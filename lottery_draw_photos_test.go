package main

import (
	"errors"
	"path/filepath"
	"testing"
)

func markTestEntrantsWithPhotos(t *testing.T, s *lotteryStore, lottery int64) {
	t.Helper()
	_, err := s.db.Exec(`INSERT INTO lottery_avatar_checks(lottery,uid,has_photo)
		SELECT lottery,uid,1 FROM lottery_entries WHERE lottery=?`, lottery)
	if err != nil {
		t.Fatal(err)
	}
}

func TestLotteryPhotoEligibilityAtSettlement(t *testing.T) {
	s := testLotteryStore(t, filepath.Join(t.TempDir(), "draw.db"))
	for i, tc := range []struct {
		name           string
		weighted       bool
		eligibleTicket int64
	}{{"ordinary", false, 3}, {"weighted", true, 3}, {"no eligible entrants", false, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := s.Create(-99, -99, int64(i+1), "年卡", 2, 100, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SetCard(r.Chat, r.ID, 700+int64(i)); err != nil {
				t.Fatal(err)
			}
			for uid := int64(1); uid <= 3; uid++ {
				if result, err := s.Join(r.Chat, r.ID, uid, "成员", 98); err != nil || result != "joined" {
					t.Fatal(result, err)
				}
			}
			if tc.weighted {
				if _, err := s.db.Exec(`UPDATE lotteries SET options='{"PointCost":1}' WHERE id=?;
					INSERT INTO lottery_entry_weights(lottery,uid,boosts) VALUES(?,1,1);
					INSERT INTO lottery_point_spends(receipt,lottery,uid) VALUES('boost',?,1)`, r.ID, r.ID, r.ID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.db.Exec("INSERT INTO lottery_avatar_checks(lottery,uid,has_photo) VALUES(?,1,0),(?,2,0)", r.ID, r.ID); err != nil {
				t.Fatal(err)
			}
			// An attempted cancellation at the deadline may only settle after all checks return.
			if _, err := s.Finish(r.Chat, r.ID, true, 100); !errors.Is(err, errLotteryPhotoChecksIncomplete) {
				t.Fatalf("partially checked draw must retry, got %v", err)
			}
			if current, err := s.Get(r.Chat, r.ID); err != nil || current.State != "open" || len(current.Winners) != 0 {
				t.Fatal(current, err)
			}
			if _, err := s.db.Exec("INSERT INTO lottery_avatar_checks(lottery,uid,has_photo) VALUES(?,3,?)", r.ID, tc.eligibleTicket == 3); err != nil {
				t.Fatal(err)
			}
			got, err := s.Finish(r.Chat, r.ID, false, 100)
			if err != nil || got.State != "drawn" || got.Count != 3 {
				t.Fatal(got, err)
			}
			if tc.eligibleTicket == 0 {
				if len(got.Winners) != 0 {
					t.Fatal("gave prize to entrant without a photo", got.Winners)
				}
			} else if len(got.Winners) != 1 || got.Winners[0].UID != tc.eligibleTicket {
				t.Fatal("expected only entrant with a visible photo", got.Winners)
			}
		})
	}
}
