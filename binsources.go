package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

type binSource string

const (
	binNet        binSource = "binlist.net"
	binIO         binSource = "binlist.io"
	onlineChecker binSource = "onlinechecker.io"
)

func (s binSource) key() string {
	if s == binNet {
		return "bin" // Honor deadlines saved by older versions.
	}
	return "bin_" + string(s)
}

func (b *BinLookup) cooldown(s binSource) error {
	var key string
	var seconds int64
	err := b.db.QueryRow(`SELECT key, CAST(value AS INTEGER)-unixepoch() AS remaining
		FROM meta WHERE key IN (?,?) AND remaining > 0
		ORDER BY remaining DESC LIMIT 1`, s.key()+"_retry", s.key()+"_rate_retry").Scan(&key, &seconds)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil || key != s.key()+"_rate_retry" {
		return errBinUnavailable
	}
	return fmt.Errorf("BIN 查询上游限流，请在 %d 秒后重试。", seconds)
}

func (b *BinLookup) lookupFailure(s binSource, err error, elapsed time.Duration) error {
	// httpJSON returns sanitized errors. Never log the URL or BIN.
	log.Printf("BIN lookup via %s failed after %s: %v", s, elapsed.Round(time.Millisecond), err)
	switch {
	case errors.Is(err, errHTTPTimeout):
		return errors.New("BIN 查询上游响应超时，请稍后重试。")
	case errors.Is(err, errHTTPRequest):
		return errors.New("无法连接 BIN 查询服务，请稍后重试。")
	}
	key := s.key() + "_retry"
	var status *HTTPStatus
	if errors.As(err, &status) && status.Code == http.StatusTooManyRequests {
		key = s.key() + "_rate_retry"
	}
	if dbErr := deferUpstream(b.db, key, httpRetryDelay(err, 30*time.Second)); dbErr != nil {
		log.Printf("Saving BIN retry deadline: %v", dbErr)
		return errBinUnavailable
	}
	if cooldown := b.cooldown(s); cooldown != nil {
		return cooldown
	}
	return errBinUnavailable
}

// The lock in Query protects the rotation and coalesces concurrent cache misses.
func (b *BinLookup) lookup(number string) (binPayload, error) {
	order := []binSource{onlineChecker, binNet, binIO}
	if len(number) == 6 {
		// Reserve Binlist.net's small quota for fallback and longer prefixes.
		order = []binSource{binIO, onlineChecker, binNet}
		if b.swap {
			order[0], order[1] = order[1], order[0]
		}
		b.swap = !b.swap
	}
	deadline := time.Now().Add(b.timeout)
	var partial binPayload
	var failure error
	for _, s := range order {
		if b.urls[s] == "" || (s == binIO && partial.PrefixOnly) {
			continue
		}
		if err := b.cooldown(s); err != nil {
			if failure == nil {
				failure = err
			}
			continue
		}
		budget := time.Until(deadline)
		if budget <= 0 {
			failure = errors.New("BIN 查询上游响应超时，请稍后重试。")
			break
		}
		limit := 3 * time.Second
		if s == binNet {
			limit = 4 * time.Second
		}
		start := time.Now()
		p, err := s.fetch(b.urls[s], number, min(budget, limit))
		if err != nil {
			report := b.lookupFailure(s, err, time.Since(start))
			if failure == nil {
				failure = report
			}
			continue
		}
		if p.NotFound {
			continue
		}
		if p.PrefixOnly {
			partial = p
			continue
		}
		return p, nil
	}
	if partial.PrefixOnly {
		return partial, nil
	}
	if failure != nil {
		return binPayload{}, failure
	}
	// Only cache a miss when all sources answered definitively.
	return binPayload{Version: 3, NotFound: true}, nil
}

func (s binSource) fetch(base, number string, timeout time.Duration) (binPayload, error) {
	url := base + number
	headers := map[string]string{"User-Agent": "tgbot/1.0 (+https://github.com/mhan24/tgbot)"}
	switch s {
	case binIO:
		url = base + number[:6] + "/"
	case binNet:
		headers["Accept-Version"] = "3"
	}
	data, err := httpJSON(http.MethodGet, url, nil, headers, timeout)
	var status *HTTPStatus
	if errors.As(err, &status) && status.Code == http.StatusNotFound && s != binIO {
		return binPayload{Version: 3, NotFound: true}, nil
	}
	if err != nil {
		return binPayload{}, err
	}
	p := normalizeBin(data)
	switch s {
	case binIO:
		if success, ok := data["success"].(bool); ok && !success && str(data["reason"]) == "No BIN number was found." {
			return binPayload{Version: 3, NotFound: true}, nil
		}
		if !flag(data["success"]) || str(obj(data["number"])["iin"]) != number[:6] {
			return binPayload{}, errHTTPResponse
		}
		p.Brand = cleanBinValue(data["category"])
		p.PrefixOnly = len(number) > 6
	case onlineChecker:
		matched := fmt.Sprint(data["bin"])
		if (matched != number && matched != number[:6]) || flag(data["isError"]) || flag(data["isDeleted"]) {
			return binPayload{}, errHTTPResponse
		}
		p = binPayload{
			Version: 3, PrefixOnly: matched != number,
			Scheme: cleanBinValue(data["brand"]), Brand: cleanBinValue(data["category"]),
			Type: cleanBinValue(data["type"]), Country: cleanBinValue(data["country"]),
			Alpha2: cleanBinValue(data["alpha2"]), BankName: cleanBinValue(data["issuer"]),
			BankURL: cleanBinValue(data["bankUrl"]), BankPhone: cleanBinValue(data["bankPhone"]),
		}
	}
	if p.Prepaid == nil && (strings.EqualFold(p.Type, "prepaid") || strings.EqualFold(p.Brand, "prepaid")) {
		prepaid := true
		p.Prepaid = &prepaid
	}
	p.fitReply()
	if !p.usable() {
		return binPayload{}, errors.New("empty BIN result")
	}
	return p, nil
}
