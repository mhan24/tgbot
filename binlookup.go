package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
)

const binUsage = "用法：/bin 45717360（6–8 位数字）。"
const binCacheTTL = 24 * time.Hour

var errBinUnavailable = errors.New("BIN 查询服务暂时不可用，请稍后重试。")
var binLevels = regexp.MustCompile(`(?i)BUSINESS|CORPORATE|PLATINUM|GOLD|CLASSIC|SIGNATURE|INFINITE|WORLD|PREMIER|PREMIUM`)
var binCommercial = regexp.MustCompile(`(?i)BUSINESS|CORPORATE|COMMERCIAL`)
var binFunding = map[string]string{"credit": "贷记", "debit": "借记", "charge": "签账", "prepaid": "预付"}
var binCurrency = map[string]string{"CNY": "人民币", "USD": "美元", "EUR": "欧元", "GBP": "英镑", "JPY": "日元", "HKD": "港币", "TWD": "新台币", "KRW": "韩元", "SGD": "新加坡元", "AUD": "澳元"}

type BinLookup struct {
	db  *sql.DB
	url string
	mu  sync.Mutex
}

func NewBinLookup(db *sql.DB) (*BinLookup, error) {
	_, err := db.Exec(metaSchema + "CREATE TABLE IF NOT EXISTS bin_cache(bin TEXT PRIMARY KEY, fetched INTEGER, payload TEXT NOT NULL)")
	if err != nil {
		return nil, err
	}
	return &BinLookup{db: db, url: "https://lookup.binlist.net/"}, nil
}

func (b *BinLookup) Prune() error {
	_, err := b.db.Exec("DELETE FROM bin_cache WHERE fetched <= ?", time.Now().Add(-binCacheTTL).Unix())
	return err
}

type binPayload struct {
	Version   int    `json:"v"`
	NotFound  bool   `json:"not_found,omitempty"`
	Scheme    string `json:"scheme"`
	Brand     string `json:"brand"`
	Type      string `json:"type"`
	Prepaid   *bool  `json:"prepaid"`
	Country   string `json:"country"`
	Emoji     string `json:"emoji"`
	Alpha2    string `json:"alpha2"`
	Currency  string `json:"currency"`
	BankName  string `json:"bank_name"`
	BankURL   string `json:"bank_url"`
	BankPhone string `json:"bank_phone"`
}

func (p binPayload) usable() bool {
	return p.Version == 3 && p != (binPayload{Version: 3})
}

// Reserve room for labels and flags in the 4096-unit message. When necessary,
// omit whole fields so a shortened phone number or URL is never shown as valid.
func (p *binPayload) fitReply() {
	fields := [...]*string{&p.Scheme, &p.Brand, &p.Type, &p.Country, &p.Emoji, &p.Alpha2, &p.Currency, &p.BankName, &p.BankURL, &p.BankPhone}
	var sizes [len(fields)]int
	total := 0
	for i, field := range fields {
		for _, r := range *field {
			sizes[i] += utf16.RuneLen(r)
		}
		total += sizes[i]
	}
	for total > 3800 {
		i := slices.Index(sizes[:], slices.Max(sizes[:]))
		total -= sizes[i]
		sizes[i] = 0
		*fields[i] = ""
	}
}

func cleanBinValue(v any) string {
	text := strings.TrimSpace(str(v))
	if strings.EqualFold(text, "unknown") {
		return ""
	}
	return text
}

func normalizeBin(data M) binPayload {
	c, b := obj(data["country"]), obj(data["bank"])
	var prepaid *bool
	if value, ok := data["prepaid"].(bool); ok {
		prepaid = &value
	}
	return binPayload{
		Version: 3, Scheme: cleanBinValue(data["scheme"]), Brand: cleanBinValue(data["brand"]),
		Type: cleanBinValue(data["type"]), Prepaid: prepaid,
		Country: cleanBinValue(c["name"]), Emoji: cleanBinValue(c["emoji"]),
		Alpha2: cleanBinValue(c["alpha2"]), Currency: cleanBinValue(c["currency"]),
		BankName: cleanBinValue(b["name"]), BankURL: cleanBinValue(b["url"]), BankPhone: cleanBinValue(b["phone"]),
	}
}

func (b *BinLookup) Query(args []string) (string, error) {
	var digits strings.Builder
	for _, arg := range args {
		for _, r := range arg {
			if r >= '0' && r <= '9' {
				digits.WriteRune(r)
			} else if r != '-' && !unicode.IsSpace(r) {
				return "", errors.New(binUsage)
			}
		}
	}
	number := digits.String()
	if len(number) < 6 || len(number) > 8 {
		return "", errors.New(binUsage)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var fetched int64
	var raw string
	now := time.Now()
	err := b.db.QueryRow("SELECT fetched,payload FROM bin_cache WHERE bin=?", number).Scan(&fetched, &raw)
	if err == nil {
		var cached binPayload
		if fetched > now.Add(-binCacheTTL).Unix() && json.Unmarshal([]byte(raw), &cached) == nil {
			cached.fitReply()
			if cached.usable() {
				return cached.format(number)
			}
		}
		if _, err = b.db.Exec("DELETE FROM bin_cache WHERE bin=?", number); err != nil {
			return "", errBinUnavailable
		}
	} else if err != sql.ErrNoRows {
		return "", errBinUnavailable
	}
	if cooling, err := upstreamCooling(b.db, "bin_retry"); err != nil || cooling {
		return "", errBinUnavailable
	}
	data, err := httpJSON(http.MethodGet, b.url+number, nil, map[string]string{"Accept-Version": "3"}, 6*time.Second)
	var status *HTTPStatus
	p := normalizeBin(data)
	p.fitReply()
	p.NotFound = errors.As(err, &status) && status.Code == http.StatusNotFound
	if (err != nil && !p.NotFound) || !p.usable() {
		if err := deferUpstream(b.db, "bin_retry", httpRetryDelay(err, 30*time.Second)); err != nil {
			return "", errBinUnavailable
		}
		if status != nil && status.Code == 429 {
			return "", errors.New("BIN 查询上游限流，请稍后再试。")
		}
		return "", errBinUnavailable
	}
	encoded, err := json.Marshal(p)
	if err != nil {
		return "", errBinUnavailable
	}
	_, err = b.db.Exec("INSERT OR REPLACE INTO bin_cache(bin,fetched,payload) VALUES(?,?,?)", number, time.Now().Unix(), string(encoded))
	if err != nil {
		return "", errBinUnavailable
	}
	return p.format(number)
}

func binTitle(s string) string {
	newWord := true
	return strings.Map(func(c rune) rune {
		start := newWord
		newWord = !unicode.IsLetter(c)
		if start {
			return unicode.ToTitle(c)
		}
		return unicode.ToLower(c)
	}, s)
}

func (p binPayload) format(number string) (string, error) {
	if p.NotFound {
		return "", fmt.Errorf("BIN %s 未收录，请确认号码后重试。", number)
	}
	show := func(s string) string {
		if s == "" {
			return "未知"
		}
		return html.EscapeString(s)
	}
	mark := func(ok bool) string {
		if ok {
			return "✓"
		}
		return "×"
	}
	kind := binFunding[strings.ToLower(p.Type)]
	if kind == "" {
		kind = p.Type
	}
	country := strings.ReplaceAll(p.Country, " (Province of China)", "")
	if strings.Contains(strings.ToLower(country), "taiwan") {
		country = "台湾"
	}
	currency := binCurrency[strings.ToUpper(p.Currency)]
	if currency == "" {
		currency = p.Currency
	}
	alpha := p.Alpha2
	if alpha == "" {
		alpha = "-"
	}
	prepaid, commercial := "未知", "未知"
	if p.Prepaid != nil {
		prepaid = mark(*p.Prepaid)
	}
	if p.Brand != "" {
		commercial = mark(binCommercial.MatchString(p.Brand))
	}
	lines := []string{"💳 卡头检测",
		fmt.Sprintf("🔢 卡头：%s", number),
		fmt.Sprintf("🌐 品牌：%s", show(binTitle(p.Scheme))),
		fmt.Sprintf("🔖 类型：%s", show(kind)),
		fmt.Sprintf("💎 等级：%s", show(binTitle(binLevels.FindString(p.Brand)))),
		fmt.Sprintf("🌍 国家：%s %s（%s）", html.EscapeString(p.Emoji), show(country), html.EscapeString(alpha)),
		fmt.Sprintf("💱 货币：%s", show(currency)),
		"🏦 银行：" + show(p.BankName),
		fmt.Sprintf("💰 预付卡：%s", prepaid),
		fmt.Sprintf("🧾 商业卡：%s", commercial),
	}
	if p.BankURL != "" {
		lines = append(lines, "🔗 发卡行网址："+show(p.BankURL))
	}
	if p.BankPhone != "" {
		lines = append(lines, "☎️ 发卡行电话："+show(p.BankPhone))
	}
	return strings.Join(lines, "\n"), nil
}
