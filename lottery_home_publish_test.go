package main

import (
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
