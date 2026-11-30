package main

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func TestLotteryCreationArguments(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		input  string
		after  time.Duration
		target int64
	}{
		{"1m", time.Minute, 0}, {"720h", 30 * 24 * time.Hour, 0},
		{"30d", 30 * 24 * time.Hour, 0}, {"43200m", 30 * 24 * time.Hour, 0},
		{"2人", 0, 2}, {"10000人", 0, 10000},
	} {
		t.Run(tc.input, func(t *testing.T) {
			p, s, d, n, err := parseLottery(strings.Fields(tc.input+" 2 社区 周边"), now)
			var wantDeadline int64
			if tc.after != 0 {
				wantDeadline = now.Add(tc.after).Unix()
			}
			if err != nil || p != "社区 周边" || s != 2 || d != wantDeadline || n != tc.target {
				t.Fatalf("got %q %d %d %d %v", p, s, d, n, err)
			}
		})
	}
	for _, input := range []string{
		"", "30m", "30m 2", "1d 0 奖品", "1d 21 奖品", "1d -2 奖品", "20人 2.2 奖品",
		"1人 1 奖品", "2人 3 奖品", "10001人 1 奖品", "0h 1 奖品", "31d 1 奖品",
		"43201m 1 奖品", "1.5h 1 奖品", "1h30m 1 奖品", "-2d 1 奖品",
		"2x 1 奖品", "1m 1 " + strings.Repeat("奖", 101), strconv.FormatUint(math.MaxUint64, 10) + "d 1 奖品",
	} {
		if _, _, _, _, err := parseLottery(strings.Fields(input), now); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
	if _, _, _, _, err := parseLottery([]string{"1h", "20", strings.Repeat("礼", 100)}, now); err != nil {
		t.Fatal("100-character prize rejected", err)
	}
}

func TestLotteryCardDisplaysStatusAndButtons(t *testing.T) {
	year := time.Now().UTC().Year() + 1
	r := lotteryRecord{ID: 8, Card: 11, Prize: "<VIP> & 礼盒", Slots: 2, Deadline: time.Date(year, 1, 1, 18, 30, 5, 0, time.UTC).Unix(), Count: 0, State: "open"}
	text := lotteryText(r)
	for _, want := range []string{"&lt;VIP&gt; &amp; 礼盒", "#8", "中奖名额：2", "报名人数：0", strconv.Itoa(year) + "-01-02 02:30:05", "北京时间", "报名中", "头像对机器人可见"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
	b := &Bot{}
	encoded, _ := json.Marshal(b.lotteryMarkup(r))
	if !strings.Contains(string(encoded), `"callback_data":"lottery:join:8"`) {
		t.Fatal(string(encoded))
	}
	r.Deadline = 1
	r.Options.PointCost = 10
	if s := lotteryText(r); !strings.Contains(s, "报名已截止") || strings.Contains(s, "报名中") {
		t.Fatal(s)
	}
	encoded, _ = json.Marshal(b.lotteryMarkup(r))
	if string(encoded) != `{"inline_keyboard":[]}` {
		t.Fatal(string(encoded))
	}
	r.Deadline, r.Target, r.State = 0, 20, "drawn"
	if s := lotteryText(r); !strings.Contains(s, "无人报名") || !strings.Contains(s, "报满 20 人") {
		t.Fatal(s)
	}
	r.Count = 2
	if s := lotteryText(r); !strings.Contains(s, "头像") || !strings.Contains(s, "无人中奖") || strings.Contains(s, "无人报名") {
		t.Fatal(s)
	}
	r.Count, r.Winners = 2, []lotteryWinner{{UID: 12, Name: "甲 <✨>"}, {UID: 13}}
	if s := lotteryText(r); !strings.Contains(s, `href="tg://user?id=12">甲 &lt;✨&gt;</a>`) || !strings.Contains(s, `href="tg://user?id=13">13</a>`) {
		t.Fatal(s)
	}
	r.Winners = r.Winners[:1]
	if s := lotteryText(r); !strings.Contains(s, "剩余 1 份未抽出") {
		t.Fatal(s)
	}
	r.State = "cancelled"
	if s := lotteryText(r); !strings.Contains(s, "已取消") || strings.Contains(s, "中奖名单") {
		t.Fatal(s)
	}
	encoded, _ = json.Marshal(b.lotteryMarkup(r))
	if string(encoded) != `{"inline_keyboard":[]}` {
		t.Fatal(string(encoded))
	}
}

func TestLotteryWinnersFitOneTelegramMessage(t *testing.T) {
	r := lotteryRecord{ID: math.MaxInt64, Prize: strings.Repeat("&", 100), State: "drawn", Slots: 20, Count: 20, Target: 20}
	for i := int64(0); i < 20; i++ {
		r.Winners = append(r.Winners, lotteryWinner{UID: math.MaxInt64 - i, Name: strings.Repeat("&🌺<", 100)})
	}
	body := lotteryText(r)
	if count := strings.Count(body, "tg://user?id="); count != 20 {
		t.Fatalf("rendered %d entries", count)
	}
	if units := len(utf16.Encode([]rune(body))); units > 4096 {
		t.Fatalf("length including markup %d", units)
	}
}
