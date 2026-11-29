package main

import (
	"fmt"
	"testing"
)

func TestLotteryChatAddresses(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  any
	}{
		{" -1009876543210 ", int64(-1009876543210)}, {"@Public_Name", "@Public_Name"},
		{"t.me/Public_Name", "@Public_Name"}, {"https://Newsroom.t.me", "@newsroom"}, {"https://Newsroom.t.me/558", "@newsroom"}, {"https://t.me/Public_Name/21?single", "@Public_Name"},
		{"https://telegram.me/Public_Name/4/21", "@Public_Name"}, {"https://t.me/s/Public_Name/21", "@Public_Name"},
		{"https://t.me/c/123/5", int64(-1000000000123)}, {"https://t.me/c/3014905211/1/83", int64(-1003014905211)},
		{"https://t.me/+inviteAb_-9", lotteryInvite("inviteAb_-9")}, {"t.me/joinchat/inviteAb_-9", lotteryInvite("inviteAb_-9")},
	} {
		got, err := lotteryChatAddress(tc.input)
		if err != nil || got != tc.want {
			t.Errorf("%q => %v, %v; want %v", tc.input, got, err, tc.want)
		}
	}
	for _, in := range []string{"", "1", "0", "https://evil.test/MyGroup", "https://t.me.evil.test/MyGroup", "https://t.me@evil.test/MyGroup", "https://evil.test@t.me/MyGroup", "https://t.me:443/MyGroup", "t.me/c/12", "t.me/c/foo/1", "t.me/c/1/0", "http://t.me/c/997852516353/3", "t.me/One/Two", "https://t.me/addlist/bad", "t.me/+", "t.me/my%2Fother", "@A B", "t.me//test"} {
		if ref, err := lotteryChatAddress(in); err == nil {
			t.Errorf("accepted %q as %v", in, ref)
		}
	}
}

type lotteryTargetAPI struct {
	Telegram
	group, channel   int64
	blocked, removed bool
}

func (a *lotteryTargetAPI) Call(method string, p M) (any, error) {
	switch method {
	case "getChat":
		switch p["chat_id"] {
		case a.group, "@Group":
			return M{"id": a.group, "type": "supergroup", "title": "团购群", "username": "Group", "invite_link": "https://t.me/+groupHash"}, nil
		case a.channel, "@Outlet":
			return M{"id": a.channel, "type": "channel", "title": "公告", "username": "Outlet", "invite_link": "https://t.me/+channelHash"}, nil
		case "@fake":
			return M{"id": a.group, "type": "supergroup", "is_direct_messages": true}, nil
		}
		return nil, fmt.Errorf("chat not found")
	case "getChatMember":
		if a.removed {
			return M{"status": "left"}, nil
		}
		return M{"status": "administrator", "can_post_messages": !a.blocked}, nil
	}
	return a.Telegram.Call(method, p)
}

func TestResolveLotteryPublishTargets(t *testing.T) {
	f := newLotteryChatTest(t)
	api := &lotteryTargetAPI{Telegram: f.api, group: f.b.group, channel: f.b.channel}
	f.b.api = api
	for _, tc := range []struct {
		value, kind, label string
		id                 int64
	}{
		{"https://t.me/Group/77", "group", "团购群（@Group）", api.group},
		{"t.me/+groupHash", "group", "团购群（@Group）", api.group},
		{"t.me/joinchat/channelHash", "channel", "公告（@Outlet）", api.channel},
		{"@Outlet", "channel", "公告（@Outlet）", api.channel},
	} {
		target, err := f.b.resolveLotteryTarget(tc.value, tc.kind)
		if err != nil || target.ID != tc.id || target.Label != tc.label {
			t.Fatalf("%s/%s: %+v %v", tc.value, tc.kind, target, err)
		}
	}
	for _, tc := range []struct{ value, kind string }{{"@Outlet", "group"}, {"@Group", "channel"}, {"t.me/+unrelated", "group"}, {"@fake", "group"}, {"t.me/+channelHash", "group"}} {
		if target, err := f.b.resolveLotteryTarget(tc.value, tc.kind); err == nil {
			t.Fatalf("wrong identity %s accepted as %+v", tc.value, target)
		}
	}
	api.blocked = true
	if _, err := f.b.resolveLotteryTarget("@Outlet", "channel"); err == nil {
		t.Fatal("accepted read-only channel")
	}
	api.removed = true
	if _, err := f.b.resolveLotteryTarget("@Group", "group"); err == nil {
		t.Fatal("accepted group bot does not administer")
	}
}

func TestLotteryForwardedTarget(t *testing.T) {
	for _, tc := range []struct {
		msg        M
		kind, want string
	}{
		{M{"forward_origin": M{"type": "channel", "chat": M{"id": int64(-10031), "type": "channel"}}}, "channel", "-10031"},
		{M{"forward_origin": M{"type": "chat", "sender_chat": M{"id": int64(-33), "type": "group"}}}, "group", "-33"},
		{M{"forward_origin": M{"type": "channel", "chat": M{"id": int64(-10031), "type": "channel"}}}, "group", ""},
		{M{"forward_origin": M{"type": "user", "sender_user": M{"id": 123}}}, "group", ""},
	} {
		id, ok := lotteryForwardedTarget(tc.msg, tc.kind)
		if id != tc.want || ok != (tc.want != "") {
			t.Fatalf("%v => %q,%t", tc.msg, id, ok)
		}
	}
}
