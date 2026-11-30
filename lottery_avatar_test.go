package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

type avatarTestTelegram struct {
	Telegram
	photo func(int64) (any, error)
}

func (a avatarTestTelegram) Call(method string, params M) (any, error) {
	if method != "getUserProfilePhotos" {
		return a.Telegram.Call(method, params)
	}
	if params["limit"] != 1 || num(params["user_id"]) < 1 {
		return nil, errors.New("invalid avatar query")
	}
	return a.photo(num(params["user_id"]))
}

func TestLotteryUserHasAvatar(t *testing.T) {
	sizes := [][]M{{{"file_id": "small"}}}
	for _, tc := range []struct {
		label          string
		result         any
		visible, valid bool
	}{
		{"visible", M{"total_count": json.Number("3"), "photos": sizes}, true, true},
		{"no visible photos", M{"total_count": 0, "photos": [][]M{}}, false, true},
		{"absent count", M{"photos": [][]M{}}, false, false},
		{"absent photos", M{"total_count": 0}, false, false},
		{"negative count", M{"total_count": -1, "photos": [][]M{}}, false, false},
		{"malformed count", M{"total_count": "0", "photos": [][]M{}}, false, false},
		{"inconsistent", M{"total_count": 1, "photos": [][]M{}}, false, false},
		{"invalid photo", M{"total_count": 1, "photos": [][]M{{{}}}}, false, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			b := &Bot{api: avatarTestTelegram{photo: func(int64) (any, error) { return tc.result, nil }}}
			visible, err := b.lotteryUserHasAvatar(context.Background(), 20)
			if visible != tc.visible || (err == nil) != tc.valid {
				t.Fatal(visible, err)
			}
		})
	}
}

func TestLotteryAvatarLookupErrors(t *testing.T) {
	for _, tc := range []struct {
		code        int
		description string
		absent      bool
	}{
		{400, "Bad Request: user not found", true},
		{400, "User not found", true},
		{400, "Bad Request: USER_ID_INVALID", true},
		{400, "Bad Request: INPUT_USER_DEACTIVATED", true},
		{400, "Bad Request: MAX_ID_INVALID", false},
		{400, "Bad Request: USER_NOT_PARTICIPANT", false},
		{403, "Forbidden: user is deactivated", true},
		{403, "Forbidden: bot was blocked by the user", false},
		{400, "Bad Request: chat not found", false},
		{400, "Bad Request: user not found in cache", false},
		{401, "Unauthorized", false},
		{503, "user not found", false},
		{429, "Too Many Requests", false},
	} {
		t.Run(tc.description, func(t *testing.T) {
			lookupErr := &APIError{Method: "getUserProfilePhotos", Code: tc.code, Description: tc.description}
			b := &Bot{api: avatarTestTelegram{photo: func(int64) (any, error) { return nil, lookupErr }}}
			visible, err := b.lotteryUserHasAvatar(context.Background(), 20)
			if visible || (err == nil) != tc.absent {
				t.Fatal(visible, err)
			}
		})
	}
}

func TestLotteryAvatarResumesAndRespectsFloodWait(t *testing.T) {
	f := newLotteryChatTest(t)
	now := time.Now().Unix()
	makeDraw := func(source int64, first int64, count int) lotteryRecord {
		t.Helper()
		r, err := f.b.lotteries.Create(f.b.group, 1, source, "Gift", 1, now, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.b.lotteries.SetCard(f.b.group, r.ID, source); err != nil {
			t.Fatal(err)
		}
		for i := range count {
			if result, err := f.b.lotteries.Join(f.b.group, r.ID, first+int64(i), "entrant", now-1); err != nil || result != "joined" {
				t.Fatal(result, err)
			}
		}
		r, err = f.b.lotteries.Get(f.b.group, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	draw, other := makeDraw(900, 1, lotteryAvatarBatch+3), makeDraw(901, 1000, 1)
	calls := map[int64]int{}
	var failure error = &APIError{Method: "getUserProfilePhotos", Code: 429, RetryAfter: 90}
	api := avatarTestTelegram{Telegram: f.api, photo: func(uid int64) (any, error) {
		calls[uid]++
		if uid == 3 && failure != nil {
			return nil, failure
		}
		return M{"total_count": 0, "photos": [][]M{}}, nil
	}}
	f.b.api = api
	if ready, err := f.b.checkLotteryAvatars(draw, now-1); ready || err != nil || len(calls) != 0 {
		t.Fatal("scanned before draw closed", ready, err, calls)
	}
	if ready, err := f.b.checkLotteryAvatars(draw, now); ready || err != nil {
		t.Fatal("failed attempt accepted", ready, err)
	}
	var checked int
	if err := f.b.db.QueryRow("SELECT count(*) FROM lottery_avatar_checks WHERE lottery=?", draw.ID).Scan(&checked); err != nil || checked != 2 {
		t.Fatal(checked, err)
	}
	if err := f.b.lotteries.Published(draw.Chat, draw.ID, draw.State, draw.Count); err != nil {
		t.Fatal(err)
	}
	f.start()
	f.b.api = api
	if ready, err := f.b.checkLotteryAvatars(other, now+89); ready || err != nil || calls[1000] != 0 {
		t.Fatal("restart lost bot-wide flood wait", ready, err, calls)
	}
	now += 95
	failure = &APIError{Method: "getUserProfilePhotos", Code: 403}
	if ready, err := f.b.checkLotteryAvatars(draw, now); ready || err != nil || calls[3] != 2 {
		t.Fatal(ready, err, calls)
	}
	if ready, err := f.b.checkLotteryAvatars(draw, now+1); ready || err != nil || calls[3] != 2 {
		t.Fatal("one draw's retry wait was skipped", ready, err, calls)
	}
	if ready, err := f.b.checkLotteryAvatars(other, now); !ready || err != nil || calls[1000] != 1 {
		t.Fatal("one unavailable user blocked another draw", ready, err, calls)
	}
	failure = nil
	if ready, err := f.b.checkLotteryAvatars(draw, now+35); ready || err != nil || calls[lotteryAvatarBatch+3] != 0 {
		t.Fatal("scan exceeded its batch", ready, err, calls)
	}
	if ready, err := f.b.checkLotteryAvatars(draw, now+40); !ready || err != nil {
		t.Fatal(ready, err)
	}
	if calls[1] != 1 || calls[2] != 1 || calls[3] != 3 {
		t.Fatal("completed checks were lost", calls)
	}
	if dirty, err := f.b.lotteries.Dirty(draw.Chat); err != nil {
		t.Fatal(err)
	} else {
		for _, id := range dirty {
			if id == draw.ID {
				t.Fatal("repeated avatar checks refreshed the same open card")
			}
		}
	}
}

func TestAvatarScanCompletesPartiallyCheckedDraw(t *testing.T) {
	f := newLotteryChatTest(t)
	now := time.Now().Unix()
	s := f.b.lotteries
	r, err := s.Create(f.b.group, 1, 88, "礼盒", 2, now, 0)
	if err != nil {
		t.Fatal(err)
	}
	r.Card = 90
	if err := s.SetCard(r.Chat, r.ID, r.Card); err != nil {
		t.Fatal(err)
	}
	for _, uid := range []int64{30, 20, 10, 40} {
		if result, err := s.Join(r.Chat, r.ID, uid, "甲", now-1); err != nil || result != "joined" {
			t.Fatal(result, err)
		}
	}
	if _, err := f.b.db.Exec("INSERT INTO lottery_avatar_checks VALUES(?,?,1)", r.ID, 30); err != nil {
		t.Fatal(err)
	}
	checked := map[int64]int{}
	f.b.api = avatarTestTelegram{Telegram: f.api, photo: func(uid int64) (any, error) {
		checked[uid]++
		return M{"total_count": 0, "photos": [][]M{}}, nil
	}}
	ready, err := f.b.checkLotteryAvatars(r, now)
	if err != nil || !ready || len(checked) != 3 || checked[10] != 1 || checked[20] != 1 || checked[40] != 1 {
		t.Fatal("skipped earlier tickets or repeated a completed check", checked, err)
	}
}
