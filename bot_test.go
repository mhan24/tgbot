package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func newBot(db *sql.DB, cfg map[string]string, api Telegram) (*Bot, error) {
	if err := saveSettings(db, cfg, io.Discard); err != nil {
		return nil, err
	}
	b, err := configuredBot(db, cfg, api)
	if err != nil {
		return nil, err
	}
	return b, b.initStores()
}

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
	b.botID = f.v.b.botID
	cf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(M{"success": true, "hostname": "verify.example", "action": "group_join", "cdata": record.nonce})
	}))
	defer cf.Close()
	handler, err := newTurnstileHandler(b.cfg, b.verification, b.submitCompletion)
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

func TestVerificationRemovesIndividualPermissions(t *testing.T) {
	f := makeVerificationFixture(t)
	for _, allow := range []bool{false, true} {
		if err := f.v.b.setVerificationPermissions(71, allow); err != nil {
			t.Fatal(err)
		}
		requests := f.api.requests["restrictChatMember"]
		req := requests[len(requests)-1]
		perms := obj(req["permissions"])
		if len(perms) != 16 || !flag(req["use_independent_chat_permissions"]) || num(req["user_id"]) != 71 {
			t.Fatalf("invalid restriction: %v", req)
		}
		for key, value := range perms {
			if value != allow {
				t.Fatalf("%s = %v, want %v", key, value, allow)
			}
		}
	}
	if len(f.api.requests["getChat"]) != 0 {
		t.Fatal("copied group defaults into individual permissions")
	}
}

func TestFloodWaitLeavesUpdatePending(t *testing.T) {
	f := makeVerificationFixture(t)
	update := M{"update_id": 77, "message": M{"chat": M{"type": "private", "id": 77}, "from": M{"id": 77}, "text": "/help"}}
	for _, code := range []int{429, 401} {
		failure := &APIError{Code: code, RetryAfter: 300}
		f.api.errors["sendMessage"] = failure
		for range 6 {
			if err := f.v.b.checkpoint(update, 0); !errors.Is(err, failure) {
				t.Fatalf("acknowledged update on %d: %v", code, err)
			}
		}
		if code == 429 && telegramRetryDelay(failure, time.Second) != 5*time.Minute {
			t.Fatal("ignored retry_after")
		}
	}
	if len(f.api.requests["sendMessage"]) != 12 || len(f.v.b.failures) != 0 {
		t.Fatal("unexpected immediate retry or consumed retry budget")
	}
	delete(f.api.errors, "sendMessage")
	if err := f.v.b.checkpoint(update, 0); err != nil {
		t.Fatal(err)
	}
}

func TestPollCursorExpiresBeforeTelegramCanChangeSequence(t *testing.T) {
	f := makeVerificationFixture(t)
	if err := f.v.b.checkpoint(M{"update_id": 500}, 0); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if id, _, err := f.v.b.pollCursor(now); err != nil || id != 501 {
		t.Fatal(id, err)
	}
	if id, _, err := f.v.b.pollCursor(now + 7*24*3600); err != nil || id != 0 {
		t.Fatal(id, err)
	}
	var count int
	if err := f.db.QueryRow("SELECT count(*) FROM processed").Scan(&count); err != nil || count != 0 {
		t.Fatal("expired IDs retained", count, err)
	}
}

func TestMenuRetryDelayAndPermanentFailure(t *testing.T) {
	for _, tc := range []struct{ code, waits int }{{429, 3}, {400, 0}, {401, 0}, {403, 0}} {
		api := &verificationTelegram{requests: map[string][]M{}, errors: map[string]error{
			"getChatAdministrators": &APIError{Code: tc.code, RetryAfter: 90},
		}}
		waits := 0
		_, _, err := syncCommandMenus(api, -1, func(d time.Duration) {
			if d != 90*time.Second {
				t.Fatal(d)
			}
			waits++
		})
		if err == nil || waits != tc.waits || len(api.requests["getChatAdministrators"]) != waits+1 {
			t.Fatal(tc, waits, err)
		}
	}
}

type identityTelegram struct {
	*verificationTelegram
	groupType, channelType string
	webhook                M
}

func (a *identityTelegram) Call(method string, p M) (any, error) {
	switch method {
	case "getMe":
		return M{"id": 1234, "username": "testbot", "active_usernames": []any{"testbot", "shop_bot"}}, nil
	case "getWebhookInfo":
		return a.webhook, nil
	case "getChat":
		if num(p["chat_id"]) == -1001 {
			return M{"type": a.groupType}, nil
		}
		return M{"id": p["chat_id"], "type": a.channelType, "username": "channel", "active_usernames": []any{"other_alias"}}, nil
	case "getChatMember":
		return M{"status": "creator"}, nil
	}
	return a.verificationTelegram.Call(method, p)
}

func TestDatabaseBoundToTelegramIdentity(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	b.api = &identityTelegram{f.api, "supergroup", "channel", M{"url": ""}}
	if err := b.identifyBot(); err != nil {
		t.Fatal(err)
	}
	if name, elsewhere := b.commandName(M{"text": "\u3000/help@Shop_Bot\u00a0extra"}); elsewhere || name != "/help" {
		t.Fatal("ignored a command addressed to an active username")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := b.poll(ctx); err != nil {
		t.Fatal(err)
	}
	var owner int64
	if err := f.db.QueryRow("SELECT value FROM meta WHERE key='managed_bot'").Scan(&owner); err != nil || owner != 1234 {
		t.Fatal("poll did not bind the database to the authenticated bot", owner, err)
	}
	f.exec("UPDATE meta SET value=9876 WHERE key='managed_bot'")
	if err := b.identifyBot(); err == nil || !strings.Contains(err.Error(), "9876") {
		t.Fatal("accepted a different bot for an existing database", err)
	}
	if err := b.poll(ctx); err == nil {
		t.Fatal("wrong bot could consume the original bot's updates")
	}
	f.exec("INSERT INTO lottery_card_limits(chat,retry_at) VALUES(-77,1)")
	if err := b.run(ctx); err == nil {
		t.Fatal("wrong bot started")
	}
	var preserved bool
	if err := f.db.QueryRow("SELECT EXISTS(SELECT 1 FROM lottery_card_limits WHERE chat=-77)").Scan(&preserved); err != nil || !preserved {
		t.Fatal("wrong bot changed stored data during startup", err)
	}
}

func TestPreflightChecksPublicSubscriptionLink(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	b.api = &identityTelegram{f.api, "supergroup", "channel", M{"url": ""}}
	for _, address := range []string{"@CHANNEL", "@Other_Alias", "", "https://t.me/+fixture", "@different_channel"} {
		b.channelURL = channelLink(address)
		err := b.identify()
		if address == "@different_channel" {
			if err == nil || !strings.Contains(err.Error(), "TELEGRAM_CHANNEL") {
				t.Fatal("preflight accepted a link to a different channel", err)
			}
		} else if err != nil {
			t.Fatalf("valid subscription link %q: %v", address, err)
		}
	}
}

func TestIdentifyChecksChatTypesBeforePolling(t *testing.T) {
	f := makeVerificationFixture(t)
	for _, tc := range []struct {
		group, channel string
		valid          bool
	}{{"supergroup", "channel", true}, {"channel", "supergroup", false}, {"group", "channel", false}, {"supergroup", "supergroup", false}} {
		f.v.b.api = &identityTelegram{f.api, tc.group, tc.channel, M{"url": ""}}
		err := f.v.b.identify()
		if (err == nil) != tc.valid {
			t.Fatal(tc, err)
		}
	}
}

func TestIdentifyRejectsActiveOrMalformedWebhook(t *testing.T) {
	f := makeVerificationFixture(t)
	for _, info := range []M{{"url": "https://example.invalid/private-hook"}, {}} {
		f.v.b.api = &identityTelegram{f.api, "supergroup", "channel", info}
		if err := f.v.b.identify(); err == nil || strings.Contains(err.Error(), "private-hook") {
			t.Fatal("preflight accepted a conflicting webhook or exposed its URL", err)
		}
	}
}

func TestCheckpointWriteFailureDoesNotResend(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	update := M{"update_id": 91, "message": M{"chat": M{"type": "private", "id": 42}, "from": M{"id": 42}, "text": "/help"}}
	f.exec("CREATE TRIGGER fail_checkpoint BEFORE INSERT ON meta BEGIN SELECT RAISE(ABORT,'test write failure'); END")
	for range 2 {
		if err := b.checkpoint(update, 0); err == nil {
			t.Fatal("acknowledged failed checkpoint")
		}
	}
	var processed int
	if err := b.db.QueryRow("SELECT count(*) FROM processed").Scan(&processed); err != nil || processed != 0 {
		t.Fatal("checkpoint was partially committed", processed, err)
	}
	f.exec("DROP TRIGGER fail_checkpoint")
	if err := b.checkpoint(update, 0); err != nil {
		t.Fatal(err)
	}
	if err := b.checkpoint(update, 0); err != nil || len(f.api.requests["sendMessage"]) != 1 {
		t.Fatal("repeated delivery", err)
	}
}

func TestPromotionClearsPendingVerification(t *testing.T) {
	f := makeVerificationFixture(t)
	f.admit(42, "member", "")
	member := M{"id": 42}
	err := f.v.b.handle(M{"chat_member": M{"chat": M{"id": f.v.b.group},
		"old_chat_member": M{"status": "restricted", "is_member": true, "user": member},
		"new_chat_member": M{"status": "administrator", "user": member}}})
	if err != nil || f.row(42) != nil {
		t.Fatal("promotion left an admission action pending", err)
	}
}

func TestSQLiteBusyDoesNotAbandonAdmission(t *testing.T) {
	f := makeVerificationFixture(t)
	// A separate writer holds the group state while Telegram redelivers.
	var seq int
	var name, path string
	if err := f.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	other, err := openDB(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	f.exec("PRAGMA busy_timeout=1")
	lock, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.Exec("INSERT INTO meta VALUES('writer','1')"); err != nil {
		t.Fatal(err)
	}
	update := M{"update_id": 31, "chat_join_request": M{"chat": M{"id": f.v.b.group}, "from": M{"id": 42}, "user_chat_id": 42}}
	for range 6 {
		err = f.v.b.checkpoint(update, 0)
		if !temporaryDatabaseError(err) || len(f.v.b.failures) != 0 {
			t.Fatalf("database lock consumed admission retries: %v", err)
		}
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := f.v.b.checkpoint(update, 0); err != nil || f.row(42) == nil || len(f.api.requests["sendMessage"]) != 1 {
		t.Fatal("admission did not recover", err)
	}
}

func TestAdmissionLookupOutageDoesNotAcknowledgeJoin(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	user := M{"id": 42}
	for index, update := range []M{
		{"chat_member": M{"chat": M{"id": b.group}, "old_chat_member": M{"status": "left"}, "new_chat_member": M{"status": "member", "user": user}}},
		{"message": M{"chat": M{"id": b.group}, "from": user, "new_chat_members": []any{user}}},
	} {
		id := index + 1
		update["update_id"] = id
		f.api.groupLookupErr = &APIError{Method: "getChatMember", Code: 503}
		for range 6 {
			if err := b.checkpoint(update, 0); err == nil {
				t.Fatal("marked an unverified admission processed during the outage")
			}
		}
		var seen bool
		if err := f.db.QueryRow("SELECT EXISTS(SELECT 1 FROM processed WHERE id=?)", id).Scan(&seen); err != nil || seen {
			t.Fatal("join was acknowledged", seen, err)
		}
		f.api.groupLookupErr = nil
		if err := b.checkpoint(update, 0); err != nil {
			t.Fatal(err)
		}
		if row := f.row(42); row == nil || !row.sent {
			t.Fatal("recovered join did not receive a verification card")
		}
		f.exec("DELETE FROM verification")
	}
}

func TestCommandRepliesStayInTopic(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	for i, command := range []string{"/help@BOT", "/bin", "/rate", "/points", "/winlist", "/create", "/clearwarn", "/start", "/unknown"} {
		msg := M{"chat": M{"id": b.group, "type": "supergroup"}, "from": M{"id": 100 + i},
			"text": command, "is_topic_message": true, "message_thread_id": 78}
		sent := len(f.api.requests["sendMessage"])
		if err := b.handle(M{"message": msg}); err != nil {
			t.Fatal(command, err)
		}
		replies := f.api.requests["sendMessage"][sent:]
		if len(replies) != 1 || num(replies[0]["message_thread_id"]) != 78 {
			t.Fatalf("%s: replies sent outside original topic: %v", command, replies)
		}
	}
	msg := M{"chat": M{"id": b.group, "type": "supergroup"}, "from": M{"id": 42}, "text": "/help", "message_thread_id": 23}
	if err := b.handle(M{"message": msg}); err != nil {
		t.Fatal(err)
	}
	calls := f.api.requests["sendMessage"]
	if calls[len(calls)-1]["message_thread_id"] != nil {
		t.Fatal("thread ID of an ordinary reply used as a forum topic")
	}
}

func TestForeignCommandLeavesDraftAndActivityAlone(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	f.exec("INSERT INTO lottery_drafts(chat,owner,source,prompt) VALUES(42,42,1,2),(?,42,1,2)", b.group)
	for _, chat := range []M{{"id": 42, "type": "private"}, {"id": b.group, "type": "supergroup"}} {
		msg := M{"chat": chat, "from": M{"id": 42}, "message_id": 3, "text": "/start@ElsewhereBot",
			"reply_to_message": M{"message_id": 2, "from": M{"id": b.botID}}}
		if err := b.handle(M{"message": msg}); err != nil {
			t.Fatal(err)
		}
		draft, err := b.lotteries.Draft(num(chat["id"]), 42)
		if err != nil || draft.Step != "prize" || draft.Prize != "" {
			t.Fatal("command for another bot changed draft", draft.Step, err)
		}
	}
	if len(f.api.requests["sendMessage"]) != 0 {
		t.Fatal("answered a command addressed to another bot")
	}
}

func TestFailedToolReplyCanBeRedelivered(t *testing.T) {
	f := makeVerificationFixture(t)
	u := M{"update_id": 501, "message": M{"chat": M{"type": "private", "id": 42}, "from": M{"id": 42}, "text": "/bin"}}
	f.api.errors["sendMessage"] = &APIError{Code: 429, RetryAfter: 1}
	if err := f.v.b.checkpoint(u, 0); err == nil {
		t.Fatal("acknowledged an undelivered reply")
	}
	delete(f.api.errors, "sendMessage")
	if err := f.v.b.checkpoint(u, 0); err != nil || len(f.api.requests["sendMessage"]) != 2 {
		t.Fatal("local command cooldown swallowed the retry", err)
	}
}

type slowBatchTelegram struct {
	*verificationTelegram
	updates []any
	onSend  func()
}

func (a *slowBatchTelegram) CallContext(ctx context.Context, method string, p M) (any, error) {
	if method != "getUpdates" {
		return a.Call(method, p)
	}
	if num(p["offset"]) == 0 {
		return a.updates, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (a *slowBatchTelegram) Call(method string, p M) (any, error) {
	if method == "sendMessage" {
		a.onSend()
	}
	return a.verificationTelegram.Call(method, p)
}

func TestMaintenanceRunsBetweenSlowUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := makeVerificationFixture(t)
		b := f.v.b
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		mock := &slowBatchTelegram{verificationTelegram: f.api}
		for id := 1; id <= 2; id++ {
			mock.updates = append(mock.updates, M{"update_id": id, "message": M{"chat": M{"type": "private", "id": 42}, "from": M{"id": 42}, "text": "/help", "date": time.Now().Add(time.Minute).Unix()}})
		}
		b.api = mock
		mock.onSend = func() {
			if len(f.api.requests["sendMessage"]) == 0 {
				f.exec("INSERT INTO audit(at) VALUES(0)")
				delete(b.maintenanceAt, "audit")
				time.Sleep(1100 * time.Millisecond)
				return
			}
			var stale int
			if err := f.db.QueryRow("SELECT count(*) FROM audit WHERE at=0").Scan(&stale); err != nil || stale != 0 {
				t.Errorf("overdue maintenance still waiting for end of batch: %d, %v", stale, err)
			}
			cancel()
		}
		if err := b.poll(ctx); err != nil || len(f.api.requests["sendMessage"]) != 2 {
			t.Fatal("batch incomplete", err)
		}
	})
}

func TestMaintenanceExpiresOnlyElapsedUserCooldowns(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	now := time.Now()
	for uid := int64(10); uid < 610; uid++ {
		b.toolLast[uid] = now.Add(-4 * time.Second)
		b.chatAI.last[uid] = now.Add(-16 * time.Second)
	}
	b.toolLast[1], b.chatAI.last[1] = now, now
	b.maintenance()
	if len(b.toolLast) != 1 || len(b.chatAI.last) != 1 || b.toolLast[1] != now || b.chatAI.last[1] != now {
		t.Fatalf("remaining cooldowns: tools=%d questions=%d", len(b.toolLast), len(b.chatAI.last))
	}
}

func TestForwardedCommandsPreserveWarnings(t *testing.T) {
	f := newLotteryChatTest(t)
	if _, err := f.b.db.Exec("INSERT INTO ad_warnings(uid,count,at) VALUES(42,2,0)"); err != nil {
		t.Fatal(err)
	}
	for _, chat := range []M{{"id": 1, "type": "private"}, {"id": f.b.group, "type": "supergroup"}} {
		for _, origin := range []M{{"forward_origin": M{"type": "hidden_user"}}, {"forward_date": 1}, {"is_automatic_forward": true}} {
			msg := M{"chat": chat, "from": M{"id": 1}, "message_id": 1000 + f.seq, "text": "/clearwarn all"}
			for key, value := range origin {
				msg[key] = value
			}
			f.route(M{"message": msg})
			var count int
			if err := f.b.db.QueryRow("SELECT count FROM ad_warnings WHERE uid=42").Scan(&count); err != nil || count != 2 {
				t.Fatalf("forwarded command changed warnings (%v, %v): count=%d err=%v", chat["type"], origin, count, err)
			}
		}
	}
	f.command(1, 1, "/clearwarn all")
	var rows int
	if err := f.b.db.QueryRow("SELECT count(*) FROM ad_warnings").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("direct command left %d rows: %v", rows, err)
	}
}

func TestInlineBotMessagesLeaveAdminDraftAlone(t *testing.T) {
	f := newLotteryChatTest(t)
	for _, chat := range []M{{"id": 1, "type": "private"}, {"id": f.b.group, "type": "supergroup"}} {
		id := num(chat["id"])
		f.command(1, id, "/create")
		draft, err := f.b.lotteries.Draft(id, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{"/cancel", "内联结果"} {
			f.route(M{"message": M{"message_id": 1000 + f.seq, "chat": chat, "from": M{"id": 1}, "text": text,
				"via_bot": M{"id": 99, "is_bot": true}, "reply_to_message": M{"message_id": draft.Prompt, "from": M{"id": f.b.botID}},
			}})
			got, err := f.b.lotteries.Draft(id, 1)
			if err != nil || got.Step != "prize" || got.Prompt != draft.Prompt {
				t.Errorf("%s inline result %q changed draft: step=%q prompt=%d err=%v", chat["type"], text, got.Step, got.Prompt, err)
			}
		}
		f.wizardReply(1, id, draft.Prompt, "月卡")
		got, err := f.b.lotteries.Draft(id, 1)
		if err != nil || got.Step != "slots" || got.Prize != "月卡" {
			t.Fatalf("direct reply did not advance the draft: %+v, %v", got, err)
		}
	}
}

func TestHelpExplainsWhitelistWithoutClassifier(t *testing.T) {
	f := makeVerificationFixture(t)
	for _, key := range []string{"", "fixture"} {
		f.v.b.ai.typesafeKey = key
		help := f.v.b.helpText()
		if !strings.Contains(help, "/whitelist") || !strings.Contains(help, "简介") || !strings.Contains(help, "/clearwarn") ||
			strings.Contains(help, "累计 3 次") != (key != "") {
			t.Errorf("moderation help disagrees with enabled features (classifier=%t)", key != "")
		}
	}
}
