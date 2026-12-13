package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func verificationTestConfig() map[string]string {
	return map[string]string{"TURNSTILE_URL": "https://verify.example/join", "TURNSTILE_SITE_KEY": "site-key", "TURNSTILE_SECRET_KEY": "secret-key", "TELEGRAM_BOT_TOKEN": "bot-token", "GROUP_ID": "-1001", "CHANNEL_ID": "-1002", "TELEGRAM_CHANNEL": "@channel"}
}

func TestArithmeticVector(t *testing.T) {
	q, answer := mathQuestion("bot-token", 901234567890123, strings.Repeat("a", 32))
	if q != "12 − 2" || answer != 10 {
		t.Fatalf("math question changed across releases: %q %d", q, answer)
	}
}

func TestVerificationEndpoint(t *testing.T) {
	f := makeVerificationFixture(t)
	nonce := f.admit(56, "request", "").nonce
	var statusUpstream = 200
	var cfResponse = map[string]any{"success": true, "hostname": "verify.example", "action": "group_join", "cdata": nonce}
	posts := 0
	cf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts++
		var args map[string]string
		if err := json.NewDecoder(r.Body).Decode(&args); err != nil || args["response"] != "widget-token" || args["secret"] != "secret-key" {
			t.Error("siteverify request has wrong payload")
		}
		w.WriteHeader(statusUpstream)
		json.NewEncoder(w).Encode(cfResponse)
	}))
	defer cf.Close()
	handle, err := newTurnstileHandler(verificationTestConfig(), f.v)
	if err != nil {
		t.Fatal(err)
	}
	h := handle.(*verificationHTTP)
	h.siteverify = cf.URL
	run := func(method, path, body, ct string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", ct)
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		return out
	}
	page := run("GET", "/join", "", "")
	if page.Code != 200 || page.Header().Get("Cache-Control") != "no-store" || !strings.Contains(page.Body.String(), `data-sitekey="site-key"`) || !strings.Contains(page.Body.String(), `inputmode="numeric"`) {
		t.Fatal("missing verification page or headers")
	}
	if run("GET", "/other", "", "").Code != 404 || run("POST", "/join?x=1", "{}", "application/json").Code != 404 || run("POST", "/join", "{}", "text/plain").Code != 415 || run("POST", "/join", "{", "application/json").Code != 400 || run("POST", "/join", strings.Repeat("a", 16385), "application/json").Code != 413 {
		t.Fatal("HTTP request boundary")
	}
	h.slots = make(chan struct{}, 1)
	h.slots <- struct{}{}
	if run("POST", "/join", "{}", "application/json").Code != 503 || run("GET", "/join", "", "").Code != 200 {
		t.Fatal("a full verification queue must keep serving the page and its health check")
	}
	<-h.slots
	payload := map[string]any{"signature": webSignature("bot-token", nonce), "challenge": nonce, "operation": "question"}
	post := func(want int) map[string]string {
		t.Helper()
		data, _ := json.Marshal(payload)
		out := run("POST", "/join", string(data), "application/json")
		if out.Code != want {
			t.Fatalf("got %d, want %d: %s", out.Code, want, out.Body)
		}
		var msg map[string]string
		json.Unmarshal(out.Body.Bytes(), &msg)
		return msg
	}
	prompt := post(200)
	want, answer := mathQuestion("bot-token", 56, nonce)
	if prompt["question"] != want || prompt["fallbackTicket"] == "" || prompt["fallbackDelayMs"] != "10000" {
		t.Fatal("unexpected math prompt")
	}
	sig := payload["signature"]
	delete(payload, "signature")
	post(401)
	payload["signature"] = webSignature("bot-token", strings.Repeat("f", 32))
	post(401)
	delete(payload, "operation")
	payload["signature"] = sig
	payload["token"] = "widget-token"
	for _, invalid := range []any{nil, true, "-1", "3.0", []int{5}} {
		payload["answer"] = invalid
		post(422)
	}
	if posts != 0 {
		t.Fatal("sent invalid identity or malformed answer upstream")
	}
	payload["answer"] = strconv.Itoa(answer + 1)
	post(422)
	payload["answer"] = strconv.Itoa(answer)
	for key, bad := range map[string]any{"hostname": "other.example", "action": "else", "cdata": "stale", "success": false} {
		original := cfResponse[key]
		cfResponse[key] = bad
		post(403)
		cfResponse[key] = original
	}
	for _, code := range []string{"invalid-input-secret", "internal-error", "timeout-or-duplicate"} {
		cfResponse["success"], cfResponse["error-codes"] = false, []string{code}
		if code == "timeout-or-duplicate" {
			post(403)
		} else {
			post(503)
		}
	}
	delete(cfResponse, "error-codes")
	cfResponse["success"] = 1
	post(503)
	cfResponse["success"] = true
	cfResponse["padding"] = strings.Repeat("x", 1<<16)
	post(503)
	delete(cfResponse, "padding")
	statusUpstream = 503
	post(503)
	statusUpstream = 200
	if _, solved, err := f.v.webStatus(nonce); err != nil || solved {
		t.Fatal("invalid submission recorded as solved", err)
	}
	if msg := post(200); msg["message"] != webSolvedText || f.row(56).state != "challenge" {
		t.Fatal("web stage must wait for confirmation")
	}
	before := posts
	for _, op := range []string{"question", "verify"} {
		payload["operation"] = op
		if msg := post(200); msg["message"] != webSolvedText {
			t.Fatalf("missing saved web result: %v", msg)
		}
		payload["challenge"] = strings.Repeat("f", 32)
		post(401)
		payload["challenge"] = nonce
		f.exec("UPDATE verification SET expires=unixepoch()-1 WHERE uid=56")
		post(410)
		f.exec("UPDATE verification SET expires=unixepoch()+60 WHERE uid=56")
	}
	if status, _ := f.v.Complete(56, nonce); status != 200 {
		t.Fatal("failed to confirm web result")
	}
	post(410)
	if posts != before || len(f.api.requests["approveChatJoinRequest"]) != 1 {
		t.Fatal("stale link or saved result repeated upstream verification")
	}
}

func TestTurnstileProductionSettings(t *testing.T) {
	for key, vals := range map[string][]string{
		"TURNSTILE_URL":        {"http://example.org", "https://u@example.org", "https://example.org?redirect=1", "https://example.org/#f", "https://example.org:90000/a", "https://example.org:0/a", "https://example.org\\example.org"},
		"TURNSTILE_SITE_KEY":   {"", "1x00000000000000000000AA"},
		"TURNSTILE_SECRET_KEY": {"", "2x00000AB"},
		"TELEGRAM_BOT_TOKEN":   {""},
	} {
		for _, v := range vals {
			cfg := verificationTestConfig()
			cfg[key] = v
			if validateTurnstile(cfg) == nil {
				t.Fatalf("accepted %s=%q", key, v)
			}
		}
	}
	cfg := verificationTestConfig()
	cfg["TURNSTILE_SITE_KEY"] = cfg["TURNSTILE_SECRET_KEY"]
	if err := validateTurnstile(cfg); err == nil {
		t.Fatal("accepted identical public and private keys")
	}
	cfg["TURNSTILE_SITE_KEY"] = `a"><img`
	h, err := newTurnstileHandler(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := httptest.NewRecorder()
	h.ServeHTTP(out, httptest.NewRequest("GET", "/join", nil))
	if bytes.Contains(out.Body.Bytes(), []byte(cfg["TURNSTILE_SITE_KEY"])) {
		t.Fatal("site key HTML escaping")
	}
}

func TestPhraseFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := makeVerificationFixture(t)
		r := f.admit(56, "request", "")
		h, err := newTurnstileHandler(verificationTestConfig(), f.v)
		if err != nil {
			t.Fatal(err)
		}
		// No token or network access is needed for text verification.
		h.(*verificationHTTP).siteverify = "invalid:"
		_, answer := mathQuestion("bot-token", r.uid, r.nonce)
		payload := M{"challenge": r.nonce, "signature": webSignature("bot-token", r.nonce), "operation": "question"}
		post := func(want int) map[string]string {
			t.Helper()
			data, _ := json.Marshal(payload)
			req := httptest.NewRequest("POST", "/join", bytes.NewReader(data))
			req.Header.Set("Content-Type", "application/json")
			out := httptest.NewRecorder()
			h.ServeHTTP(out, req)
			var reply map[string]string
			if err := json.Unmarshal(out.Body.Bytes(), &reply); err != nil || out.Code != want {
				t.Fatalf("got %d, want %d: %s", out.Code, want, out.Body)
			}
			return reply
		}
		ticket := post(200)["fallbackTicket"]
		payload["operation"], payload["answer"], payload["phrase"] = "phrase", strconv.Itoa(answer), "我不是机器人"
		post(400)
		payload["fallbackTicket"] = ticket
		time.Sleep(fallbackDelay - time.Millisecond)
		post(400)
		time.Sleep(time.Millisecond)
		payload["fallbackTicket"] = ticket + "x"
		post(400)
		payload["fallbackTicket"] = fallbackTicket("bot-token", strings.Repeat("f", 32), "1")
		post(400)
		payload["fallbackTicket"] = ticket
		payload["token"] = "invalid"
		post(400)
		delete(payload, "token")
		payload["signature"] = "invalid"
		post(401)
		payload["signature"] = webSignature("bot-token", r.nonce)
		for _, invalid := range []any{nil, false, "", "我是机器人", "我不是机器人！"} {
			payload["phrase"] = invalid
			post(400)
		}
		payload["phrase"] = " 我不是机器人 "
		payload["answer"] = strconv.Itoa(answer + 1)
		post(422)
		if status, _ := f.v.Complete(r.uid, r.nonce); status != 403 {
			t.Fatal("invalid fallback proof accepted")
		}
		payload["answer"] = strconv.Itoa(answer)
		if post(200)["message"] != webSolvedText || f.row(r.uid).state != "challenge" {
			t.Fatal("web stage must still require private confirmation")
		}
		if status, _ := f.v.Complete(r.uid+1, r.nonce); status != 410 {
			t.Fatal("another user confirmed")
		}
		f.api.channelStatus = "left"
		if status, _ := f.v.Complete(r.uid, r.nonce); status != 403 {
			t.Fatal("missing subscription accepted")
		}
		f.api.channelStatus = "member"
		if status, _ := f.v.Complete(r.uid, r.nonce); status != 200 || !f.row(r.uid).approved {
			t.Fatal("valid confirmation failed")
		}
		post(410)
	})
}
