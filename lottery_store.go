package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"math/big"
)

type lotteryWinner struct {
	UID  int64
	Name string
}

type lotteryRecord struct {
	ID, Chat, SourceChat, Source, Card int64
	Deadline, Target                   int64
	Slots, Count                       int
	Prize, State, Keyword              string
	Winners                            []lotteryWinner
}

type lotteryStore struct{ db *sql.DB }

func newLotteryStore(db *sql.DB) (*lotteryStore, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
CREATE TABLE IF NOT EXISTS lotteries (
	id INTEGER PRIMARY KEY,
	chat INTEGER NOT NULL,
	source_chat INTEGER NOT NULL,
	source INTEGER NOT NULL CHECK (source > 0),
	card INTEGER NOT NULL DEFAULT 0,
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
	CHECK ((deadline > 0 AND target = 0) OR (deadline = 0 AND target >= slots))
);
CREATE UNIQUE INDEX IF NOT EXISTS lottery_card ON lotteries(chat, card) WHERE card > 0;
CREATE INDEX IF NOT EXISTS lottery_open ON lotteries(chat, deadline) WHERE state = 'open';
CREATE INDEX IF NOT EXISTS lottery_dirty ON lotteries(chat, id)
	WHERE card = 0 OR shown_state != state OR shown_count != entrants;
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
	prize TEXT NOT NULL DEFAULT '',
	keyword TEXT NOT NULL DEFAULT '',
	slots INTEGER NOT NULL DEFAULT 0,
	mode TEXT NOT NULL DEFAULT '',
	draw_when TEXT NOT NULL DEFAULT '',
	updated INTEGER NOT NULL DEFAULT (unixepoch()),
	PRIMARY KEY (chat, owner)
);`)
	if err != nil {
		return nil, err
	}
	for _, table := range []string{"lotteries", "lottery_drafts"} {
		var hasKeyword bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name='keyword')", table).Scan(&hasKeyword); err != nil {
			return nil, err
		}
		if !hasKeyword {
			if _, err = tx.Exec("ALTER TABLE " + table + " ADD COLUMN keyword TEXT NOT NULL DEFAULT ''"); err != nil {
				return nil, err
			}
		}
	}
	if _, err = tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS lottery_open_keyword ON lotteries(chat,keyword)
		WHERE state='open' AND keyword!=''`); err != nil {
		return nil, err
	}
	return &lotteryStore{db}, tx.Commit()
}

const lotterySelect = `SELECT id, chat, source_chat, source, card, prize, slots, deadline, target, entrants, state, winners, keyword FROM lotteries `
const lotteryBySource = lotterySelect + "WHERE chat=? AND source_chat=? AND source=?"
const lotteryInsert = `INSERT INTO lotteries(chat,source_chat,source,prize,slots,deadline,target,keyword)
	VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(chat,source_chat,source) DO NOTHING
	ON CONFLICT(chat,keyword) WHERE state='open' AND keyword!='' DO NOTHING`

func scanLottery(row *sql.Row) (lotteryRecord, error) {
	var r lotteryRecord
	var winners string
	err := row.Scan(&r.ID, &r.Chat, &r.SourceChat, &r.Source, &r.Card, &r.Prize, &r.Slots, &r.Deadline, &r.Target, &r.Count, &r.State, &winners, &r.Keyword)
	if err == nil {
		err = json.Unmarshal([]byte(winners), &r.Winners)
	}
	return r, err
}

func (s *lotteryStore) Create(chat, sourceChat, source int64, prize string, slots int, deadline, target int64) (lotteryRecord, error) {
	_, err := s.db.Exec(lotteryInsert, chat, sourceChat, source, prize, slots, deadline, target, "")
	if err != nil {
		return lotteryRecord{}, err
	}
	return scanLottery(s.db.QueryRow(lotteryBySource, chat, sourceChat, source))
}

func (s *lotteryStore) Get(chat, id int64) (lotteryRecord, error) {
	return scanLottery(s.db.QueryRow(lotterySelect+"WHERE chat=? AND id=?", chat, id))
}

func (s *lotteryStore) Latest(chat int64) (lotteryRecord, error) {
	return scanLottery(s.db.QueryRow(lotterySelect+"WHERE chat=? AND card>0 ORDER BY id DESC LIMIT 1", chat))
}

func (s *lotteryStore) ByCard(chat, card int64) (lotteryRecord, error) {
	return scanLottery(s.db.QueryRow(lotterySelect+"WHERE chat=? AND card=? AND card>0", chat, card))
}

func (s *lotteryStore) ByKeyword(chat int64, keyword string, now int64) (lotteryRecord, error) {
	return scanLottery(s.db.QueryRow(lotterySelect+`WHERE chat=? AND keyword=? AND keyword!='' AND state='open' AND card>0
		AND (deadline=0 OR deadline>?) AND (target=0 OR entrants<target)`, chat, keyword, now))
}

func (s *lotteryStore) SetCard(chat, id, card int64) error {
	return s.ReplaceCard(chat, id, 0, card)
}

func (s *lotteryStore) ReplaceCard(chat, id, oldCard, newCard int64) error {
	if oldCard < 0 || newCard <= 0 {
		return errors.New("invalid lottery card ID")
	}
	var bound int64
	return s.db.QueryRow(`UPDATE lotteries SET card=? WHERE chat=? AND id=? AND card IN (?,?)
		RETURNING card`, newCard, chat, id, oldCard, newCard).Scan(&bound)
}

// Each accepted user gets exactly one contiguous ticket. Capacity checks, ticket
// assignment and the count trigger run in the same SQLite write statement.
func (s *lotteryStore) Join(chat, id, uid int64, name string, now int64) (string, error) {
	result, err := s.db.Exec(`INSERT INTO lottery_entries(lottery,uid,name,ticket)
		SELECT id,?,?,entrants+1 FROM lotteries WHERE chat=? AND id=? AND state='open' AND card>0
		AND (deadline=0 OR deadline>?) AND (target=0 OR entrants<target)
		ON CONFLICT(lottery,uid) DO NOTHING`, uid, name, chat, id, now)
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if n == 1 {
		return "joined", nil
	}
	var duplicate bool
	err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM lottery_entries e JOIN lotteries l ON l.id=e.lottery
		WHERE l.chat=? AND l.id=? AND e.uid=? AND l.state='open' AND l.card>0
		AND (l.deadline=0 OR l.deadline>?) AND (l.target=0 OR l.entrants<l.target))`, chat, id, uid, now).Scan(&duplicate)
	if duplicate {
		return "duplicate", nil
	}
	return "closed", err
}

// The first statement takes the SQLite writer lock. If an entry races the
// draw, observing it in the count and recording its ticket are indivisible.
func (s *lotteryStore) Finish(chat, id int64, cancel bool, now int64) (lotteryRecord, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return lotteryRecord{}, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE lotteries SET state=CASE
		WHEN ? AND (deadline=0 OR deadline>?) AND (target=0 OR entrants<target)
		THEN 'cancelled' ELSE 'drawn' END WHERE chat=? AND id=? AND state='open'
		AND (? OR (deadline>0 AND deadline<=?) OR (target>0 AND entrants>=target))`,
		cancel, now, chat, id, cancel, now)
	if err != nil {
		return lotteryRecord{}, err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return lotteryRecord{}, err
	}
	r, err := scanLottery(tx.QueryRow(lotterySelect+"WHERE chat=? AND id=?", chat, id))
	if err != nil {
		return lotteryRecord{}, err
	}
	if changed == 1 && r.State == "drawn" {
		if err = drawLotteryWinners(tx, &r); err != nil {
			return lotteryRecord{}, err
		}
	}
	return r, tx.Commit()
}

// A partial Fisher–Yates shuffle samples tickets uniformly without replacement.
// Only the selected seats are read from disk, even for a large timed draw.
func drawLotteryWinners(tx *sql.Tx, r *lotteryRecord) error {
	swaps := make(map[int64]int64)
	ticketAt := func(i int64) int64 {
		if seat, ok := swaps[i]; ok {
			return seat
		}
		return i
	}
	for i := 0; i < min(r.Count, r.Slots); i++ {
		remaining := int64(r.Count - i)
		x, err := rand.Int(rand.Reader, big.NewInt(remaining))
		if err != nil {
			return err
		}
		index := x.Int64() + 1
		ticket := ticketAt(index)
		swaps[index] = ticketAt(remaining)
		var w lotteryWinner
		if err := tx.QueryRow("SELECT uid,name FROM lottery_entries WHERE lottery=? AND ticket=?", r.ID, ticket).Scan(&w.UID, &w.Name); err != nil {
			return err
		}
		r.Winners = append(r.Winners, w)
	}
	encoded, err := json.Marshal(r.Winners)
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE lotteries SET winners=? WHERE id=?", string(encoded), r.ID)
	return err
}

func (s *lotteryStore) Due(chat, now int64) ([]int64, error) {
	return s.ids(`SELECT id FROM lotteries WHERE chat=? AND state='open'
		AND ((deadline>0 AND deadline<=?) OR (target>0 AND entrants>=target)) ORDER BY id`, chat, now)
}

func (s *lotteryStore) Dirty(chat int64) ([]int64, error) {
	return s.ids(`SELECT id FROM lotteries WHERE chat=?
		AND (card=0 OR shown_state != state OR shown_count != entrants) ORDER BY id`, chat)
}

func (s *lotteryStore) ids(query string, args ...any) ([]int64, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *lotteryStore) Published(chat, id int64, state string, count int) error {
	_, err := s.db.Exec(`UPDATE lotteries SET shown_state=state,shown_count=entrants
		WHERE chat=? AND id=? AND card>0 AND state=? AND entrants=?`, chat, id, state, count)
	return err
}
