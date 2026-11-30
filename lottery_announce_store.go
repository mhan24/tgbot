package main

// Zero is pending. An accepted scheduled message has no usable Telegram ID yet.
const scheduledAnnouncement int64 = -1

// Enqueue on settlement so upgrading the schema never broadcasts past results.
// A full result card sent after settlement is already a new message in its room.
const lotteryAnnouncementSchema = `
CREATE TABLE IF NOT EXISTS lottery_announcements (
	lottery INTEGER NOT NULL REFERENCES lotteries(id),
	chat INTEGER NOT NULL,
	card INTEGER NOT NULL,
	message INTEGER NOT NULL DEFAULT 0,
	retry_at INTEGER NOT NULL DEFAULT 0,
	flood_until INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(lottery,chat)
);
CREATE INDEX IF NOT EXISTS lottery_announcement_due ON lottery_announcements(retry_at) WHERE message=0 AND card>0;
CREATE INDEX IF NOT EXISTS lottery_announcement_flood ON lottery_announcements(flood_until) WHERE flood_until>0;
CREATE TRIGGER IF NOT EXISTS lottery_announcement_flood_room AFTER UPDATE OF flood_until ON lottery_announcements
WHEN NEW.flood_until>OLD.flood_until
BEGIN
	INSERT INTO lottery_card_limits(chat,retry_at) VALUES(NEW.chat,NEW.flood_until)
		ON CONFLICT(chat) DO UPDATE SET retry_at=max(retry_at,excluded.retry_at);
END;
CREATE TRIGGER IF NOT EXISTS lottery_queue_announcements AFTER UPDATE OF state ON lotteries
WHEN OLD.state='open' AND NEW.state='drawn'
BEGIN
	INSERT INTO lottery_announcements(lottery,chat,card)
		SELECT id,` + lotteryCardChatSQL + `,card FROM lotteries WHERE id=NEW.id;
	INSERT INTO lottery_announcements(lottery,chat,card)
		SELECT lottery,chat,card FROM lottery_partners WHERE lottery=NEW.id AND decision='yes'
		ON CONFLICT(lottery,chat) DO NOTHING;
END;
CREATE TRIGGER IF NOT EXISTS lottery_announcement_new_card AFTER UPDATE OF card ON lotteries
WHEN NEW.state='drawn' AND NEW.card>0 AND NEW.card!=OLD.card
BEGIN
	UPDATE lottery_announcements SET card=NEW.card,message=NEW.card,retry_at=0
		WHERE lottery=NEW.id AND chat=(SELECT ` + lotteryCardChatSQL + ` FROM lotteries WHERE id=NEW.id) AND message=0;
END;
CREATE TRIGGER IF NOT EXISTS lottery_announcement_new_copy AFTER UPDATE OF card ON lottery_partners
WHEN NEW.done=1 AND NEW.decision='yes' AND NEW.card>0 AND NEW.card!=OLD.card
BEGIN
	UPDATE lottery_announcements SET card=NEW.card,message=NEW.card,retry_at=0
		WHERE lottery=NEW.lottery AND chat=NEW.chat AND message=0 AND EXISTS (
			SELECT 1 FROM lotteries WHERE id=NEW.lottery AND state='drawn' AND ` + lotteryCardChatSQL + `!=NEW.chat
		);
END;`

type lotteryAnnouncement struct {
	Lottery, Chat, Card int64
	leaseUntil          int64
}

func (s *lotteryStore) claimAnnouncement(group, now int64) (lotteryAnnouncement, error) {
	var a lotteryAnnouncement
	err := s.db.QueryRow(`UPDATE lottery_announcements SET retry_at=? WHERE rowid=(
		SELECT a.rowid FROM lottery_announcements a JOIN lotteries l ON l.id=a.lottery
		WHERE l.chat=? AND l.state='drawn' AND a.message=0 AND a.card>0 AND a.retry_at<=?
		AND NOT EXISTS (SELECT 1 FROM lottery_card_limits WHERE chat=a.chat AND retry_at>?)
		AND NOT EXISTS (SELECT 1 FROM lottery_announcements WHERE flood_until>0 AND flood_until>?)
		ORDER BY a.retry_at,a.rowid LIMIT 1
	) RETURNING lottery,chat,card,retry_at`, now+120, group, now, now, now).Scan(&a.Lottery, &a.Chat, &a.Card, &a.leaseUntil)
	return a, err
}

func (s *lotteryStore) finishAnnouncement(a lotteryAnnouncement, messageID, retryAt int64) error {
	// Keep the first successful receipt; only the current lease may schedule a retry.
	_, err := s.db.Exec(`UPDATE lottery_announcements SET message=?,retry_at=?
		WHERE lottery=? AND chat=? AND message=0 AND (retry_at=? OR ?!=0)`,
		messageID, retryAt, a.Lottery, a.Chat, a.leaseUntil, messageID)
	return err
}

// Telegram may rate-limit the bot while other destinations are still waiting.
func (s *lotteryStore) delayAnnouncements(a lotteryAnnouncement, retryAt int64) error {
	_, err := s.db.Exec(`UPDATE lottery_announcements SET flood_until=max(flood_until,?),
		retry_at=CASE WHEN message=0 AND retry_at=? THEN ? ELSE retry_at END WHERE lottery=? AND chat=?`,
		retryAt, a.leaseUntil, retryAt, a.Lottery, a.Chat)
	return err
}
