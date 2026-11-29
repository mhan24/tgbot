package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type adTestTelegram struct {
	calls   []string
	replies []string
}

func (a *adTestTelegram) Call(method string, p M) (any, error) {
	a.calls = append(a.calls, method)
	switch method {
	case "getChatMember":
		status := "member"
		if num(p["user_id"]) == 1 {
			status = "creator"
		}
		return M{"status": status, "user": M{"id": p["user_id"], "first_name": "name"}}, nil
	case "sendMessage":
		a.replies = append(a.replies, str(p["text"]))
	}
	return M{}, nil
}

func (*adTestTelegram) Download(string) ([]byte, error) { return nil, nil }

func TestAdDrainIsolatesTelegramFailures(t *testing.T) {
	f := makeVerificationFixture(t)
	g := f.v.b.ads
	enqueue := func(uid int64) {
		g.inflight++
		g.results <- adResult{job: adJob{id: uid, uid: uid}, isAd: true, score: 1}
	}
	f.exec("INSERT INTO ad_warnings(uid,count,at) VALUES(10,2,0)")
	f.api.errors["banChatMember"] = &APIError{Method: "banChatMember", Code: 403}
	enqueue(10)
	enqueue(11)
	if err := g.Drain(); err != nil {
		t.Fatal(err)
	}
	var warnings int
	if err := f.db.QueryRow("SELECT count FROM ad_warnings WHERE uid=11").Scan(&warnings); err != nil || warnings != 1 {
		t.Fatalf("next member warnings=%d, err=%v", warnings, err)
	}
	if g.Busy() || len(f.api.requests["banChatMember"]) != 1 || len(f.api.requests["sendMessage"]) != 1 {
		t.Fatal("moderation queue did not finish both decisions")
	}
	f.exec("DROP TABLE ad_whitelist")
	enqueue(12)
	if err := g.Drain(); err == nil {
		t.Fatal("database failure should reach maintenance")
	}
}

func TestAdModerationAndWhitelist(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "bot.sqlite3"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	api := &adTestTelegram{}
	b, err := newBot(db, map[string]string{"GROUP_ID": "-1", "CHANNEL_ID": "-2", "TELEGRAM_BOT_TOKEN": "token", "TURNSTILE_URL": "https://example.org/verify", "TURNSTILE_SITE_KEY": "site", "TURNSTILE_SECRET_KEY": "secret", "TYPESAFE_API_KEY": "judge"}, api)
	if err != nil {
		t.Fatal(err)
	}
	defer b.ads.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"answers":{"is_ad":{"noul":0.98}}}`) }))
	defer s.Close()
	b.ai.judgeURL = s.URL
	message := M{"chat": M{"id": int64(-1)}, "from": M{"id": int64(3), "first_name": "<&"}, "text": "ad"}
	publish := func(id int) {
		t.Helper()
		message["message_id"] = id
		if err := b.ads.Submit(message); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(time.Second * 3)
		for b.ads.Busy() {
			if err := b.ads.Drain(); err != nil {
				t.Fatal(err)
			}
			if time.Now().After(deadline) {
				t.Fatal("moderation timeout")
			}
			time.Sleep(time.Millisecond)
		}
	}
	count := func(want int) {
		t.Helper()
		var n int
		if err := db.QueryRow("SELECT coalesce(sum(count),0) FROM ad_warnings WHERE uid=3").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Fatalf("warning count=%d, want %d", n, want)
		}
	}
	publish(10)
	publish(10)
	count(1)
	if !strings.Contains(api.replies[0], "&lt;&amp;") {
		t.Error("unescaped member name")
	}
	publish(11)
	count(2)
	command := M{"text": "/whitelist add 3", "chat": M{"id": 1}, "from": M{"id": 3}}
	if err := b.ads.Command(command, "/whitelist"); err != nil {
		t.Fatal(err)
	}
	count(2)
	command["from"] = M{"id": 1}
	if err := b.ads.Command(command, "/whitelist"); err != nil {
		t.Fatal(err)
	}
	count(0)
	publish(12)
	count(0)
	command["text"] = "/whitelist remove 3"
	if err := b.ads.Command(command, "/whitelist"); err != nil {
		t.Fatal(err)
	}
	publish(13)
	publish(14)
	publish(15)
	count(0)
	calls := " " + strings.Join(api.calls, " ") + " "
	if strings.Count(calls, " banChatMember ") != 1 || !strings.Contains(calls, "banChatMember unbanChatMember") {
		t.Fatalf("moderation calls: %s", calls)
	}
	message["from"] = M{"id": 1}
	publish(16)
	if strings.Count(strings.Join(api.calls, " "), "deleteMessage") != 6 {
		t.Fatalf("admin moderated: %v", api.calls)
	}
}
