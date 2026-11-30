package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"
)

const lotteryAvatarSchema = `
CREATE TABLE IF NOT EXISTS lottery_avatar_checks (
	lottery INTEGER NOT NULL,
	uid INTEGER NOT NULL,
	has_photo INTEGER NOT NULL CHECK(has_photo IN (0,1)),
	PRIMARY KEY(lottery,uid),
	FOREIGN KEY(lottery,uid) REFERENCES lottery_entries(lottery,uid) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS lottery_avatar_retries (
	lottery INTEGER PRIMARY KEY,
	retry_at INTEGER NOT NULL
);
CREATE TRIGGER IF NOT EXISTS lottery_avatar_scan_started AFTER INSERT ON lottery_avatar_retries WHEN NEW.lottery>0
BEGIN UPDATE lotteries SET shown_count=-1 WHERE id=NEW.lottery AND state='open' AND card>0; END;`

const lotteryAvatarBatch = 16

func (b *Bot) lotteryUserHasAvatar(ctx context.Context, uid int64) (bool, error) {
	const method = "getUserProfilePhotos"
	params := M{"user_id": uid, "limit": 1}
	var result any
	var err error
	if api, ok := b.api.(interface {
		CallContext(context.Context, string, M) (any, error)
	}); ok {
		result, err = api.CallContext(ctx, method, params)
	} else {
		result, err = b.api.Call(method, params)
	}
	if err != nil {
		var api *APIError
		if errors.As(err, &api) {
			reason := strings.ToLower(strings.TrimSpace(api.Description))
			switch api.Code {
			case 400:
				reason = strings.TrimPrefix(reason, "bad request: ")
				if reason == "user not found" || reason == "user is deactivated" {
					return false, nil
				}
			case 403:
				if strings.TrimPrefix(reason, "forbidden: ") == "user is deactivated" {
					return false, nil
				}
			}
		}
		return false, err
	}
	// A missing or malformed count must never disqualify a participant.
	var payload struct {
		Total  *int64 `json:"total_count"`
		Photos [][]struct {
			FileID string `json:"file_id"`
		} `json:"photos"`
	}
	raw, err := json.Marshal(result)
	if err == nil {
		err = json.Unmarshal(raw, &payload)
	}
	if err == nil && payload.Total != nil && payload.Photos != nil {
		if *payload.Total == 0 && len(payload.Photos) == 0 {
			return false, nil
		}
		if *payload.Total > 0 && len(payload.Photos) == 1 {
			for _, size := range payload.Photos[0] {
				if size.FileID != "" {
					return true, nil
				}
			}
		}
	}
	return false, errors.New("getUserProfilePhotos returned invalid photo data")
}

func (b *Bot) checkLotteryAvatars(r lotteryRecord, now int64) (bool, error) {
	if !lotteryDue(r, now) {
		return false, nil
	}
	// Seek past the checked prefix using the (lottery,uid) indexes. The second
	// branch fills any gaps left by an interrupted scan that ran in ticket order.
	users, err := b.lotteries.ids(`WITH progress AS (
		SELECT coalesce(max(uid),0) AS last_uid FROM lottery_avatar_checks WHERE lottery=?1
	)
	SELECT uid FROM (SELECT uid FROM lottery_entries WHERE lottery=?1 AND uid>(SELECT last_uid FROM progress) ORDER BY uid)
	UNION ALL
	SELECT e.uid FROM lottery_entries e WHERE e.lottery=?1 AND e.uid<=(SELECT last_uid FROM progress)
		AND NOT EXISTS(SELECT 1 FROM lottery_avatar_checks c WHERE c.lottery=e.lottery AND c.uid=e.uid)
	LIMIT ?2`, r.ID, lotteryAvatarBatch+1)
	if err != nil || len(users) == 0 {
		return err == nil, err
	}
	// The first scan marks the published card for a one-time "checking avatars" update.
	if _, err := b.db.Exec("INSERT INTO lottery_avatar_retries(lottery,retry_at) VALUES(?,0) ON CONFLICT(lottery) DO NOTHING", r.ID); err != nil {
		return false, err
	}
	var waiting bool
	if err := b.db.QueryRow("SELECT EXISTS(SELECT 1 FROM lottery_avatar_retries WHERE lottery IN (0,?) AND retry_at>?)", r.ID, now).Scan(&waiting); waiting || err != nil {
		return false, err
	}

	// The long-poll loop also serves verification requests; yield between short batches.
	batchEnd := time.Now().Add(3 * time.Second)
	for _, uid := range users[:min(len(users), lotteryAvatarBatch)] {
		if time.Now().After(batchEnd) {
			return false, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		hasPhoto, err := b.lotteryUserHasAvatar(ctx, uid)
		cancel()
		if err != nil {
			key, delay := r.ID, 30
			var api *APIError
			if errors.As(err, &api) {
				if api.Code == 429 {
					key = 0 // Telegram's flood wait applies to requests from the whole bot.
				}
				delay = max(delay, api.RetryAfter)
			}
			_, saveErr := b.db.Exec(`INSERT INTO lottery_avatar_retries(lottery,retry_at) VALUES(?,?)
				ON CONFLICT(lottery) DO UPDATE SET retry_at=max(retry_at,excluded.retry_at)`, key, max(now, time.Now().Unix())+int64(delay))
			log.Printf("lottery %d avatar check: %v", r.ID, err)
			return false, saveErr
		}
		if _, err := b.db.Exec("INSERT INTO lottery_avatar_checks(lottery,uid,has_photo) VALUES(?,?,?) ON CONFLICT(lottery,uid) DO NOTHING", r.ID, uid, hasPhoto); err != nil {
			return false, err
		}
	}
	return len(users) <= lotteryAvatarBatch, nil
}
