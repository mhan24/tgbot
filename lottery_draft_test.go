package main

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestLotteryDraftScopeAndReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lottery.db")
	s := testLotteryStore(t, path)
	const group, admin = -99, 51
	d, err := s.StartDraft(group, admin, 8)
	if err != nil || d.Step != "prize" {
		t.Fatal(d, err)
	}
	next := d
	next.Prompt, next.Prize, next.Step = 17, "月卡", "slots"
	if err := s.SaveDraft(d, next); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveDraft(d, next); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("an old prompt could change the next step", err)
	}
	if _, err := s.StartDraft(group, 52, 11); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartDraft(admin, admin, 8); err != nil {
		t.Fatal(err)
	}
	s = testLotteryStore(t, path)
	if got, err := s.StartDraft(group, admin, 8); !reflect.DeepEqual(got, next) || err != nil {
		t.Fatal("replayed /create reset the draft after restart", got, err)
	}
	current, err := s.StartDraft(group, admin, 18)
	if err != nil || current.Source != 18 || current.Prize != "" || current.Prompt != 0 {
		t.Fatal("new /create failed to replace draft", current, err)
	}
	if err := s.CancelDraft(next); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("old draft cancelled new session", err)
	}
	if _, err := s.StartDraft(group, admin, 8); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("old /create replay replaced new session", err)
	}
	if err := s.CancelDraft(current); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartDraft(group, admin, 18); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("cancelled draft reopened by Telegram retry", err)
	}
	if _, err := s.Draft(admin, admin); err != nil {
		t.Fatal("group session affected private draft", err)
	}
	other, err := s.Draft(group, 52)
	if err != nil || other.Source != 11 {
		t.Fatal("group session affected other admin's draft", other, err)
	}
	if _, err := s.db.Exec("UPDATE lottery_drafts SET updated=unixepoch()-86401 WHERE chat=? AND owner=?", group, 52); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Draft(group, 52); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("expired draft still active", err)
	}
	if err := s.SaveDraft(other, other); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("expired draft revived", err)
	}
}

func TestLotteryDraftConfirmOnce(t *testing.T) {
	store := testLotteryStore(t, filepath.Join(t.TempDir(), "lottery.db"))
	const group = -99
	now := time.Unix(12345, 0)
	d, err := store.StartDraft(group, 51, 9)
	if err != nil {
		t.Fatal(err)
	}
	preview := d
	preview.Prompt, preview.Step, preview.Prize, preview.Slots = 42, "preview", "月卡", 2
	if err := store.SaveDraft(d, preview); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConfirmDraft(group, preview, now, nil); err == nil {
		t.Fatal("invalid preview should roll back")
	}
	valid := preview
	valid.Condition = "30m"
	if err := store.SaveDraft(preview, valid); err != nil {
		t.Fatal("draft could not be corrected after failure", err)
	}
	if _, err := store.ConfirmDraft(-100, valid, now, nil); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("group draft published to wrong group", err)
	}
	wrong := valid
	wrong.Prompt--
	if _, err := store.ConfirmDraft(group, wrong, now, nil); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("stale prompt published", err)
	}
	var workers sync.WaitGroup
	for range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			_, err := store.ConfirmDraft(group, valid, now, nil)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				t.Error(err)
			}
		}()
	}
	workers.Wait()
	dirty, err := store.Dirty(group)
	if err != nil || len(dirty) != 1 {
		t.Fatal("confirm retries must queue one draw", dirty, err)
	}
	published, err := store.Get(group, dirty[0])
	if err != nil || published.Deadline != now.Add(30*time.Minute).Unix() || published.Slots != 2 || published.Prize != "月卡" {
		t.Fatal("draw used wrong preview or deadline", published, err)
	}
	if _, err := store.Draft(group, 51); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("confirmed draft still active", err)
	}
	recovered, err := store.ConfirmedDraft(group, group, valid.Owner, valid.Prompt)
	if err != nil || recovered.ID != published.ID || recovered.Source != d.Source {
		t.Fatal("confirmation retry did not find the saved draw", recovered, err)
	}
	for _, key := range [][2]int64{{valid.Owner + 1, valid.Prompt}, {valid.Owner, valid.Prompt - 1}} {
		if _, err := store.ConfirmedDraft(group, group, key[0], key[1]); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("found a confirmed preview with mismatched owner or prompt", key, err)
		}
	}
	newDraft, err := store.StartDraft(group, valid.Owner, 50)
	if err != nil {
		t.Fatal(err)
	}
	discarded := newDraft
	discarded.Prompt, discarded.Step = 51, "preview"
	if err := store.SaveDraft(newDraft, discarded); err != nil {
		t.Fatal(err)
	}
	if err := store.CancelDraft(discarded); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConfirmedDraft(group, group, discarded.Owner, discarded.Prompt); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("discarded draft returned a previous draw", err)
	}
}

func TestLotteryKeywordReservation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lottery.db")
	s := testLotteryStore(t, path)
	const group = -99
	const keyword = "领取 VIP"
	now := time.Now()
	makeDraft := func(admin int64) lotteryDraft {
		d, err := s.StartDraft(admin, admin, 1)
		if err != nil {
			t.Fatal(err)
		}
		preview := d
		preview.Step, preview.Prompt = "preview", 7
		preview.Prize, preview.Slots, preview.Condition, preview.Keyword = "礼物", 1, "2人", keyword
		if err := s.SaveDraft(d, preview); err != nil {
			t.Fatal(err)
		}
		return preview
	}
	drafts := []lotteryDraft{makeDraft(51), makeDraft(52)}
	s = testLotteryStore(t, path)
	var workers sync.WaitGroup
	var draws [2]lotteryRecord
	var errs [2]error
	for i, draft := range drafts {
		workers.Add(1)
		go func() {
			defer workers.Done()
			draws[i], errs[i] = s.ConfirmDraft(group, draft, now, nil)
		}()
	}
	workers.Wait()
	first, conflict := 0, 1
	if errs[first] != nil {
		first, conflict = conflict, first
	}
	if errs[first] != nil || !errors.Is(errs[conflict], errLotteryKeywordInUse) || draws[first].Keyword != keyword {
		t.Fatalf("expected exactly one keyword reservation, got %v, %v", draws, errs)
	}
	d := drafts[conflict]
	if remaining, err := s.Draft(d.Chat, d.Owner); !reflect.DeepEqual(remaining, d) || err != nil {
		t.Fatal("conflict did not leave the preview editable", remaining, err)
	}
	if _, err := s.ByKeyword(group, group, 19, keyword, now.Unix()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("unpublished draw accepted keyword", err)
	}
	r := draws[first]
	if err := s.SetCard(group, r.ID, 18); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ByKeyword(group, group, 19, keyword, now.Unix()); err != nil || got.ID != r.ID {
		t.Fatal("published keyword not found", got, err)
	}
	for _, mismatch := range []string{"领取 vip", "领取", ""} {
		if _, err := s.ByKeyword(group, group, 19, mismatch, now.Unix()); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("inexact or empty keyword matched", err)
		}
	}
	if _, err := s.ByKeyword(group-1, group-1, 19, keyword, now.Unix()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("keyword matched another group", err)
	}
	if _, err := s.ConfirmDraft(group-1, makeDraft(53), now, nil); err != nil {
		t.Fatal("same keyword in another group should be allowed", err)
	}
	for uid := int64(1); uid <= 2; uid++ {
		if status, err := s.Join(group, r.ID, uid, "成员", now.Unix()); err != nil || status != "joined" {
			t.Fatal(status, err)
		}
	}
	if _, err := s.ByKeyword(group, group, 19, keyword, now.Unix()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("full draw still matched its keyword", err)
	}
	markTestEntrantsWithPhotos(t, s, r.ID)
	if _, err := s.Finish(group, r.ID, false, now.Unix()); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ConfirmDraft(group, d, now, nil); err != nil || got.ID == r.ID || got.Keyword != keyword {
		t.Fatal("settled draw did not release keyword", got, err)
	}
}
