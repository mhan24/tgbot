package main

import (
	"database/sql"
)

const lotteryTable = `CREATE TABLE IF NOT EXISTS lotteries (
	id INTEGER PRIMARY KEY,
	chat INTEGER NOT NULL,
	source_chat INTEGER NOT NULL,
	source INTEGER NOT NULL CHECK (source > 0),
	card INTEGER NOT NULL DEFAULT 0,
	published_at INTEGER NOT NULL DEFAULT 0,
	options TEXT NOT NULL DEFAULT '{}',
	comments INTEGER NOT NULL DEFAULT 0,
	comment_target INTEGER NOT NULL DEFAULT 0,
	awaiting INTEGER NOT NULL DEFAULT 0,
	prize TEXT NOT NULL,
	keyword TEXT NOT NULL DEFAULT '',
	slots INTEGER NOT NULL CHECK (slots > 0),
	deadline INTEGER NOT NULL,
	target INTEGER NOT NULL,
	entrants INTEGER NOT NULL DEFAULT 0,
	state TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'drawn', 'cancelled')),
	winners TEXT NOT NULL DEFAULT '[]',
	shown_state TEXT NOT NULL DEFAULT 'open',
	shown_count INTEGER NOT NULL DEFAULT 0,
	UNIQUE (chat, source_chat, source),
	CHECK ((deadline > 0 AND target = 0 AND comment_target = 0) OR
	       (deadline = 0 AND target >= slots AND comment_target = 0) OR
	       (deadline = 0 AND target = 0 AND comment_target > 0))
);`

const lotterySchema = `DROP INDEX IF EXISTS lottery_card;
CREATE UNIQUE INDEX IF NOT EXISTS lottery_physical_card ON lotteries((` + lotteryCardChatSQL + `),card) WHERE card>0;
CREATE INDEX IF NOT EXISTS lottery_latest ON lotteries(chat,published_at DESC,id DESC) WHERE card>0;
CREATE INDEX IF NOT EXISTS lottery_open ON lotteries(chat, deadline) WHERE state = 'open';
CREATE INDEX IF NOT EXISTS lottery_dirty ON lotteries(chat, id)
	WHERE card = 0 OR shown_state != state OR shown_count != entrants;
CREATE TABLE IF NOT EXISTS lottery_card_limits(chat INTEGER PRIMARY KEY, retry_at INTEGER NOT NULL);
DELETE FROM lottery_card_limits WHERE retry_at<=unixepoch();
CREATE TABLE IF NOT EXISTS lottery_entries (
	lottery INTEGER NOT NULL REFERENCES lotteries(id),
	uid INTEGER NOT NULL CHECK (uid > 0),
	name TEXT NOT NULL,
	ticket INTEGER NOT NULL,
	PRIMARY KEY (lottery, uid),
	UNIQUE (lottery, ticket)
);
CREATE TRIGGER IF NOT EXISTS lottery_count_entry AFTER INSERT ON lottery_entries
BEGIN
	UPDATE lotteries SET entrants = entrants + 1 WHERE id = NEW.lottery;
END;
CREATE TABLE IF NOT EXISTS lottery_drafts (
	chat INTEGER NOT NULL,
	owner INTEGER NOT NULL CHECK (owner > 0),
	source INTEGER NOT NULL CHECK (source > 0),
	prompt INTEGER NOT NULL DEFAULT 0,
	step TEXT NOT NULL DEFAULT 'prize',
	options TEXT NOT NULL DEFAULT '{}',
	prize TEXT NOT NULL DEFAULT '',
	keyword TEXT NOT NULL DEFAULT '',
	slots INTEGER NOT NULL DEFAULT 0,
	mode TEXT NOT NULL DEFAULT '',
	draw_when TEXT NOT NULL DEFAULT '',
	updated INTEGER NOT NULL DEFAULT (unixepoch()),
	PRIMARY KEY (chat, owner)
);
CREATE UNIQUE INDEX IF NOT EXISTS lottery_open_keyword ON lotteries(chat,keyword)
	WHERE state='open' AND keyword!='';`

func newLotteryStore(db *sql.DB) (*lotteryStore, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(lotteryTable); err != nil {
		return nil, err
	}

	// Old installations constrained every draw to a deadline or participant count.
	var modern, keyword bool
	err = tx.QueryRow("SELECT count(*) FILTER (WHERE name='options'), count(*) FILTER (WHERE name='keyword') FROM pragma_table_info('lotteries')").Scan(&modern, &keyword)
	if err != nil {
		return nil, err
	}
	if !keyword {
		if _, err = tx.Exec("ALTER TABLE lotteries ADD COLUMN keyword TEXT NOT NULL DEFAULT ''"); err != nil {
			return nil, err
		}
	}
	if !modern {
		if _, err = tx.Exec("PRAGMA defer_foreign_keys=ON; DROP TRIGGER IF EXISTS lottery_count_entry"); err != nil {
			return nil, err
		}
		const cols = "id,chat,source_chat,source,card,prize,keyword,slots,deadline,target,entrants,state,winners,shown_state,shown_count"
		// Reinsert into the original parent name so SQLite resolves the entries'
		// deferred foreign keys before commit.
		if _, err = tx.Exec("CREATE TEMP TABLE lotteries_upgrade AS SELECT " + cols + " FROM lotteries; DROP TABLE lotteries;" + lotteryTable +
			"INSERT INTO lotteries(" + cols + ") SELECT * FROM lotteries_upgrade; DROP TABLE lotteries_upgrade"); err != nil {
			return nil, err
		}
	}
	var hasPublished bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('lotteries') WHERE name='published_at')").Scan(&hasPublished); err != nil {
		return nil, err
	}
	if !hasPublished {
		if _, err = tx.Exec("ALTER TABLE lotteries ADD COLUMN published_at INTEGER NOT NULL DEFAULT 0"); err != nil {
			return nil, err
		}
	}
	if _, err = tx.Exec(lotterySchema); err != nil {
		return nil, err
	}
	for col, def := range map[string]string{"keyword": "''", "options": "'{}'"} {
		var exists bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('lottery_drafts') WHERE name=?)", col).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			if _, err = tx.Exec("ALTER TABLE lottery_drafts ADD COLUMN " + col + " TEXT NOT NULL DEFAULT " + def); err != nil {
				return nil, err
			}
		}
	}
	if _, err = tx.Exec(lotteryActivitySchema); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(lotteryPartnerSchema); err != nil {
		return nil, err
	}
	// Only unpublished timed draws need their original registration period.
	// Once a draft has been replaced, retain any remaining time with a one-minute minimum.
	if _, err = tx.Exec(`UPDATE lotteries AS l SET options=json_set(options,'$.DurationSeconds', coalesce(
		(SELECT duration FROM lottery_signings WHERE lottery=l.id AND duration>0),
		(SELECT CAST(draw_when AS INTEGER)*CASE substr(draw_when,-1) WHEN 'm' THEN 60 WHEN 'h' THEN 3600 WHEN 'd' THEN 86400 END
		 FROM lottery_drafts WHERE chat=l.source_chat AND source=l.source AND step='closed'),
		max(1,(deadline-unixepoch()+59)/60)*60))
		WHERE state='open' AND card=0 AND deadline>0 AND json_extract(options,'$.DurationSeconds') IS NULL`); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(lotteryAnnouncementSchema); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(lotteryPinSchema); err != nil {
		return nil, err
	}
	// Pin delivery and per-draw speaking thresholds only operate during registration.
	if _, err = tx.Exec(`CREATE TRIGGER IF NOT EXISTS lottery_clear_closed_work AFTER UPDATE OF state ON lotteries
		WHEN OLD.state='open' AND NEW.state!='open'
		BEGIN
			DELETE FROM lottery_speakers WHERE lottery=NEW.id;
			DELETE FROM lottery_pins WHERE lottery=NEW.id;
		END;
		DELETE FROM lottery_speakers WHERE EXISTS(SELECT 1 FROM lotteries WHERE id=lottery_speakers.lottery AND state!='open');
		DELETE FROM lottery_pins WHERE EXISTS(SELECT 1 FROM lotteries WHERE id=lottery_pins.lottery AND state!='open');`); err != nil {
		return nil, err
	}
	var hasAvatarChecks bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='lottery_avatar_checks')").Scan(&hasAvatarChecks); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(lotteryAvatarSchema); err != nil {
		return nil, err
	}
	if !hasAvatarChecks {
		// Existing registration cards need the new rule even when nobody else joins.
		if _, err = tx.Exec("UPDATE lotteries SET shown_count=-1 WHERE state='open' AND card>0"); err != nil {
			return nil, err
		}
	}
	return &lotteryStore{db}, tx.Commit()
}
