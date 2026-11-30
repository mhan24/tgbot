package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestExplicitHomeChecksBotAtConfirmation(t *testing.T) {
	f := newLotteryChatTest(t)
	o := lotteryOptions{PublishSet: true, PublishChat: f.b.group}
	for _, status := range []string{"left", "restricted", "member", "administrator"} {
		f.b.api = wizardMembership{Telegram: f.api, uid: f.b.botID, status: status}
		_, err := f.b.publicationApprovals(o, 1)
		if (err == nil) != (status == "administrator") {
			t.Fatalf("home bot status %s, confirmation error %v", status, err)
		}
	}
}

func TestJointPublicationReportsFailedHomeAndRecovery(t *testing.T) {
	f := newLotteryChatTest(t)
	a := makeTargetOwnerMock(f)
	a.owned[a.channel] = true
	r := f.targetDraw(950, lotteryOptions{PublishSet: true, PublishChat: f.b.group, PublishChatLabel: "读书群", PublishChannel: a.channel, PublishChannelLabel: "新书频道（@books）"}, "")
	if r.Awaiting {
		t.Fatal("the home receipt must never require a signature")
	}
	a.failSend = f.b.group
	if err := f.b.lotteryTick(); err == nil {
		t.Fatal("expected an error from sending the first card")
	}
	status := func() string {
		t.Helper()
		edits := a.edits[r.SourceChat]
		if len(edits) == 0 {
			t.Fatal("creator preview has no status")
		}
		return str(edits[len(edits)-1]["text"])
	}
	if got := status(); !strings.Contains(got, "读书群 卡片同步失败") || !strings.Contains(got, "新书频道（@books） 已同意") {
		t.Fatal("unreported home delivery failure", got)
	}
	a.failSend = 0
	f.tick()
	f.tick()
	if got := status(); !strings.Contains(got, "读书群 已发布") || !strings.Contains(got, "新书频道（@books） 已发布") {
		t.Fatal("incomplete recovered status", got)
	}
	if len(a.posts[f.b.group]) != 1 || len(a.posts[a.channel]) != 1 {
		t.Fatal("duplicate or missing cards", a.posts)
	}
}

func TestTimedDrawStartsWithFirstPublishedCard(t *testing.T) {
	f := newLotteryChatTest(t)
	api := makeTargetOwnerMock(f)
	group := f.b.group
	r := f.targetDraw(700, lotteryOptions{PublishSet: true, PublishChat: group}, "")
	if _, err := f.b.db.Exec("UPDATE lotteries SET deadline=1 WHERE id=?", r.ID); err != nil {
		t.Fatal(err)
	}
	api.failSend = group
	if err := f.b.lotteryTick(); err == nil {
		t.Fatal("expected initial delivery to fail")
	}
	r, err := f.b.lotteries.Get(group, r.ID)
	if err != nil || r.State != "open" || r.Card != 0 {
		t.Fatal("unpublished draw was settled", r, err)
	}
	winlist := fmt.Sprintf("/winlist %d", r.ID)
	f.command(19, 19, winlist)
	if replies := api.posts[19]; len(replies) != 1 || !strings.Contains(str(replies[0]["text"]), "待发布") || strings.Contains(str(replies[0]["text"]), "报名中") {
		t.Fatal("unpublished draw was advertised as accepting entries", replies)
	}
	now := time.Now().Unix()
	if settled, err := f.b.lotteries.Finish(group, r.ID, false, now); err != nil || settled.State != "open" {
		t.Fatal("manual check settled an unpublished draw", settled, err)
	}
	f.start()
	f.b.api = api
	api.failSend = 0
	f.tick()
	r, err = f.b.lotteries.Get(group, r.ID)
	if err != nil || r.State != "open" || r.Card <= 0 || r.Deadline < now+600 || r.Deadline > time.Now().Unix()+600 {
		t.Fatal("registration period was not restored on delivery", r, err)
	}
	if posts := api.posts[group]; len(posts) != 1 || !strings.Contains(str(posts[0]["text"]), "发布 10 分钟后") || !strings.Contains(str(posts[0]["text"]), "报名中") {
		t.Fatal("first delivery was not the registration card", posts)
	}
	f.command(19, 19, winlist)
	if replies := api.posts[19]; len(replies) != 2 || !strings.Contains(str(replies[1]["text"]), "报名中") {
		t.Fatal("winlist did not open with the first card", replies)
	}
	if joined, err := f.b.lotteries.Join(group, r.ID, 51, "甲", now+59); err != nil || joined != "joined" {
		t.Fatal(joined, err)
	}
	if err := f.b.lotteries.ReplaceCard(group, r.ID, r.Card, r.Card+1, now+300); err != nil {
		t.Fatal(err)
	}
	if replaced, err := f.b.lotteries.Get(group, r.ID); err != nil || replaced.Deadline != r.Deadline {
		t.Fatal("replacing a card extended the lottery", replaced, err)
	}
	other := f.targetDraw(705, lotteryOptions{PublishSet: true, PublishChat: group}, "")
	if cancelled, err := f.b.lotteries.Finish(group, other.ID, true, other.Deadline+1); err != nil || cancelled.State != "cancelled" {
		t.Fatal("could not cancel an unpublished draw", cancelled, err)
	}
}

type limitedCardAPI struct {
	Telegram
	chat     int64
	limited  bool
	attempts int
}

func (a *limitedCardAPI) Call(method string, p M) (any, error) {
	if method == "sendMessage" && num(p["chat_id"]) == a.chat {
		a.attempts++
		if a.limited {
			return nil, &APIError{Method: method, Code: 429, RetryAfter: 900}
		}
	}
	return a.Telegram.Call(method, p)
}

func TestFirstCardFloodWaitPersistsAndOtherDrawFinishes(t *testing.T) {
	f := newLotteryChatTest(t)
	owner := makeTargetOwnerMock(f)
	owner.owned[owner.group], owner.owned[owner.channel] = true, true
	other := f.targetDraw(900, lotteryOptions{PublishSet: true, PublishChat: f.b.group}, "")
	f.tick()
	if _, err := f.b.db.Exec("UPDATE lotteries SET deadline=1 WHERE id=?", other.ID); err != nil {
		t.Fatal(err)
	}
	r := f.targetDraw(910, lotteryOptions{PublishSet: true, PublishChat: owner.group, PublishChannel: owner.channel}, "")
	blocked := &limitedCardAPI{Telegram: owner, chat: owner.group, limited: true}
	f.b.api = blocked
	prompt := lotteryDraft{Chat: 1, Prompt: 911}
	if err := f.b.deliverConfirmedDraft(M{"id": "first"}, prompt, r); err != nil {
		t.Fatal(err)
	}
	var retryAt int64
	if err := f.b.db.QueryRow("SELECT retry_at FROM lottery_card_limits WHERE chat=?", owner.group).Scan(&retryAt); err != nil || retryAt < time.Now().Unix()+895 {
		t.Fatal("initial confirmation lost server wait", retryAt, err)
	}
	f.start()
	f.b.api = blocked
	if err := f.b.deliverConfirmedDraft(M{"id": "again"}, prompt, r); err != nil {
		t.Fatal(err)
	}
	f.tick()
	if blocked.attempts != 1 || len(owner.posts[owner.channel]) != 0 {
		t.Fatal("retried a blocked first card or posted a copy prematurely", blocked.attempts, owner.posts)
	}
	var receipt int
	if err := f.b.db.QueryRow("SELECT message FROM lottery_announcements WHERE lottery=? AND chat=?", other.ID, f.b.group).Scan(&receipt); err != nil || receipt <= 0 {
		t.Fatal("unrelated draw did not announce while first room was limited", receipt, err)
	}
	if _, err := f.b.db.Exec("UPDATE lottery_card_limits SET retry_at=0"); err != nil {
		t.Fatal(err)
	}
	blocked.limited = false
	f.tick()
	if blocked.attempts != 2 || len(owner.posts[owner.group]) != 1 || len(owner.posts[owner.channel]) != 1 {
		t.Fatal("deferred card and its approved copy did not recover", blocked.attempts, owner.posts)
	}
}

func TestPartnerCardFloodWaitAlsoAppliesToOtherDrawsInRoom(t *testing.T) {
	f := newLotteryChatTest(t)
	owner := makeTargetOwnerMock(f)
	owner.owned[owner.channel] = true
	r := f.targetDraw(900, lotteryOptions{PublishSet: true, PublishChat: f.b.group, PublishChannel: owner.channel}, "")
	api := &limitedCardAPI{Telegram: owner, chat: owner.channel, limited: true}
	f.b.api = api
	f.tick()
	if api.attempts != 1 || len(owner.posts[f.b.group]) != 1 {
		t.Fatal("missing initial publication attempts", api.attempts)
	}
	f.start()
	f.b.api = api
	other := f.targetDraw(910, lotteryOptions{PublishSet: true, PublishChannel: owner.channel}, "")
	if err := f.b.publishLottery(other); err != nil {
		t.Fatal(err)
	}
	f.tick()
	if api.attempts != 1 {
		t.Fatal("a new draw bypassed the partner room's flood wait")
	}
	var until int64
	if err := f.b.db.QueryRow("SELECT retry_at FROM lottery_partners WHERE lottery=? AND chat=?", r.ID, owner.channel).Scan(&until); err != nil || until < time.Now().Unix()+895 {
		t.Fatal(until, err)
	}
}
