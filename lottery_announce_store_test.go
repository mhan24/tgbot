package main

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestDrawQueuesOnlyItsPublishedRooms(t *testing.T) {
	path := filepath.Join(t.TempDir(), "announcements.db")
	s := testLotteryStore(t, path)
	const home int64 = -11
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate upgrading a database with historical results.
	exec("DROP TRIGGER lottery_queue_announcements")
	exec(`INSERT INTO lotteries(chat,source_chat,source,card,prize,slots,deadline,target,state)
		VALUES(?,1,1,201,'旧活动',1,1000,0,'drawn')`, home)
	s = testLotteryStore(t, path)

	r, err := s.Create(home, 1, 2, "新活动", 1, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE lotteries SET options='{"PublishSet":true,"PublishChat":-21,"PublishChannel":-22}' WHERE id=?`, r.ID)
	exec(`INSERT INTO lottery_partners(lottery,chat,token,decision,card) VALUES
		(?,-21,'anchor','yes',0),(?,-22,'channel','yes',302),(?,-23,'late','yes',0),(?,-24,'rejected','no',0)`,
		r.ID, r.ID, r.ID, r.ID)
	if err = s.SetCard(home, r.ID, 301); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Join(home, r.ID, 123, "报名者", 900); got != "joined" || err != nil {
		t.Fatal(got, err)
	}
	if _, err = s.Finish(home, r.ID, false, 1000); !errors.Is(err, errLotteryPhotoChecksIncomplete) {
		t.Fatal(err)
	}
	if _, err = s.claimAnnouncement(home, 1000); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("rollback or upgrade queued a notice", err)
	}
	markTestEntrantsWithPhotos(t, s, r.ID)
	if _, err = s.Finish(home, r.ID, false, 1000); err != nil {
		t.Fatal(err)
	}
	a, err := s.claimAnnouncement(home, 1000)
	if err != nil || a.Lottery != r.ID || a.Chat != -21 || a.Card != 301 {
		t.Fatal("external anchor must be ready even before its result edit", a, err)
	}
	if err = s.delayAnnouncements(a, 1400); err != nil {
		t.Fatal(err)
	}
	// A fresh final result sent in place of a missing registration card counts as the notice.
	if err = s.ReplaceCard(home, r.ID, 301, 303, 1001); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE lottery_partners SET card=401,done=1 WHERE lottery=? AND chat=-23", r.ID)
	s = testLotteryStore(t, path)
	if _, err = s.claimAnnouncement(home, 1399); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("restarting or replacing a card lost Telegram's flood wait", err)
	}
	if err := s.delayCards(-22, 1420); err != nil {
		t.Fatal(err)
	}
	if _, err = s.claimAnnouncement(home, 1400); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("result announcement bypassed a room's existing card flood wait", err)
	}
	b, err := s.claimAnnouncement(home, 1420)
	if err != nil || b.Chat != -22 || b.Card != 302 {
		t.Fatal("expected only the channel's original result card", b, err)
	}
	if _, err = s.claimAnnouncement(home, 1420); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("overlapping claims", err)
	}
	if err = s.finishAnnouncement(b, 304, 0); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE lottery_partners SET card=305,done=1 WHERE lottery=? AND chat=-22", r.ID)
	if _, err = s.Finish(home, r.ID, false, 1600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.claimAnnouncement(home, 2000); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("a delivered or unapproved notice was claimed again", err)
	}
	rows, err := s.ids("SELECT message FROM lottery_announcements ORDER BY chat DESC")
	if err != nil || len(rows) != 3 || rows[0] != 303 || rows[1] != 304 || rows[2] != 401 {
		t.Fatal("original delivery receipts must survive card replacements and replay", rows, err)
	}
}
