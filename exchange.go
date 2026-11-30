package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"math"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const rateUsage = "用法：/rate 100 USD CNY，或 /rate USD CNY。"
const metaSchema = "CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY,value TEXT);"

var errRateUnavailable = errors.New("汇率服务暂时不可用，请稍后重试。")
var amountPattern = regexp.MustCompile(`^(?:[0-9]{1,15}|[0-9]{1,3}(?:,[0-9]{3}){1,4}|[0-9]{1,3}(?:_[0-9]{3}){1,4})(?:\.[0-9]{1,8})?$`)
var amountSeparators = strings.NewReplacer(",", "", "_", "")

type Exchange struct {
	db  *sql.DB
	url string
	mu  sync.Mutex
}

func NewExchange(db *sql.DB) (*Exchange, error) {
	_, err := db.Exec(metaSchema + "CREATE TABLE IF NOT EXISTS rates(base TEXT PRIMARY KEY, stamp INTEGER, fetched INTEGER, payload TEXT NOT NULL)")
	if err != nil {
		return nil, err
	}
	return &Exchange{db: db, url: "https://api.exchangerate.fun/latest?base=USD"}, nil
}

func upstreamCooling(db *sql.DB, key string) (bool, error) {
	var waiting bool
	err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM meta WHERE key=? AND cast(value AS INTEGER)>unixepoch())", key).Scan(&waiting)
	return waiting, err
}

func deferUpstream(db *sql.DB, key string, delay time.Duration) error {
	// Round up so the whole-second SQLite timestamp never shortens Retry-After.
	until := time.Now().Add(delay).Unix() + 1
	_, err := db.Exec(`INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE
		SET value=max(cast(value AS INTEGER),cast(excluded.value AS INTEGER))`, key, until)
	return err
}

func (e *Exchange) usdRates() (rates M, stamp int64, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var fetched int64
	var raw string
	now := time.Now()
	err = e.db.QueryRow("SELECT stamp,fetched,payload FROM rates WHERE base='USD'").Scan(&stamp, &fetched, &raw)
	if err == nil && now.Unix()-fetched < 3600 {
		if cached, parseErr := decodeObject(strings.NewReader(raw)); parseErr == nil && len(cached) > 0 {
			return cached, stamp, nil
		}
	}
	if err != nil && err != sql.ErrNoRows {
		return nil, 0, errRateUnavailable
	}
	if cooling, err := upstreamCooling(e.db, "exchange_retry"); err != nil || cooling {
		return nil, 0, errRateUnavailable
	}
	payload, err := httpJSON(http.MethodGet, e.url, nil, nil, 6*time.Second)
	rates = obj(payload["rates"])
	if err != nil || len(rates) == 0 {
		if dbErr := deferUpstream(e.db, "exchange_retry", httpRetryDelay(err, 30*time.Second)); dbErr != nil {
			log.Printf("Saving exchange retry deadline: %v", dbErr)
		}
		return nil, 0, errRateUnavailable
	}
	stamp = num(payload["timestamp"])
	if s, ok := payload["timestamp"].(string); ok {
		if parsed, err := strconv.ParseInt(s, 10, 64); err == nil {
			stamp = parsed
		}
	}
	encoded, err := json.Marshal(rates)
	if err != nil {
		return nil, 0, errRateUnavailable
	}
	_, err = e.db.Exec("INSERT OR REPLACE INTO rates(base,stamp,fetched,payload) VALUES ('USD',?,?,?)", stamp, now.Unix(), string(encoded))
	if err != nil {
		return nil, 0, errRateUnavailable
	}
	return rates, stamp, nil
}

// Eight significant decimal digits, using round-half-to-even on the exact ratio.
func formatRate(r *big.Rat) string {
	if r.Sign() == 0 {
		return "0"
	}
	n, d := new(big.Int).Set(r.Num()), new(big.Int).Set(r.Denom())
	exponent := len(n.String()) - len(d.String())
	power := func(ex int) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(ex)), nil) }
	if exponent >= 0 {
		if n.Cmp(new(big.Int).Mul(d, power(exponent))) < 0 {
			exponent--
		}
	} else if new(big.Int).Mul(n, power(-exponent)).Cmp(d) < 0 {
		exponent--
	}
	places := 7 - exponent
	if places >= 0 {
		n.Mul(n, power(places))
	} else {
		d.Mul(d, power(-places))
	}
	q, remain := new(big.Int), new(big.Int)
	q.QuoRem(n, d, remain)
	cmp := remain.Lsh(remain, 1).Cmp(d)
	if cmp > 0 || (cmp == 0 && q.Bit(0) == 1) {
		q.Add(q, big.NewInt(1))
	}
	digits := q.String()
	if places <= 0 {
		return digits + strings.Repeat("0", -places)
	}
	if len(digits) <= places {
		digits = strings.Repeat("0", 1+places-len(digits)) + digits
	}
	split := len(digits) - places
	return strings.TrimSuffix(strings.TrimRight(digits[:split]+"."+digits[split:], "0"), ".")
}

func (e *Exchange) Convert(args []string) (string, error) {
	if len(args) != 2 && len(args) != 3 {
		return "", errors.New(rateUsage)
	}
	raw := "1"
	if len(args) == 3 {
		raw = args[0]
		args = args[1:]
	}
	if !amountPattern.MatchString(raw) {
		return "", errors.New("金额格式不正确：最多 15 位整数、8 位小数，不接受负数与科学计数。")
	}
	raw = amountSeparators.Replace(raw)
	amount, _ := new(big.Rat).SetString(raw)
	rates, stamp, err := e.usdRates()
	if err != nil {
		return "", err
	}
	source, target := strings.ToUpper(args[0]), strings.ToUpper(args[1])
	readRate := func(code string) (*big.Rat, error) {
		value, ok := rates[code]
		if !ok {
			return nil, fmt.Errorf("暂不支持币种 %s，例如 /rate USD CNY。", html.EscapeString(clipRunes(code, 32)))
		}
		var decimal string
		switch v := value.(type) {
		case json.Number:
			decimal = v.String()
		case string:
			decimal = v
		}
		if len(decimal) > 128 {
			return nil, errRateUnavailable
		}
		// Bound the exponent before constructing an exact arbitrary-precision rate.
		f, parseErr := strconv.ParseFloat(decimal, 64)
		if parseErr != nil || !(f > 0) || math.IsInf(f, 0) {
			return nil, errRateUnavailable
		}
		r, ok := new(big.Rat).SetString(decimal)
		if !ok {
			return nil, errRateUnavailable
		}
		return r, nil
	}
	from, err := readRate(source)
	if err != nil {
		return "", err
	}
	to, err := readRate(target)
	if err != nil {
		return "", err
	}
	unit := new(big.Rat).Quo(to, from)
	result := new(big.Rat).Mul(unit, amount)
	when := "来源未提供"
	if stamp > 0 {
		when = time.Unix(stamp, 0).In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04") + "（北京时间，每小时更新）"
	}
	source, target = html.EscapeString(source), html.EscapeString(target)
	return fmt.Sprintf("%s %s = %s %s\n单位汇率：1 %s = %s %s\n数据时间：%s\n来源：exchangerate.fun",
		raw, source, formatRate(result), target, source, formatRate(unit), target, when), nil
}
