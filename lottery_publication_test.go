package main

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

type targetOwnerMock struct {
	*partnerMock
	owned     map[int64]bool
	fixedCard bool
}

func (a *targetOwnerMock) Call(method string, p M) (any, error) {
	chat := num(p["chat_id"])
	if method == "getChatMember" && num(p["user_id"]) == 1 && a.owned[chat] {
		return M{"status": "creator"}, nil
	}
	result, err := a.partnerMock.Call(method, p)
	if err == nil && method == "sendMessage" && chat < 0 && a.fixedCard {
		return M{"message_id": int64(127)}, nil
	}
	return result, err
}

func makeTargetOwnerMock(f *lotteryChatTest) *targetOwnerMock {
	a := &targetOwnerMock{partnerMock: &partnerMock{Telegram: f.api, group: -1007010, channel: -1008010, posts: map[int64][]M{}, edits: map[int64][]M{}}, owned: map[int64]bool{}}
	f.b.api = a
	return a
}

func (f *lotteryChatTest) targetDraw(source int64, o lotteryOptions, keyword string) lotteryRecord {
	f.t.Helper()
	d, err := f.b.lotteries.StartDraft(1, 1, source)
	if err != nil {
		f.t.Fatal(err)
	}
	p := d
	p.Step, p.Prompt, p.Condition, p.Mode, p.Slots, p.Prize = "preview", source+1, "10m", "timed", 1, "礼盒"
	p.Options, p.Keyword = o, keyword
	if err = f.b.lotteries.SaveDraft(d, p); err != nil {
		f.t.Fatal(err)
	}
	grants, err := f.b.publicationApprovals(o, p.Owner)
	if err != nil {
		f.t.Fatal(err)
	}
	r, err := f.b.lotteries.ConfirmDraft(f.b.group, p, time.Now(), grants)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func TestPublishOnlyToSelectedChannel(t *testing.T) {
	f := newLotteryChatTest(t)
	a := makeTargetOwnerMock(f)
	a.owned[a.channel] = true
	a.fixedCard = true
	home, err := f.b.lotteries.Create(f.b.group, 1, 801, "主群", 1, time.Now().Add(time.Hour).Unix(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.b.lotteries.SetCard(home.Chat, home.ID, 127); err != nil {
		t.Fatal(err)
	}
	r := f.targetDraw(900, lotteryOptions{PublishSet: true, PublishChannel: a.channel}, "")
	if r.Awaiting {
		t.Fatal("creator already administers the selected channel")
	}
	f.tick()
	f.tick()
	if len(a.posts[a.channel]) != 1 || len(a.posts[f.b.group]) != 0 {
		t.Fatal("unexpected physical publication", a.posts)
	}
	r, err = f.b.lotteries.Get(f.b.group, r.ID)
	if err != nil || r.Card != 127 {
		t.Fatal(r, err)
	}
	var bound int64
	if err = f.b.db.QueryRow("SELECT card FROM lottery_partners WHERE lottery=? AND chat=?", r.ID, a.channel).Scan(&bound); err != nil || bound != 127 {
		t.Fatal(bound, err)
	}
	if got, err := f.b.lotteries.ByCard(f.b.group, 127); err != nil || got.ID != home.ID {
		t.Fatal("home card lookup crossed targets", got, err)
	}
	key := testDrawCard{strconv.FormatInt(r.ID, 10), r.Card}
	f.click(key, 32, f.b.group, r.Card)
	f.click(key, 33, a.channel, r.Card)
	r, err = f.b.lotteries.Get(f.b.group, r.ID)
	if err != nil || r.Count != 1 {
		t.Fatal("foreign copy or valid channel click mishandled", r, err)
	}
	if _, err = f.b.db.Exec("UPDATE lotteries SET deadline=1 WHERE id=?", r.ID); err != nil {
		t.Fatal(err)
	}
	f.tick()
	f.tick()
	found := false
	for _, m := range a.edits[a.channel] {
		if strings.Contains(str(m["text"]), "member33") {
			found = true
		}
	}
	if !found || len(a.posts[f.b.group]) != 0 || len(a.posts[a.channel]) != 2 || !strings.Contains(str(a.posts[a.channel][1]["text"]), "member33") {
		t.Fatal("settled card went to wrong place")
	}
}

func TestSelectedGroupAndUnownedChannelShareConsent(t *testing.T) {
	f := newLotteryChatTest(t)
	a := makeTargetOwnerMock(f)
	a.owned[a.group] = true
	r := f.targetDraw(901, lotteryOptions{PublishSet: true, PublishChat: a.group, PublishChannel: a.channel}, "开门")
	f.tick()
	if !r.Awaiting || len(a.posts[f.b.group])+len(a.posts[a.group])+len(a.posts[a.channel]) != 0 {
		t.Fatal("published before target approved")
	}
	channelToken := f.partnerToken(r.ID, a.channel)
	target, err := f.b.signingRequest(channelToken)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.b.lotteries.signPartner(f.b.group, target, channelToken, 52, "yes", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	f.tick()
	f.tick()
	if len(a.posts[a.group]) != 1 || len(a.posts[a.channel]) != 1 || len(a.posts[f.b.group]) != 0 {
		t.Fatal("wrong targets", a.posts)
	}
	if _, err = f.b.signingRequest(channelToken); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("consent was reusable", err)
	}
	f.command(70, f.b.group, "开门")
	f.command(75, a.group, "开门")
	got, err := f.b.lotteries.Get(f.b.group, r.ID)
	if err != nil || got.Count != 1 {
		t.Fatal("keyword entry escaped the selected group", got, err)
	}
}

func TestPublicationRequiresAuthorizingAdminsRights(t *testing.T) {
	f := newLotteryChatTest(t)
	a := &pinTelegram{Telegram: f.api, kind: "group", member: M{"status": "administrator", "can_pin_messages": true}}
	f.b.api = a
	o := lotteryOptions{PublishSet: true, PublishChat: f.b.group, Pin: true}
	role := &publicationMemberOverride{Telegram: a, user: 1, member: M{"status": "administrator"}}
	f.b.api = role
	if _, err := f.b.publicationApprovals(o, 1); err == nil {
		t.Fatal("unprivileged home admin authorized a pin")
	}
	role.member["can_pin_messages"] = true
	if _, err := f.b.publicationApprovals(o, 1); err != nil {
		t.Fatal(err)
	}

	const channel = -1000000032100
	a.kind, a.member = "channel", M{"status": "creator"}
	o = lotteryOptions{PublishSet: true, PublishChannel: channel, Pin: true}
	role.member = M{"status": "administrator", "can_post_messages": true}
	approvals, err := f.b.publicationApprovals(o, 1)
	if err != nil || approvals[channel] {
		t.Fatal("channel admin without edit permission auto-approved a pin", approvals, err)
	}
	role.member["can_edit_messages"] = true
	if approvals, err = f.b.publicationApprovals(o, 1); err != nil || !approvals[channel] {
		t.Fatal(approvals, err)
	}
}

type publicationMemberOverride struct {
	Telegram
	user   int64
	member M
}

func (a *publicationMemberOverride) Call(method string, p M) (any, error) {
	if method == "getChatMember" && num(p["user_id"]) == a.user {
		return a.member, nil
	}
	return a.Telegram.Call(method, p)
}

func TestHomeCardLookupIgnoresDrawFromFormerManagedGroup(t *testing.T) {
	f := newLotteryChatTest(t)
	a := makeTargetOwnerMock(f)
	a.owned[a.group] = true
	r := f.targetDraw(900, lotteryOptions{PublishSet: true, PublishChat: a.group}, "")
	f.tick()
	r, err := f.b.lotteries.Get(f.b.group, r.ID)
	if err != nil || r.Card <= 0 {
		t.Fatal(r, err)
	}
	if _, err = f.b.lotteries.ByCard(a.group, r.Card); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("home reply resolved a draw owned by another group", err)
	}
}

func TestCancelledDrawSkipsUndeliveredPartner(t *testing.T) {
	f := newLotteryChatTest(t)
	a := makeTargetOwnerMock(f)
	a.owned[a.channel] = true
	r := f.targetDraw(900, lotteryOptions{PublishSet: true, PublishChat: f.b.group, PublishChannel: a.channel}, "")
	a.failSend = a.channel
	if err := f.b.lotteryTick(); err == nil {
		t.Fatal("expected channel publication to fail")
	}
	f.command(1, 1, "/cancel "+strconv.FormatInt(r.ID, 10))
	a.failSend = 0
	if _, err := f.b.db.Exec("UPDATE lottery_partners SET retry_at=0"); err != nil {
		t.Fatal(err)
	}
	f.tick()
	var card int64
	var done, problem bool
	if err := f.b.db.QueryRow("SELECT card,done,problem FROM lottery_partners WHERE lottery=? AND chat=?", r.ID, a.channel).Scan(&card, &done, &problem); err != nil || card != 0 || !done || problem || len(a.posts[a.channel]) != 0 {
		t.Fatal("cancelled draw sent a first post to an unreached channel or left work queued", card, done, problem, err)
	}
}
