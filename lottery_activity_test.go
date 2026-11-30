package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestDelayedMessagesUseCardPublishedWhenSent(t *testing.T) {
	f := newLotteryChatTest(t)
	b := f.b
	const partner = -7777
	const keyword = "奖券"
	now := time.Now().Unix()
	r := activityTestDraw(t, b, lotteryOptions{PointCost: 1, MinMessages: 1, CommentTarget: 3}, 0)
	if _, err := b.db.Exec(`UPDATE lotteries SET keyword=? WHERE id=?;
		INSERT INTO lottery_partners(lottery,chat,token,decision,card) VALUES(?,?,'signed','yes',40);
		UPDATE lottery_partners SET card=80 WHERE lottery=? AND chat=?`, keyword, r.ID, r.ID, partner, r.ID, partner); err != nil {
		t.Fatal(err)
	}
	if err := b.lotteries.ReplaceCard(r.Chat, r.ID, 100, 150, now); err != nil {
		t.Fatal(err)
	}
	if err := b.lotteries.ReplaceCard(r.Chat, r.ID, 150, 200, now); err != nil {
		t.Fatal(err)
	}
	f.start()
	s := f.b.lotteries
	for _, tc := range []struct {
		chat, message, reply int64
		keywordOK, boostOK   bool
	}{
		{r.Chat, 99, 100, false, false}, {r.Chat, 105, 100, true, true},
		{r.Chat, 155, 150, true, true}, {r.Chat, 205, 100, true, false},
		{partner, 38, 40, false, false}, {partner, 60, 40, true, true},
		{partner, 85, 80, true, true}, {-9999, 110, 100, false, false},
	} {
		got, err := s.ByKeyword(r.Chat, tc.chat, tc.message, keyword, now)
		if err != nil && !errors.Is(err, sql.ErrNoRows) || (got.ID == r.ID) != tc.keywordOK {
			t.Fatal("keyword", tc, got.ID, err)
		}
		draws, err := s.messageBoostDraws(r.Chat, tc.chat, 2, tc.message, tc.reply, now)
		var want []int64
		if tc.boostOK {
			want = []int64{r.ID}
		}
		if err != nil || !slices.Equal(draws, want) {
			t.Fatal("boost", tc, draws, err)
		}
	}
	if err := s.recordActivity(r.Chat, 2, 99, now-60, "before"); err != nil {
		t.Fatal(err)
	}
	if err := s.recordActivity(r.Chat, 2, 105, now, "during"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(r.Chat, r.ID)
	if err != nil || got.Comments != 1 {
		t.Fatal("comment count", got.Comments, err)
	}
	if reason, err := s.ActivityRequirement(r, 2); err != nil || reason != "" {
		t.Fatal("member message count", reason, err)
	}
	if _, err := s.Finish(r.Chat, r.ID, true, now); err != nil {
		t.Fatal(err)
	}
	var changes int
	if err := s.db.QueryRow("SELECT count(*) FROM lottery_card_changes WHERE lottery=?", r.ID).Scan(&changes); err != nil || changes != 0 {
		t.Fatal("closed draw retained old card IDs", changes, err)
	}
}

func activityTestDraw(t *testing.T, b *Bot, opts lotteryOptions, goal int64) lotteryRecord {
	t.Helper()
	options, err := json.Marshal(opts)
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.db.Exec(lotteryInsert, b.group, 1, 701, "奖品", 1, 0, goal, "", string(options), opts.CommentTarget)
	if err != nil {
		t.Fatal(err)
	}
	r, err := scanLottery(b.db.QueryRow(lotteryBySource, b.group, 1, 701))
	if err != nil {
		t.Fatal(err)
	}
	if err = b.lotteries.SetCard(b.group, r.ID, 100); err != nil {
		t.Fatal(err)
	}
	r.Card = 100
	return r
}

func TestLotteryMessagesPointsAndCommentDraw(t *testing.T) {
	f := newLotteryChatTest(t)
	b := f.b
	r := activityTestDraw(t, b, lotteryOptions{MinMessages: 2, MinPoints: 2, PointCost: 1, CommentTarget: 4}, 0)
	at := time.Now().Unix() - 180
	write := func(uid, id, when int64, text string) {
		t.Helper()
		err := b.recordLotteryMessage(M{"chat": M{"id": b.group}, "from": M{"id": uid}, "message_id": id, "date": when, "text": text})
		if err != nil {
			t.Fatal(err)
		}
	}
	write(2, 95, at-60, "before publication")
	write(2, 101, at, "你好")
	write(98, 102, at, "在讨论区临时发言的非成员")
	write(2, 101, at+40, "redelivered")
	write(2, 102, at+3, "刷屏")
	write(2, 103, at+60, " 你好 ")
	write(2, 104, at+65, "第二条")
	write(2, 105, at+100, "/points")
	message, err := b.lotteries.ActivityRequirement(r, 2)
	if err != nil || message != "" {
		t.Fatal(message, err)
	}
	message, err = b.lotteries.ActivityRequirement(r, 3)
	if err != nil || !strings.Contains(message, "0/2") {
		t.Fatal(message, err)
	}
	result, err := b.lotteries.Join(b.group, r.ID, 2, "甲", at+70)
	if err != nil || result != "joined" {
		t.Fatal(result, err)
	}
	res, err := b.lotteries.boost(r, 2, "tap1", at+71)
	if err != nil || !strings.Contains(res, "权重为 2") {
		t.Fatal(res, err)
	}
	if _, err = b.lotteries.boost(r, 2, "tap1", at+72); err != nil {
		t.Fatal(err)
	}
	for i, multiplier := range []int{4, 8} {
		res, err = b.lotteries.boost(r, 2, fmt.Sprintf("extra%d", i), at+73)
		if err != nil || !strings.Contains(res, fmt.Sprintf("权重为 %d", multiplier)) {
			t.Fatal(res, err)
		}
	}
	var balance, earned, boosts int
	if err = b.db.QueryRow(`SELECT balance,earned,boosts FROM lottery_accounts,lottery_entry_weights WHERE lottery_accounts.uid=2 AND lottery_entry_weights.uid=2`).Scan(&balance, &earned, &boosts); err != nil || balance != 0 || earned != 3 || boosts != 3 {
		t.Fatal(balance, earned, boosts, err)
	}
	write(3, 106, at+100, "new participant")
	write(4, 107, at+110, "another participant")
	// Reaching total volume closes eligibility immediately, including paid weight changes.
	res, err = b.lotteries.boost(r, 2, "late", at+125)
	if err != nil || strings.Contains(res, "已用") {
		t.Fatal(res, err)
	}
	result, err = b.lotteries.Join(b.group, r.ID, 5, "迟到", at+125)
	if err != nil || result != "closed" {
		t.Fatal(result, err)
	}
	markTestEntrantsWithPhotos(t, b.lotteries, r.ID)
	got, err := b.lotteries.Finish(b.group, r.ID, false, at+130)
	if err != nil || got.Comments != 4 || got.State != "drawn" || len(got.Winners) != 1 || got.Winners[0].UID != 2 {
		t.Fatal(got, err)
	}
}

type inviteTestAPI struct {
	Telegram
	requests   int
	revoked    bool
	blocked    string
	slowMethod string
}

func TestLotteryPointRefundOnlyOnce(t *testing.T) {
	f := newLotteryChatTest(t)
	b := f.b
	r := activityTestDraw(t, b, lotteryOptions{PointCost: 2}, 10)
	now := time.Now().Unix()
	for i := range 4 {
		if err := b.lotteries.recordActivity(b.group, 2, 105+int64(i), now-120+30*int64(i), fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	if status, err := b.lotteries.Join(b.group, r.ID, 2, "甲", now); err != nil || status != "joined" {
		t.Fatal(status, err)
	}
	for i := range 2 {
		response, err := b.lotteries.boost(r, 2, fmt.Sprint(i), now)
		if err != nil || !strings.Contains(response, "已用 2 分") {
			t.Fatal(response, err)
		}
	}
	for range 2 {
		if closed, err := b.lotteries.Finish(b.group, r.ID, true, now); err != nil || closed.State != "cancelled" {
			t.Fatal(closed, err)
		}
		var balance, earned int
		if err := b.db.QueryRow("SELECT balance,earned FROM lottery_accounts WHERE chat=? AND uid=2", b.group).Scan(&balance, &earned); err != nil || balance != 4 || earned != 4 {
			t.Fatal(balance, earned, err)
		}
	}
}

func (a *inviteTestAPI) Call(method string, p M) (any, error) {
	if method == a.slowMethod {
		time.Sleep(2 * time.Second)
	}
	switch method {
	case "getChatMember":
		status := "left"
		if num(p["user_id"]) == 1 {
			status = "administrator"
		} else if num(p["user_id"]) == 24 {
			return nil, &APIError{Code: 400, Description: "Bad Request: USER_NOT_PARTICIPANT"}
		}
		return M{"status": status}, nil
	case "createChatInviteLink":
		if !flag(p["creates_join_request"]) {
			return nil, fmt.Errorf("not a request link")
		}
		a.requests++
		return M{"invite_link": "https://t.me/+testCampaign", "creates_join_request": true, "is_revoked": false, "is_primary": false}, nil
	case "revokeChatInviteLink":
		if a.blocked != "" && p["invite_link"] == a.blocked {
			return nil, &APIError{Method: method, Code: 403, Description: "Forbidden"}
		}
		a.revoked = true
		return M{"invite_link": p["invite_link"], "is_revoked": true}, nil
	}
	return a.Telegram.Call(method, p)
}

func TestLotteryReferralExpiresDuringTelegramCall(t *testing.T) {
	for _, tc := range []struct {
		prefix      string
		uid         int64
		method      string
		wantCreated int
	}{
		{"getref", 1, "getChatMember", 0},
		{"ref", 21, "getChatMember", 0},
		{"ref", 21, "createChatInviteLink", 1},
	} {
		t.Run(tc.prefix+"/"+tc.method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newLotteryChatTest(t)
				api := &inviteTestAPI{Telegram: f.api, slowMethod: tc.method}
				f.b.api = api
				r := activityTestDraw(t, f.b, lotteryOptions{MinInvites: 1}, 5)
				if _, err := f.b.db.Exec("UPDATE lotteries SET target=0,deadline=? WHERE id=?", time.Now().Unix()+1, r.ID); err != nil {
					t.Fatal(err)
				}
				payload := fmt.Sprintf("%s_%d", tc.prefix, r.ID)
				if tc.prefix == "ref" {
					payload += "_1"
				}
				handled, err := f.b.lotteryActivityStart(tc.uid, payload)
				if !handled || err != nil {
					t.Fatal(handled, err)
				}
				messages := f.api.requests["sendMessage"]
				if len(messages) != 1 || !strings.Contains(str(messages[0]["text"]), "邀请已结束") || messages[0]["reply_markup"] != nil || api.requests != tc.wantCreated {
					t.Errorf("expired invitation: messages=%v, created=%d", messages, api.requests)
				}
				var referrals, links int
				if err := f.b.db.QueryRow("SELECT (SELECT count(*) FROM lottery_referrals),(SELECT count(*) FROM lottery_invite_links)").Scan(&referrals, &links); err != nil || referrals != 0 || links != tc.wantCreated {
					t.Fatal(referrals, links, err)
				}
			})
		})
	}
}

func TestLotteryInviteReceipts(t *testing.T) {
	const link = "https://t.me/+testCampaign"
	for _, tc := range []struct {
		name   string
		revoke bool
		reply  M
		ok     bool
	}{
		{"created", false, M{"invite_link": link, "creates_join_request": true, "is_revoked": false, "is_primary": false}, true},
		{"direct join", false, M{"invite_link": link, "creates_join_request": false, "is_revoked": false, "is_primary": false}, false},
		{"already revoked", false, M{"invite_link": link, "creates_join_request": true, "is_revoked": true, "is_primary": false}, false},
		{"missing status", false, M{"invite_link": link, "creates_join_request": true}, false},
		{"primary", false, M{"invite_link": link, "creates_join_request": true, "is_revoked": false, "is_primary": true}, false},
		{"public URL", false, M{"invite_link": "https://t.me/public", "creates_join_request": true, "is_revoked": false, "is_primary": false}, false},
		{"revoked", true, M{"invite_link": link, "is_revoked": true}, true},
		{"other link", true, M{"invite_link": "https://t.me/+other", "is_revoked": true}, false},
		{"still active", true, M{"invite_link": link, "is_revoked": false}, false},
		{"empty receipt", true, M{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newLotteryChatTest(t).b
			r := activityTestDraw(t, b, lotteryOptions{MinInvites: 1}, 5)
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				json.NewEncoder(w).Encode(M{"ok": true, "result": tc.reply})
			}))
			defer mock.Close()
			b.api = &TelegramAPI{base: mock.URL + "/", client: mock.Client()}
			if tc.revoke {
				if _, err := b.lotteries.Finish(b.group, r.ID, true, time.Now().Unix()); err != nil {
					t.Fatal(err)
				}
				if _, err := b.db.Exec("INSERT INTO lottery_invite_links(lottery,link) VALUES(?,?)", r.ID, link); err != nil {
					t.Fatal(err)
				}
				if err := b.closeLotteryInviteLinks(); err != nil {
					t.Fatal(err)
				}
			} else {
				got, err := b.lotteryGroupInvite(r)
				if (err == nil) != tc.ok || tc.ok && got != link {
					t.Fatal(got, err)
				}
			}
			var retry int64
			err := b.db.QueryRow("SELECT revoke_after FROM lottery_invite_links WHERE lottery=?", r.ID).Scan(&retry)
			wantStored := tc.ok
			if tc.revoke {
				wantStored = !tc.ok
			}
			if !wantStored {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatal("unexpected saved link", err)
				}
			} else if err != nil || tc.revoke && retry <= time.Now().Unix() {
				t.Fatal("missing link or retry", retry, err)
			}
		})
	}
}

func TestLotteryInviteCleanupContinuesAfterPermissionFailure(t *testing.T) {
	f := newLotteryChatTest(t)
	b := f.b
	api := &inviteTestAPI{Telegram: b.api, blocked: "https://t.me/+one"}
	b.api = api
	for i, link := range []string{api.blocked, "https://t.me/+two"} {
		r, err := b.lotteries.Create(b.group, 1, int64(i+1), "礼物", 1, 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = b.lotteries.Finish(b.group, r.ID, true, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		if _, err = b.db.Exec("INSERT INTO lottery_invite_links(lottery,link) VALUES(?,?)", r.ID, link); err != nil {
			t.Fatal(err)
		}
	}
	previousGroup := b.group
	b.group = -801
	if err := b.closeLotteryInviteLinks(); err != nil {
		t.Fatal(err)
	}
	var postponed int
	if err := b.db.QueryRow("SELECT count(*) FROM lottery_invite_links WHERE revoke_after>0").Scan(&postponed); err != nil || postponed != 0 || api.revoked {
		t.Fatal("processed an invite belonging to another managed group", postponed, err)
	}
	b.group = previousGroup
	for range 2 {
		if err := b.closeLotteryInviteLinks(); err != nil {
			t.Fatal(err)
		}
	}
	var link string
	var retry int64
	if err := b.db.QueryRow("SELECT link,revoke_after FROM lottery_invite_links").Scan(&link, &retry); err != nil || link != api.blocked || retry <= time.Now().Unix() || !api.revoked {
		t.Fatal(link, retry, api.revoked, err)
	}
}

func TestLotteryInviteCleanupChecksWhichResourceExpired(t *testing.T) {
	for _, tc := range []struct {
		reason string
		gone   bool
	}{
		{"Bad Request: INVITE_HASH_EXPIRED", true},
		{"Bad Request: INVITE_HASH_INVALID", true},
		{"Bad Request: access to the chat was revoked", false},
		{"Bad Request: request expired", false},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			f := newLotteryChatTest(t)
			b := f.b
			r := activityTestDraw(t, b, lotteryOptions{MinInvites: 1}, 5)
			now := time.Now().Unix()
			if _, err := b.lotteries.Finish(b.group, r.ID, true, now); err != nil {
				t.Fatal(err)
			}
			if _, err := b.db.Exec("INSERT INTO lottery_invite_links(lottery,link) VALUES(?,?)", r.ID, "https://t.me/+testCampaign"); err != nil {
				t.Fatal(err)
			}
			const retry = 100000
			f.api.errors = map[string]error{"revokeChatInviteLink": &APIError{Code: 400, Description: tc.reason, RetryAfter: retry}}
			if err := b.closeLotteryInviteLinks(); err != nil {
				t.Fatal(err)
			}
			var due int64
			err := b.db.QueryRow("SELECT revoke_after FROM lottery_invite_links WHERE lottery=?", r.ID).Scan(&due)
			if tc.gone {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatal("kept a confirmed invalid invite", err)
				}
			} else if err != nil || due < now+retry {
				t.Fatal("lost pending revocation or its retry deadline", due, err)
			}
		})
	}
}
func TestLotteryReferralRequiresVerifiedNewMembership(t *testing.T) {
	f := newLotteryChatTest(t)
	b := f.b
	api := &inviteTestAPI{Telegram: b.api}
	b.api = api
	r := activityTestDraw(t, b, lotteryOptions{MinInvites: 1}, 5)
	payload := fmt.Sprintf("ref_%d_1", r.ID)
	join := func(uid int64, oldStatus, newStatus string) {
		t.Helper()
		if err := b.lotteryMembershipEvent(M{"chat": M{"id": b.group}, "old_chat_member": M{"status": oldStatus}, "new_chat_member": M{"status": newStatus, "user": M{"id": uid}}}); err != nil {
			t.Fatal(err)
		}
	}
	open := func(uid int64) {
		t.Helper()
		handled, err := b.lotteryActivityStart(uid, payload)
		if !handled || err != nil {
			t.Fatal(handled, err)
		}
	}
	request := func(uid int64, link string) {
		t.Helper()
		if err := b.lotteryReferralRequest(M{"chat": M{"id": b.group}, "from": M{"id": uid}, "invite_link": M{"invite_link": link}}); err != nil {
			t.Fatal(err)
		}
	}
	verify := func(uid int64) {
		t.Helper()
		if _, err := b.db.Exec(`INSERT INTO verification(uid,chat,kind,nonce,expires,state,approved) VALUES(?,?,'request','n',?,'passed',1)`, uid, uid, time.Now().Unix()+800); err != nil {
			t.Fatal(err)
		}
	}
	count := func(want int) {
		t.Helper()
		var got int
		if err := b.db.QueryRow("SELECT count(*) FROM lottery_referrals WHERE credited=1 AND inviter=1").Scan(&got); err != nil || got != want {
			t.Fatal(got, want, err)
		}
	}
	if _, err := b.db.Exec("INSERT INTO verification(uid,chat,kind,nonce,expires,state) VALUES(1,?,'member','n',unixepoch()+240,'challenge')", b.group); err != nil {
		t.Fatal(err)
	}
	open(29)
	if api.requests != 0 {
		t.Fatal("issued an invite for a member still in verification")
	}
	if _, err := b.db.Exec("DELETE FROM verification WHERE uid=1"); err != nil {
		t.Fatal(err)
	}
	open(1)
	join(20, "member", "left")
	open(20)
	open(21)
	request(21, "https://t.me/+unrelated")
	verify(21)
	join(21, "left", "member")
	open(22)
	request(22, "https://t.me/+testCampaign")
	join(22, "left", "member") // Still unverified.
	open(23)                   // Never joined.
	count(0)
	msg, err := b.lotteries.ActivityRequirement(r, 1)
	if err != nil || !strings.Contains(msg, "0/1") {
		t.Fatal(msg, err)
	}
	open(24)
	request(24, "https://t.me/+testCampaign")
	verify(24)
	join(24, "left", "member")
	join(24, "left", "member")
	join(24, "member", "left")
	join(24, "left", "member")
	count(1)

	// Telegram can deliver the successful join after an approval response was lost.
	open(25)
	request(25, "https://t.me/+testCampaign")
	verify(25)
	if _, err := b.db.Exec("UPDATE verification SET approved=0 WHERE uid=25"); err != nil {
		t.Fatal(err)
	}
	join(25, "left", "member")
	join(25, "left", "member")
	count(2)
	if api.requests != 1 {
		t.Fatal("campaign invite links were not reused")
	}
	if msg, err = b.lotteries.ActivityRequirement(r, 1); err != nil || msg != "" {
		t.Fatal(msg, err)
	}
	if _, err = b.lotteries.Finish(b.group, r.ID, true, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err = b.closeLotteryInviteLinks(); err != nil || !api.revoked {
		t.Fatal("unused link still active", err)
	}
}
