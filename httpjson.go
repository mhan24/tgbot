package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

type M = map[string]any

func obj(v any) M      { m, _ := v.(M); return m }
func str(v any) string { s, _ := v.(string); return s }
func flag(v any) bool  { b, _ := v.(bool); return b }
func list(v any) []any { a, _ := v.([]any); return a }

func num(v any) int64 {
	switch n := v.(type) {
	case json.Number:
		i, _ := n.Int64()
		return i
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	case float32:
		return int64(n)
	}
	return 0
}

type HTTPStatus struct {
	Code   int
	Detail string
}

func (e *HTTPStatus) Error() string { return fmt.Sprintf("HTTP %d", e.Code) }

// Keep JSON numbers as decimals, including Telegram IDs and exchange rates.
func decodeObject(r io.Reader) (M, error) {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	var m M
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, errors.New("unreadable response")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unreadable response")
	}
	return m, nil
}

func httpJSON(method, url string, body any, headers map[string]string, timeout time.Duration) (M, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return nil, errors.New("invalid request URL")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "tgbot/1.0")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	client := http.Client{Timeout: timeout}
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("request failed")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 1200))
		detail := []rune(string(data))
		if len(detail) > 300 {
			detail = detail[:300]
		}
		return nil, &HTTPStatus{Code: res.StatusCode, Detail: string(detail)}
	}
	return decodeObject(res.Body)
}
