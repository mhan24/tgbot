package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func (g *AdGuard) Busy() bool {
	var busy bool
	err := g.b.db.QueryRow("SELECT EXISTS(SELECT 1 FROM ad_pending_checks WHERE chat=?)", g.b.group).Scan(&busy)
	return err != nil || busy
}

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
	f.v.b.ai.typesafeKey = "test"
	g := f.v.b.ads
	enqueue := func(id, uid int64) {
		f.exec("INSERT INTO ad_pending_checks(chat,message,uid,name,text,score,retry_at) VALUES(?,?,?,'','ad',1,0)", g.b.group, id, uid)
	}
	f.exec("INSERT INTO ad_warnings(uid,count,at) VALUES(10,2,0)")
	f.api.errors["unbanChatMember"] = &APIError{Method: "unbanChatMember", Code: 429, RetryAfter: 120}
	enqueue(10, 10)
	enqueue(11, 11)
	if err := g.Drain(); err != nil {
		t.Fatal(err)
	}
	if err := g.Drain(); err != nil {
		t.Fatal(err)
	}
	var warnings int
	if err := f.db.QueryRow("SELECT count FROM ad_warnings WHERE uid=11").Scan(&warnings); err != nil || warnings != 1 {
		t.Fatalf("next member warnings=%d, err=%v", warnings, err)
	}
	if g.Busy() || len(f.api.requests["unbanChatMember"]) != 1 || len(f.api.requests["sendMessage"]) != 1 {
		t.Fatal("moderation queue did not finish both decisions")
	}
	// More messages must not bring forward Telegram's retry deadline.
	enqueue(99, 10)
	if err := g.Drain(); err != nil {
		t.Fatal(err)
	}
	var at int64
	if err := f.db.QueryRow("SELECT at FROM ad_warnings WHERE uid=10").Scan(&at); err != nil || at+verifyRetry < time.Now().Unix()+119 {
		t.Fatalf("removal retry deadline lost: %d, %v", at, err)
	}
	delete(f.api.errors, "unbanChatMember")
	f.exec("UPDATE ad_warnings SET at=0 WHERE uid=10")
	restarted, err := newAdGuard(f.v.b)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if err := restarted.Drain(); err != nil || len(f.api.requests["unbanChatMember"]) != 2 {
		t.Fatal("deferred removal did not survive restart", err)
	}
	f.exec("DROP TABLE ad_whitelist")
	enqueue(12, 12)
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
	if strings.Contains(calls, " banChatMember ") || strings.Count(calls, " unbanChatMember ") != 1 {
		t.Fatalf("moderation calls: %s", calls)
	}
	message["from"] = M{"id": 1}
	publish(16)
	if strings.Count(strings.Join(api.calls, " "), "deleteMessage") != 5 {
		t.Fatalf("admin moderated: %v", api.calls)
	}
}

func TestAdCommandsRequireOneTarget(t *testing.T) {
	f := makeVerificationFixture(t)
	msg := M{"chat": M{"id": f.v.b.group}, "reply_to_message": M{"from": M{"id": 99}}}
	f.exec("INSERT INTO ad_warnings VALUES(99,2,0)")
	if err := f.v.b.ads.clear(1, msg, []string{"99", "100"}); err != nil {
		t.Fatal(err)
	}
	msg["chat"] = M{"id": 1}
	if err := f.v.b.ads.clear(1, msg, nil); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.db.QueryRow("SELECT count FROM ad_warnings WHERE uid=99").Scan(&count); err != nil || count != 2 {
		t.Fatal("ambiguous target cleared warnings", err)
	}
}

func TestAdDecisionSurvivesRestartAndIgnoresStaleEdits(t *testing.T) {
	f := makeVerificationFixture(t)
	f.v.b.ai.typesafeKey = "test"
	job := adJob{id: 20, uid: 2}
	f.api.errors["deleteMessage"] = &APIError{Code: 403}
	if err := f.v.b.ads.punish(t.Context(), job, 1); err != nil {
		t.Fatal(err)
	}
	if len(f.api.requests["sendMessage"]) != 0 {
		t.Fatal("warned after Telegram rejected deletion")
	}
	delete(f.api.errors, "deleteMessage")
	f.api.errors["getChatMember"] = &APIError{Code: 429, RetryAfter: 100}
	if err := f.v.b.ads.punish(t.Context(), job, 1); err != nil {
		t.Fatal(err)
	}
	var due int64
	if err := f.db.QueryRow("SELECT retry_at FROM ad_pending_checks WHERE message=?", job.id).Scan(&due); err != nil || due < time.Now().Unix()+99 {
		t.Fatal("lost deferred ad check", err)
	}
	delete(f.api.errors, "getChatMember")
	f.exec("UPDATE ad_pending_checks SET retry_at=0")
	restarted, err := newAdGuard(f.v.b)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if err := restarted.Drain(); err != nil {
		t.Fatal(err)
	}
	if err := restarted.punish(t.Context(), job, 1); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.db.QueryRow("SELECT count FROM ad_warnings WHERE uid=2").Scan(&count); err != nil || count != 1 || len(f.api.requests["sendMessage"]) != 1 {
		t.Fatalf("count=%d err=%v, duplicated warning for a replay or superseded edit", count, err)
	}
}

func TestAdRecoveryRespectsExemptions(t *testing.T) {
	f := makeVerificationFixture(t)
	f.exec("INSERT INTO ad_warnings VALUES(2,3,0)")
	if err := f.v.b.ads.Drain(); err != nil || len(f.api.requests["getChatMember"]) != 0 {
		t.Fatal("disabled moderation processed a previous removal", err)
	}
	f.v.b.ai.typesafeKey = "test"
	for _, status := range []string{"whitelisted", "administrator", "left", "kicked"} {
		f.exec("INSERT OR REPLACE INTO ad_warnings VALUES(2,3,0)")
		f.api.groupStatus = status
		if status == "whitelisted" {
			f.api.groupStatus = "member"
			f.exec("INSERT INTO ad_whitelist VALUES(2,'A',1,0)")
		}
		if err := f.v.b.ads.Drain(); err != nil || len(f.api.requests["unbanChatMember"]) != 0 {
			t.Fatalf("attempted removal of %s member: %v", status, err)
		}
		f.exec("DELETE FROM ad_whitelist WHERE uid=2")
	}
	f.exec("INSERT INTO ad_warnings VALUES(2,3,0)")
	f.api.errors["getChatMember"] = &APIError{Code: 400, Description: "Bad Request: user not found"}
	if err := f.v.b.ads.Drain(); err != nil {
		t.Fatal(err)
	}
	var pending bool
	if err := f.db.QueryRow("SELECT EXISTS(SELECT 1 FROM ad_warnings WHERE uid=2)").Scan(&pending); err != nil || pending {
		t.Fatal("scheduled another removal for a missing user", err)
	}
}

func TestPendingAdNoticeFailureDoesNotDelayRemoval(t *testing.T) {
	f := makeVerificationFixture(t)
	f.v.b.ai.typesafeKey = "test"
	f.exec("INSERT INTO ad_pending_checks(chat,message,uid,name,text,score,retry_at) VALUES(?,1,2,'A','ad',1,0)", f.v.b.group)
	f.exec("INSERT INTO ad_warnings VALUES(3,3,0)")
	f.api.errors["sendMessage"] = &APIError{Code: 429, RetryAfter: 120}
	if err := f.v.b.ads.Drain(); err != nil || len(f.api.requests["unbanChatMember"]) != 1 {
		t.Fatal("failed notice blocked an independent removal", err)
	}
}

func TestAdManagementRepliesInCommandTopic(t *testing.T) {
	f := makeVerificationFixture(t)
	f.api.groupStatus = "administrator"
	msg := M{"chat": M{"id": f.v.b.group}, "from": M{"id": 1}, "message_thread_id": 27, "is_topic_message": true}
	for _, command := range []string{"/whitelist add 2", "/whitelist list", "/clearwarn 2", "/whitelist remove 2"} {
		msg["text"] = command
		if err := f.v.b.ads.Command(msg, strings.Fields(command)[0]); err != nil {
			t.Fatal(err)
		}
	}
	cards := f.api.requests["sendMessage"]
	if len(cards) != 4 {
		t.Fatal("missing command replies")
	}
	for _, card := range cards {
		if num(card["message_thread_id"]) != 27 {
			t.Fatal("ad management reply left its topic")
		}
	}
}

func TestAdMessageIncludesHiddenLinksAndCaptionlessButtons(t *testing.T) {
	const target = "https://example.com/promo"
	entity := []any{M{"type": "text_link", "url": target}}
	keyboard := M{"inline_keyboard": []any{[]any{M{"text": "打开", "url": target}}}}
	for _, message := range []M{
		{"text": strings.Repeat("文字", 1500), "entities": entity},
		{"caption": "照片", "caption_entities": entity},
		{"photo": []any{M{}}, "reply_markup": keyboard},
	} {
		if text := clipRunes(adMessageText(message), 2000); !strings.Contains(text, target) {
			t.Fatal("moderation did not receive the link destination")
		}
	}
}

func TestAdReviewBacklogAndPreviousDecisionsSurviveRestart(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	b.ai.typesafeKey = "fixture"
	f.exec("DROP TABLE ad_pending_checks")
	f.exec(`CREATE TABLE ad_pending_checks(chat INTEGER,message INTEGER,uid INTEGER,name TEXT,text TEXT,score REAL,retry_at INTEGER,PRIMARY KEY(chat,message)) WITHOUT ROWID`)
	f.exec("INSERT INTO ad_pending_checks VALUES(?,99,99,'','previous version',1,0)", b.group)
	old, err := newAdGuard(b)
	if err != nil {
		t.Fatal(err)
	}
	old.start.Do(func() {}) // Keep every new item queued until restart.
	for id := 1; id <= 65; id++ {
		if err := old.Submit(M{"chat": M{"id": b.group}, "from": M{"id": id}, "message_id": id, "text": "ordinary"}); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()
	var queued int
	if err := b.db.QueryRow("SELECT count(*) FROM ad_pending_checks").Scan(&queued); err != nil || queued != 66 {
		t.Fatal("legacy decision or queued messages lost", queued, err)
	}
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"answers":{"is_ad":{"noul":0.1}}}`)
	}))
	defer server.Close()
	b.ai.judgeURL = server.URL
	restarted, err := newAdGuard(b)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	deadline := time.Now().Add(5 * time.Second)
	for restarted.Busy() {
		if err := restarted.Drain(); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("review backlog remained after restart")
		}
		time.Sleep(time.Millisecond)
	}
	if calls.Load() != 65 || len(f.api.requests["deleteMessage"]) != 1 || num(f.api.requests["deleteMessage"][0]["message_id"]) != 99 {
		t.Fatal("reclassified previous decision or lost work", calls.Load())
	}
}

func TestAdClassifierRetriesAndIgnoresSupersededVerdicts(t *testing.T) {
	f := makeVerificationFixture(t)
	b, g := f.v.b, f.v.b.ads
	b.ai.typesafeKey = "fixture"
	g.start.Do(func() {})
	responses := make(chan chan string)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ch := make(chan string, 1)
		select {
		case responses <- ch:
		case <-r.Context().Done():
			return
		}
		select {
		case reply := <-ch:
			if reply == "limited" {
				w.Header().Set("Retry-After", "180")
				w.WriteHeader(429)
			} else {
				fmt.Fprint(w, reply)
			}
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	b.ai.judgeURL = server.URL
	msg := M{"chat": M{"id": b.group}, "message_id": 7, "from": M{"id": 2}, "text": "first"}
	submit := func() {
		t.Helper()
		if err := g.Submit(msg); err != nil {
			t.Fatal(err)
		}
	}
	classify := func(action func(), reply string) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- g.classifyNext() }()
		select {
		case ch := <-responses:
			action()
			ch <- reply
		case err := <-done:
			t.Fatalf("no classification request: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("classification request timed out")
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	submit()
	for _, reply := range []string{`{}`, "limited"} {
		classify(func() {}, reply)
		var score float64
		var due int64
		if err := f.db.QueryRow("SELECT score,retry_at FROM ad_pending_checks").Scan(&score, &due); err != nil || score >= 0 || due <= time.Now().Unix() {
			t.Fatal("unavailable model cleared or immediately repeated the review", score, due, err)
		}
		var modelRetry int64
		if err := f.db.QueryRow("SELECT value FROM meta WHERE key='ad_model_retry'").Scan(&modelRetry); err != nil || modelRetry < time.Now().Unix()+59 || (reply == "limited" && modelRetry < time.Now().Unix()+179) {
			t.Fatal("classifier lost shared model retry-after", modelRetry, err)
		}
		f.exec("UPDATE ad_pending_checks SET retry_at=0")
		if err := g.classifyNext(); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("another job contacted unavailable model", err)
		}
		f.exec("DELETE FROM meta WHERE key='ad_model_retry'")
	}
	classify(func() { msg["edit_date"] = time.Now().Unix(); msg["text"] = "edited"; submit() }, `{"answers":{"is_ad":{"noul":1}}}`)
	var text string
	var score float64
	if err := f.db.QueryRow("SELECT text,score FROM ad_pending_checks").Scan(&text, &score); err != nil || text != "edited" || score >= 0 {
		t.Fatal("stale ad verdict applied to edited content", text, score, err)
	}
	classify(func() { msg["text"] = ""; submit() }, `{"answers":{"is_ad":{"noul":1}}}`)
	if g.Busy() {
		t.Fatal("cleared edit reappeared after late verdict")
	}
	msg["text"] = "old queued message"
	submit()
	f.exec("UPDATE ad_pending_checks SET expires=unixepoch()-1")
	if err := g.Drain(); err != nil || g.Busy() || len(f.api.requests["deleteMessage"]) != 0 {
		t.Fatal("expired review retained or enforced", err)
	}
}

func TestAdNoticeRetrySurvivesRestartWithoutRepeatingPenalty(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	b.ai.typesafeKey = "fixture"
	f.exec("INSERT INTO ad_pending_checks(chat,message,uid,name,text,score,retry_at) VALUES(?,1,2,'A','ad',1,0),(?,2,3,'B','ad',1,0)", b.group, b.group)
	f.exec("INSERT INTO ad_warnings(uid,count,at) VALUES(3,2,0)")
	f.api.errors["sendMessage"] = &APIError{Code: 429, RetryAfter: 120}
	if err := b.ads.Drain(); err != nil {
		t.Fatal(err)
	}
	if err := b.ads.Drain(); err != nil {
		t.Fatal(err)
	}
	if len(f.api.requests["sendMessage"]) != 1 || len(f.api.requests["deleteMessage"]) != 2 || len(f.api.requests["unbanChatMember"]) != 1 {
		t.Fatal("notification backoff interrupted moderation")
	}
	var count int
	var retry int64
	if err := f.db.QueryRow("SELECT count(*),(SELECT value FROM meta WHERE key='ad_notice_retry') FROM ad_notices").Scan(&count, &retry); err != nil || count != 2 || retry < time.Now().Unix()+119 {
		t.Fatal("receipts or retry deadline lost", count, retry, err)
	}
	delete(f.api.errors, "sendMessage")
	restarted, err := newAdGuard(b)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if err := restarted.Drain(); err != nil || len(f.api.requests["sendMessage"]) != 1 {
		t.Fatal("retried early", err)
	}
	f.exec("DELETE FROM meta WHERE key='ad_notice_retry'")
	if err := restarted.Drain(); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Drain(); err != nil {
		t.Fatal(err)
	}
	replies := f.api.requests["sendMessage"]
	if len(replies) != 3 || !strings.Contains(str(replies[1]["text"]), "1/3") || !strings.Contains(str(replies[2]["text"]), "移出") || len(f.api.requests["deleteMessage"]) != 2 || len(f.api.requests["unbanChatMember"]) != 1 {
		t.Fatal("missing receipt or repeated moderation")
	}
	if err := f.db.QueryRow("SELECT count(*) FROM ad_notices").Scan(&count); err != nil || count != 0 {
		t.Fatal("delivered receipts retained", count, err)
	}
}

func TestAdEditsInvalidateStoredVerdictsAndLeases(t *testing.T) {
	f := makeVerificationFixture(t)
	b, g := f.v.b, f.v.b.ads
	b.ai.typesafeKey = "fixture"
	g.start.Do(func() {})
	msg := M{"chat": M{"id": b.group}, "message_id": 8, "from": M{"id": 2}, "edit_date": time.Now().Unix()}
	original := strings.Repeat("a", 200)
	// Older versions stored only this prefix of a positive decision's input.
	f.exec("INSERT INTO ad_pending_checks(chat,message,uid,name,text,score,retry_at) VALUES(?,8,2,'',?,1,0)", b.group, original)
	submit := func(value string) {
		t.Helper()
		msg["text"] = value
		if err := g.Submit(msg); err != nil {
			t.Fatal(err)
		}
	}
	submit(original)
	var score float64
	if err := f.db.QueryRow("SELECT score FROM ad_pending_checks").Scan(&score); err != nil || score >= 0 {
		t.Fatal("legacy truncated verdict survived edit", score, err)
	}
	replies := make(chan chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ch := make(chan string, 1)
		replies <- ch
		select {
		case value := <-ch:
			fmt.Fprint(w, value)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	b.ai.judgeURL = server.URL
	done := make(chan error, 2)
	claim := func() chan string {
		t.Helper()
		go func() { done <- g.classifyNext() }()
		select {
		case ch := <-replies:
			return ch
		case <-time.After(2 * time.Second):
			t.Fatal("unclaimed edit")
			return nil
		}
	}
	first := claim()
	submit("different")
	submit(original)
	second := claim()
	first <- `{"answers":{"is_ad":{"noul":1}}}`
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow("SELECT score FROM ad_pending_checks").Scan(&score); err != nil || score >= 0 {
		t.Fatal("earlier claim applied to later identical edit", score, err)
	}
	second <- `{"answers":{"is_ad":{"noul":0}}}`
	if err := <-done; err != nil || g.Busy() {
		t.Fatal("latest clean revision retained", err)
	}
}

type slowAdTelegram struct {
	*verificationTelegram
	bounded int
}

func (a *slowAdTelegram) CallContext(ctx context.Context, method string, p M) (any, error) {
	if method == "getChatMember" && num(p["user_id"]) == 2 {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 3*time.Second {
			a.bounded++
		}
		return nil, context.DeadlineExceeded
	}
	return a.Call(method, p)
}

func TestAdWorkBudgetsLeaveOtherActionsAvailable(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	b.ai.typesafeKey = "fixture"
	api := &slowAdTelegram{verificationTelegram: f.api}
	b.api = api
	f.exec("INSERT INTO ad_pending_checks(chat,message,uid,name,text,score,retry_at) VALUES(?,1,2,'','ad',1,0),(?,2,2,'','ad',1,0)", b.group, b.group)
	f.exec("INSERT INTO ad_warnings VALUES(3,3,0)")
	if err := b.ads.Drain(); err != nil || api.bounded != 1 || len(api.requests["unbanChatMember"]) != 1 || len(api.requests["sendMessage"]) != 1 {
		t.Fatal("slow moderation item starved removal or notice", err)
	}
}

func TestAdDisabledStillDeliversOutstandingNotice(t *testing.T) {
	f := makeVerificationFixture(t)
	f.exec("INSERT INTO ad_notices(uid,warning,body) VALUES(7,0,'removed')")
	f.exec("INSERT INTO ad_warnings VALUES(2,3,0)")
	if err := f.v.b.ads.Drain(); err != nil || len(f.api.requests["sendMessage"]) != 1 || len(f.api.requests["getChatMember"]) != 0 {
		t.Fatal("stopping classification also stopped delivering prior decisions", err)
	}
}
