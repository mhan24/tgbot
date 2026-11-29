package main

import (
	"database/sql"
	"errors"
	"path/filepath"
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
	if got, err := s.StartDraft(group, admin, 8); got != next || err != nil {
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
	if _, err := store.ConfirmDraft(group, preview, now); err == nil {
		t.Fatal("invalid preview should roll back")
	}
	valid := preview
	valid.Condition = "30m"
	if err := store.SaveDraft(preview, valid); err != nil {
		t.Fatal("draft could not be corrected after failure", err)
	}
	if _, err := store.ConfirmDraft(-100, valid, now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("group draft published to wrong group", err)
	}
	wrong := valid
	wrong.Prompt--
	if _, err := store.ConfirmDraft(group, wrong, now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("stale prompt published", err)
	}
	var workers sync.WaitGroup
	for range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			_, err := store.ConfirmDraft(group, valid, now)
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
