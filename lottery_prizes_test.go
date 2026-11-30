package main

import (
	"encoding/json"
	"fmt"
	"html"
	"math"
	"math/big"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestLotteryPrizeList(t *testing.T) {
	prizes, err := parseLotteryPrizes("\r\n <月卡> & 礼券 × 2\r\n年卡*1\n")
	if err != nil || !reflect.DeepEqual(prizes, []lotteryPrize{{"<月卡> & 礼券", 2}, {"年卡", 1}}) {
		t.Fatal(prizes, err)
	}
	if lotteryPrizeSlots(prizes) != 3 || lotteryPrizeList(prizes) != "&lt;月卡&gt; &amp; 礼券 × 2\n年卡 × 1" {
		t.Fatal("prize quantities or escaped preview text changed")
	}
	for _, input := range []string{"", "月卡\n年卡", " × 10", "月卡 × 0", "月卡 × 1.5",
		"月卡 × 20\n年卡 × 1", "月卡 × 1\n月卡 × 2", strings.Repeat("奖", 41) + " × 1"} {
		if _, err := parseLotteryPrizes(input); err == nil {
			t.Errorf("accepted invalid prize list %q", input)
		}
	}
}

func TestWeightedLotteryRanges(t *testing.T) {
	counts := map[int64]int{}
	for i := range int64(15) {
		groups := []lotteryWeightGroup{{0, []int64{1}}, {1, []int64{2}}, {2, []int64{3}}, {3, []int64{4}}}
		ticket, _, err := takeWeightedTicket(groups, big.NewInt(i))
		if err != nil {
			t.Fatal(err)
		}
		counts[ticket]++
	}
	if !reflect.DeepEqual(counts, map[int64]int{1: 1, 2: 2, 3: 4, 4: 8}) {
		t.Fatal("doublings did not match the advertised relative shares", counts)
	}
	groups := []lotteryWeightGroup{{70, []int64{10, 11}}, {0, []int64{12}}}
	// At the first offset after 2^70 this must pick the second ticket in the group.
	if got, _, err := takeWeightedTicket(groups, new(big.Int).Lsh(big.NewInt(1), 70)); err != nil || got != 11 {
		t.Fatal("large equal-weight group boundary", got, err)
	}
	if got, _, err := takeWeightedTicket(groups, new(big.Int).Lsh(big.NewInt(1), 70)); err != nil || got != 12 {
		t.Fatal("one unboosted share was lost after the heavily weighted ticket", got, err)
	}
	if got, _, err := takeWeightedTicket(groups, big.NewInt(0)); err != nil || got != 10 {
		t.Fatal("selection returned the same ticket twice", got, err)
	}
}

func TestLotteryPrizeSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "draw.db")
	s := testLotteryStore(t, path)
	const chat = -10
	draw, err := s.Create(chat, chat, 1, "群抽奖", 4, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	opts := lotteryOptions{Prizes: []lotteryPrize{{"月卡", 2}, {"年卡", 2}}, PointCost: 10}
	encoded, err := json.Marshal(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE lotteries SET options=? WHERE id=?", string(encoded), draw.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCard(chat, draw.ID, 12); err != nil {
		t.Fatal(err)
	}
	for id := int64(1); id <= 3; id++ {
		if joined, err := s.Join(chat, draw.ID, id, fmt.Sprintf("成员%d", id), 50); err != nil || joined != "joined" {
			t.Fatal(joined, err)
		}
	}
	if _, err := s.db.Exec("INSERT INTO lottery_accounts(chat,uid,last_id,last_at,last_text,earned,balance) VALUES(?,2,1,1,'',650,650)", chat); err != nil {
		t.Fatal(err)
	}
	draw.Options = opts
	for i := range 65 {
		if _, err := s.boost(draw, 2, fmt.Sprintf("boost-%d", i), 55); err != nil {
			t.Fatal(err)
		}
	}
	var boosts int
	if err := s.db.QueryRow("SELECT boosts FROM lottery_entry_weights WHERE lottery=? AND uid=2", draw.ID).Scan(&boosts); err != nil || boosts != 65 {
		t.Fatal("repeated purchases did not produce 2^65 shares", boosts, err)
	}
	if _, err := s.db.Exec("UPDATE lottery_entry_weights SET boosts=? WHERE lottery=?", int64(math.MaxInt64), draw.ID); err != nil {
		t.Fatal(err)
	}
	markTestEntrantsWithPhotos(t, s, draw.ID)
	if _, err := s.Finish(chat, draw.ID, false, 100); err == nil {
		t.Fatal("attempted to allocate a corrupt weight with no matching payments")
	}
	if _, err := s.db.Exec("DELETE FROM lottery_entry_weights WHERE lottery=? AND uid=2", draw.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Finish(chat, draw.ID, false, 100); err == nil {
		t.Fatal("settled a paid entry at base weight after losing its weight row")
	}
	saved, err := s.Get(chat, draw.ID)
	if err != nil || saved.State != "open" || len(saved.Winners) != 0 {
		t.Fatal(saved, err)
	}
	var announcements int
	if err := s.db.QueryRow("SELECT count(*) FROM lottery_announcements WHERE lottery=?", draw.ID).Scan(&announcements); err != nil || announcements != 0 {
		t.Fatal(announcements, err)
	}
	if _, err := s.db.Exec("INSERT INTO lottery_entry_weights(lottery,uid,boosts) VALUES(?,2,65)", draw.ID); err != nil {
		t.Fatal(err)
	}
	r, err := s.Finish(chat, draw.ID, false, 100)
	if err != nil || len(r.Winners) != 3 {
		t.Fatal(r, err)
	}
	seen := map[int64]bool{}
	for i, w := range r.Winners {
		if seen[w.UID] || w.UID < 1 || w.UID > 3 || w.Prize != opts.Prizes[i/2].Name {
			t.Fatal("invalid winner or prize", w)
		}
		seen[w.UID] = true
	}
	body := lotteryText(r)
	if !strings.Contains(body, "剩余 1 份未抽出") || strings.Count(body, "tg://user?id=") != 3 {
		t.Fatal(body)
	}
	replay, err := testLotteryStore(t, path).Finish(chat, draw.ID, false, 200)
	if err != nil || !reflect.DeepEqual(replay.Winners, r.Winners) || lotteryText(replay) != body {
		t.Fatal("award assignments changed after reopening the database", replay, err)
	}
}

func TestMultiPrizeCardFitsTelegram(t *testing.T) {
	r := lotteryRecord{Slots: 20, Count: 20, State: "drawn", Options: lotteryOptions{
		RequireChannel: true, MinInvites: 10, MinMessages: 1000, MinPoints: 1000, PointCost: 100, CommentTarget: 1000,
	}}
	for i := range 20 {
		name := fmt.Sprintf("%02d", i) + strings.Repeat("🌙", 37) + "<"
		r.Options.Prizes = append(r.Options.Prizes, lotteryPrize{name, 1})
		r.Winners = append(r.Winners, lotteryWinner{UID: int64(i + 1), Name: strings.Repeat("🍒", 20), Prize: name})
	}
	// Telegram applies its character limit after parsing HTML markup and entities.
	for _, state := range []string{"open", "drawn"} {
		r.State = state
		text := html.UnescapeString(regexp.MustCompile("<[^>]+>").ReplaceAllString(lotteryText(r), ""))
		if units := len(utf16.Encode([]rune(text))); units > 4096 {
			t.Fatalf("%s card has %d UTF-16 units", state, units)
		}
		for _, p := range r.Options.Prizes {
			if !strings.Contains(text, p.Name) {
				t.Fatalf("%s missing %q", state, p.Name)
			}
		}
	}
}

func TestInvalidPrizeCountsLeaveDrawOpen(t *testing.T) {
	s := testLotteryStore(t, filepath.Join(t.TempDir(), "draw.db"))
	for i, count := range []int{-1, 0, 21} {
		draw, err := s.Create(-10, -10, int64(i+1), "月卡", 1, 100, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetCard(draw.Chat, draw.ID, int64(i+1)); err != nil {
			t.Fatal(err)
		}
		opts, err := json.Marshal(lotteryOptions{Prizes: []lotteryPrize{{"异常奖项", count}, {"月卡", 1}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec("UPDATE lotteries SET options=? WHERE id=?", string(opts), draw.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Finish(draw.Chat, draw.ID, false, 100); err == nil {
			t.Errorf("draw accepted prize count %d", count)
		}
		saved, err := s.Get(draw.Chat, draw.ID)
		if err != nil || saved.State != "open" {
			t.Errorf("prize count %d left draw %q: %v", count, saved.State, err)
		}
	}
}
