package main

import (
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
	for _, uid := range []int64{12, 97, 98} {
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
	send(b.group, 12, 116, 0, nil)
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
	send(b.group, 12, 117, 0, nil)
	posts := f.api.requests["sendMessage"]
	if !strings.Contains(str(posts[len(posts)-1]["text"]), "请回复") {
		t.Fatal("ambiguous draw did not ask for a specific card")
	}
	send(b.group, 12, 118, 99, nil) // unrelated message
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
	if err := b.db.QueryRow("SELECT count(*) FROM lottery_point_spends").Scan(&debits); err != nil || debits != 3 {
		t.Fatal(debits, err)
	}
}
