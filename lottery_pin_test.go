package main

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type pinTelegram struct {
	Telegram
	kind                       string
	member                     M
	chatLookups, memberLookups int
	failChat                   int64
	fail                       error
	pinDelay                   time.Duration
	pins                       []M
	notices                    []M
}

func (a *pinTelegram) Call(method string, p M) (any, error) {
	switch method {
	case "getChat":
		a.chatLookups++
		return M{"id": num(p["chat_id"]), "type": a.kind}, nil
	case "getChatMember":
		a.memberLookups++
		return a.member, nil
	case "pinChatMessage":
		a.pins = append(a.pins, p)
		time.Sleep(a.pinDelay)
		if num(p["chat_id"]) == a.failChat && a.fail != nil {
			return nil, a.fail
		}
		return true, nil
	case "sendMessage":
		a.notices = append(a.notices, p)
	}
	return a.Telegram.Call(method, p)
}

func TestLotteryPinRights(t *testing.T) {
	f := newLotteryChatTest(t)
	a := &pinTelegram{Telegram: f.api}
	f.b.api = a
	for _, tc := range []struct {
		kind   string
		member M
		want   bool
	}{
		{"group", M{"status": "administrator", "can_pin_messages": true}, true},
		{"supergroup", M{"status": "administrator", "can_edit_messages": true}, false},
		{"channel", M{"status": "administrator", "can_post_messages": true, "can_pin_messages": true}, false},
		{"channel", M{"status": "administrator", "can_edit_messages": true}, true},
		{"channel", M{"status": "creator"}, true},
		{"channel", M{"status": "member", "can_edit_messages": true}, false},
	} {
		a.kind, a.member = tc.kind, tc.member
		if err := f.b.validateLotteryPin(-10030); (err == nil) != tc.want {
			t.Fatalf("%s %v: %v", tc.kind, tc.member, err)
		}
	}
}

func TestPublicationChecksPinWithPostingRights(t *testing.T) {
	f := newLotteryChatTest(t)
	const channel = -10030
	for _, tc := range []struct{ post, edit, approved bool }{
		{true, true, true}, {true, false, false}, {false, true, false},
	} {
		a := &pinTelegram{Telegram: f.api, kind: "channel", member: M{
			"status": "administrator", "can_post_messages": tc.post, "can_edit_messages": tc.edit,
		}}
		f.b.api = a
		approvals, err := f.b.publicationApprovals(lotteryOptions{PublishSet: true, PublishChannel: channel, Pin: true}, 1)
		if (err == nil) != tc.approved || approvals[channel] != tc.approved {
			t.Fatalf("post %v edit %v: %v, %v", tc.post, tc.edit, approvals, err)
		}
		wantMembers := 1
		if tc.approved {
			wantMembers++ // The signing administrator is checked separately.
		}
		if a.chatLookups != 1 || a.memberLookups != wantMembers {
			t.Fatalf("post %v edit %v: getChat %d, getChatMember %d", tc.post, tc.edit, a.chatLookups, a.memberLookups)
		}
	}
}

func TestLotteryPinDelivery(t *testing.T) {
	f := newLotteryChatTest(t)
	const channel int64 = -100300
	const group int64 = -100400
	a := &pinTelegram{Telegram: f.api, failChat: group, fail: &APIError{Code: 403}}
	f.b.api = a
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.b.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	create := func(source int64, opts string) lotteryRecord {
		t.Helper()
		r, err := f.b.lotteries.Create(f.b.group, 1, source, "月卡", 1, 0, 2)
		if err != nil {
			t.Fatal(err)
		}
		exec("UPDATE lotteries SET options=? WHERE id=?", opts, r.ID)
		return r
	}
	r := create(11, fmt.Sprintf(`{"Pin":true,"PublishSet":true,"PublishChat":%d,"PublishChannel":%d}`, group, channel))
	exec("INSERT INTO lottery_partners(lottery,chat,token,decision) VALUES(?,?,'pin-gr','yes')", r.ID, group)
	exec("INSERT INTO lottery_partners(lottery,chat,token,decision) VALUES(?,?,'pin-ch','yes')", r.ID, channel)
	exec("UPDATE lotteries SET card=81 WHERE id=?", r.ID)
	exec("UPDATE lottery_partners SET card=72 WHERE lottery=? AND chat=?", r.ID, channel)
	off := create(12, `{}`)
	exec("UPDATE lotteries SET card=73 WHERE id=?", off.ID)
	stopped := create(13, `{"Pin":true}`)
	exec("UPDATE lotteries SET card=74 WHERE id=?", stopped.ID)
	exec("UPDATE lotteries SET state='cancelled' WHERE id=?", stopped.ID)
	unapproved := create(14, `{"Pin":true}`)
	exec("UPDATE lotteries SET awaiting=1,card=75 WHERE id=?", unapproved.ID)
	tick := func() {
		t.Helper()
		if err := f.b.syncLotteryPins(); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	tick()
	if len(a.pins) != 2 || len(a.notices) != 1 {
		t.Fatalf("pins %v notices %v", a.pins, a.notices)
	}
	if num(a.notices[0]["chat_id"]) != 1 || num(obj(a.notices[0]["reply_parameters"])["message_id"]) != 11 || !strings.Contains(str(a.notices[0]["text"]), "置顶尚未成功") {
		t.Fatal(a.notices)
	}
	seen := map[int64]int64{}
	for _, p := range a.pins {
		seen[num(p["chat_id"])] = num(p["message_id"])
		if !flag(p["disable_notification"]) {
			t.Fatal(p)
		}
	}
	if seen[channel] != 72 || seen[group] != 81 {
		t.Fatal(seen)
	}
	// A restart must retain already confirmed pins. Only the failed group is retried.
	f.start()
	f.b.api = a
	a.fail = nil
	exec("UPDATE lottery_pins SET retry_at=0 WHERE lottery=? AND chat=?", r.ID, group)
	tick()
	tick()
	if len(a.pins) != 3 || num(a.pins[2]["chat_id"]) != group || len(a.notices) != 2 || !strings.Contains(str(a.notices[1]["text"]), "成功置顶") {
		t.Fatalf("pins %v notices %v", a.pins, a.notices)
	}
	exec("UPDATE lottery_partners SET card=83 WHERE lottery=? AND chat=?", r.ID, channel)
	tick()
	if len(a.pins) != 4 || num(a.pins[3]["message_id"]) != 83 || num(a.pins[3]["chat_id"]) != channel {
		t.Fatal(a.pins)
	}
	// A channel-only publication pins the channel, not the home group.
	channelOnly := create(15, fmt.Sprintf(`{"Pin":true,"PublishSet":true,"PublishChannel":%d}`, channel))
	exec("UPDATE lotteries SET card=84 WHERE id=?", channelOnly.ID)
	tick()
	if len(a.pins) != 5 || num(a.pins[4]["chat_id"]) != channel {
		t.Fatal(a.pins)
	}
	home := create(16, `{"Pin":true}`)
	exec("UPDATE lotteries SET card=85 WHERE id=?", home.ID)
	sameRoom := create(17, `{"Pin":true}`)
	exec("UPDATE lotteries SET card=86 WHERE id=?", sameRoom.ID)
	a.failChat = f.b.group
	a.fail = &APIError{Code: 429, RetryAfter: 900}
	tick()
	var seconds int64
	if err := f.b.db.QueryRow("SELECT retry_at-unixepoch() FROM lottery_pins WHERE lottery=?", home.ID).Scan(&seconds); err != nil || seconds < 890 || len(a.pins) != 6 || num(a.pins[5]["chat_id"]) != f.b.group {
		t.Fatal(seconds, err, a.pins)
	}
	f.start()
	f.b.api = a
	tick()
	if len(a.pins) != 6 {
		t.Fatal("attempted another pin in the same room during the flood wait", a.pins)
	}
	exec("UPDATE lottery_card_limits SET retry_at=0")
	exec("UPDATE lottery_pins SET retry_at=0")
	a.fail = nil
	tick()
	if len(a.pins) != 8 {
		t.Fatal("pending pins did not resume", a.pins)
	}
}

func TestLotteryPinRecreatesDeletedCard(t *testing.T) {
	f := newLotteryChatTest(t)
	a := &pinTelegram{Telegram: f.api, failChat: f.b.group, fail: &APIError{Code: 400, Description: "Bad Request: message to pin not found"}}
	f.b.api = a
	r, err := f.b.lotteries.Create(f.b.group, 1, 11, "月卡", 1, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.b.db.Exec("UPDATE lotteries SET options=? WHERE id=?", `{"Pin":true}`, r.ID); err != nil {
		t.Fatal(err)
	}
	f.tick()
	if len(a.pins) != 1 || len(a.notices) != 2 {
		t.Fatal(a.pins, a.notices)
	}
	first := num(a.pins[0]["message_id"])
	a.fail = nil
	f.api.errors = map[string]error{"editMessageText": &APIError{Code: 400, Description: "Bad Request: message to edit not found"}}
	f.tick()
	f.tick()
	r, err = f.b.lotteries.Get(f.b.group, r.ID)
	if err != nil || len(a.pins) != 2 || num(a.pins[1]["message_id"]) != r.Card || r.Card == first {
		t.Fatal(r, err, a.pins)
	}
}

func TestLotteryPinBatchRespectsRegistrationDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLotteryChatTest(t)
		a := &pinTelegram{Telegram: f.api, pinDelay: 2 * time.Second, failChat: f.b.group, fail: &APIError{Code: 403}}
		f.b.api = a
		for source := int64(1); source <= 2; source++ {
			r, err := f.b.lotteries.Create(f.b.group, 1, source, "月卡", 1, time.Now().Unix()+1, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.b.db.Exec(`UPDATE lotteries SET options='{"Pin":true}',card=? WHERE id=?`, source+10, r.ID); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.b.syncLotteryPins(); err != nil {
			t.Fatal(err)
		}
		if len(a.pins) != 1 || len(a.notices) != 0 {
			t.Fatalf("pin attempts=%d, notices=%d", len(a.pins), len(a.notices))
		}
	})
}
