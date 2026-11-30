package main

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func (s *lotteryStore) Create(chat, sourceChat, source int64, prize string, slots int, deadline, target int64) (lotteryRecord, error) {
	_, err := s.db.Exec(lotteryInsert, chat, sourceChat, source, prize, slots, deadline, target, "", "{}", 0)
	if err != nil {
		return lotteryRecord{}, err
	}
	return scanLottery(s.db.QueryRow(lotteryBySource, chat, sourceChat, source))
}

func (s *lotteryStore) SetCard(chat, id, card int64) error {
	return s.ReplaceCard(chat, id, 0, card, time.Now().Unix())
}

func testLotteryStore(t *testing.T, path string) *lotteryStore {
	t.Helper()
	db, err := openDB(path, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store, err := newLotteryStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestLatestLotteryUsesFirstPublication(t *testing.T) {
	s := testLotteryStore(t, filepath.Join(t.TempDir(), "lottery.db"))
	const chat = -99
	var ids []int64
	for source := int64(1); source <= 3; source++ {
		draw, err := s.Create(chat, chat, source, "礼品", 1, 3000, 0)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, draw.ID)
	}
	for _, change := range []struct{ id, old, card, at, latest int64 }{
		{ids[1], 0, 50, 1000, ids[1]},
		{ids[0], 0, 60, 1001, ids[0]},
		{ids[1], 50, 70, 1002, ids[0]},
		{ids[2], 0, 80, 1001, ids[2]},
	} {
		if err := s.ReplaceCard(chat, change.id, change.old, change.card, change.at); err != nil {
			t.Fatal(err)
		}
		got, err := s.Latest(chat)
		if err != nil || got.ID != change.latest {
			t.Fatalf("published card %d: latest draw = %d, want %d: %v", change.card, got.ID, change.latest, err)
		}
	}
}

func TestLotteryStoreReplayAndCardBinding(t *testing.T) {
	s := testLotteryStore(t, filepath.Join(t.TempDir(), "lottery.db"))
	const chat = -99
	first, err := s.Create(chat, 71, 9, "礼品", 3, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := s.Create(chat, 71, 9, "changed", 1, 2000, 0)
	if err != nil || !reflect.DeepEqual(replayed, first) {
		t.Fatal("replay changed the original draw", replayed, err)
	}
	for _, sourceChat := range []int64{chat, 72} {
		other, err := s.Create(chat, sourceChat, 9, "礼品", 1, 1000, 0)
		if err != nil || other.ID == first.ID {
			t.Fatal("different private/group messages collided", err)
		}
	}
	if ids, err := s.Dirty(chat); err != nil || !slices.Contains(ids, first.ID) {
		t.Fatal("unpublished draw missing from delivery queue", ids, err)
	}
	if state, err := s.Join(chat, first.ID, 77, "A", 998); err != nil || state != "closed" {
		t.Fatal("joined an unpublished card", state, err)
	}
	if err := s.SetCard(chat, first.ID, 200); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCard(chat, first.ID, 201); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("stale publication replaced an existing card", err)
	}
	if err := s.ReplaceCard(chat, first.ID, 200, 201, 999); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ByCard(chat, 200); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("old card still bound", err)
	}
	if got, err := s.ByCard(chat, 201); err != nil || got.ID != first.ID {
		t.Fatal("card not found", got, err)
	}
	if _, err := s.Get(chat-1, first.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("foreign chat could find draw", err)
	}
	for _, test := range []struct {
		uid  int64
		time int64
		want string
	}{{71, 999, "joined"}, {71, 999, "duplicate"}, {90, 1000, "closed"}} {
		if state, err := s.Join(chat, first.ID, test.uid, "报名人", test.time); err != nil || state != test.want {
			t.Fatal(state, err)
		}
	}
	if err := s.Published(chat, first.ID, "open", 0); err != nil {
		t.Fatal(err)
	}
	if ids, err := s.Dirty(chat); err != nil || !slices.Contains(ids, first.ID) {
		t.Fatal("stale count acknowledged a newer signup", ids, err)
	}
	if err := s.Published(chat, first.ID, "open", 1); err != nil {
		t.Fatal(err)
	}
	if ids, err := s.Dirty(chat); err != nil || slices.Contains(ids, first.ID) {
		t.Fatal("synchronized signup card still queued", ids, err)
	}
	if ids, err := s.Due(chat, 1000, 0); err != nil || !slices.Equal(ids, []int64{first.ID}) {
		t.Fatal("only published draws should be scheduled", ids, err)
	}
	markTestEntrantsWithPhotos(t, s, first.ID)
	finished, err := s.Finish(chat, first.ID, true, 1000)
	if err != nil || finished.State != "drawn" || !reflect.DeepEqual(finished.Winners, []lotteryWinner{{UID: 71, Name: "报名人"}}) {
		t.Fatal("overdue draw was cancelled or winner missing", finished, err)
	}
	if err := s.Published(chat, first.ID, "open", 1); err != nil {
		t.Fatal(err)
	}
	if ids, err := s.Dirty(chat); err != nil || !slices.Contains(ids, first.ID) {
		t.Fatal("stale acknowledgement hid the winner update", ids, err)
	}
	if err := s.Published(chat, first.ID, "drawn", 1); err != nil {
		t.Fatal(err)
	}
	if ids, err := s.Dirty(chat); err != nil || slices.Contains(ids, first.ID) {
		t.Fatal("acknowledged draw remains dirty", ids, err)
	}
}

func TestLotteryStoreConcurrentJoinAndFinish(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lottery.db")
	s := testLotteryStore(t, path)
	const chat = -10
	r, err := s.Create(chat, chat, 123, "周边", 5, 0, 12)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetCard(chat, r.ID, 456); err != nil {
		t.Fatal(err)
	}
	var joined atomic.Int64
	var workers sync.WaitGroup
	for uid := int64(1); uid <= 40; uid++ {
		for range 2 {
			workers.Add(1)
			go func() {
				defer workers.Done()
				state, err := s.Join(chat, r.ID, uid, "测试", 123)
				if err != nil {
					t.Error(err)
				} else if state == "joined" {
					joined.Add(1)
				}
			}()
		}
	}
	workers.Wait()
	got, err := s.Get(chat, r.ID)
	if err != nil || got.Count != 12 || joined.Load() != 12 {
		t.Fatal("capacity was not enforced", got, joined.Load(), err)
	}
	markTestEntrantsWithPhotos(t, s, r.ID)
	var winners [4][]lotteryWinner
	for i := range winners {
		workers.Add(1)
		go func() {
			defer workers.Done()
			// Even an attempted cancellation must settle a full draw.
			settled, err := s.Finish(chat, r.ID, i%2 == 0, 123)
			if err != nil || settled.State != "drawn" {
				t.Error("full draw did not settle", err)
				return
			}
			winners[i] = settled.Winners
		}()
	}
	workers.Wait()
	seen := map[int64]bool{}
	for _, w := range winners[0] {
		if seen[w.UID] || w.Name != "测试" || w.UID < 1 || w.UID > 40 {
			t.Fatal("invalid winner", w)
		}
		seen[w.UID] = true
	}
	if len(seen) != 5 {
		t.Fatal("wrong winner count", seen)
	}
	reopened := testLotteryStore(t, path)
	replay, err := reopened.Finish(chat, r.ID, false, 10000)
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range winners {
		if !slices.Equal(result, replay.Winners) {
			t.Fatal("winner snapshot changed on retry or restart", result, replay.Winners)
		}
	}
}

func TestLotteryStoreCancelAndEmptyDraw(t *testing.T) {
	s := testLotteryStore(t, filepath.Join(t.TempDir(), "lottery.db"))
	s.db.SetMaxOpenConns(1)
	for i, want := range []string{"cancelled", "drawn"} {
		r, err := s.Create(-1, -1, int64(i+1), "奖品", 2, 1000, 0)
		if err != nil {
			t.Fatal(err)
		}
		if early, err := s.Finish(-1, r.ID, false, 900); err != nil || early.State != "open" {
			t.Fatal("draw settled before its advertised deadline", err)
		}
		now := int64(900)
		if i != 0 {
			if err := s.SetCard(-1, r.ID, 5); err != nil {
				t.Fatal(err)
			}
			now = 1000
		}
		r, err = s.Finish(-1, r.ID, i == 0, now)
		if err != nil || r.State != want || len(r.Winners) != 0 {
			t.Fatal(r, err)
		}
		if state, err := s.Join(-1, r.ID, 23, "测试", 950); err != nil || state != "closed" {
			t.Fatal(state, err)
		}
		if replay, err := s.Finish(-1, r.ID, i != 0, 1000); err != nil || !reflect.DeepEqual(replay, r) {
			t.Fatal("mutated a terminal draw", replay, err)
		}
	}
}

func TestLotteryStoreAddsKeywordToExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lottery.db")
	s := testLotteryStore(t, path)
	draw, err := s.Create(-1, 10, 100, "礼物", 1, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.StartDraft(10, 10, 101)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP INDEX lottery_open_keyword;
		ALTER TABLE lotteries DROP COLUMN keyword;
		ALTER TABLE lottery_drafts DROP COLUMN keyword;`); err != nil {
		t.Fatal(err)
	}
	s = testLotteryStore(t, path)
	if got, err := s.Get(-1, draw.ID); err != nil || !reflect.DeepEqual(got, draw) {
		t.Fatal("existing button draw changed", got, err)
	}
	if got, err := s.Draft(10, 10); err != nil || !reflect.DeepEqual(got, d) {
		t.Fatal("existing draft changed", got, err)
	}
	if err := s.SetCard(-1, draw.ID, 30); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ByKeyword(-1, -1, 31, "", 999); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("blank message matched an existing button draw", err)
	}
}
