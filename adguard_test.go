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
	f.exec("UPDATE meta SET value=0 WHERE key='ad_flood_unbanChatMember'")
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

func TestAdActionFloodWaitAcrossMembers(t *testing.T) {
	for _, method := range []string{"getChatMember", "deleteMessage", "unbanChatMember"} {
		t.Run(method, func(t *testing.T) {
			f := makeVerificationFixture(t)
			b := f.v.b
			b.ai.typesafeKey = "fixture"
			for uid := 2; uid <= 4; uid++ {
				f.exec("INSERT INTO ad_warnings(uid,count,at) VALUES(?,2,0)", uid)
				f.exec("INSERT INTO ad_pending_checks(chat,message,uid,name,text,score,retry_at) VALUES(?,?,?,'','ad',1,0)", b.group, uid, uid)
			}
			if method == "getChatMember" {
				f.exec("INSERT INTO ad_warnings(uid,count,at) VALUES(10,3,0)")
			}
			f.api.errors[method] = &APIError{Method: method, Code: 429, RetryAfter: 120}
			if err := b.ads.Drain(); err != nil {
				t.Fatal(err)
			}
			restarted, err := newAdGuard(b)
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			for range 3 {
				if err := restarted.Drain(); err != nil {
					t.Fatal(err)
				}
			}
			if n := len(f.api.requests[method]); n != 1 {
				t.Fatalf("%s called %d times within one flood wait", method, n)
			}
			if method == "unbanChatMember" && len(f.api.requests["deleteMessage"]) != 3 {
				t.Fatal("removal flood wait blocked message deletion")
			}
		})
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

func TestAdDeletionAfterRightsReturn(t *testing.T) {
	for _, tc := range []struct {
		method string
		code   int
		reason string
	}{
		{"deleteMessage", 400, "Bad Request: not enough rights to delete messages"},
		{"getChatMember", 403, "Forbidden: bot was kicked from the supergroup chat"},
	} {
		t.Run(tc.method, func(t *testing.T) {
			f := makeVerificationFixture(t)
			g := f.v.b.ads
			f.exec("INSERT INTO ad_pending_checks(chat,message,uid,name,text,score,retry_at,expires) VALUES(?,1,2,'','ad',1,0,unixepoch()+3600),(?,2,3,'','ad',1,0,unixepoch()+3600)", g.b.group, g.b.group)
			f.api.errors[tc.method] = &APIError{Code: tc.code, Description: tc.reason}
			run := func() {
				t.Helper()
				if err := g.retryCheck(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			run()
			run()
			var jobs, warnings int
			if err := f.db.QueryRow("SELECT count(*),(SELECT count(*) FROM ad_warnings) FROM ad_pending_checks").Scan(&jobs, &warnings); err != nil || jobs != 2 || warnings != 0 || len(f.api.requests[tc.method]) != 1 {
				t.Fatalf("permission outage: jobs=%d warnings=%d calls=%d err=%v", jobs, warnings, len(f.api.requests[tc.method]), err)
			}
			delete(f.api.errors, tc.method)
			f.exec("UPDATE meta SET value=0 WHERE key=?", "ad_flood_"+tc.method)
			f.exec("UPDATE ad_pending_checks SET retry_at=0")
			run()
			f.api.errors["deleteMessage"] = &APIError{Code: 400, Description: "Bad Request: message to delete not found"}
			run()
			run()
			var members, uid int
			if err := f.db.QueryRow("SELECT count(*),min(uid),sum(count) FROM ad_warnings").Scan(&members, &uid, &warnings); err != nil || members != 1 || uid != 2 || warnings != 1 || g.Busy() {
				t.Fatalf("recovery: members=%d uid=%d warnings=%d err=%v", members, uid, warnings, err)
			}
		})
	}
}

func TestAdMessageSpecificRefusalExpires(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	b.ai.typesafeKey = "test"
	f.exec("INSERT INTO ad_pending_checks(chat,message,uid,name,text,score,retry_at,expires) VALUES(?,1,2,'','ad',1,0,unixepoch()+3600),(?,2,3,'','ad',1,0,unixepoch()+3600)", b.group, b.group)
	f.api.errors["deleteMessage"] = &APIError{Code: 400, Description: "Bad Request: message can't be deleted"}
	if err := b.ads.Drain(); err != nil {
		t.Fatal(err)
	}
	var due int64
	if err := f.db.QueryRow("SELECT retry_at FROM ad_pending_checks WHERE message=1").Scan(&due); err != nil || due <= time.Now().Unix() {
		t.Fatal("missing deferred deletion", due, err)
	}
	delete(f.api.errors, "deleteMessage")
	if err := b.ads.Drain(); err != nil {
		t.Fatal(err)
	}
	f.exec("UPDATE ad_pending_checks SET expires=unixepoch()-1,retry_at=0 WHERE message=1")
	if err := b.ads.Drain(); err != nil || b.ads.Busy() {
		t.Fatal("expired deletion still pending", err)
	}
	deletions := f.api.requests["deleteMessage"]
	if len(deletions) != 2 || num(deletions[0]["message_id"]) != 1 || num(deletions[1]["message_id"]) != 2 {
		t.Fatal("specific refusal blocked other messages or retried after expiry", deletions)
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
	f.exec("INSERT INTO ad_pending_checks(chat,message,uid,name,text,score,retry_at) VALUES(?,?,?,'','ad',1,0)", f.v.b.group, job.id, job.uid)
	if err := f.v.b.ads.retryCheck(t.Context()); err != nil {
		t.Fatal(err)
	}
	var due int64
	if err := f.db.QueryRow("SELECT retry_at FROM ad_pending_checks WHERE message=?", job.id).Scan(&due); err != nil || due < time.Now().Unix()+99 {
		t.Fatal("lost deferred ad check", err)
	}
	delete(f.api.errors, "getChatMember")
	f.exec("UPDATE meta SET value=0 WHERE key='ad_flood_getChatMember'")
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

func TestIdleChatPrunesExpiredWarningIDs(t *testing.T) {
	f := makeVerificationFixture(t)
	f.exec("INSERT INTO ad_warned_messages VALUES(?,1,unixepoch()-31*86400),(?,2,unixepoch())", f.v.b.group, f.v.b.group)
	f.v.b.maintenance()
	var id int64
	var count int
	if err := f.db.QueryRow("SELECT count(*),max(message) FROM ad_warned_messages").Scan(&count, &id); err != nil || count != 1 || id != 2 {
		t.Fatalf("remaining IDs: count=%d max=%d err=%v", count, id, err)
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

func TestAdPendingActionsUseCurrentThresholdAfterRestart(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	b.ai.typesafeKey = "fixture"
	f.exec("INSERT INTO ad_pending_checks(chat,message,uid,name,text,score,retry_at) VALUES(?,1,2,'','ad',0.96,0),(?,2,3,'','ad',0.99,0)", b.group, b.group)
	b.cfg["AD_THRESHOLD"] = "0.99"
	restarted, err := newAdGuard(b)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	for range 2 {
		if err := restarted.Drain(); err != nil {
			t.Fatal(err)
		}
	}
	deleted := f.api.requests["deleteMessage"]
	if restarted.Busy() || len(deleted) != 1 || num(deleted[0]["message_id"]) != 2 {
		t.Fatalf("applied a stale threshold: %v", deleted)
	}
}

func TestAdDeletionAfterSenderLeft(t *testing.T) {
	for _, tc := range []struct {
		status     string
		lookupErr  error
		wantDelete bool
	}{
		{"left", nil, true},
		{"absent", &APIError{Code: 400, Description: "Bad Request: USER_NOT_PARTICIPANT"}, true},
		{"unavailable", &APIError{Code: 400, Description: "Bad Request: member list is inaccessible"}, false},
		{"administrator", nil, false},
	} {
		t.Run(tc.status, func(t *testing.T) {
			f := makeVerificationFixture(t)
			b := f.v.b
			f.api.groupStatus, f.api.groupLookupErr = tc.status, tc.lookupErr
			f.exec("INSERT INTO ad_pending_checks(chat,message,uid,name,text,score,retry_at,expires) VALUES(?,17,2,'A','ad',1,0,unixepoch()+3600)", b.group)
			if err := b.ads.retryCheck(t.Context()); err != nil {
				t.Fatal(err)
			}
			deleted := f.api.requests["deleteMessage"]
			if (len(deleted) == 1) != tc.wantDelete || tc.wantDelete && num(deleted[0]["message_id"]) != 17 {
				t.Fatalf("unexpected deletions: %v", deleted)
			}
			var warnings int
			if err := f.db.QueryRow("SELECT count(*) FROM ad_warnings").Scan(&warnings); err != nil || warnings != 0 {
				t.Fatal(warnings, err)
			}
		})
	}
}

func TestAdWarningRequiresMatchingMemberAndConfirmedDeletion(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	var memberChecks, deletions atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/getChatMember":
			uid := 2
			if memberChecks.Add(1) == 1 {
				uid = 3
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"status":"member","user":{"id":%d}}}`, uid)
		case "/deleteMessage":
			if deletions.Add(1) == 1 {
				fmt.Fprint(w, `{"ok":true,"result":{}}`)
			} else {
				fmt.Fprint(w, `{"ok":true,"result":true}`)
			}
		default:
			t.Errorf("unexpected method %s", r.URL.Path)
		}
	}))
	defer mock.Close()
	b.api = &TelegramAPI{base: mock.URL + "/", client: mock.Client()}
	f.exec("INSERT INTO ad_pending_checks(chat,message,uid,name,text,score,retry_at) VALUES(?,7,2,'','ad',1,0)", b.group)
	for i := range 3 {
		f.exec("UPDATE ad_pending_checks SET retry_at=0")
		if err := b.ads.retryCheck(t.Context()); err != nil {
			t.Fatal(err)
		}
		var warned bool
		if err := f.db.QueryRow("SELECT EXISTS(SELECT 1 FROM ad_warnings WHERE uid=2)").Scan(&warned); err != nil || warned != (i == 2) || deletions.Load() != int32(i) {
			t.Fatalf("attempt %d: warnings=%v deletions=%d err=%v", i+1, warned, deletions.Load(), err)
		}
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

func TestAdNoticeNeedsTelegramMessageReceipt(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	for _, tc := range []struct {
		result string
		sent   bool
	}{
		{`true`, false},
		{`{}`, false},
		{fmt.Sprintf(`{"chat":{"id":%d}}`, b.group), false},
		{fmt.Sprintf(`{"chat":{"id":%d},"message_id":0.5}`, b.group), false},
		{fmt.Sprintf(`{"chat":{"id":%d},"message_id":8}`, b.group-1), false},
		{fmt.Sprintf(`{"chat":{"id":%d},"message_id":0}`, b.group), true},
		{fmt.Sprintf(`{"chat":{"id":%d},"message_id":8}`, b.group), true},
	} {
		mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"ok":true,"result":%s}`, tc.result)
		}))
		b.api = &TelegramAPI{base: mock.URL + "/", client: mock.Client()}
		f.exec("INSERT INTO ad_notices(uid,warning,body) VALUES(2,1,'警告')")
		if err := b.ads.sendNotices(t.Context()); err != nil {
			t.Fatal(err)
		}
		mock.Close()
		var pending, deferred bool
		err := f.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ad_notices),EXISTS(
			SELECT 1 FROM meta WHERE key='ad_notice_retry' AND cast(value AS INTEGER)>unixepoch())`).Scan(&pending, &deferred)
		if err != nil || pending == tc.sent || deferred == tc.sent {
			t.Errorf("receipt %s: pending=%v deferred=%v err=%v", tc.result, pending, deferred, err)
		}
		f.exec("DELETE FROM meta WHERE key='ad_notice_retry'")
		f.exec("DELETE FROM ad_notices")
	}
}

func TestTelegramChatLookupMatchesRequestedProfile(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"ok":true,"result":{"id":17,"username":"example","active_usernames":["alias"]}}`)
	}))
	defer mock.Close()
	api := &TelegramAPI{base: mock.URL + "/", client: mock.Client()}
	for _, tc := range []struct {
		ref any
		ok  bool
	}{{18, false}, {17, true}, {"17", true}, {"18", false}, {"@Example", true}, {"@Alias", true}, {"@another", false}} {
		_, err := api.Call("getChat", M{"chat_id": tc.ref})
		var apiErr *APIError
		if (err == nil) != tc.ok || (err != nil && (!errors.As(err, &apiErr) || apiErr.Code != 503)) {
			t.Errorf("requested %v: %v", tc.ref, err)
		}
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

func TestAdManagementRollsBackWhenAuditFails(t *testing.T) {
	for _, command := range []string{"/whitelist add 2", "/whitelist remove 2", "/clearwarn 2", "/clearwarn all"} {
		t.Run(command, func(t *testing.T) {
			f := makeVerificationFixture(t)
			f.api.groupStatus = "administrator"
			b := f.v.b
			white := command == "/whitelist remove 2"
			if white {
				f.exec("INSERT INTO ad_whitelist VALUES(2,'A',1,0)")
			}
			f.exec("INSERT INTO ad_warnings VALUES(2,2,0)")
			f.exec("INSERT INTO ad_notices(uid,warning,body) VALUES(2,1,'notice')")
			f.exec("INSERT INTO ad_pending_checks(chat,message,uid,name,text,score,retry_at) VALUES(?,1,2,'A','ad',1,0)", b.group)
			f.exec("CREATE TRIGGER fail_ad_audit BEFORE INSERT ON audit BEGIN SELECT RAISE(ABORT,'audit unavailable'); END")
			msg := M{"text": command, "chat": M{"id": b.group}, "from": M{"id": 1}}
			if err := b.ads.Command(msg, strings.Fields(command)[0]); err == nil {
				t.Fatal("audit error was not reported")
			}
			var whitelisted bool
			var warnings, pending, notices int
			err := f.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ad_whitelist), (SELECT count(*) FROM ad_warnings),
				(SELECT count(*) FROM ad_pending_checks), (SELECT count(*) FROM ad_notices)`).Scan(&whitelisted, &warnings, &pending, &notices)
			if err != nil || whitelisted != white || warnings != 1 || pending != 1 || notices != 1 {
				t.Fatalf("whitelist=%v warnings=%d pending=%d notices=%d err=%v", whitelisted, warnings, pending, notices, err)
			}
			f.exec("DROP TRIGGER fail_ad_audit")
			if err := b.ads.Command(msg, strings.Fields(command)[0]); err != nil {
				t.Fatal(err)
			}
			var audits int
			if err := f.db.QueryRow("SELECT count(*) FROM audit WHERE actor=1").Scan(&audits); err != nil || audits != 1 {
				t.Fatalf("audits after retry=%d err=%v", audits, err)
			}
		})
	}
}

func TestAdMessageIncludesHiddenLinksAndCaptionlessButtons(t *testing.T) {
	const target = "https://example.com/promo"
	entity := []any{M{"type": "text_link", "url": target}}
	keyboard := M{"inline_keyboard": []any{[]any{M{"text": "打开", "url": target}}}}
	prefix := strings.Repeat("🐱", 2100) + " "
	for _, message := range []M{
		{"text": strings.Repeat("文字", 1500), "entities": entity},
		{"text": prefix + target, "entities": []any{M{"type": "url", "offset": 4201, "length": len(target)}}},
		{"text": "打开预览", "link_preview_options": M{"url": target}},
		{"caption": "照片", "caption_entities": entity},
		{"photo": []any{M{}}, "reply_markup": keyboard},
	} {
		if text := adMessageText(message); !strings.Contains(text, target) {
			t.Fatal("moderation did not receive the link destination")
		}
	}
	if text := adMessageText(M{"text": "plain", "link_preview_options": M{"url": target, "is_disabled": true}}); text != "plain" {
		t.Fatal("disabled preview affected the verdict input", text)
	}
	content := target + strings.Repeat("字", 2000-len(target))
	message := M{"text": content, "entities": []any{M{"type": "url", "offset": 0, "length": len(target)}}, "link_preview_options": M{"url": target}}
	if text := adMessageText(message); text != content {
		t.Fatal("duplicate URL metadata displaced the end of the message")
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

func TestMemberProfileQueueRestoresKnownGroupMembersOnce(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	f.exec("INSERT INTO lottery_accounts VALUES(?,2,1,1,x'',1,1),(?,3,1,1,x'',1,1),(?,9,1,1,x'',1,1)", b.group, b.group, b.channel)
	f.exec("INSERT INTO lottery_known_members VALUES(?,3,0),(?,4,1),(?,5,1),(?,8,1)", b.group, b.group, b.group, b.channel)
	f.exec("INSERT INTO ad_whitelist VALUES(5,'member',1,0)")
	f.exec("INSERT INTO verification(uid,chat,kind,nonce,expires,state) VALUES(6,?,'member','',0,'passed'),(7,?,'member','',0,'passed')", b.group, b.channel)
	f.exec("INSERT INTO verification(uid,chat,kind,nonce,expires,state,approved) VALUES(12,12,'request','',0,'passed',1),(13,13,'request','',0,'passed',0)")
	f.exec("INSERT INTO ad_warnings VALUES(14,1,0)")
	f.exec("INSERT INTO lotteries(id,chat,source_chat,source,prize,slots,deadline,target) VALUES(1,?,?,12,'test',1,0,2)", b.group, b.group)
	f.exec("INSERT INTO lottery_entries VALUES(1,11,'player',1)")
	f.exec(`CREATE TRIGGER stop_sweep BEFORE INSERT ON meta WHEN NEW.key='member_profiles_seeded'
		BEGIN SELECT RAISE(ABORT,'cannot save completion'); END`)
	var count int
	if err := seedMemberProfiles(b); err == nil {
		t.Fatal("sweep lost marker error")
	}
	if err := f.db.QueryRow("SELECT count(*) FROM member_profile_checks").Scan(&count); err != nil || count != 0 {
		t.Fatalf("partially seeded queue=%d err=%v", count, err)
	}
	f.exec("DROP TRIGGER stop_sweep")
	if err := seedMemberProfiles(b); err != nil {
		t.Fatal(err)
	}
	var ids string
	if err := f.db.QueryRow("SELECT group_concat(uid,',') FROM (SELECT uid FROM member_profile_checks ORDER BY uid)").Scan(&ids); err != nil || ids != "2,4,6,11,12,14" {
		t.Fatalf("restored group members=%s err=%v", ids, err)
	}
	f.exec("DELETE FROM member_profile_checks")
	if err := seedMemberProfiles(b); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow("SELECT count(*) FROM member_profile_checks").Scan(&count); err != nil || count != 0 {
		t.Fatalf("startup repeated the sweep, count=%d err=%v", count, err)
	}
}

func TestMemberProfileQueueChecksActiveSendersAndHonorsFloodWait(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	f.exec("INSERT INTO ad_whitelist VALUES(10,'member',1,0)")
	send := func(event string, chat, uid int64, extras M) {
		t.Helper()
		msg := M{"chat": M{"id": chat, "type": "supergroup"}, "from": M{"id": uid}, "message_id": 123, "photo": []any{M{}}}
		for k, v := range extras {
			msg[k] = v
		}
		if err := b.handle(M{event: msg}); err != nil {
			t.Fatal(err)
		}
	}
	send("message", b.group, 2, nil)
	send("edited_message", b.group, 2, nil)
	send("edited_message", b.group, 3, nil)
	send("message", b.group, 9, M{"sender_chat": M{"id": b.group}})
	send("message", b.group, 9, M{"from": M{"id": 9, "is_bot": true}})
	send("edited_message", b.group, 10, nil)
	send("message", b.channel, 11, nil)
	send("message", 12, 12, M{"chat": M{"id": 12, "type": "private"}})
	for _, chat := range []int64{b.group, b.channel} {
		uid := int64(4)
		if chat == b.channel {
			uid = 11
		}
		if err := b.handle(M{"callback_query": M{"id": "button", "from": M{"id": uid}, "message": M{"chat": M{"id": chat}}}}); err != nil {
			t.Fatal(err)
		}
	}
	var ids string
	if err := f.db.QueryRow("SELECT group_concat(uid,',') FROM (SELECT uid FROM member_profile_checks ORDER BY uid)").Scan(&ids); err != nil || ids != "2,3,4" || len(f.api.requests["getChat"]) != 0 {
		t.Fatalf("queued=%s synchronous lookups=%d err=%v", ids, len(f.api.requests["getChat"]), err)
	}

	var lookups, bans atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeObject(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		switch r.URL.Path {
		case "/getChat":
			if lookups.Add(1) == 1 {
				w.WriteHeader(429)
				fmt.Fprint(w, `{"ok":false,"parameters":{"retry_after":120}}`)
				return
			}
			if num(p["chat_id"]) == 4 {
				w.WriteHeader(403)
				fmt.Fprint(w, `{"ok":false,"description":"Forbidden"}`)
				return
			}
			bio := ""
			if num(p["chat_id"]) == 2 {
				bio = "https://t.me/sooo?start=a_123"
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"type":"private","id":%d,"bio":%q}}`, num(p["chat_id"]), bio)
		case "/getChatMember":
			fmt.Fprintf(w, `{"ok":true,"result":{"status":"member","user":{"id":%d,"is_bot":false}}}`, num(p["user_id"]))
		case "/banChatMember":
			if num(p["chat_id"]) != b.group || num(p["user_id"]) != 2 {
				t.Errorf("banned wrong member: %v", p)
			}
			bans.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		default:
			t.Errorf("unexpected lookup: %s", r.URL.Path)
		}
	}))
	defer mock.Close()
	b.api = &TelegramAPI{base: mock.URL + "/", client: mock.Client()}
	drain := func() {
		t.Helper()
		if err := b.ads.Drain(); err != nil {
			t.Fatal(err)
		}
	}
	drain()
	var retry int64
	if err := f.db.QueryRow("SELECT value FROM meta WHERE key='member_profiles_retry'").Scan(&retry); err != nil || retry < time.Now().Unix()+119 {
		t.Fatal("missing server retry deadline", retry, err)
	}
	drain()
	if bans.Load() != 0 || lookups.Load() != 1 {
		t.Fatal("flood wait ignored")
	}
	f.exec("DELETE FROM meta WHERE key='member_profiles_retry'")
	drain()
	drain()
	drain()
	send("message", b.group, 3, nil)
	drain()
	if bans.Load() != 1 || lookups.Load() != 4 {
		t.Fatalf("bans=%d lookups=%d", bans.Load(), lookups.Load())
	}
	f.exec("UPDATE member_profile_checks SET due=0 WHERE uid=3")
	send("edited_message", b.group, 3, nil)
	drain()
	if lookups.Load() != 5 || bans.Load() != 1 {
		t.Fatal("active member was not rechecked after cooldown")
	}
}
