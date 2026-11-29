package main

import (
	"strings"
	"testing"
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
