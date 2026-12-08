package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Telegram interface {
	Call(method string, data M) (any, error)
	Download(filePath string) ([]byte, error)
}

const maxDownloadBytes = 5 * 1024 * 1024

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

func (e *APIError) chatUnavailable() bool {
	return e.Code == 403 || e.Code == 400 && strings.EqualFold(e.Description, "Bad Request: chat not found")
}

func telegramErrorIs(err error, code int, reasons ...string) bool {
	var api *APIError
	if !errors.As(err, &api) || api.Code != code {
		return false
	}
	reason := strings.ToLower(strings.TrimSpace(api.Description))
	reason = strings.TrimPrefix(reason, strings.ToLower(http.StatusText(code))+": ")
	return slices.Contains(reasons, reason)
}

func telegramUserUnavailable(err error) bool {
	return telegramErrorIs(err, 400, "user not found", "user is deactivated", "input_user_deactivated", "user_id_invalid") ||
		telegramErrorIs(err, 403, "user is deactivated")
}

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
	case "getChat", "sendMessage", "editMessageText":
		if method == "editMessageText" && str(data["inline_message_id"]) != "" {
			if !flag(result) {
				return nil, &APIError{method, 503, "Invalid inline edit confirmation", 5}
			}
			break
		}
		chat := obj(result)
		if method != "getChat" {
			// A scheduled send can return zero. An edit must confirm the original message.
			id, ok := telegramNonnegativeInt(chat["message_id"])
			if !ok || method == "editMessageText" && (id == 0 || id != num(data["message_id"])) {
				return nil, &APIError{method, 503, "Invalid message receipt", 5}
			}
			chat = obj(chat["chat"])
		}
		if !telegramChatMatches(method, data["chat_id"], chat) {
			return nil, &APIError{method, 503, "Mismatched chat response", 5}
		}
	case "getChatMember":
		member := obj(result)
		if uid := num(data["user_id"]); uid <= 0 || num(obj(member["user"])["id"]) != uid {
			return nil, &APIError{method, 503, "Mismatched membership response", 5}
		}
		switch member["status"] {
		case "creator", "administrator", "member", "left":
		case "restricted":
			if _, ok := member["is_member"].(bool); !ok {
				return nil, &APIError{method, 503, "Invalid restriction status", 5}
			}
			for _, permission := range chatPermissions {
				if _, ok := member[permission].(bool); !ok {
					return nil, &APIError{method, 503, "Incomplete member permissions", 5}
				}
			}
			fallthrough
		case "kicked":
			if _, ok := telegramNonnegativeInt(member["until_date"]); !ok {
				return nil, &APIError{method, 503, "Invalid restriction expiry", 5}
			}
		default:
			return nil, &APIError{method, 503, "Unknown membership status", 5}
		}
	case "deleteMessage", "restrictChatMember", "banChatMember", "unbanChatMember", "approveChatJoinRequest", "declineChatJoinRequest", "pinChatMessage":
		if !flag(result) {
			return nil, &APIError{method, 503, "Invalid action confirmation", 5}
		}
	}
	return result, nil
}

func telegramNonnegativeInt(value any) (int64, bool) {
	switch n := value.(type) {
	case json.Number:
		id, err := n.Int64()
		return id, err == nil && id >= 0
	case int:
		return int64(n), n >= 0
	case int64:
		return n, n >= 0
	}
	return 0, false
}

func telegramChatMatches(method string, ref any, chat M) bool {
	id := num(chat["id"])
	if id == 0 {
		return false
	}
	target := fmt.Sprint(ref)
	handle, named := strings.CutPrefix(target, "@")
	if !named {
		want, err := strconv.ParseInt(target, 10, 64)
		return err == nil && want == id
	}
	if handle == "" {
		return false
	}
	// Only getChat returns the full list of active aliases.
	if method != "getChat" || strings.EqualFold(handle, str(chat["username"])) {
		return true
	}
	return slices.ContainsFunc(list(chat["active_usernames"]), func(v any) bool { return strings.EqualFold(handle, str(v)) })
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
	// Attachments are limited to 5 MiB even when Telegram did not report a size.
	b, err := io.ReadAll(io.LimitReader(res.Body, maxDownloadBytes+1))
	if err != nil {
		return nil, &APIError{"download", 503, "File download failed", 5}
	}
	if len(b) > maxDownloadBytes {
		return nil, &APIError{"download", 413, "File exceeds image size limit", 5}
	}
	return b, nil
}
