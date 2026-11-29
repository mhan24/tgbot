package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestUpdateRoutingAndCheckpoint(t *testing.T) {
	fixture := makeVerificationFixture(t)
	b := fixture.v.b
	upd := func(id, chat int64, cmd string) M {
		return M{"update_id": id, "message": M{"message_id": id, "date": int64(5), "chat": M{"id": chat, "type": "supergroup"}, "from": M{"id": int64(42)}, "text": cmd}}
	}
	for _, u := range []M{upd(100, -33, "/help"), upd(101, b.group, "/help@other"), upd(102, b.group, "/help@bot"), upd(102, b.group, "/help@bot")} {
		if err := b.checkpoint(u, 5); err != nil {
			t.Fatal(err)
		}
	}
	old := upd(103, b.group, "/help")
	if err := b.checkpoint(old, 6); err != nil {
		t.Fatal(err)
	}
	sends := fixture.api.requests["sendMessage"]
	if len(sends) != 1 || !strings.Contains(str(sends[0]["text"]), "/bin") || sends[0]["parse_mode"] != "HTML" {
		t.Fatal("unexpected help routing")
	}
	var offset int64
	if err := b.db.QueryRow("SELECT value FROM meta WHERE key='offset'").Scan(&offset); err != nil || offset != 104 {
		t.Fatalf("offset %d: %v", offset, err)
	}
	slow := upd(104, b.group, "/help")
	fixture.api.errors["sendMessage"] = errors.New("temporary failure")
	for i := 0; i < 4; i++ {
		if err := b.checkpoint(slow, 0); err == nil {
			t.Fatal("acknowledged a retryable failure early")
		}
	}
	if err := b.checkpoint(slow, 0); err != nil {
		t.Fatal(err)
	}
	var action string
	if err := b.db.QueryRow("SELECT action FROM audit ORDER BY id DESC LIMIT 1").Scan(&action); err != nil || action != "update_abandoned" {
		t.Fatal("failed update not audited", err)
	}
	fixture.api.errors["sendMessage"] = &APIError{Method: "sendMessage", Code: 403, Description: "blocked"}
	if err := b.checkpoint(upd(105, b.group, "/help"), 0); err != nil {
		t.Fatal(err)
	}
	if err := b.db.QueryRow("SELECT action FROM audit ORDER BY id DESC LIMIT 1").Scan(&action); err != nil || action != "update_failed" {
		t.Fatal("permanent failure not audited", err)
	}
}

type waitingTelegram struct {
	*verificationTelegram
	polling chan struct{}
}

func (a *waitingTelegram) CallContext(ctx context.Context, method string, p M) (any, error) {
	if method != "getUpdates" {
		return a.Call(method, p)
	}
	close(a.polling)
	<-ctx.Done()
	return nil, ctx.Err()
}
func TestPendingRequestSurvivesRestartAndCompletesDuringLongPoll(t *testing.T) {
	f := makeVerificationFixture(t)
	update := M{"update_id": int64(7), "chat_join_request": M{"chat": M{"id": int64(-1001)}, "from": M{"id": int64(28), "first_name": "T"}, "user_chat_id": int64(80)}}
	if err := f.v.b.checkpoint(update, 0); err != nil {
		t.Fatal(err)
	}
	record := f.row(28)
	if record == nil || record.chat != 80 || record.sent != true {
		t.Fatal("request card was not sent to provided private chat")
	}
	mock := &waitingTelegram{f.api, make(chan struct{})}
	b, err := newBot(f.db, verificationTestConfig(), mock)
	if err != nil {
		t.Fatal(err)
	}
	cf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(M{"success": true, "hostname": "verify.example", "action": "group_join", "cdata": record.nonce})
	}))
	defer cf.Close()
	handler, err := newTurnstileHandler(b.cfg, b.submitCompletion)
	if err != nil {
		t.Fatal(err)
	}
	handler.(*verificationHTTP).siteverify = cf.URL
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- b.poll(ctx) }()
	select {
	case <-mock.polling:
	case <-time.After(2 * time.Second):
		t.Fatal("poll did not start")
	}
	_, answer := mathQuestion("bot-token", 28, record.nonce)
	payload := M{"initData": testWebIdentity(28), "challenge": record.nonce, "answer": strconv.Itoa(answer), "token": "widget-token"}
	data, _ := json.Marshal(payload)
	for range 2 {
		r := httptest.NewRequest("POST", "/join", bytes.NewReader(data))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("verification failed: %d %s", w.Code, w.Body)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("poll did not stop")
	}
	if len(mock.requests["approveChatJoinRequest"]) != 1 || !f.row(28).approved {
		t.Fatal("duplicate or missing approval")
	}
}
