package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type verificationTelegram struct {
	requests                         map[string][]M
	errors                           map[string]error
	groupLookupErr, channelLookupErr error
	channelDelay                     time.Duration
	memberErrors                     map[int64]error
	groupPermissions                 M
	sendReceipt                      M
	groupStatus, channelStatus, bio  string
}

func (v *verificationTelegram) Call(method string, p M) (any, error) {
	v.requests[method] = append(v.requests[method], p)
	if err := v.errors[method]; err != nil {
		return nil, err
	}
	switch method {
	case "getUserProfilePhotos":
		return M{"total_count": 1, "photos": []any{[]any{M{"file_id": "avatar"}}}}, nil
	case "getChatMember":
		if num(p["chat_id"]) == -1002 {
			time.Sleep(v.channelDelay)
			if v.channelLookupErr != nil {
				return nil, v.channelLookupErr
			}
			return M{"status": v.channelStatus, "is_member": v.channelStatus == "restricted"}, nil
		}
		if err := v.memberErrors[num(p["user_id"])]; err != nil {
			return nil, err
		}
		if v.groupLookupErr != nil {
			return nil, v.groupLookupErr
		}
		member := M{"status": v.groupStatus, "is_member": v.groupStatus == "restricted"}
		for key, value := range v.groupPermissions {
			member[key] = value
		}
		return member, nil
	case "getChat":
		return M{"type": "private", "id": p["chat_id"], "bio": v.bio, "permissions": M{"can_send_messages": true}}, nil
	case "sendMessage":
		if v.sendReceipt != nil {
			return v.sendReceipt, nil
		}
		return M{"message_id": len(v.requests[method]), "chat": M{"id": p["chat_id"]}}, nil
	default:
		return true, nil
	}
}
func (v *verificationTelegram) Download(string) ([]byte, error) { return nil, nil }

type verifyFixture struct {
	t   *testing.T
	db  *sql.DB
	v   *Verification
	api *verificationTelegram
}

func makeVerificationFixture(t *testing.T) *verifyFixture {
	t.Helper()
	db, err := openDB(filepath.Join(t.TempDir(), "test.sqlite3"), false)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	api := &verificationTelegram{requests: map[string][]M{}, errors: map[string]error{}, groupStatus: "member", channelStatus: "member"}
	b, err := newBot(db, verificationTestConfig(), api)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.ads.Close)
	b.username = "bot"
	b.botID = 1234
	return &verifyFixture{t, db, b.verification, api}
}
func (f *verifyFixture) admit(uid int64, kind, bio string) *verificationRow {
	f.t.Helper()
	chat := uid
	if kind == "member" {
		chat = f.v.b.group
	}
	if err := f.v.Admit(M{"id": uid, "first_name": "A"}, kind, chat, nil, bio, 0); err != nil {
		f.t.Fatal(err)
	}
	return f.row(uid)
}
func (f *verifyFixture) row(uid int64) *verificationRow {
	f.t.Helper()
	r, err := f.v.row(uid)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}
func (f *verifyFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Exec(q, args...); err != nil {
		f.t.Fatal(err)
	}
}
func (f *verifyFixture) tick() {
	f.t.Helper()
	if err := f.v.Tick(); err != nil {
		f.t.Fatal(err)
	}
}
func (f *verifyFixture) complete(r *verificationRow, want int) {
	f.t.Helper()
	if _, err := f.v.saveWebProof(r.uid, r.nonce); err != nil {
		f.t.Fatal(err)
	}
	status, msg := f.v.Complete(r.uid, r.nonce)
	if status != want {
		f.t.Fatalf("got %d; want %d: %s", status, want, msg)
	}
}

func TestAdmissionRequestLifetime(t *testing.T) {
	f := makeVerificationFixture(t)
	r := f.admit(2, "request", "")
	if r == nil || r.card != 1 || !r.sent || r.kind != "request" || !regexp.MustCompile(`^[a-f0-9]{32}$`).MatchString(r.nonce) {
		t.Fatal("failed to deliver request challenge")
	}
	card := f.api.requests["sendMessage"][0]
	buttons := obj(card["reply_markup"])["inline_keyboard"].([][]M)
	if len(buttons) != 3 || buttons[0][0]["url"] != "https://t.me/channel" || buttons[1][0]["web_app"] != nil ||
		buttons[1][0]["url"] != "https://verify.example/join#challenge="+r.nonce+"&signature="+webSignature("bot-token", r.nonce) ||
		buttons[2][0]["callback_data"] != "confirm_"+r.nonce {
		t.Fatal("invalid private verification card")
	}
	f.admit(2, "request", "")
	if len(f.api.requests["sendMessage"]) != 1 {
		t.Fatal("duplicate admission card")
	}
	// Re-initialization uses the existing database, including the link already sent to Telegram.
	restarted, err := newVerification(f.v.b)
	if err != nil {
		t.Fatal(err)
	}
	f.v = restarted
	if status, _ := f.v.Complete(3, r.nonce); status != 410 {
		t.Fatal("wrong user authorized")
	}
	f.api.channelStatus = "left"
	f.complete(r, 403)
	f.api.channelStatus = "restricted"
	f.complete(r, 200)
	f.complete(r, 200)
	if len(f.api.requests["approveChatJoinRequest"]) != 1 || !f.row(2).approved {
		t.Fatal("not approved exactly once")
	}
	var n int
	if err := f.db.QueryRow("SELECT count(*) FROM audit WHERE action='verified'").Scan(&n); err != nil || n != 1 {
		t.Fatal("replayed audit", err, n)
	}
	f.admit(2, "member", "")
	if len(f.api.requests["restrictChatMember"]) != 0 {
		t.Fatal("rechallenged approved member")
	}
}

func TestVerificationProofAndAuditCommitTogether(t *testing.T) {
	for _, kind := range []string{"request", "member"} {
		t.Run(kind, func(t *testing.T) {
			f := makeVerificationFixture(t)
			r := f.admit(2, kind, "")
			f.exec("CREATE TRIGGER audit_unavailable BEFORE INSERT ON audit WHEN NEW.action='verified' BEGIN SELECT RAISE(ABORT,'test audit failure'); END")
			f.complete(r, 503)
			if f.row(2).state != "challenge" || len(f.api.requests["approveChatJoinRequest"]) != 0 {
				t.Fatal("failed audit committed the proof or approved the applicant")
			}
			f.exec("DROP TRIGGER audit_unavailable")
			f.complete(r, 200)
			f.complete(r, 200)
			var n int
			if err := f.db.QueryRow("SELECT count(*) FROM audit WHERE target=2 AND action='verified'").Scan(&n); err != nil || n != 1 {
				t.Fatalf("retried verification audit count=%d: %v", n, err)
			}
		})
	}
}

func TestMembershipLookupDuringAdmission(t *testing.T) {
	f := makeVerificationFixture(t)
	r := f.admit(2, "request", "")
	for _, tc := range []struct {
		code        int
		description string
		httpStatus  int
	}{
		{400, "Bad Request: USER_NOT_PARTICIPANT", 403},
		{400, "Bad Request: member list is inaccessible", 503},
		{400, "Bad Request: chat not found", 503},
		{403, "Forbidden: bot is not a member of the channel chat", 503},
		{503, "Network failure", 503},
	} {
		f.api.errors["getChatMember"] = &APIError{Code: tc.code, Description: tc.description}
		f.complete(r, tc.httpStatus)
		if f.row(r.uid).state != "challenge" || len(f.api.requests["approveChatJoinRequest"]) != 0 {
			t.Fatal("lookup failure consumed the challenge or approved the applicant")
		}
	}
	delete(f.api.errors, "getChatMember")
	f.complete(r, 200)
}

func TestAdmissionBatchWithMemberLookupFailure(t *testing.T) {
	for _, tc := range []struct {
		reason       string
		wantFailures int
	}{
		{"USER_NOT_PARTICIPANT", 0},
		{"user not found in cache", 1},
		{"member list is inaccessible", 1},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			f := makeVerificationFixture(t)
			b := f.v.b
			f.api.memberErrors = map[int64]error{
				42: &APIError{Code: 400, Description: "Bad Request: " + tc.reason},
				43: &APIError{Code: 503, Description: "Service unavailable"},
			}
			update := M{"update_id": 51, "message": M{
				"chat": M{"id": b.group}, "from": M{"id": 42},
				"new_chat_members": []any{M{"id": 42}, M{"id": 43}},
			}}
			if err := b.checkpoint(update, 0); !telegramErrorIs(err, 503, "service unavailable") {
				t.Fatal("acknowledged the update during an admission outage", err)
			}
			delete(f.api.memberErrors, 43)
			for range 2 {
				if err := b.checkpoint(update, 0); err != nil {
					t.Fatal(err)
				}
			}
			if r := f.row(43); f.row(42) != nil || r == nil || !r.sent {
				t.Fatal("active member missed the challenge after an earlier lookup failed")
			}
			if calls := f.api.requests["restrictChatMember"]; len(calls) != 1 || num(calls[0]["user_id"]) != 43 || len(f.api.requests["sendMessage"]) != 1 {
				t.Fatal("wrong member restricted or duplicate challenge", calls)
			}
			var failures int
			if err := f.db.QueryRow("SELECT count(*) FROM audit WHERE action='update_failed'").Scan(&failures); err != nil || failures != tc.wantFailures {
				t.Fatal("wrong failure audit", failures, err)
			}
		})
	}
}

func TestVerificationDeferredAuditRetry(t *testing.T) {
	f := makeVerificationFixture(t)
	f.admit(2, "request", "")
	f.exec("UPDATE verification SET expires=0 WHERE uid=2")
	f.api.errors["declineChatJoinRequest"] = &APIError{Code: 403}
	f.exec("CREATE TRIGGER audit_unavailable BEFORE INSERT ON audit BEGIN SELECT RAISE(ABORT,'test audit failure'); END")
	if err := f.v.Tick(); err == nil {
		t.Fatal("expected failure to record the deferred conclusion")
	}
	if r := f.row(2); r == nil || r.finishAttempts != 0 || r.retryAt != 0 {
		t.Fatal("advanced the retry past its missing audit entry")
	}
	f.exec("DROP TRIGGER audit_unavailable")
	f.tick()
	var audits int
	if err := f.db.QueryRow("SELECT count(*) FROM audit WHERE target=2 AND action='verification_conclusion_deferred:timeout'").Scan(&audits); err != nil || audits != 1 || f.row(2).finishAttempts != 1 {
		t.Fatal("retry failed to persist both the attempt and its audit entry", audits, err)
	}
}

func TestVerificationTickKeepsUnreadableRestrictionsIsolated(t *testing.T) {
	f := makeVerificationFixture(t)
	f.api.groupStatus = "restricted"
	snapshots := []struct {
		raw   string
		until int64
	}{{"{", 0}, {"null", 0}, {"", 0}, {`{"can_send_messages":null}`, 0}, {`{"can_send_messages":"true"}`, 0}, {"{}", -1}}
	for i, saved := range snapshots {
		uid := i + 2
		f.exec("INSERT INTO verification(uid,chat,kind,nonce,expires,state) VALUES(?,?,'member','saved',unixepoch()+3600,'passed')", uid, f.v.b.group)
		f.exec("INSERT INTO verification_restrictions VALUES(?,?,?)", uid, saved.raw, saved.until)
	}
	f.exec("INSERT INTO verification(uid,chat,kind,nonce,expires) VALUES(10,10,'request','next',unixepoch()+300)")
	f.tick()
	if !f.row(10).sent || len(f.api.requests["restrictChatMember"]) != 0 {
		t.Fatal("unreadable restrictions changed permissions or blocked another applicant")
	}
	for i, saved := range snapshots {
		uid := int64(i + 2)
		var got string
		var until int64
		r := f.row(uid)
		if err := f.db.QueryRow("SELECT permissions,until_date FROM verification_restrictions WHERE uid=?", uid).Scan(&got, &until); err != nil ||
			got != saved.raw || until != saved.until || r.restored || r.retryAt <= time.Now().Unix() {
			t.Fatalf("uid=%d: saved policy or pending retry lost: %+v, %v", uid, r, err)
		}
	}
	// A renewed challenge inherits even an empty stored snapshot; absence would lift the mute.
	f.exec("UPDATE verification SET expires=0,retry_at=0 WHERE uid=4")
	f.tick()
	var saved string
	if err := f.db.QueryRow("SELECT permissions FROM verification_restrictions WHERE uid=4").Scan(&saved); err != nil || saved != "" || f.row(4).state != "challenge" {
		t.Fatal("renewal lost the original restriction record", saved, err)
	}
}

func TestVerificationTickYieldsBetweenSlowMembers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := makeVerificationFixture(t)
		f.api.groupStatus = "restricted"
		f.api.channelDelay = 4 * time.Second
		for _, uid := range []int{2, 3} {
			f.exec("INSERT INTO verification(uid,chat,kind,nonce,expires,state) VALUES(?,?,'member','ok',?,'passed')", uid, f.v.b.group, time.Now().Unix()+3600)
		}
		f.tick()
		if !f.row(2).restored || f.row(3).restored {
			t.Fatal("slow verification batch kept the update loop for another member")
		}
		f.tick()
		if !f.row(3).restored {
			t.Fatal("remaining member did not resume on the next tick")
		}
	})
}

func TestFailedConclusionAuditLeavesRecoverableVerification(t *testing.T) {
	for _, state := range []string{"challenge", "reject_bot", "reject_ad_profile", "passed"} {
		t.Run(state, func(t *testing.T) {
			f := makeVerificationFixture(t)
			f.admit(2, "request", "")
			f.exec("UPDATE verification SET state=?, expires=0 WHERE uid=2", state)
			if state == "passed" {
				f.exec("UPDATE verification SET expires=unixepoch()+3600 WHERE uid=2")
				f.api.groupStatus = "left"
				f.api.errors["approveChatJoinRequest"] = &APIError{Code: 400, Description: "HIDE_REQUESTER_MISSING"}
			}
			f.exec("CREATE TRIGGER audit_unavailable BEFORE INSERT ON audit BEGIN SELECT RAISE(ABORT,'test audit failure'); END")
			if err := f.v.Tick(); err == nil || f.row(2) == nil {
				t.Fatal("failed audit discarded the pending verification", err)
			}
			f.exec("DROP TRIGGER audit_unavailable")
			f.tick()
			var n int
			if err := f.db.QueryRow("SELECT count(*) FROM audit WHERE target=2").Scan(&n); err != nil || n != 1 || f.row(2) != nil {
				t.Fatal("retry did not persist a single conclusion", n, err)
			}
		})
	}
}

func TestDirectMemberVerificationAndDeparture(t *testing.T) {
	f := makeVerificationFixture(t)
	r := f.admit(2, "member", "")
	if len(f.api.requests["restrictChatMember"]) != 1 {
		t.Fatal("direct join was not restricted")
	}
	card := f.api.requests["sendMessage"][0]
	buttons := obj(card["reply_markup"])["inline_keyboard"].([][]M)
	if buttons[1][0]["url"] != "https://t.me/bot?start=verify_"+r.nonce {
		t.Fatal("expected private Telegram link")
	}
	for _, uid := range []int64{99, 2} {
		ok, err := f.v.OpenPrivate(uid, uid, "verify_"+r.nonce)
		if !ok || err != nil {
			t.Fatal(err)
		}
	}
	cards := f.api.requests["sendMessage"]
	if len(cards) != 3 || cards[1]["reply_markup"] != nil || cards[2]["reply_markup"] == nil {
		t.Fatal("not bound to Telegram sender")
	}
	f.api.groupStatus = "restricted"
	f.complete(r, 200)
	if !f.row(2).restored || len(f.api.requests["restrictChatMember"]) != 2 {
		t.Fatal("failed to restore permissions")
	}
	if _, err := f.v.OpenPrivate(2, 2, "verify_"+r.nonce); err != nil {
		t.Fatal(err)
	}
	replies := f.api.requests["sendMessage"]
	if last := replies[len(replies)-1]; last["text"] != "你已通过验证。" || last["reply_markup"] != nil {
		t.Fatal("group deep link did not return the saved result")
	}
	f.admit(4, "member", "")
	if err := f.v.Forget(4); err != nil || f.row(4) != nil {
		t.Fatal("retained departed user's challenge", err)
	}
	edits := f.api.requests["editMessageText"]
	if edits[len(edits)-1]["text"] != concludedText["cancelled"] {
		t.Fatal("card was not retired")
	}
	if err := f.v.Forget(2); err != nil || f.row(2) == nil {
		t.Fatal("lost a passed verification", err)
	}
}

func TestVerificationPreservesNewModeratorRestriction(t *testing.T) {
	for _, permissions := range []M{{"until_date": time.Now().Add(time.Hour).Unix()}, {"can_send_polls": true}} {
		for _, deferred := range []bool{false, true} {
			f := makeVerificationFixture(t)
			r := f.admit(2, "member", "")
			f.api.groupStatus = "restricted"
			calls := 1
			if deferred {
				f.api.errors["restrictChatMember"] = &APIError{Code: 429, RetryAfter: 90}
				f.complete(r, 200)
				delete(f.api.errors, "restrictChatMember")
				f.exec("UPDATE verification SET retry_at=0")
				calls++
			}
			f.api.groupPermissions = permissions
			if deferred {
				f.tick()
			} else {
				f.complete(r, 200)
			}
			f.tick()
			if row := f.row(2); !row.restored || row.state != "passed" || len(f.api.requests["restrictChatMember"]) != calls {
				t.Fatal("verification overwrote the moderator's restriction", permissions, deferred)
			}
		}
	}
}

func TestAdmissionRestoresOriginalRestrictionAfterRetryAndRestart(t *testing.T) {
	for _, mode := range []string{"partial", "permanent mute", "expires shortly", "reverify", "lost mute receipt"} {
		t.Run(mode, func(t *testing.T) {
			f := makeVerificationFixture(t)
			until := time.Now().Add(time.Hour).Unix()
			f.api.groupStatus = "restricted"
			switch mode {
			case "permanent mute":
				until = 0
			case "expires shortly":
				until = time.Now().Unix() + 20
				f.api.groupPermissions = M{"until_date": until}
			default:
				f.api.groupPermissions = M{"until_date": until, "can_send_photos": true}
			}
			// The mute reached Telegram, but the next send did not. The live
			// membership no longer shows the permissions we must later restore.
			if mode == "lost mute receipt" {
				f.api.errors["restrictChatMember"] = &APIError{Code: 503}
			} else {
				f.api.errors["sendMessage"] = &APIError{Code: 429}
			}
			r := f.admit(2, "member", "")
			f.api.groupPermissions = nil
			before := len(f.api.requests["restrictChatMember"])
			if (mode == "permanent mute" && before != 0) || (mode != "permanent mute" && before != 1) {
				t.Fatal("initial mute", before)
			}
			delete(f.api.errors, "sendMessage")
			delete(f.api.errors, "restrictChatMember")
			restarted, err := newVerification(f.v.b)
			if err != nil {
				t.Fatal(err)
			}
			f.v = restarted
			f.exec("UPDATE verification SET retry_at=0")
			f.tick()
			if !f.row(2).sent || len(f.api.requests["restrictChatMember"]) != before {
				t.Fatal("repeated or lost mute on card delivery retry")
			}
			if mode == "reverify" {
				f.api.errors["restrictChatMember"] = &APIError{Code: 429}
				f.complete(r, 200)
				delete(f.api.errors, "restrictChatMember")
				f.api.channelStatus = "left"
				f.exec("UPDATE verification SET retry_at=0")
				f.tick()
				replacement := f.row(2)
				if replacement.nonce == r.nonce || replacement.state != "challenge" {
					t.Fatal("expected replacement challenge")
				}
				r = replacement
				f.api.channelStatus = "member"
				before++
			}
			f.complete(r, 200)
			calls := f.api.requests["restrictChatMember"]
			switch mode {
			case "permanent mute":
				if len(calls) != before || !f.row(2).restored {
					t.Fatal("removed an existing permanent mute")
				}
			case "expires shortly":
				if len(calls) != before || f.row(2).retryAt != until {
					t.Fatal("near-expiry restriction was changed early")
				}
				f.exec("UPDATE verification_restrictions SET until_date=unixepoch()-1")
				f.exec("UPDATE verification SET retry_at=0")
				f.tick()
				calls = f.api.requests["restrictChatMember"]
				if len(calls) != before+1 || !flag(obj(calls[before]["permissions"])["can_send_messages"]) {
					t.Fatal("expired prior restriction not released")
				}
			default:
				if len(calls) != before+1 || num(calls[before]["until_date"]) != until ||
					!flag(obj(calls[before]["permissions"])["can_send_photos"]) || flag(obj(calls[before]["permissions"])["can_send_messages"]) {
					t.Fatal("original permissions or expiry lost")
				}
			}
			f.exec("UPDATE verification SET expires=0")
			f.tick()
			var remaining int
			if err := f.db.QueryRow("SELECT count(*) FROM verification_restrictions").Scan(&remaining); err != nil || remaining != 0 {
				t.Fatal("expired permission snapshot retained", remaining, err)
			}
		})
	}
}

func TestAdmissionProfileRules(t *testing.T) {
	f := makeVerificationFixture(t)
	for _, link := range []string{"t.me/sooo?start=a_1", "详情：https://T.ME/SoOo?start=a_123。", "领取https://t.me/sooo?start=a_123", "👇🏻https://t.me/sooo?start=a_123", "link (http://t.me/sooo?start=a_123)."} {
		if !hasReferralLink(link) {
			t.Fatalf("missing referral %q", link)
		}
	}
	for i, link := range []string{"https://t.me/sooo", "https://t.me/example?start=a_123", "https://example.com/t.me/sooo?start=a_123", "https://t.me/sooo?start=a_123abc", "https://evil.t.me/sooo?start=a_123", "t.me/sooo?start=a_123%5Fmore", "t.me/sooo?start=a_123.part", "https://example.com/?go=https://t.me/sooo?start=a_123", "@t.me/sooo?start=a_123", "https://t.me/sooo?start=a_123/more"} {
		if f.admit(int64(10+i), "request", link) == nil {
			t.Fatalf("false positive for %q", link)
		}
	}
	old := f.admit(2, "request", "")
	if f.admit(2, "request", "https://t.me/sooo?start=a_123") != nil {
		t.Fatal("advertised request retained")
	}
	f.complete(old, 410)
	if bans := f.api.requests["banChatMember"]; len(bans) != 1 || num(bans[0]["user_id"]) != 2 || bans[0]["until_date"] != nil {
		t.Fatal("did not permanently ban advertising applicant")
	}
	f.api.bio = "看这里：t.me/Sooo?start=a_123"
	if f.admit(5, "member", "") != nil || len(f.api.requests["banChatMember"]) != 2 || len(f.api.requests["unbanChatMember"]) != 0 {
		t.Fatal("did not remove direct advertiser")
	}
	f.exec("INSERT INTO ad_whitelist VALUES(5,'A',1,0)")
	if f.admit(5, "member", "") == nil {
		t.Fatal("ignored whitelist")
	}
}

func TestAdmissionDeliveryTimeoutAndRetry(t *testing.T) {
	f := makeVerificationFixture(t)
	f.api.errors["sendMessage"] = &APIError{Code: 500}
	r := f.admit(2, "request", "")
	if r.sent || r.sendAttempts != 0 || r.retryAt == 0 {
		t.Fatal("delivery retry missing")
	}
	delete(f.api.errors, "sendMessage")
	f.exec("UPDATE verification SET retry_at=0,expires=unixepoch()+5")
	beforeDelivery := time.Now().Unix()
	f.tick()
	if r = f.row(2); !r.sent || r.expires < beforeDelivery+int64(f.v.b.verifySeconds) {
		t.Fatal("retried card did not provide its full verification period")
	}
	f.api.errors["declineChatJoinRequest"] = &APIError{Code: 403, Description: "not enough rights"}
	f.exec("UPDATE verification SET expires=0")
	f.tick()
	if f.row(2).finishAttempts != 1 {
		t.Fatal("conclusion retry missing")
	}
	f.complete(r, 410)
	delete(f.api.errors, "declineChatJoinRequest")
	f.exec("UPDATE verification SET retry_at=0")
	f.tick()
	if f.row(2) != nil {
		t.Fatal("did not clean expired challenge")
	}
	f.api.errors["restrictChatMember"] = &APIError{Code: 403}
	if f.admit(3, "member", "") != nil || len(f.api.requests["unbanChatMember"]) != 1 {
		t.Fatal("unrestricted direct join remained after mute failure")
	}
	f.api.errors["unbanChatMember"] = &APIError{Code: 503}
	if row := f.admit(4, "member", ""); row == nil || row.finishAttempts != 1 {
		t.Fatal("failed removal was not scheduled for retry", row)
	}
	var deferred int
	if err := f.db.QueryRow("SELECT count(*) FROM audit WHERE target=4 AND action='verification_conclusion_deferred:restrict_failed'").Scan(&deferred); err != nil || deferred != 1 {
		t.Fatal("deferred removal lost the reason for failing verification", deferred, err)
	}
}

func TestAdmissionWaitsForUsableMessageReceipt(t *testing.T) {
	f := makeVerificationFixture(t)
	for i, receipt := range []M{{"message_id": 0}, {}} {
		f.api.sendReceipt = receipt
		uid := int64(i + 2)
		r := f.admit(uid, "request", "")
		if r.sent || r.card != 0 || r.sendAttempts != 0 || r.retryAt <= time.Now().Unix() {
			t.Fatalf("started countdown without a card: %+v", r)
		}
		f.api.sendReceipt = nil
		f.exec("UPDATE verification SET expires=unixepoch()-1,retry_at=0 WHERE uid=?", uid)
		before := time.Now().Unix()
		f.tick()
		if next := f.row(uid); !next.sent || next.card <= 0 || next.nonce != r.nonce || next.expires < before+int64(f.v.b.verifySeconds) {
			t.Fatalf("delivery did not recover: %+v", next)
		}
	}
}

func TestAdmissionChecksMuteAfterLastLostReceipt(t *testing.T) {
	for _, muted := range []bool{true, false} {
		t.Run(fmt.Sprintf("muted=%t", muted), func(t *testing.T) {
			f := makeVerificationFixture(t)
			f.api.errors["restrictChatMember"] = &APIError{Code: 503}
			f.admit(2, "member", "")
			for attempt := 1; attempt < deliveryAttempts-1; attempt++ {
				f.exec("UPDATE verification SET retry_at=0 WHERE uid=2")
				f.tick()
			}
			r := f.row(2)
			if r == nil || r.sent || r.sendAttempts != deliveryAttempts-1 {
				t.Fatal("missing pending delivery", r)
			}
			// The worker saw a member just before calling Telegram. A lost
			// final reply may still leave the live account fully muted.
			if muted {
				f.api.groupStatus = "restricted"
			}
			if err := f.v.deliver(r, M{"status": "member"}); err != nil {
				t.Fatal(err)
			}
			next := f.row(2)
			if muted {
				if next == nil || !next.sent || next.nonce != r.nonce || len(f.api.requests["unbanChatMember"]) != 0 {
					t.Fatal("removed a muted member instead of delivering verification", next)
				}
			} else if next != nil || len(f.api.requests["unbanChatMember"]) != 1 {
				t.Fatal("left an unrestricted member after the last failed mute", next)
			}
			var failures int
			if err := f.db.QueryRow("SELECT count(*) FROM audit WHERE target=2 AND action='verification_restrict_failed'").Scan(&failures); err != nil || muted && failures != 0 || !muted && failures != 1 {
				t.Fatal("incorrect number of mute failure records", failures, err)
			}
		})
	}
}

func TestAdmissionReturnRequestRetriesCurrentMembership(t *testing.T) {
	for _, kind := range []string{"request", "member"} {
		t.Run(kind, func(t *testing.T) {
			f := makeVerificationFixture(t)
			first := f.admit(2, kind, "")
			f.complete(first, 200)
			if err := f.v.Forget(2); err != nil {
				t.Fatal(err)
			}
			f.complete(first, 410)
			f.api.errors["approveChatJoinRequest"] = &APIError{Code: 429, RetryAfter: 120}
			r := f.admit(2, "request", "")
			if r == nil || r.kind != "request" || r.approved || r.approveAttempts != 0 || r.retryAt < time.Now().Unix()+119 {
				t.Fatalf("renewed request did not retain Telegram's delay: %+v", r)
			}
			attempts := len(f.api.requests["approveChatJoinRequest"])
			f.admit(2, "request", "")
			f.tick()
			if len(f.api.requests["approveChatJoinRequest"]) != attempts {
				t.Fatal("retried early")
			}
			delete(f.api.errors, "approveChatJoinRequest")
			f.exec("UPDATE verification SET retry_at=0")
			f.tick()
			if !f.row(2).approved || len(f.api.requests["sendMessage"]) != 1 {
				t.Fatal("recent proof failed to approve the new request")
			}
		})
	}
}

func TestVerificationSurvivesRepeatedTelegramOutages(t *testing.T) {
	for _, kind := range []string{"member", "request"} {
		for _, code := range []int{429, 503} {
			t.Run(kind+"/"+strconv.Itoa(code), func(t *testing.T) {
				f := makeVerificationFixture(t)
				limited := &APIError{Code: code, RetryAfter: 600}
				f.api.errors["sendMessage"] = limited
				r := f.admit(2, kind, "")
				for i := 0; i < deliveryAttempts+1; i++ {
					f.exec("UPDATE verification SET expires=unixepoch()-10,retry_at=0")
					f.tick()
					if next := f.admit(2, kind, ""); next == nil || next.nonce != r.nonce || next.sent || next.sendAttempts != 0 || next.retryAt < time.Now().Unix()+599 {
						t.Fatal("upstream failure replaced or expired the challenge")
					}
				}
				delete(f.api.errors, "sendMessage")
				f.exec("UPDATE verification SET retry_at=0")
				f.tick()
				r = f.row(2)
				if !r.sent || r.expires < time.Now().Unix()+int64(f.v.b.verifySeconds)-1 {
					t.Fatal("missing full verification period after delivery")
				}
				method := "approveChatJoinRequest"
				f.api.groupStatus = "left"
				if kind == "member" {
					method = "restrictChatMember"
					f.api.groupStatus = "restricted"
				}
				f.api.errors[method] = limited
				f.complete(r, 200)
				for i := 0; i < permissionAttempts+1; i++ {
					f.exec("UPDATE verification SET retry_at=0")
					f.tick()
				}
				if next := f.row(2); next.approveAttempts != 0 || next.restoreAttempts != 0 || next.retryAt < time.Now().Unix()+599 {
					t.Fatal("upstream failure consumed permission failure budget")
				}
				delete(f.api.errors, method)
				f.exec("UPDATE verification SET retry_at=0")
				f.tick()
				if next := f.row(2); !next.approved && !next.restored {
					t.Fatal("permission work was abandoned")
				}
			})
		}
	}
}

func TestDeferredMemberActionsRespectCurrentMembership(t *testing.T) {
	for _, status := range []string{"administrator", "kicked"} {
		t.Run(status, func(t *testing.T) {
			f := makeVerificationFixture(t)
			for i, state := range []string{"challenge", "reject_bot", "reject_ad_profile"} {
				uid := int64(i + 2)
				f.exec("INSERT INTO verification(uid,chat,kind,nonce,expires,state,finish_attempts) VALUES(?,?,'member','old',unixepoch()+30,?,?)", uid, f.v.b.group, state, i)
			}
			f.exec("INSERT INTO ad_whitelist VALUES(4,'A',1,0)")
			f.api.groupStatus = status
			f.tick()
			if f.row(2) != nil || f.row(3) != nil || f.row(4) != nil || len(f.api.requests["restrictChatMember"])+len(f.api.requests["banChatMember"])+len(f.api.requests["sendMessage"]) != 0 {
				t.Fatal("delayed verification acted on a promoted or departed member")
			}
		})
	}
}

func TestAdmissionNewRequestAfterUnobservedDeparture(t *testing.T) {
	f := makeVerificationFixture(t)
	r := f.admit(2, "request", "")
	f.complete(r, 200)
	f.admit(2, "request", "")
	if len(f.api.requests["approveChatJoinRequest"]) != 1 {
		t.Fatal("replayed request approved while already in group")
	}
	f.api.groupStatus = "left"
	if r = f.admit(2, "request", ""); !r.approved || len(f.api.requests["approveChatJoinRequest"]) != 2 {
		t.Fatal("older approval masked a new application")
	}
	f.api.groupLookupErr = &APIError{Code: 400, Description: "Bad Request: user not found"}
	if r = f.admit(2, "request", ""); !r.approved || len(f.api.requests["approveChatJoinRequest"]) != 3 {
		t.Fatal("missing group member lost the new application")
	}
}

func TestNewApplicationAfterDeferredApproval(t *testing.T) {
	for _, scenario := range []string{"exhausted", "rate_limited", "unsubscribed"} {
		t.Run(scenario, func(t *testing.T) {
			f := makeVerificationFixture(t)
			f.api.groupStatus = "left"
			admit := func(chat, date int64) *verificationRow {
				t.Helper()
				if err := f.v.Admit(M{"id": 2}, "request", chat, nil, "", date); err != nil {
					t.Fatal(err)
				}
				return f.row(2)
			}
			r := admit(20, 1000)
			f.api.errors["approveChatJoinRequest"] = &APIError{Code: 429, RetryAfter: 120}
			f.complete(r, 200)
			if scenario != "rate_limited" {
				f.exec("UPDATE verification SET approve_attempts=?", permissionAttempts)
			}
			delete(f.api.errors, "approveChatJoinRequest")
			if same := admit(20, 1000); same.approved || same.nonce != r.nonce || len(f.api.requests["approveChatJoinRequest"]) != 1 {
				t.Fatal("replaying an old application reset its permission work")
			}
			if scenario == "unsubscribed" {
				f.api.channelStatus = "left"
			}
			next := admit(30, 1300)
			if next.chat != 30 || next.updated != 1300 || next.approveAttempts != 0 {
				t.Fatalf("new application inherited the old chat or failure count: %+v", next)
			}
			switch scenario {
			case "exhausted":
				if !next.approved || len(f.api.requests["approveChatJoinRequest"]) != 2 {
					t.Fatal("new application could not use the recent proof")
				}
			case "rate_limited":
				if next.approved || next.retryAt < time.Now().Unix()+119 || len(f.api.requests["approveChatJoinRequest"]) != 1 {
					t.Fatal("new application ignored the outstanding rate limit")
				}
				f.exec("UPDATE verification SET retry_at=0")
				f.tick()
				if !f.row(2).approved {
					t.Fatal("new application never resumed")
				}
			case "unsubscribed":
				if next.state != "challenge" || next.nonce == r.nonce || len(f.api.requests["approveChatJoinRequest"]) != 1 {
					t.Fatal("new application bypassed channel membership")
				}
			}
		})
	}
}

func TestReturningMemberMustStillFollowChannel(t *testing.T) {
	for _, kind := range []string{"member", "request"} {
		t.Run(kind, func(t *testing.T) {
			f := makeVerificationFixture(t)
			first := f.admit(2, "member", "")
			f.complete(first, 200)
			if err := f.v.Forget(2); err != nil {
				t.Fatal(err)
			}
			f.api.channelStatus = "left"
			r := f.admit(2, kind, "")
			if r == nil || r.state != "challenge" || r.nonce == first.nonce || !r.sent {
				t.Fatal("used old proof without current channel membership")
			}
			f.complete(r, 403)
			if len(f.api.requests["approveChatJoinRequest"]) != 0 {
				t.Fatal("approved a former subscriber")
			}
		})
	}
	f := makeVerificationFixture(t)
	r := f.admit(2, "member", "")
	f.complete(r, 200)
	if err := f.v.Forget(2); err != nil {
		t.Fatal(err)
	}
	f.api.bio = "t.me/sooo?start=a_123"
	if f.admit(2, "member", "") != nil || len(f.api.requests["banChatMember"]) != 1 {
		t.Fatal("returning member skipped profile rule")
	}
}

func TestReturningProofExpiresDuringSubscriptionLookup(t *testing.T) {
	for _, kind := range []string{"member", "request"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := makeVerificationFixture(t)
				first := f.admit(2, "member", "")
				f.complete(first, 200)
				if err := f.v.Forget(2); err != nil {
					t.Fatal(err)
				}
				f.exec("UPDATE verification SET expires=? WHERE uid=2", time.Now().Unix()+1)
				f.api.channelDelay = 2 * time.Second
				r := f.admit(2, kind, "")
				if r == nil || r.state != "challenge" || !r.sent || r.nonce == first.nonce || len(f.api.requests["approveChatJoinRequest"]) != 0 {
					t.Fatal("return reused a proof that expired while Telegram was answering")
				}
			})
		})
	}
}

func TestPermissionRecoveryRevalidatesBeforeGranting(t *testing.T) {
	for _, kind := range []string{"member", "request"} {
		for _, proof := range []string{"unsubscribed", "expired", "allowed"} {
			t.Run(kind+"/"+proof, func(t *testing.T) {
				f := makeVerificationFixture(t)
				r := f.admit(2, kind, "")
				method := "approveChatJoinRequest"
				if kind == "member" {
					f.api.groupStatus = "restricted"
					method = "restrictChatMember"
				} else {
					f.api.groupStatus = "left"
				}
				f.api.errors[method] = &APIError{Code: 429, RetryAfter: 90}
				f.complete(r, 200)
				delete(f.api.errors, method)
				if proof == "unsubscribed" {
					f.api.channelStatus = "left"
				} else if proof == "expired" {
					f.exec("UPDATE verification SET expires=0")
					f.api.channelLookupErr = &APIError{Code: 503}
				}
				f.exec("UPDATE verification SET retry_at=0")
				f.tick()
				row := f.row(2)
				if proof == "allowed" {
					if row == nil || row.nonce != r.nonce || !(row.approved || row.restored) {
						t.Fatal("did not finish valid permission work")
					}
				} else if row == nil || row.state != "challenge" || row.approved || row.restored || row.nonce == r.nonce {
					t.Fatal("granted pending permission with a stale proof")
				}
			})
		}
	}
}

func TestApprovalCanRecoverLostTelegramReceipt(t *testing.T) {
	f := makeVerificationFixture(t)
	r := f.admit(2, "request", "")
	f.api.errors["approveChatJoinRequest"] = &APIError{Code: 400, Description: "Bad Request: HIDE_REQUESTER_MISSING"}
	f.complete(r, 200)
	f.complete(r, 200)
	if !f.row(2).approved || len(f.api.requests["approveChatJoinRequest"]) != 1 {
		t.Fatal("discarded existing membership")
	}

	r = f.admit(3, "request", "")
	f.api.groupLookupErr = &APIError{Code: 400, Description: "Bad Request: USER_ALREADY_PARTICIPANT"}
	f.complete(r, 200)
	if row := f.row(3); row == nil || row.approved || row.retryAt == 0 {
		t.Fatal("membership lookup error treated as an approval receipt")
	}
	f.api.groupLookupErr = nil
	f.exec("UPDATE verification SET retry_at=0 WHERE uid=3")
	f.tick()
	if row := f.row(3); row == nil || !row.approved || len(f.api.requests["approveChatJoinRequest"]) != 2 {
		t.Fatal("did not reconcile approval after membership lookup recovered")
	}
}

func TestAdmissionInterpretsTelegramErrorsForTheRequestedAction(t *testing.T) {
	for _, tc := range []struct {
		reason string
		status int
		keep   bool
	}{
		{"Bad Request: INPUT_USER_DEACTIVATED", 410, false},
		{"Bad Request: USER_ALREADY_PARTICIPANT_CHECK_FAILED", 200, true},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			f := makeVerificationFixture(t)
			r := f.admit(2, "request", "")
			f.api.errors["approveChatJoinRequest"] = &APIError{Code: 400, Description: tc.reason}
			f.complete(r, tc.status)
			row := f.row(2)
			if (row != nil) != tc.keep || row != nil && (row.approved || row.retryAt == 0) {
				t.Fatal("incorrect outcome for approval error", tc.reason)
			}
		})
	}
	f := makeVerificationFixture(t)
	f.admit(2, "member", "")
	f.exec("UPDATE verification SET expires=0")
	f.api.errors["unbanChatMember"] = &APIError{Code: 400, Description: "Bad Request: USER_ALREADY_PARTICIPANT"}
	f.tick()
	if row := f.row(2); row == nil || row.finishAttempts != 1 || row.retryAt == 0 {
		t.Fatal("a join-request status was accepted as a removal receipt")
	}
}

func TestApprovalRetryRecognizesExistingMembershipWithoutChannelLookup(t *testing.T) {
	f := makeVerificationFixture(t)
	r := f.admit(2, "request", "")
	f.api.errors["approveChatJoinRequest"] = &APIError{Code: 503}
	f.complete(r, 200)
	f.api.channelLookupErr = &APIError{Code: 503}
	delete(f.api.requests, "getChatMember")
	f.exec("UPDATE verification SET retry_at=0")
	f.tick()
	calls := f.api.requests["getChatMember"]
	if row := f.row(2); row == nil || !row.approved || len(calls) != 1 || num(calls[0]["chat_id"]) != f.v.b.group {
		t.Fatalf("failed to reconcile approval with a single group lookup: %v", calls)
	}
}

func TestUnknownGroupMemberCanCompletePendingRequest(t *testing.T) {
	f := makeVerificationFixture(t)
	r := f.admit(2, "request", "")
	f.api.errors["approveChatJoinRequest"] = &APIError{Code: 500}
	f.complete(r, 200)
	delete(f.api.errors, "approveChatJoinRequest")
	f.api.groupLookupErr = &APIError{Code: 400, Description: "Bad Request: user not found"}
	f.exec("UPDATE verification SET retry_at=0")
	f.tick()
	if !f.row(2).approved || len(f.api.requests["approveChatJoinRequest"]) != 2 {
		t.Fatal("pending approval required existing group membership")
	}
}

func TestAdminBotInviteRetiresFailedBan(t *testing.T) {
	f := makeVerificationFixture(t)
	bot := M{"id": 8, "is_bot": true}
	f.api.errors["banChatMember"] = &APIError{Code: 429, RetryAfter: 60}
	if err := f.v.Admit(bot, "member", f.v.b.group, nil, "", 0); err != nil || f.row(8) == nil {
		t.Fatal("ban retry missing", err)
	}
	f.api.groupStatus = "creator"
	if err := f.v.Admit(bot, "member", f.v.b.group, M{"id": 42}, "", 0); err != nil {
		t.Fatal(err)
	}
	f.exec("UPDATE verification SET retry_at=0")
	f.tick()
	if f.row(8) != nil || len(f.api.requests["banChatMember"]) != 1 {
		t.Fatal("retried an obsolete ban")
	}
}

func TestAdmissionProfileRejectionRetries(t *testing.T) {
	f := makeVerificationFixture(t)
	first := f.admit(2, "request", "")
	f.api.errors["banChatMember"] = &APIError{Code: 429, RetryAfter: 90}
	r := f.admit(2, "request", "t.me/sooo?start=a_123")
	f.complete(first, 410)
	if r == nil || r.state != "ban_referral" || r.retryAt < time.Now().Unix()+89 {
		t.Fatalf("failed rejection was lost: %+v", r)
	}
	f.admit(2, "request", "t.me/sooo?start=a_123")
	second := f.admit(3, "request", "t.me/sooo?start=a_45")
	f.tick()
	if second == nil || second.retryAt < r.retryAt || len(f.api.requests["banChatMember"]) != 1 {
		t.Fatal("ignored rejection retry delay")
	}
	delete(f.api.errors, "banChatMember")
	f.exec("DELETE FROM meta WHERE key='referral_ban_retry'")
	f.exec("UPDATE verification_referral_bans SET retry_at=0")
	f.tick()
	if f.row(2) != nil || f.row(3) != nil || len(f.api.requests["banChatMember"]) != 3 || len(f.api.requests["declineChatJoinRequest"]) != 0 {
		t.Fatal("rejection did not finish")
	}
}

func TestObservedReferralBanRechecksMembership(t *testing.T) {
	for _, status := range []string{"administrator", "left", "kicked", "whitelisted"} {
		t.Run(status, func(t *testing.T) {
			f := makeVerificationFixture(t)
			r := f.admit(2, "member", "")
			f.complete(r, 200)
			f.api.bio = "t.me/sooo?start=a_123"
			f.api.errors["banChatMember"] = &APIError{Code: 503}
			if err := f.v.CheckMemberProfile(context.Background(), 2); err != nil {
				t.Fatal(err)
			}
			f.complete(r, 410)
			if pending, err := f.v.Pending(2); err != nil || !pending {
				t.Fatal("deferred ban lost", err)
			}
			if status == "whitelisted" {
				f.exec("INSERT INTO ad_whitelist VALUES(2,'A',1,0)")
			} else {
				f.api.groupStatus = status
			}
			delete(f.api.errors, "banChatMember")
			f.exec("UPDATE verification_referral_bans SET retry_at=0")
			restarted, err := newVerification(f.v.b)
			if err != nil {
				t.Fatal(err)
			}
			if err := restarted.Tick(); err != nil {
				t.Fatal(err)
			}
			if pending, err := f.v.Pending(2); err != nil || pending || len(f.api.requests["banChatMember"]) != 1 {
				t.Fatal("restarted ban disregarded new membership or exemption", err)
			}
			if status == "whitelisted" {
				f.complete(r, 200)
				if !f.row(2).restored {
					t.Fatal("discarded whitelisted member's original verification")
				}
			}
		})
	}
}

func TestReferralBanWhitelistPreservesOriginalRestriction(t *testing.T) {
	f := makeVerificationFixture(t)
	f.api.groupStatus = "restricted"
	f.api.groupPermissions = M{"can_send_photos": true}
	before := f.admit(2, "member", "")
	f.api.groupPermissions = nil
	f.api.bio = "t.me/sooo?start=a_123"
	f.api.errors["banChatMember"] = &APIError{Code: 503}
	if err := f.v.CheckMemberProfile(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	f.exec("INSERT INTO ad_whitelist VALUES(2,'A',1,0)")
	f.exec("UPDATE verification SET expires=unixepoch()-1 WHERE uid=2")
	f.exec("UPDATE verification_referral_bans SET retry_at=0")
	f.tick()
	f.complete(before, 200)
	calls := f.api.requests["restrictChatMember"]
	last := obj(calls[len(calls)-1]["permissions"])
	if !flag(last["can_send_photos"]) || flag(last["can_send_messages"]) {
		t.Fatal("whitelisted member's preexisting restriction changed")
	}
}

func TestWhitelistedReferralApplicantResumesLatestRequest(t *testing.T) {
	for _, recentProof := range []bool{false, true} {
		f := makeVerificationFixture(t)
		if recentProof {
			f.complete(f.admit(2, "member", ""), 200)
		}
		f.api.bio = "t.me/sooo?start=a_123"
		f.api.errors["banChatMember"] = &APIError{Code: 503}
		if err := f.v.CheckMemberProfile(context.Background(), 2); err != nil {
			t.Fatal(err)
		}
		if err := f.v.Forget(2); err != nil {
			t.Fatal(err)
		}
		f.api.groupStatus = "left"
		if err := f.v.Admit(M{"id": 2}, "request", 82, nil, "", 1001); err != nil {
			t.Fatal(err)
		}
		if r := f.row(2); r == nil || r.state != "ban_referral" || r.chat != 82 || r.updated != 1001 || r.kind != "request" {
			t.Fatal("lost the pending applicant identity", r)
		}
		f.exec("INSERT INTO ad_whitelist VALUES(2,'A',1,0)")
		f.exec("UPDATE verification_referral_bans SET retry_at=0")
		f.tick()
		r := f.row(2)
		if r == nil || r.kind != "request" || r.chat != 82 || r.approved != recentProof || !recentProof && !r.sent {
			t.Fatalf("recent proof %t: %+v", recentProof, r)
		}
	}
}

func TestApplicationReplaysPreservePendingConclusion(t *testing.T) {
	for _, bio := range []string{"", "model-classified promotion"} {
		f := makeVerificationFixture(t)
		if bio != "" {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, `{"answers":{"is_ad_profile":{"noul":1}}}`)
			}))
			t.Cleanup(s.Close)
			f.v.b.ads.typesafeKey, f.v.b.ads.judgeURL = "test", s.URL
		}
		user := M{"id": 2}
		admit := func(date int64, bio string) *verificationRow {
			t.Helper()
			if err := f.v.Admit(user, "request", 2, nil, bio, date); err != nil {
				t.Fatal(err)
			}
			return f.row(2)
		}
		f.api.errors["declineChatJoinRequest"] = &APIError{Code: 429, RetryAfter: 120}
		r := admit(1000, bio)
		if bio == "" {
			f.exec("UPDATE verification SET expires=unixepoch()-1")
			admit(1000, "")
			r = f.row(2)
		}
		sent := len(f.api.requests["sendMessage"])
		if next := admit(1000, ""); r.finishAttempts != 1 || next.nonce != r.nonce || next.state != r.state || next.retryAt != r.retryAt || len(f.api.requests["sendMessage"]) != sent || len(f.api.requests["declineChatJoinRequest"]) != 1 {
			t.Fatal("replayed application replaced its outstanding decision")
		}
		if next := admit(1001, ""); next.state != "challenge" || next.nonce == r.nonce || next.updated != 1001 || !next.sent || len(f.api.requests["banChatMember"]) != 0 {
			t.Fatal("new application inherited an obsolete rejection")
		}
	}
}

func TestRejectedApplicantJoiningGroupKeepsModeration(t *testing.T) {
	f := makeVerificationFixture(t)
	f.api.errors["banChatMember"] = &APIError{Code: 429, RetryAfter: 120}
	r := f.admit(2, "request", "t.me/sooo?start=a_123")
	next := f.admit(2, "member", "")
	if next.kind != "member" || next.state != "ban_referral" || next.retryAt != r.retryAt || next.chat != f.v.b.group || len(f.api.requests["sendMessage"]) != 0 {
		t.Fatal("member join discarded the pending profile rejection")
	}
	delete(f.api.errors, "banChatMember")
	f.exec("DELETE FROM meta WHERE key='referral_ban_retry'")
	f.exec("UPDATE verification_referral_bans SET retry_at=0")
	f.tick()
	if f.row(2) != nil || len(f.api.requests["unbanChatMember"]) != 0 || len(f.api.requests["banChatMember"]) != 2 {
		t.Fatal("did not finish the rejection in the group")
	}
}

func TestAdmissionDoesNotUndoModeratorBanOrBanOnLookupError(t *testing.T) {
	f := makeVerificationFixture(t)
	f.admit(2, "member", "")
	f.exec("UPDATE verification SET expires=0")
	f.api.groupStatus = "kicked"
	f.tick()
	if len(f.api.requests["unbanChatMember"]) != 0 || f.row(2) != nil {
		t.Fatal("timeout should leave the moderator's ban in place")
	}
	f.api.errors["getChatMember"] = &APIError{Code: 500}
	err := f.v.Admit(M{"id": 8, "is_bot": true}, "member", f.v.b.group, M{"id": 44}, "", 0)
	if err == nil || len(f.api.requests["banChatMember"]) != 0 {
		t.Fatal("failed inviter lookup treated as permission to ban")
	}
	delete(f.api.errors, "getChatMember")
	f.api.groupStatus = "administrator"
	if err := f.v.Admit(M{"id": 8, "is_bot": true}, "member", f.v.b.group, M{"id": 44}, "", 0); err != nil || len(f.api.requests["banChatMember"]) != 0 {
		t.Fatal("administrator-invited bot was banned", err)
	}
	if err := f.v.Admit(M{"id": 8, "is_bot": true}, "member", f.v.b.group, nil, "", 0); err != nil || len(f.api.requests["banChatMember"]) != 1 {
		t.Fatal("unauthorized bot was not banned", err)
	}
}

func TestUnfinishedVerificationConclusionsRecover(t *testing.T) {
	for _, state := range []string{"challenge", "reject_ad_profile", "reject_bot"} {
		t.Run(state, func(t *testing.T) {
			f := makeVerificationFixture(t)
			f.exec("INSERT INTO verification(uid,chat,kind,nonce,expires,state,finish_attempts,card) VALUES(2,2,'request','old',0,?,?,99)", state, conclusionAttempts-1)
			if pending, err := f.v.Pending(2); err != nil || !pending {
				t.Fatalf("unchecked user can use member features: %v", err)
			}
			f.api.errors["declineChatJoinRequest"] = &APIError{Code: 429, RetryAfter: 7200}
			f.tick()
			if r := f.row(2); r == nil || r.finishAttempts != conclusionAttempts || r.retryAt < time.Now().Unix()+7199 {
				t.Fatal("did not preserve Telegram's retry deadline")
			}
			f.api.errors["declineChatJoinRequest"] = &APIError{Code: 403}
			f.exec("UPDATE verification SET retry_at=0")
			f.tick()
			if r := f.row(2); r == nil || r.finishAttempts != conclusionAttempts+1 || r.retryAt < time.Now().Unix()+3599 {
				t.Fatal("exhausted conclusion was stalled or retried too soon")
			}
			delete(f.api.errors, "declineChatJoinRequest")
			f.exec("UPDATE verification SET retry_at=0")
			f.tick()
			if f.row(2) != nil || len(f.api.requests["declineChatJoinRequest"]) != 3 || len(f.api.requests["editMessageText"]) != 0 {
				t.Fatal("did not finish deferred conclusion cleanly")
			}
		})
	}
}

func TestAdmissionPermissionFailures(t *testing.T) {
	for _, kind := range []string{"member", "request"} {
		t.Run(kind, func(t *testing.T) {
			f := makeVerificationFixture(t)
			r := f.admit(2, kind, "")
			method, action := "approveChatJoinRequest", "verification_approve_gaveup"
			if kind == "member" {
				method, action = "restrictChatMember", "verification_restore_gaveup"
				f.api.groupStatus = "restricted"
			} else {
				f.api.groupStatus = "left"
			}
			f.api.errors[method] = &APIError{Code: 403, Description: "not enough rights"}
			f.complete(r, 200)
			for i := 1; i < permissionAttempts-1; i++ {
				f.exec("UPDATE verification SET retry_at=0")
				f.tick()
			}
			f.exec("UPDATE verification SET retry_at=0")
			f.exec("CREATE TRIGGER audit_unavailable BEFORE INSERT ON audit BEGIN SELECT RAISE(ABORT,'test audit failure'); END")
			if err := f.v.Tick(); err == nil {
				t.Fatal("expected final attempt audit to fail")
			}
			if row := f.row(2); row.approveAttempts+row.restoreAttempts != permissionAttempts-1 || row.retryAt != 0 {
				t.Fatal("stopped retrying without recording the final failure")
			}
			f.exec("DROP TRIGGER audit_unavailable")
			for i := 0; i < permissionAttempts+1; i++ {
				f.exec("UPDATE verification SET retry_at=0")
				f.tick()
			}
			r = f.row(2)
			if r == nil || r.state != "passed" || r.approved || r.restored || r.approveAttempts+r.restoreAttempts != permissionAttempts {
				t.Fatal("permission retry limit")
			}
			var n int
			if err := f.db.QueryRow("SELECT count(*) FROM audit WHERE action=?", action).Scan(&n); err != nil || n != 1 {
				t.Fatal("missing audit", err)
			}
			if kind == "member" {
				cards := f.api.requests["sendMessage"]
				if !strings.Contains(str(cards[len(cards)-1]["text"]), "手动解除限制") {
					t.Fatal("missing admin notice")
				}
			}
		})
	}
	f := makeVerificationFixture(t)
	r := f.admit(2, "request", "")
	f.api.groupStatus = "left"
	f.api.errors["approveChatJoinRequest"] = &APIError{Code: 400, Description: "HIDE_REQUESTER_MISSING"}
	f.complete(r, 410)
	if f.row(2) != nil {
		t.Fatal("expired application retained")
	}
	r = f.admit(2, "request", "")
	f.api.errors["approveChatJoinRequest"] = &APIError{Code: 400, Description: "USER_ALREADY_PARTICIPANT"}
	f.complete(r, 200)
	if !f.row(2).approved {
		t.Fatal("already approved member still pending")
	}
}

func TestAdmissionSchemaChecked(t *testing.T) {
	f := makeVerificationFixture(t)
	old := f.admit(2, "member", "")
	f.exec("DROP TABLE verification_restrictions")
	// A pre-upgrade database with a live card must pass the read-only preflight.
	var path string
	if err := f.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	readonly, err := openDB(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer readonly.Close()
	if err := checkVerificationSchema(readonly); err != nil {
		t.Fatal(err)
	}
	var tables int
	if err := readonly.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='verification_restrictions'").Scan(&tables); err != nil || tables != 0 {
		t.Fatal("preflight changed the existing database", tables, err)
	}
	if _, err := newVerification(f.v.b); err != nil || f.row(2).nonce != old.nonce {
		t.Fatal("upgrade lost a live challenge", err)
	}
	f.exec("ALTER TABLE verification ADD COLUMN outdated TEXT")
	if _, err := newVerification(f.v.b); err == nil {
		t.Fatal("accepted incompatible verification schema")
	}
}

func TestDirectVerificationChecksMembershipAtSubmission(t *testing.T) {
	for _, tc := range []struct {
		status string
		err    error
		code   int
	}{
		{"left", nil, 410}, {"kicked", nil, 410}, {"", &APIError{Code: 400, Description: "Bad Request: user not found"}, 410},
		{"administrator", nil, 200}, {"", &APIError{Code: 429, RetryAfter: 90}, 503},
	} {
		f := makeVerificationFixture(t)
		r := f.admit(2, "member", "")
		f.api.groupStatus = tc.status
		f.api.errors["getChatMember"] = tc.err
		f.complete(r, tc.code)
		if len(f.api.requests["restrictChatMember"]) != 1 {
			t.Fatal("issued a permission grant after membership changed")
		}
		row := f.row(2)
		if tc.code == 503 {
			if row == nil || row.state != "challenge" {
				t.Fatal("transient lookup abandoned the challenge")
			}
		} else if row != nil {
			t.Fatal("kept a verification grant for an absent or exempt member")
		}
	}
}

func TestMemberLeavingDuringPermissionRestore(t *testing.T) {
	for _, retry := range []bool{false, true} {
		f := makeVerificationFixture(t)
		r := f.admit(2, "member", "")
		f.api.groupStatus = "restricted"
		gone := &APIError{Code: 400, Description: "USER_NOT_PARTICIPANT"}
		if retry {
			f.api.errors["restrictChatMember"] = &APIError{Code: 429, RetryAfter: 120}
			f.complete(r, 200)
			f.api.errors["restrictChatMember"] = gone
			f.exec("UPDATE verification SET retry_at=0")
			f.tick()
		} else {
			f.api.errors["restrictChatMember"] = gone
			f.complete(r, 410)
		}
		if row := f.row(2); row == nil || row.kind != "departed" || row.restored {
			t.Fatal("marked an absent member's permissions as restored")
		}
		f.complete(r, 410)
		f.api.channelStatus = "left"
		delete(f.api.errors, "restrictChatMember")
		if next := f.admit(2, "member", ""); next == nil || next.state != "challenge" {
			t.Fatal("returning member bypassed the subscription check")
		}
	}
}

func TestWebProofInvalidatedWhileSiteverifyIsInFlight(t *testing.T) {
	for _, invalidate := range []string{
		"UPDATE verification SET sent=0",
		"UPDATE verification SET expires=0",
		"UPDATE verification SET nonce='new-application'",
		"INSERT INTO verification_referral_bans(uid,chat,kind,updated) VALUES(2,2,'request',0)",
	} {
		f := makeVerificationFixture(t)
		r := f.admit(2, "request", "")
		f.exec(invalidate)
		if saved, err := f.v.saveWebProof(2, r.nonce); err != nil || saved {
			t.Fatalf("recorded a stale web proof after %s: %v", invalidate, err)
		}
	}
}
