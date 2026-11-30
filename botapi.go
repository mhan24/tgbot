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
		client:   &http.Client{Timeout: 45 * time.Second, CheckRedirect: sameOriginRedirect},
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
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		return nil, &APIError{method, res.StatusCode, "Unexpected redirect", 5}
	}
	headerWait := int(retryAfter(res.Header.Get("Retry-After")) / time.Second)
	reply, err := decodeObject(res.Body)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if res.StatusCode >= 400 {
			return nil, &APIError{method, res.StatusCode, "HTTP error", max(5, headerWait)}
		}
		return nil, &APIError{method, 503, "Invalid API response", 5}
	}
	if !flag(reply["ok"]) || res.StatusCode >= 400 {
		code := res.StatusCode
		if code < 400 {
			code = int(num(reply["error_code"]))
			if code < 400 || code > 599 {
				code = 503
			}
		}
		description := clipRunes(str(reply["description"]), 300)
		if description == "" {
			description = "Invalid API response"
		}
		wait := headerWait
		if v := obj(reply["parameters"])["retry_after"]; v != nil {
			if seconds, e := strconv.Atoi(fmt.Sprint(v)); e == nil && seconds > 0 && int64(seconds) <= (1<<63-1)/int64(time.Second) {
				wait = max(wait, seconds)
			}
		}
		if wait <= 0 {
			wait = 5
		}
		return nil, &APIError{method, code, description, wait}
	}
	result := reply["result"]
	if result == nil || result == false {
		return nil, &APIError{method, 503, "Missing or unsuccessful API result", 5}
	}
	switch method {
	case "getUpdates":
		if _, ok := result.([]any); !ok {
			return nil, &APIError{method, 503, "Invalid update list", 5}
		}
	case "getChatMember":
		switch obj(result)["status"] {
		case "creator", "administrator", "member", "left", "kicked":
		case "restricted":
			if _, ok := obj(result)["is_member"].(bool); !ok {
				return nil, &APIError{method, 503, "Invalid restriction status", 5}
			}
		default:
			return nil, &APIError{method, 503, "Unknown membership status", 5}
		}
	}
	return result, nil
}

func (a *TelegramAPI) Download(filePath string) ([]byte, error) {
	return a.DownloadContext(context.Background(), filePath)
}

func (a *TelegramAPI) DownloadContext(ctx context.Context, filePath string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.fileBase+filePath, nil)
	if err != nil {
		return nil, &APIError{"download", 503, "Invalid Telegram URL", 5}
	}
	res, err := a.client.Do(req)
	if err != nil {
		return nil, &APIError{"download", 503, "Network failure", 5}
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, &APIError{"download", res.StatusCode, "File download failed", 5}
	}
	// AI attachments are limited to 5 MiB even when Telegram did not report a size.
	b, err := io.ReadAll(io.LimitReader(res.Body, maxAIImageBytes+1))
	if err != nil {
		return nil, &APIError{"download", 503, "File download failed", 5}
	}
	if len(b) > maxAIImageBytes {
		return nil, &APIError{"download", 413, "File exceeds image size limit", 5}
	}
	return b, nil
}
