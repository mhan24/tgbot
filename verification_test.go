package main

import (
	"database/sql"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

type verificationTelegram struct {
	requests                        map[string][]M
	errors                          map[string]error
	groupLookupErr                  error
	groupStatus, channelStatus, bio string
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
			return M{"status": v.channelStatus, "is_member": v.channelStatus == "restricted"}, nil
		}
		if v.groupLookupErr != nil {
			return nil, v.groupLookupErr
		}
		return M{"status": v.groupStatus, "is_member": v.groupStatus == "restricted"}, nil
	case "getChat":
		return M{"bio": v.bio, "permissions": M{"can_send_messages": true}}, nil
	case "sendMessage":
		return M{"message_id": len(v.requests[method])}, nil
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
	if len(buttons) != 2 || buttons[0][0]["url"] != "https://t.me/channel" || str(obj(buttons[1][0]["web_app"])["url"]) != "https://verify.example/join?challenge="+r.nonce {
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
	f.complete(r, 200)
	if !f.row(2).restored || len(f.api.requests["restrictChatMember"]) != 2 {
		t.Fatal("failed to restore permissions")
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

func TestAdmissionProfileRules(t *testing.T) {
	f := makeVerificationFixture(t)
	for i, link := range []string{"https://t.me/sooo", "https://t.me/example?start=a_123", "https://example.com/t.me/sooo?start=a_123", "https://t.me/sooo?start=a_123abc", "https://evil.t.me/sooo?start=a_123"} {
		if f.admit(int64(10+i), "request", link) == nil {
			t.Fatalf("false positive for %q", link)
		}
	}
	old := f.admit(2, "request", "")
	if f.admit(2, "request", "https://t.me/sooo?start=a_123") != nil {
		t.Fatal("advertised request retained")
	}
	f.complete(old, 410)
	if len(f.api.requests["declineChatJoinRequest"]) != 1 {
		t.Fatal("did not decline advertisement")
	}
	f.api.bio = "看这里：t.me/Sooo?start=a_123"
	if f.admit(5, "member", "") != nil || len(f.api.requests["banChatMember"]) != 0 || len(f.api.requests["unbanChatMember"]) != 1 || flag(f.api.requests["unbanChatMember"][0]["only_if_banned"]) {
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
	if r.sent || r.sendAttempts != 1 || r.retryAt == 0 {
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

func TestVerificationSurvivesRepeatedFloodLimits(t *testing.T) {
	for _, kind := range []string{"member", "request"} {
		t.Run(kind, func(t *testing.T) {
			f := makeVerificationFixture(t)
			limited := &APIError{Code: 429, RetryAfter: 600}
			f.api.errors["sendMessage"] = limited
			r := f.admit(2, kind, "")
			for i := 0; i < deliveryAttempts+1; i++ {
				f.exec("UPDATE verification SET expires=unixepoch()-10,retry_at=0")
				f.tick()
				if next := f.admit(2, kind, ""); next == nil || next.nonce != r.nonce || next.sent || next.retryAt < time.Now().Unix()+599 {
					t.Fatal("rate-limited delivery replaced or expired the challenge")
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
				t.Fatal("rate limit consumed permission failure budget")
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
	if f.admit(2, "member", "") != nil || len(f.api.requests["unbanChatMember"]) != 1 {
		t.Fatal("returning member skipped profile rule")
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
	f.api.errors["declineChatJoinRequest"] = &APIError{Code: 429, RetryAfter: 90}
	r := f.admit(2, "request", "t.me/sooo?start=a_123")
	f.complete(first, 410)
	if r == nil || r.state != "reject_ad_profile" || r.retryAt < time.Now().Unix()+89 {
		t.Fatalf("failed rejection was lost: %+v", r)
	}
	f.admit(2, "request", "t.me/sooo?start=a_123")
	f.tick()
	if len(f.api.requests["declineChatJoinRequest"]) != 1 {
		t.Fatal("ignored rejection retry delay")
	}
	delete(f.api.errors, "declineChatJoinRequest")
	f.exec("UPDATE verification SET retry_at=0")
	f.tick()
	if f.row(2) != nil || len(f.api.requests["declineChatJoinRequest"]) != 2 {
		t.Fatal("rejection did not finish")
	}
}

func TestApplicationReplaysPreservePendingConclusion(t *testing.T) {
	for _, bio := range []string{"", "t.me/sooo?start=a_123"} {
		f := makeVerificationFixture(t)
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
		if next := admit(1001, ""); next.state != "challenge" || next.nonce == r.nonce || next.updated != 1001 || !next.sent {
			t.Fatal("new application inherited an obsolete rejection")
		}
	}
}

func TestRejectedApplicantJoiningGroupKeepsModeration(t *testing.T) {
	f := makeVerificationFixture(t)
	f.api.errors["declineChatJoinRequest"] = &APIError{Code: 429, RetryAfter: 120}
	r := f.admit(2, "request", "t.me/sooo?start=a_123")
	next := f.admit(2, "member", "")
	if next.kind != "member" || next.state != "reject_ad_profile" || next.retryAt != r.retryAt || next.chat != f.v.b.group || len(f.api.requests["sendMessage"]) != 0 {
		t.Fatal("member join discarded the pending profile rejection")
	}
	f.exec("UPDATE verification SET retry_at=0")
	f.tick()
	if f.row(2) != nil || len(f.api.requests["unbanChatMember"]) != 1 || len(f.api.requests["declineChatJoinRequest"]) != 1 {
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
			f.api.errors[method] = &APIError{Code: 500}
			f.complete(r, 200)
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
