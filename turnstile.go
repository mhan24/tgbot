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
	"strconv"
	"strings"
	"time"
	"unicode"
)

//go:embed verify_page.html
var verificationPage string

const cfSiteverify = "https://challenges.cloudflare.com/turnstile/v0/siteverify"
const maxVerificationBody = 16384
const fallbackDelay = 10 * time.Second
const fallbackPhrase = "我不是机器人"

var (
	validChallenge   = regexp.MustCompile(`^[a-f0-9]{32}$`)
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

// Group deep links expose the nonce. Only the private card includes this signature.
func webSignature(token, nonce string) string {
	return hex.EncodeToString(verificationHMAC([]byte(token), "join-web-v1:"+nonce))
}

// The browser cannot prove a widget outage. Bind the fallback to the question
// and a server-issued start time rather than trusting a client error flag.
func fallbackTicket(token, challenge, readyAt string) string {
	mac := verificationHMAC([]byte(token), "join-phrase-v1:"+challenge+":"+readyAt)
	return readyAt + "." + hex.EncodeToString(mac)
}

func fallbackReady(token, challenge, ticket string) bool {
	readyAt, _, ok := strings.Cut(ticket, ".")
	stamp, err := strconv.ParseInt(readyAt, 10, 64)
	return ok && err == nil && stamp <= time.Now().UnixMilli() &&
		hmac.Equal([]byte(ticket), []byte(fallbackTicket(token, challenge, readyAt)))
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
	slots                                       chan struct{}
}

func newTurnstileHandler(cfg map[string]string, verification *Verification) (http.Handler, error) {
	if err := validateTurnstile(cfg); err != nil {
		return nil, err
	}
	target, _ := url.Parse(cfg["TURNSTILE_URL"])
	path := target.EscapedPath()
	if path == "" {
		path = "/"
	}
	page := strings.ReplaceAll(verificationPage, "__SITE_KEY__", html.EscapeString(cfg["TURNSTILE_SITE_KEY"]))
	if verification != nil {
		page = strings.ReplaceAll(page, "__BOT_NAME__", html.EscapeString(verification.b.username))
	}
	return &verificationHTTP{path: path, host: strings.ToLower(target.Hostname()),
		page:  page,
		token: cfg["TELEGRAM_BOT_TOKEN"], secret: cfg["TURNSTILE_SECRET_KEY"], siteverify: cfSiteverify,
		client: &http.Client{Timeout: 8 * time.Second, CheckRedirect: sameOriginRedirect}, verification: verification, slots: make(chan struct{}, 24)}, nil
}

func (h *verificationHTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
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
	reply := map[string]string{key: message}
	if key == "question" {
		readyAt := strconv.FormatInt(time.Now().Add(fallbackDelay).UnixMilli(), 10)
		reply["fallbackTicket"] = fallbackTicket(h.token, str(payload["challenge"]), readyAt)
		reply["fallbackDelayMs"] = strconv.FormatInt(fallbackDelay.Milliseconds(), 10)
	}
	json.NewEncoder(w).Encode(reply)
}

func (h *verificationHTTP) verify(r *http.Request, payload map[string]any) (int, string, string) {
	challenge, _ := payload["challenge"].(string)
	if !validChallenge.MatchString(challenge) {
		return 400, "message", "验证链接有误，请从机器人私聊重新打开。"
	}
	signature, _ := payload["signature"].(string)
	if !hmac.Equal([]byte(signature), []byte(webSignature(h.token, challenge))) {
		return 401, "message", "验证链接无效，请使用机器人私聊中的完整链接。"
	}
	uid, solved, err := h.verification.webStatus(challenge)
	if err != nil {
		log.Printf("verification lookup: %v", err)
		return 503, "message", "暂时无法读取验证状态，请稍后重试。"
	}
	if uid == 0 {
		return 410, "message", expiredChallenge
	}
	if solved {
		return 200, "message", webSolvedText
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
	if payload["operation"] == "phrase" {
		if _, mixed := payload["token"]; mixed || !fallbackReady(h.token, challenge, str(payload["fallbackTicket"])) {
			return 400, "message", "文字验证尚不可用，请稍后重试或重新打开验证页。"
		}
		if strings.TrimSpace(str(payload["phrase"])) != fallbackPhrase {
			return 400, "message", "请输入「" + fallbackPhrase + "」，不含引号。"
		}
	} else if status, msg := h.checkTurnstile(r, challenge, str(payload["token"])); status != 0 {
		return status, "message", msg
	}
	value, _ := strconv.Atoi(answer)
	if value != expected {
		return 422, "message", "答案不正确，请再算一次。"
	}
	saved, err := h.verification.saveWebProof(uid, challenge)
	if err != nil {
		log.Printf("verification web proof: %v", err)
		return 503, "message", "暂时无法保存验证结果，请重试。"
	}
	if !saved {
		return 410, "message", expiredChallenge
	}
	return 200, "message", webSolvedText
}

func (h *verificationHTTP) checkTurnstile(r *http.Request, challenge, token string) (int, string) {
	if len(token) == 0 || len(token) > 2048 {
		return 400, "请重新完成 Cloudflare 验证。"
	}
	data, _ := json.Marshal(map[string]string{"secret": h.secret, "response": token})
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, h.siteverify, bytes.NewReader(data))
	if err != nil {
		return 503, "暂时无法连接 Cloudflare，请稍后重试。"
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		return 503, "暂时无法连接 Cloudflare，请稍后重试。"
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
		return 503, "暂时无法连接 Cloudflare，请稍后重试。"
	}
	if !*result.Success {
		for _, code := range result.Codes {
			switch code {
			case "internal-error", "missing-input-secret", "invalid-input-secret", "bad-request":
				log.Printf("Turnstile siteverify: %s", code)
				return 503, "人机验证服务暂时不可用，请稍后重试。"
			}
		}
	}
	if !*result.Success || result.Hostname != h.host || result.Action != "group_join" || result.Cdata != challenge {
		return 403, "Cloudflare 验证未通过，请重新验证。"
	}
	return 0, ""
}
