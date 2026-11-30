package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type announcementTelegram struct {
	Telegram
	posts []M
	send  func(M) (any, error)
}

func (a *announcementTelegram) Call(method string, p M) (any, error) {
	if method != "sendMessage" {
		return a.Telegram.Call(method, p)
	}
	a.posts = append(a.posts, p)
	if a.send != nil {
		return a.send(p)
	}
	return M{"message_id": len(a.posts) + 100, "chat": M{"id": p["chat_id"]}}, nil
}

func TestLotteryAnnouncementsReachPublishedRooms(t *testing.T) {
	f := newLotteryChatTest(t)
	owner := makeTargetOwnerMock(f)
	owner.group, owner.channel = -1000000001234, -1000000001235
	owner.owned[owner.group], owner.owned[owner.channel] = true, true
	r := f.targetDraw(123, lotteryOptions{PublishSet: true, PublishChat: owner.group, PublishChannel: owner.channel}, "")
	f.tick()
	r, err := f.b.lotteries.Get(f.b.group, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status, err := f.b.lotteries.Join(r.Chat, r.ID, 99, "A < B", time.Now().Unix()); err != nil || status != "joined" {
		t.Fatal(status, err)
	}
	if _, err := f.b.db.Exec("UPDATE lotteries SET deadline=1 WHERE id=?", r.ID); err != nil {
		t.Fatal(err)
	}
	r.Deadline = 1
	r, err = f.b.finishLottery(r, false, time.Now().Unix())
	if err != nil || r.State != "drawn" || len(r.Winners) != 1 {
		t.Fatal(r, err)
	}
	api := &announcementTelegram{Telegram: f.api}
	f.b.api = api
	if err := f.b.syncLotteryAnnouncements(); err != nil {
		t.Fatal(err)
	}
	f.start()
	f.b.api = api
	if err := f.b.syncLotteryAnnouncements(); err != nil {
		t.Fatal(err)
	}
	want := map[int64]bool{owner.group: true, owner.channel: true}
	for _, p := range api.posts {
		chat := num(p["chat_id"])
		text := str(p["text"])
		if !want[chat] || flag(p["disable_notification"]) || p["parse_mode"] != "HTML" ||
			!strings.Contains(text, "开奖") || !strings.Contains(text, "礼盒") ||
			!strings.Contains(text, `href="tg://user?id=99">A &lt; B</a>`) {
			t.Fatalf("unexpected announcement in %d: %v", chat, p)
		}
		var card int64
		if err := f.b.db.QueryRow("SELECT card FROM lottery_partners WHERE lottery=? AND chat=?", r.ID, chat).Scan(&card); err != nil ||
			!strings.Contains(text, fmt.Sprintf("https://t.me/c/%d/%d", -1000000000000-chat, card)) {
			t.Fatalf("incorrect card link for %d: %s (%v)", chat, text, err)
		}
		delete(want, chat)
	}
	if len(want) > 0 {
		t.Fatal("missing announcements", want)
	}
}

func TestLotteryAnnouncementMultiPrizeAndReceipt(t *testing.T) {
	r := lotteryRecord{ID: 71, State: "drawn", Count: 2, Slots: 3,
		Options: lotteryOptions{Prizes: []lotteryPrize{{"书 <A>", 2}, {"书 B", 1}}},
		Winners: []lotteryWinner{{UID: 77, Name: "", Prize: "书 <A>"}, {UID: 78, Name: "<友>", Prize: "书 B"}},
	}
	body := lotteryAnnouncementText(r)
	for _, want := range []string{"#71", `tg://user?id=77">77</a>　书 &lt;A&gt;`, `&lt;友&gt;</a>　书 B`, "剩余 1 份"} {
		if !strings.Contains(body, want) {
			t.Fatal(want, body)
		}
	}
	r.Winners = nil
	if !strings.Contains(lotteryAnnouncementText(r), "无人符合中奖条件") {
		t.Fatal("missing no-winner result")
	}
	for _, result := range []any{true, M{"message_id": 0}, M{"message_id": 811, "chat": M{"id": -48}}} {
		tg := &announcementTelegram{send: func(p M) (any, error) { return result, nil }}
		id, err := (&Bot{api: tg}).sendLotteryAnnouncement(lotteryAnnouncement{Chat: -49, Card: 110}, r)
		if err == nil || id != 0 || num(obj(tg.posts[0]["reply_parameters"])["message_id"]) != 110 {
			t.Fatal("malformed receipt was accepted or reply targeted the wrong card", result, id, err)
		}
	}
}

func TestLotteryTickDeliversOtherResultsAfterUnreadableDraw(t *testing.T) {
	for _, state := range []string{"open", "drawn"} {
		t.Run(state, func(t *testing.T) {
			f := newLotteryChatTest(t)
			b := f.b
			for i := int64(1); i <= 2; i++ {
				r, err := b.lotteries.Create(b.group, 1, i, "礼盒", 1, 1, 0)
				if err != nil {
					t.Fatal(err)
				}
				if err := b.lotteries.SetCard(b.group, r.ID, 100+i); err != nil {
					t.Fatal(err)
				}
				if state == "drawn" {
					if _, err := b.lotteries.Finish(b.group, r.ID, false, time.Now().Unix()); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := b.db.Exec("UPDATE lotteries SET winners='invalid',shown_count=-1 WHERE id=1"); err != nil {
				t.Fatal(err)
			}
			api := &announcementTelegram{Telegram: f.api}
			b.api = api
			if err := b.lotteryTick(); err == nil {
				t.Fatal("unreadable draw was not reported")
			}
			if len(api.posts) != 1 || !strings.Contains(str(api.posts[0]["text"]), "#2 已开奖") {
				t.Fatalf("unrelated result announcement not delivered: %v", api.posts)
			}
			var savedState, winners string
			if err := b.db.QueryRow("SELECT state,winners FROM lotteries WHERE id=1").Scan(&savedState, &winners); err != nil || savedState != state || winners != "invalid" {
				t.Fatal("unreadable lottery was modified", savedState, winners, err)
			}
			if state == "drawn" {
				var pending bool
				if err := b.db.QueryRow("SELECT message=0 AND retry_at>unixepoch() FROM lottery_announcements WHERE lottery=1").Scan(&pending); err != nil || !pending {
					t.Fatal("lost pending result", pending, err)
				}
			}
		})
	}
}

func TestLotteryAnnouncementDeliveryRecovery(t *testing.T) {
	f := newLotteryChatTest(t)
	owner := makeTargetOwnerMock(f)
	owner.owned[owner.channel] = true
	r := f.targetDraw(634, lotteryOptions{PublishSet: true, PublishChat: f.b.group, PublishChannel: owner.channel}, "")
	f.tick()
	if _, err := f.b.db.Exec("UPDATE lotteries SET deadline=1 WHERE id=?", r.ID); err != nil {
		t.Fatal(err)
	}
	r.Deadline = 1
	if _, err := f.b.finishLottery(r, false, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	api := &announcementTelegram{Telegram: f.api, send: func(p M) (any, error) {
		return nil, &APIError{Code: 429, RetryAfter: 600}
	}}
	f.b.api = api
	run := func() {
		t.Helper()
		if err := f.b.syncLotteryAnnouncements(); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if len(api.posts) != 1 {
		t.Fatal("rate limit was not honored across recipients", len(api.posts))
	}
	f.start()
	f.b.api = api
	run()
	if len(api.posts) != 1 {
		t.Fatal("restart bypassed flood wait")
	}
	var until int64
	if err := f.b.db.QueryRow("SELECT max(flood_until) FROM lottery_announcements").Scan(&until); err != nil || until < time.Now().Unix()+595 {
		t.Fatal("lost retry_after", until, err)
	}
	var roomUntil int64
	if err := f.b.db.QueryRow("SELECT retry_at FROM lottery_card_limits WHERE chat=?", num(api.posts[0]["chat_id"])).Scan(&roomUntil); err != nil || roomUntil != until {
		t.Fatal("the result's flood wait did not reach other deliveries to its room", roomUntil, err)
	}
	if _, err := f.b.db.Exec("UPDATE lottery_announcements SET flood_until=0,retry_at=0; UPDATE lottery_card_limits SET retry_at=0"); err != nil {
		t.Fatal(err)
	}
	api.send = func(p M) (any, error) {
		if num(p["chat_id"]) == f.b.group {
			return nil, errors.New("network unavailable")
		}
		return M{"message_id": 197, "chat": M{"id": p["chat_id"]}}, nil
	}
	run()
	run()
	if len(api.posts) != 3 {
		t.Fatal("temporary failure blocked the other room or retried immediately", api.posts)
	}
	if _, err := f.b.db.Exec("UPDATE lottery_announcements SET retry_at=0 WHERE message=0"); err != nil {
		t.Fatal(err)
	}
	api.send = nil
	run()
	run()
	if len(api.posts) != 4 || num(api.posts[3]["chat_id"]) != f.b.group {
		t.Fatal("did not retry only the failed announcement", api.posts)
	}
}

func TestScheduledResultAnnouncementSurvivesRestart(t *testing.T) {
	f := newLotteryChatTest(t)
	card := f.create(f.b.group, "2人")
	f.click(card, 41, f.b.group, card.msg)
	f.click(card, 42, f.b.group, card.msg)
	draw, err := f.b.lotteries.ByCard(f.b.group, card.msg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.b.finishLottery(draw, false, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sendMessage" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		posts++
		fmt.Fprintf(w, `{"ok":true,"result":{"chat":{"id":%d},"message_id":0}}`, draw.Chat)
	}))
	defer server.Close()
	api := &TelegramAPI{base: server.URL + "/", client: server.Client()}
	for range 2 {
		f.start()
		f.b.api = api
		if err := f.b.syncLotteryAnnouncements(); err != nil {
			t.Fatal(err)
		}
		// Advance all retry deadlines to exercise the next delivery attempt.
		if _, err := f.b.db.Exec("UPDATE lottery_announcements SET retry_at=0"); err != nil {
			t.Fatal(err)
		}
	}
	if posts != 1 {
		t.Fatalf("Telegram accepted the same result %d times", posts)
	}
}
