package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLotteryBoostMessageResolution(t *testing.T) {
	f := newLotteryChatTest(t)
	b := f.b
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := b.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	a := activityTestDraw(t, b, lotteryOptions{PointCost: 2}, 20)
	for _, uid := range []int64{12, 13, 97, 98} {
		exec("INSERT INTO lottery_accounts VALUES(?,?,1,1,'a',20,20)", b.group, uid)
		if status, err := b.lotteries.Join(b.group, a.ID, uid, "member", time.Now().Unix()); err != nil || status != "joined" {
			t.Fatal(status, err)
		}
	}
	exec("INSERT INTO verification(uid,chat,kind,nonce,expires) VALUES(97,97,'member','n',?)", time.Now().Unix()+500)
	send := func(chat, uid, id, reply int64, extra M) {
		t.Helper()
		m := M{"from": M{"id": uid}, "chat": M{"type": "supergroup", "id": chat}, "text": "喜+1", "message_id": id}
		if reply != 0 {
			m["reply_to_message"] = M{"message_id": reply}
		}
		for k, v := range extra {
			m[k] = v
		}
		f.route(M{"message": m})
	}
	balance := func(uid int64, want int) {
		t.Helper()
		var got int
		if err := b.db.QueryRow("SELECT balance FROM lottery_accounts WHERE chat=? AND uid=?", b.group, uid).Scan(&got); err != nil || got != want {
			t.Fatalf("user %d balance %d, want %d: %v", uid, got, want, err)
		}
	}
	send(b.group, 12, 95, 0, nil) // written before the card
	send(b.group, 12, 110, 0, M{"forward_origin": M{"type": "user"}})
	send(b.group, 12, 111, 0, M{"sender_chat": M{"id": b.group}})
	send(b.group, 97, 112, 0, nil)
	send(b.group, 98, 113, 0, nil)
	balance(12, 20)
	balance(97, 20)
	balance(98, 20)
	send(b.group, 12, 115, 0, nil)
	send(b.group, 12, 115, 0, nil)
	balance(12, 18)
	keyword := f.keywordCard("喜+1")
	send(b.group, 13, 116, a.Card, nil)
	balance(13, 18)
	send(b.group, 12, 117, 0, nil)
	entry, err := b.lotteries.ByCard(b.group, keyword.msg)
	if err != nil || entry.Count != 1 {
		t.Fatal("configured keyword did not take precedence", entry, err)
	}
	balance(12, 18)
	if _, err := b.lotteries.Finish(b.group, entry.ID, true, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}

	other, err := b.lotteries.Create(b.group, b.group, 501, "礼盒", 1, 0, 18)
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE lotteries SET options='{"PointCost":3}',card=101 WHERE id=?`, other.ID)
	if state, err := b.lotteries.Join(b.group, other.ID, 12, "member", time.Now().Unix()); err != nil || state != "joined" {
		t.Fatal(state, err)
	}
	send(b.group, 12, 118, 0, nil)
	posts := f.api.requests["sendMessage"]
	if !strings.Contains(str(posts[len(posts)-1]["text"]), "请回复") {
		t.Fatal("ambiguous draw did not ask for a specific card")
	}
	send(b.group, 12, 120, 99, nil) // unrelated message
	balance(12, 18)
	send(b.group, 12, 119, 101, nil)
	balance(12, 15)
	const partner int64 = -100787
	exec("INSERT INTO lottery_partners(lottery,chat,token,decision,card) VALUES(?,?,'signed','yes',56)", a.ID, partner)
	send(partner, 12, 55, 0, nil) // local publication uses ID 56
	send(-100711, 12, 119, 101, nil)
	balance(12, 15)
	send(partner, 12, 119, 56, nil) // same numeric incoming message as the main group; different receipt
	balance(12, 13)
	exec("UPDATE lotteries SET deadline=1,target=0 WHERE id=?", a.ID)
	send(partner, 12, 120, 56, nil)
	exec("UPDATE lotteries SET target=0,comment_target=2,comments=2 WHERE id=?", other.ID)
	send(b.group, 12, 121, 101, nil)
	balance(12, 13)
	var debits int
	if err := b.db.QueryRow("SELECT count(*) FROM lottery_point_spends").Scan(&debits); err != nil || debits != 4 {
		t.Fatal(debits, err)
	}
}

func TestPaidBoostReceiptSurvivesSettlementAndRestart(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancel), func(t *testing.T) {
			f := newLotteryChatTest(t)
			b := f.b
			r := activityTestDraw(t, b, lotteryOptions{PointCost: 2}, 10)
			now := time.Now().Unix()
			if _, err := b.db.Exec("INSERT INTO lottery_accounts VALUES(?,21,1,1,'a',10,10)", b.group); err != nil {
				t.Fatal(err)
			}
			if state, err := b.lotteries.Join(b.group, r.ID, 21, "甲", now); state != "joined" || err != nil {
				t.Fatal(state, err)
			}
			msg := M{"message_id": 110, "from": M{"id": 21}, "chat": M{"id": b.group, "type": "supergroup"}, "text": "喜+1", "is_topic_message": true, "message_thread_id": 30}
			update := M{"update_id": 9000, "message": msg}
			wait := &APIError{Code: 429, RetryAfter: 90}
			f.api.errors = map[string]error{"sendMessage": wait}
			if err := b.checkpoint(update, 0); !errors.Is(err, wait) {
				t.Fatal("expected failed receipt delivery", err)
			}
			delete(f.api.errors, "sendMessage")
			want, balance := "已扣除 2 积分", 8
			if cancel {
				want, balance = "2 积分已退回", 10
			} else {
				if _, err := b.db.Exec("UPDATE lotteries SET target=0,deadline=? WHERE id=?", now, r.ID); err != nil {
					t.Fatal(err)
				}
				markTestEntrantsWithPhotos(t, b.lotteries, r.ID)
			}
			if _, err := b.lotteries.Finish(b.group, r.ID, cancel, now); err != nil {
				t.Fatal(err)
			}
			f.start()
			newDraw := f.keywordCard("喜+1")
			if err := f.b.checkpoint(update, 0); err != nil {
				t.Fatal(err)
			}
			posts := f.api.requests["sendMessage"]
			last := posts[len(posts)-1]
			if !strings.Contains(str(last["text"]), fmt.Sprintf("#%d", r.ID)) || !strings.Contains(str(last["text"]), want) || num(last["message_thread_id"]) != 30 ||
				num(obj(last["reply_parameters"])["message_id"]) != 110 {
				t.Fatal("missing original purchase receipt", last)
			}
			var actual, spends int
			if err := f.b.db.QueryRow("SELECT balance,(SELECT count(*) FROM lottery_point_spends) FROM lottery_accounts WHERE chat=? AND uid=21", b.group).Scan(&actual, &spends); err != nil || actual != balance || spends != 1 {
				t.Fatal(actual, spends, err)
			}
			if after, err := f.b.lotteries.ByCard(b.group, newDraw.msg); err != nil || after.Count != 0 {
				t.Fatal("old purchase entered another draw", after, err)
			}
		})
	}
}
