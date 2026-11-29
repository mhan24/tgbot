package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

type Telegram interface {
	Call(method string, data M) (any, error)
	Download(filePath string) ([]byte, error)
}

type TelegramAPI struct {
	base, fileBase string
	client         *http.Client
}

func NewTelegram(token string) *TelegramAPI {
	return &TelegramAPI{
		base:     "https://api.telegram.org/bot" + token + "/",
		fileBase: "https://api.telegram.org/file/bot" + token + "/",
		client:   &http.Client{Timeout: 45 * time.Second},
	}
}

type APIError struct {
	Method      string
	Code        int
	Description string
	RetryAfter  int
}

func (e *APIError) Permanent() bool { return e.Code == 400 || e.Code == 403 }
func (e *APIError) Error() string   { return fmt.Sprintf("%s: %d %s", e.Method, e.Code, e.Description) }

func (a *TelegramAPI) Call(method string, data M) (any, error) {
	return a.CallContext(context.Background(), method, data)
}

func (a *TelegramAPI) CallContext(ctx context.Context, method string, data M) (any, error) {
	if data == nil {
		data = M{}
	}
	body, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base+method, bytes.NewReader(body))
	if err != nil {
		return nil, &APIError{method, 503, "Invalid Telegram URL", 5}
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := a.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &APIError{method, 503, "Network failure", 5}
	}
	defer res.Body.Close()
	reply, err := decodeObject(res.Body)
	if err != nil {
		if res.StatusCode >= 400 {
			return nil, &APIError{method, res.StatusCode, "HTTP error", 5}
		}
		return nil, &APIError{method, 503, "Invalid API response", 5}
	}
	if !flag(reply["ok"]) || res.StatusCode >= 400 {
		description, ok := reply["description"].(string)
		if !ok {
			return nil, &APIError{method, 503, "Invalid API response", 5}
		}
		code := int(num(reply["error_code"]))
		if code == 0 {
			code = res.StatusCode
		}
		wait := 5
		if v := obj(reply["parameters"])["retry_after"]; v != nil {
			if seconds, e := strconv.Atoi(fmt.Sprint(v)); e == nil {
				wait = max(1, seconds)
			}
		}
		return nil, &APIError{method, code, description, wait}
	}
	result, ok := reply["result"]
	if !ok {
		return nil, &APIError{method, 503, "Missing API result", 5}
	}
	return result, nil
}

func (a *TelegramAPI) Download(filePath string) ([]byte, error) {
	res, err := a.client.Get(a.fileBase + filePath)
	if err != nil {
		return nil, &APIError{"download", 503, "Network failure", 5}
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, &APIError{"download", res.StatusCode, "File download failed", 5}
	}
	// AI attachments are limited to 5 MiB even when Telegram did not report a size.
	const limit = 5 << 20
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, &APIError{"download", 503, "File download failed", 5}
	}
	if len(b) > limit {
		return nil, &APIError{"download", 413, "File exceeds image size limit", 5}
	}
	return b, nil
}
