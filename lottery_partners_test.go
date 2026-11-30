package main

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type partnerMock struct {
	Telegram
	group, channel int64
	blockPost      bool
	signerReadOnly bool
	botRemoved     bool
	revoked        bool
	failSend       int64
	posts          map[int64][]M
	edits          map[int64][]M
}

type limitedPreviewAPI struct {
	Telegram
	edits int
}

func (a *limitedPreviewAPI) Call(method string, p M) (any, error) {
	if method == "editMessageText" && num(p["chat_id"]) == 1 {
		a.edits++
		if a.edits == 1 {
			return nil, &APIError{Code: 429, RetryAfter: 900}
		}
	}
	return a.Telegram.Call(method, p)
}

func TestPartnerPreviewWaitDoesNotDelayOtherDraws(t *testing.T) {
	f := newLotteryChatTest(t)
	owner := makeTargetOwnerMock(f)
	a := &limitedPreviewAPI{Telegram: owner}
	f.b.api = a
	first := makePartnerLottery(t, f, []int64{owner.channel}, 121, "")
	second := makePartnerLottery(t, f, []int64{owner.group}, 131, "")
	deliver := func(draw lotteryRecord) {
		t.Helper()
		if err := f.b.deliverConfirmedDraft(M{"id": "publish"}, lotteryDraft{Chat: 1, Prompt: draw.Source + 1}, draw); err != nil {
			t.Fatal(err)
		}
	}
	deliver(first)
	f.start()
	f.b.api = a
	deliver(first)
	deliver(second)
	independent, err := f.b.lotteries.Create(f.b.group, 1, 140, "礼物", 1, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.b.lotteries.SetCard(f.b.group, independent.ID, 141); err != nil {
		t.Fatal(err)
	}
	f.tick()
	got, err := f.b.lotteries.Get(f.b.group, independent.ID)
	if err != nil || got.State != "drawn" || a.edits != 1 {
		t.Fatal("preview flood wait was lost or delayed an unrelated draw", got.State, a.edits, err)
	}
	var until int64
	if err := f.b.db.QueryRow("SELECT retry_at FROM lottery_card_limits WHERE chat=1").Scan(&until); err != nil || until < time.Now().Unix()+895 {
		t.Fatal("missing Telegram retry_after", until, err)
	}
	if _, err := f.b.db.Exec("UPDATE lottery_card_limits SET retry_at=0 WHERE chat=1"); err != nil {
		t.Fatal(err)
	}
	f.tick()
	deliver(first)
	f.tick()
	if a.edits != 3 {
		t.Fatal("each pending preview should be updated once", a.edits)
	}
}

func TestMissingSigningPreviewRecoversAfterRestart(t *testing.T) {
	f := newLotteryChatTest(t)
	const partner = -100072
	r := makePartnerLottery(t, f, []int64{partner}, 300, "")
	f.api.errors = map[string]error{
		"editMessageText": &APIError{Code: 400, Description: "Bad Request: message to edit not found"},
		"sendMessage":     &APIError{Code: 403, Description: "Forbidden"},
	}
	f.tick()
	f.start()
	delete(f.api.errors, "sendMessage")
	f.tick()
	if len(f.api.requests["sendMessage"]) != 1 || len(f.api.requests["editMessageText"]) != 1 {
		t.Fatal("a blocked creator was immediately retried after restart")
	}
	if _, err := f.b.db.Exec("UPDATE lottery_card_limits SET retry_at=0"); err != nil {
		t.Fatal(err)
	}
	f.tick()
	posts := f.api.requests["sendMessage"]
	if len(posts) != 2 || num(posts[1]["chat_id"]) != r.SourceChat || !strings.Contains(str(posts[1]["text"]), "sign_"+f.partnerToken(r.ID, partner)) {
		t.Fatal("missing replacement notice with the outstanding signing link", posts)
	}
	f.start()
	f.tick()
	delete(f.api.errors, "editMessageText")
	if _, err := f.b.db.Exec("UPDATE lottery_signings SET revision=revision+1 WHERE lottery=?", r.ID); err != nil {
		t.Fatal(err)
	}
	f.tick()
	edits := f.api.requests["editMessageText"]
	if len(edits) != 3 || num(edits[2]["message_id"]) != 2 || len(f.api.requests["sendMessage"]) != 2 {
		t.Fatal("future updates must edit the saved replacement", edits)
	}
	// Expiry still closes the draw, even if the replacement preview was removed as well.
	if _, err := f.b.db.Exec("UPDATE lottery_signings SET expires=1 WHERE lottery=?", r.ID); err != nil {
		t.Fatal(err)
	}
	f.api.errors["editMessageText"] = &APIError{Code: 400, Description: "Bad Request: message to edit not found"}
	f.tick()
	f.tick()
	closed, err := f.b.lotteries.Get(r.Chat, r.ID)
	if err != nil || closed.State != "cancelled" || len(f.api.requests["sendMessage"]) != 2 || len(f.api.requests["editMessageText"]) != 4 {
		t.Fatal("an expired signing request was reposted or retried", closed.State, err)
	}
}

func (a *partnerMock) Call(method string, p M) (any, error) {
	chat := num(p["chat_id"])
	switch method {
	case "getChat":
		if p["chat_id"] == "@another" {
			chat = a.channel
		}
		kind := "supergroup"
		if chat == a.channel {
			kind = "channel"
		}
		return M{"id": chat, "type": kind, "title": "联合目标"}, nil
	case "getChatMember":
		if chat == a.group || chat == a.channel {
			user := num(p["user_id"])
			if user == 10009 {
				if a.botRemoved {
					return M{"status": "left"}, nil
				}
				return M{"status": "administrator", "can_post_messages": !a.blockPost}, nil
			}
			if !a.revoked && (chat == a.group && user == 51 || chat == a.channel && user == 52) {
				return M{"status": "administrator", "can_post_messages": !a.signerReadOnly}, nil
			}
			return M{"status": "member"}, nil
		}
	case "sendMessage":
		if a.failSend == chat {
			return nil, &APIError{Method: method, Code: 503, Description: "temporary"}
		}
		a.posts[chat] = append(a.posts[chat], p)
	case "editMessageText":
		a.edits[chat] = append(a.edits[chat], p)
	}
	return a.Telegram.Call(method, p)
}

func makePartnerLottery(t *testing.T, f *lotteryChatTest, ids []int64, source int64, keyword string) lotteryRecord {
	t.Helper()
	d, err := f.b.lotteries.StartDraft(1, 1, source)
	if err != nil {
		t.Fatal(err)
	}
	p := d
	p.Step, p.Prize, p.Slots, p.Condition, p.Mode, p.Prompt, p.Keyword = "preview", "月卡", 1, "10m", "timed", source+1, keyword
	p.Options.Partners = ids
	if err = f.b.lotteries.SaveDraft(d, p); err != nil {
		t.Fatal(err)
	}
	r, err := f.b.lotteries.ConfirmDraft(f.b.group, p, time.Now().Add(-3*time.Hour), nil)
	if err != nil || !r.Awaiting {
		t.Fatal(r, err)
	}
	return r
}

func (f *lotteryChatTest) partnerToken(lottery, chat int64) string {
	f.t.Helper()
	var token string
	if err := f.b.db.QueryRow("SELECT token FROM lottery_partners WHERE lottery=? AND chat=?", lottery, chat).Scan(&token); err != nil {
		f.t.Fatal(err)
	}
	return token
}

func TestLotteryPartnerApprovalAndCopies(t *testing.T) {
	f := newLotteryChatTest(t)
	a := &partnerMock{Telegram: f.api, group: -10070000, channel: -10080000, posts: map[int64][]M{}, edits: map[int64][]M{}}
	f.b.api = a
	partners, err := f.b.resolveLotteryPartners("-10070000 @another")
	if err != nil || len(partners) != 2 || partners[1] != a.channel {
		t.Fatal(partners, err)
	}
	a.blockPost = true
	if _, err := f.b.resolveLotteryPartners("@another"); err == nil {
		t.Fatal("accepted a channel without publishing permission")
	}
	a.blockPost = false
	a.botRemoved = true
	if _, err := f.b.resolveLotteryPartners("-10070000"); err == nil {
		t.Fatal("accepted a group the bot no longer administers")
	}
	a.botRemoved = false
	r := makePartnerLottery(t, f, partners, 123, "")
	msg := func(uid int64) M { return M{"from": M{"id": uid}, "chat": M{"id": uid, "type": "private"}} }
	approve := func(uid int64, token, decision string) {
		t.Helper()
		q := M{"id": "click", "from": M{"id": uid}, "message": M{"message_id": int64(11), "chat": M{"id": uid, "type": "private"}}, "data": "sign:" + decision + ":" + token}
		if err := f.b.partnerCallback(q); err != nil {
			t.Fatal(err)
		}
	}
	gToken, cToken := f.partnerToken(r.ID, a.group), f.partnerToken(r.ID, a.channel)
	for _, pair := range []struct {
		u     int64
		token string
	}{{51, gToken}, {52, cToken}, {53, gToken}} {
		if err := f.b.partnerStart(msg(pair.u), "sign_"+pair.token); err != nil {
			t.Fatal(err)
		}
		last := a.posts[pair.u][0]
		if (last["reply_markup"] != nil) != (pair.u != 53) {
			t.Fatalf("bad signing preview for user %d: %v", pair.u, last)
		}
	}
	approve(51, cToken, "yes") // admin of the other destination
	a.revoked = true
	approve(51, gToken, "yes")
	a.revoked = false
	a.blockPost = true
	approve(52, cToken, "yes")
	if _, err := f.b.signingRequest(cToken); err != nil {
		t.Fatal("signed after losing channel posting rights", err)
	}
	a.blockPost = false
	a.signerReadOnly = true
	approve(52, cToken, "yes")
	if _, err := f.b.signingRequest(cToken); err != nil {
		t.Fatal("channel admin without posting rights approved publication", err)
	}
	a.signerReadOnly = false
	approve(52, cToken, "yes")
	approve(52, cToken, "no") // replay cannot reverse a signature
	f.tick()
	if len(a.posts[f.b.group])+len(a.posts[a.group])+len(a.posts[a.channel]) != 0 {
		t.Fatal("published before all approvals")
	}
	r, err = f.b.lotteries.Get(f.b.group, r.ID)
	if err != nil || !r.Awaiting || r.State != "open" {
		t.Fatal(r, err)
	}
	now := time.Now().Unix()
	approve(51, gToken, "yes")
	r, err = f.b.lotteries.Get(f.b.group, r.ID)
	if err != nil || r.Awaiting || lotteryDue(r, now) || r.Options.DurationSeconds != 600 {
		t.Fatal("final signature should release the draw for publication", r, err)
	}
	a.failSend = a.channel
	if err = f.b.lotteryTick(); err == nil {
		t.Fatal("copy delivery failure hidden")
	}
	if len(a.posts[f.b.group]) != 1 || len(a.posts[a.group]) != 1 || len(a.posts[a.channel]) != 0 {
		t.Fatal("partial release", a.posts)
	}
	report, err := f.b.partnerApprovalText(r)
	if err != nil || !strings.Contains(report, fmt.Sprintf("%d 卡片同步失败", a.channel)) || !strings.Contains(report, fmt.Sprintf("%d 已发布", a.group)) {
		t.Fatal("creator cannot see partial delivery status", report, err)
	}
	a.failSend = 0
	if _, err = f.b.db.Exec("UPDATE lottery_partners SET retry_at=0"); err != nil {
		t.Fatal(err)
	}
	f.tick()
	f.tick()
	if len(a.posts[a.group]) != 1 || len(a.posts[a.channel]) != 1 || len(a.posts[f.b.group]) != 1 {
		t.Fatal("copy retry duplicated or omitted posts", a.posts)
	}
	var card int64
	if err = f.b.db.QueryRow("SELECT card FROM lottery_partners WHERE lottery=? AND chat=?", r.ID, a.channel).Scan(&card); err != nil {
		t.Fatal(err)
	}
	bound, err := f.b.lotteries.PartnerCard(r.Chat, r.ID, a.channel, card)
	if err != nil || !bound {
		t.Fatal("copy binding missing", err)
	}
	bound, err = f.b.lotteries.PartnerCard(r.Chat, r.ID, a.channel, card+42)
	if err != nil || bound {
		t.Fatal("forwarded copy matched", err)
	}
	f.click(testDrawCard{fmt.Sprint(r.ID), card}, 77, a.channel, card)
	if _, err = f.b.db.Exec("UPDATE lotteries SET deadline=1 WHERE id=?", r.ID); err != nil {
		t.Fatal(err)
	}
	f.tick()
	f.tick()
	for _, chat := range []int64{f.b.group, a.group, a.channel} {
		updates := a.edits[chat]
		if len(updates) == 0 || !strings.Contains(str(updates[len(updates)-1]["text"]), "中奖名单") || !strings.Contains(str(updates[len(updates)-1]["text"]), "member77") {
			t.Fatalf("missing results in %d: %v", chat, updates)
		}
		posts := a.posts[chat]
		if len(posts) != 2 || !strings.Contains(str(posts[1]["text"]), "member77") || flag(posts[1]["disable_notification"]) {
			t.Fatalf("expected a new result message in %d: %v", chat, posts)
		}
	}
}

func TestLotteryPartnerDenialExpiryAndKeyword(t *testing.T) {
	f := newLotteryChatTest(t)
	a := &partnerMock{Telegram: f.api, group: -10070000, channel: -10080000, posts: map[int64][]M{}, edits: map[int64][]M{}}
	f.b.api = a
	for i, action := range []string{"no", "expire", "yes"} {
		r := makePartnerLottery(t, f, []int64{a.group}, int64(200+i*3), "好运")
		token := f.partnerToken(r.ID, a.group)
		p, err := f.b.signingRequest(token)
		if err != nil {
			t.Fatal(err)
		}
		if action == "expire" {
			if _, err = f.b.db.Exec("UPDATE lottery_signings SET expires=1 WHERE lottery=?", r.ID); err != nil {
				t.Fatal(err)
			}
			if err = f.b.lotteries.signPartner(f.b.group, p, token, 51, "yes", time.Now().Unix()); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal(err)
			}
		} else if err = f.b.lotteries.signPartner(f.b.group, p, token, 51, action, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		f.tick()
		r, err = f.b.lotteries.Get(f.b.group, r.ID)
		if err != nil || r.Awaiting {
			t.Fatal(r, err)
		}
		if action != "yes" {
			if r.State != "cancelled" || r.Card != 0 || len(a.posts[a.group]) != 0 || len(a.posts[f.b.group]) != 0 {
				t.Fatalf("aborted lottery published: %+v", r)
			}
			continue
		}
		for _, chat := range []int64{-1009999, a.group, a.group} {
			f.command(79, chat, "好运")
		}
		r, err = f.b.lotteries.Get(f.b.group, r.ID)
		if err != nil || r.Count != 1 {
			t.Fatal("wrong linked-chat keyword count", r, err)
		}
	}
}

func TestPartnerDecisionReplaysReceiptAfterRestart(t *testing.T) {
	for _, decision := range []string{"yes", "no"} {
		t.Run(decision, func(t *testing.T) {
			f := newLotteryChatTest(t)
			a := &partnerMock{Telegram: f.api, group: -10070000, edits: map[int64][]M{}}
			f.b.api = a
			r := makePartnerLottery(t, f, []int64{a.group}, 150, "")
			token := f.partnerToken(r.ID, a.group)
			click := func(uid int64, action string) error {
				return f.b.partnerCallback(M{"id": "signature", "from": M{"id": uid}, "message": M{"message_id": 11, "chat": M{"id": uid, "type": "private"}}, "data": "sign:" + action + ":" + token})
			}
			wait := &APIError{Code: 429, RetryAfter: 30}
			f.api.errors = map[string]error{"editMessageText": wait}
			if err := click(51, decision); !errors.Is(err, wait) {
				t.Fatal("missing receipt delivery error", err)
			}
			delete(f.api.errors, "editMessageText")
			f.start()
			f.b.api = a
			a.revoked = true
			if err := click(52, decision); err != nil || len(a.edits[52]) != 0 {
				t.Fatal("another user recovered the signer's private receipt", err)
			}
			if err := click(51, decision); err != nil {
				t.Fatal(err)
			}
			want := "已同意联合发布"
			if decision == "no" {
				want = "已拒绝发布"
			}
			edits := a.edits[51]
			if len(edits) != 2 || num(edits[1]["message_id"]) != 11 || !strings.Contains(str(edits[1]["text"]), want) {
				t.Fatal("decision receipt not restored", edits)
			}
			var rev int
			if err := f.b.db.QueryRow("SELECT revision FROM lottery_signings WHERE lottery=?", r.ID).Scan(&rev); err != nil || rev != 2 {
				t.Fatal("reapplied decision", rev, err)
			}
		})
	}
}

func TestPartnerCanReviewKeywordAndDeclineWithoutPostingRights(t *testing.T) {
	f := newLotteryChatTest(t)
	a := &partnerMock{Telegram: f.api, channel: -10080000, posts: map[int64][]M{}, edits: map[int64][]M{}}
	f.b.api = a
	r := makePartnerLottery(t, f, []int64{a.channel}, 123, "<好运>")
	token := f.partnerToken(r.ID, a.channel)
	msg := M{"from": M{"id": 52}, "chat": M{"id": 52, "type": "private"}, "message_id": 11}
	for _, canPost := range []bool{true, false} {
		a.blockPost = !canPost
		if err := f.b.partnerStart(msg, "sign_"+token); err != nil {
			t.Fatal(err)
		}
		preview := a.posts[52][len(a.posts[52])-1]
		if !strings.Contains(str(preview["text"]), "<code>&lt;好运&gt;</code>") || wizardButton(preview, "拒绝发布") != "sign:no:"+token {
			t.Errorf("canPost=%v: missing keyword or refusal button: %v", canPost, preview)
		}
		if (wizardButton(preview, "同意联合发布") != "") != canPost {
			t.Errorf("approval button does not match posting rights: %v", preview)
		}
	}
	q := M{"id": "click", "from": msg["from"], "message": msg, "data": "sign:yes:" + token}
	if err := f.b.partnerCallback(q); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.signingRequest(token); err != nil {
		t.Fatal("accepted approval without posting rights", err)
	}
	q["data"] = "sign:no:" + token
	if err := f.b.partnerCallback(q); err != nil {
		t.Fatal(err)
	}
	if r, err := f.b.lotteries.Get(f.b.group, r.ID); err != nil || r.State != "cancelled" {
		t.Fatal(r.State, err)
	}
}
