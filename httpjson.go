package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type M = map[string]any

func obj(v any) M      { m, _ := v.(M); return m }
func str(v any) string { s, _ := v.(string); return s }
func flag(v any) bool  { b, _ := v.(bool); return b }
func list(v any) []any { a, _ := v.([]any); return a }

func clipRunes(text string, limit int) string {
	count := 0
	for i := range text {
		if count == limit {
			return text[:i]
		}
		count++
	}
	return text
}

func num(v any) int64 {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0
		}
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
	Code       int
	RetryAfter time.Duration
}

func (e *HTTPStatus) Error() string { return fmt.Sprintf("HTTP %d", e.Code) }

// Retry-After accepts whole seconds or an HTTP date.
func retryAfter(header string) time.Duration {
	if header == "" {
		return 0
	}
	if seconds, err := strconv.ParseUint(header, 10, 64); err == nil {
		return time.Duration(min(seconds, uint64((1<<63-1)/int64(time.Second)))) * time.Second
	}
	if date, err := http.ParseTime(header); err == nil {
		return max(0, date.Sub(time.Now().Truncate(time.Second)))
	}
	return 0
}

func httpRetryDelay(err error, minimum time.Duration) time.Duration {
	var status *HTTPStatus
	if errors.As(err, &status) {
		return max(minimum, status.RetryAfter)
	}
	return minimum
}

var errHTTPTimeout = errors.New("request timed out")
var errHTTPRequest = errors.New("request failed")
var errHTTPResponse = errors.New("unreadable response")

// Keep timeout information without exposing request URLs, tokens or response data.
func safeHTTPError(err, fallback error) error {
	var networkErr net.Error
	if errors.As(err, &networkErr) && networkErr.Timeout() {
		return errHTTPTimeout
	}
	return fallback
}

// Keep JSON numbers as decimals, including Telegram IDs and exchange rates.
func decodeObject(r io.Reader) (M, error) {
	const maxJSONBytes = 16 << 20
	body := &io.LimitedReader{R: r, N: maxJSONBytes + 1}
	dec := json.NewDecoder(body)
	dec.UseNumber()
	var m M
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, safeHTTPError(err, errHTTPResponse)
	}
	if _, err := dec.Token(); err != io.EOF || body.N == 0 {
		return nil, safeHTTPError(err, errHTTPResponse)
	}
	return m, nil
}

func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	origin := via[0].URL
	if len(via) >= 10 || req.URL.Scheme != origin.Scheme || !strings.EqualFold(req.URL.Host, origin.Host) {
		return http.ErrUseLastResponse
	}
	return nil
}

func httpJSON(method, url string, body any, headers map[string]string, timeout time.Duration) (M, error) {
	return httpJSONContext(context.Background(), method, url, body, headers, timeout)
}

func httpJSONContext(ctx context.Context, method, url string, body any, headers map[string]string, timeout time.Duration) (M, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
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
	if method == http.MethodPost {
		// A redirect may otherwise forward API keys and private request bodies.
		client.CheckRedirect = sameOriginRedirect
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, safeHTTPError(err, errHTTPRequest)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, &HTTPStatus{Code: res.StatusCode, RetryAfter: retryAfter(res.Header.Get("Retry-After"))}
	}
	return decodeObject(res.Body)
}
