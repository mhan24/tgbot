package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

//go:embed verify_page.html
var verificationPage string

const cfSiteverify = "https://challenges.cloudflare.com/turnstile/v0/siteverify"
const maxVerificationBody = 16384

var (
	validChallenge   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	validMathAnswer  = regexp.MustCompile(`^[0-9]{1,3}$`)
	testTurnstileKey = regexp.MustCompile(`^[123]x0+(AA|BB|AB|FF)$`)
)

func validateTurnstile(cfg map[string]string) error {
	raw := cfg["TURNSTILE_URL"]
	target, err := url.Parse(raw)
	if err != nil || target.Scheme != "https" || target.Hostname() == "" || target.User != nil ||
		strings.ContainsAny(raw, "\\?#") || strings.IndexFunc(raw, unicode.IsSpace) >= 0 ||
		cfg["TURNSTILE_SITE_KEY"] == "" || cfg["TURNSTILE_SECRET_KEY"] == "" || cfg["TELEGRAM_BOT_TOKEN"] == "" {
		return errors.New("configure an HTTPS verification URL, Turnstile site key and secret, and bot token")
	}
	if target.Port() != "" {
		port, err := strconv.Atoi(target.Port())
		if err != nil || port < 1 || port > 65535 {
			return errors.New("invalid Turnstile URL port")
		}
	}
	if cfg["TURNSTILE_SITE_KEY"] == cfg["TURNSTILE_SECRET_KEY"] {
		return errors.New("请分别填写 Turnstile 站点密钥和私钥，两者不能相同")
	}
	for _, key := range []string{cfg["TURNSTILE_SITE_KEY"], cfg["TURNSTILE_SECRET_KEY"]} {
		if testTurnstileKey.MatchString(key) {
			return errors.New("use production Cloudflare Turnstile keys")
		}
	}
	return nil
}

func verificationHMAC(key []byte, value string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(value))
	return mac.Sum(nil)
}

func telegramWebUser(initData, token string, now time.Time) (int64, bool) {
	pairs := strings.Split(initData, "&")
	if len(pairs) > 64 {
		return 0, false
	}
	fields := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		rawKey, rawValue, ok := strings.Cut(pair, "=")
		key, err1 := url.QueryUnescape(rawKey)
		value, err2 := url.QueryUnescape(rawValue)
		if !ok || err1 != nil || err2 != nil || key == "" || strings.ContainsAny(key, "=\r\n") || strings.ContainsAny(value, "\r\n") {
			return 0, false
		}
		if _, duplicate := fields[key]; duplicate {
			return 0, false
		}
		fields[key] = value
	}
	rawHash := fields["hash"]
	if len(rawHash) != 64 || strings.ToLower(rawHash) != rawHash {
		return 0, false
	}
	sig, err := hex.DecodeString(rawHash)
	if err != nil {
		return 0, false
	}
	delete(fields, "hash")
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	lines := make([]string, len(keys))
	for i, key := range keys {
		lines[i] = key + "=" + fields[key]
	}
	signingKey := verificationHMAC([]byte("WebAppData"), token)
	if !hmac.Equal(sig, verificationHMAC(signingKey, strings.Join(lines, "\n"))) {
		return 0, false
	}
	stamp, err := strconv.ParseInt(fields["auth_date"], 10, 64)
	if err != nil || stamp < now.Unix()-300 || stamp > now.Unix()+30 {
		return 0, false
	}
	var user struct {
		ID int64 `json:"id"`
	}
	if err = json.Unmarshal([]byte(fields["user"]), &user); err != nil || user.ID <= 0 {
		return 0, false
	}
	return user.ID, true
}

func mathQuestion(token string, uid int64, nonce string) (string, int) {
	digest := verificationHMAC([]byte(token), fmt.Sprintf("join-math-v1:%d:%s", uid, nonce))
	left, right := 2+int(digest[0])%12, 1+int(digest[1])%9
	if digest[2]%2 != 0 {
		return fmt.Sprintf("%d + %d", left, right), left + right
	}
	if right > left {
		left, right = right, left
	}
	return fmt.Sprintf("%d − %d", left, right), left - right
}

type verificationHTTP struct {
	path, host, page, token, secret, siteverify string
	client                                      *http.Client
	verification                                *Verification
	complete                                    func(int64, string) (int, string)
	slots                                       chan struct{}
}

func newTurnstileHandler(cfg map[string]string, verification *Verification, complete func(int64, string) (int, string)) (http.Handler, error) {
	if err := validateTurnstile(cfg); err != nil {
		return nil, err
	}
	target, _ := url.Parse(cfg["TURNSTILE_URL"])
	path := target.EscapedPath()
	if path == "" {
		path = "/"
	}
	return &verificationHTTP{path: path, host: strings.ToLower(target.Hostname()),
		page:  strings.ReplaceAll(verificationPage, "__SITE_KEY__", html.EscapeString(cfg["TURNSTILE_SITE_KEY"])),
		token: cfg["TELEGRAM_BOT_TOKEN"], secret: cfg["TURNSTILE_SECRET_KEY"], siteverify: cfSiteverify,
		client: &http.Client{Timeout: 8 * time.Second, CheckRedirect: sameOriginRedirect}, verification: verification, complete: complete, slots: make(chan struct{}, 24)}, nil
}

func (h *verificationHTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.EscapedPath() != h.path {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, h.page)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		w.WriteHeader(405)
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		http.NotFound(w, r)
		return
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		w.WriteHeader(415)
		return
	}
	if r.ContentLength > maxVerificationBody || r.ContentLength == 0 {
		w.WriteHeader(413)
		return
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		w.WriteHeader(503)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxVerificationBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			w.WriteHeader(413)
		} else {
			w.WriteHeader(400)
		}
		return
	}
	var payload map[string]any
	if err = json.Unmarshal(body, &payload); err != nil || payload == nil {
		w.WriteHeader(400)
		return
	}
	status, key, message := h.verify(r, payload)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{key: message})
}

func (h *verificationHTTP) verify(r *http.Request, payload map[string]any) (int, string, string) {
	challenge, _ := payload["challenge"].(string)
	if !validChallenge.MatchString(challenge) {
		return 400, "message", "验证链接有误，请从机器人私聊重新打开。"
	}
	initData, _ := payload["initData"].(string)
	uid, ok := telegramWebUser(initData, h.token, time.Now())
	if !ok {
		return 401, "message", "Telegram 身份验证已失效，请从机器人私聊重新打开。"
	}
	row, err := h.verification.row(uid)
	if err != nil {
		log.Printf("verification lookup uid=%d: %v", uid, err)
		return 503, "message", "暂时无法读取验证状态，请稍后重试。"
	}
	if status, msg := row.challengeStatus(challenge); status != 0 {
		return status, "message", msg
	}
	question, expected := mathQuestion(h.token, uid, challenge)
	if payload["operation"] == "question" {
		return 200, "question", question
	}
	answer, _ := payload["answer"].(string)
	answer = strings.TrimSpace(answer)
	if !validMathAnswer.MatchString(answer) {
		return 422, "message", "请输入计算结果。如果没有看到题目，请重新打开验证页。"
	}
	token, _ := payload["token"].(string)
	if len(token) == 0 || len(token) > 2048 {
		return 400, "message", "请重新完成 Cloudflare 验证。"
	}
	data, _ := json.Marshal(map[string]string{"secret": h.secret, "response": token})
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, h.siteverify, bytes.NewReader(data))
	if err != nil {
		return 503, "message", "暂时无法连接 Cloudflare，请稍后重试。"
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		return 503, "message", "暂时无法连接 Cloudflare，请稍后重试。"
	}
	defer resp.Body.Close()
	var result struct {
		Success                 *bool `json:"success"`
		Hostname, Action, Cdata string
		Codes                   []string `json:"error-codes"`
	}
	const maxResponse = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse || resp.StatusCode/100 != 2 || json.Unmarshal(body, &result) != nil || result.Success == nil {
		return 503, "message", "暂时无法连接 Cloudflare，请稍后重试。"
	}
	if !*result.Success {
		for _, code := range result.Codes {
			switch code {
			case "internal-error", "missing-input-secret", "invalid-input-secret", "bad-request":
				log.Printf("Turnstile siteverify: %s", code)
				return 503, "message", "人机验证服务暂时不可用，请稍后重试。"
			}
		}
	}
	if !*result.Success || result.Hostname != h.host || result.Action != "group_join" || result.Cdata != challenge {
		return 403, "message", "Cloudflare 验证未通过，请重新验证。"
	}
	value, _ := strconv.Atoi(answer)
	if value != expected {
		return 422, "message", "答案不正确，请再算一次。"
	}
	status, msg := h.complete(uid, challenge)
	return status, "message", msg
}
