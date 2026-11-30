package main

import (
	"database/sql"
	"encoding/json"
	"errors"
)

type lotteryWinner struct {
	UID   int64
	Name  string
	Prize string `json:",omitempty"`
}

type lotteryRecord struct {
	ID, Chat, SourceChat, Source, Card int64
	Deadline, Target                   int64
	Slots, Count                       int
	Prize, State, Keyword              string
	Winners                            []lotteryWinner
	Options                            lotteryOptions
	Comments                           int
	Awaiting                           bool
}

type lotteryStore struct{ db *sql.DB }

const lotterySelect = `SELECT id, chat, source_chat, source, card, prize, slots, deadline, target, entrants, state, winners, keyword, options, comments, awaiting FROM lotteries `
const lotteryBySource = lotterySelect + "WHERE chat=? AND source_chat=? AND source=?"
const lotteryInsert = `INSERT INTO lotteries(chat,source_chat,source,prize,slots,deadline,target,keyword,options,comment_target)
	VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(chat,source_chat,source) DO NOTHING
	ON CONFLICT(chat,keyword) WHERE state='open' AND keyword!='' DO NOTHING`

func scanLottery(row *sql.Row) (lotteryRecord, error) {
	var r lotteryRecord
	var winners, options string
	err := row.Scan(&r.ID, &r.Chat, &r.SourceChat, &r.Source, &r.Card, &r.Prize, &r.Slots, &r.Deadline, &r.Target, &r.Count, &r.State, &winners, &r.Keyword, &options, &r.Comments, &r.Awaiting)
	if err == nil {
		err = json.Unmarshal([]byte(winners), &r.Winners)
	}
	if err == nil {
		err = json.Unmarshal([]byte(options), &r.Options)
	}
	return r, err
}

func (s *lotteryStore) Get(chat, id int64) (lotteryRecord, error) {
	return scanLottery(s.db.QueryRow(lotterySelect+"WHERE chat=? AND id=?", chat, id))
}

func (s *lotteryStore) Latest(chat int64) (lotteryRecord, error) {
	return scanLottery(s.db.QueryRow(lotterySelect+"WHERE chat=? AND card>0 ORDER BY published_at DESC,id DESC LIMIT 1", chat))
}

func (s *lotteryStore) ByCard(chat, card int64) (lotteryRecord, error) {
	return scanLottery(s.db.QueryRow(lotterySelect+"WHERE chat=? AND "+lotteryCardChatSQL+"=chat AND card=? AND card>0", chat, card))
}

// A message ID is only comparable to the published card in its own chat.
const lotteryLocalCardSQL = `(CASE WHEN ` + lotteryCardChatSQL + `=? THEN card ELSE
	(SELECT card FROM lottery_partners WHERE lottery=lotteries.id AND chat=? AND decision='yes') END)`

// Telegram may deliver a message after its original registration card was replaced.
const lotteryMessageCardSQL = `coalesce((SELECT card FROM lottery_card_changes WHERE lottery=lotteries.id
	AND chat=? AND replacement>? ORDER BY replacement LIMIT 1),` + lotteryLocalCardSQL + `)`

func (s *lotteryStore) ByKeyword(group, chat, message int64, keyword string, now int64) (lotteryRecord, error) {
	return scanLottery(s.db.QueryRow(lotterySelect+`WHERE chat=? AND keyword=? AND keyword!='' AND `+activityOpen+
		` AND `+lotteryMessageCardSQL+` BETWEEN 1 AND ?-1`, group, keyword, now, chat, message, chat, chat, message))
}

func (s *lotteryStore) delayCards(chat, retryAt int64) error {
	_, err := s.db.Exec(`INSERT INTO lottery_card_limits(chat,retry_at) VALUES(?,?)
		ON CONFLICT(chat) DO UPDATE SET retry_at=max(retry_at,excluded.retry_at)`, chat, retryAt)
	return err
}

func (s *lotteryStore) ReplaceCard(chat, id, oldCard, newCard, sentAt int64) error {
	if oldCard < 0 || newCard <= 0 || sentAt <= 0 {
		return errors.New("invalid lottery card ID")
	}
	var bound int64
	return s.db.QueryRow(`UPDATE lotteries SET card=?,
		published_at=CASE WHEN card=0 THEN ? ELSE published_at END,
		deadline=CASE WHEN card=0 AND deadline>0 AND json_extract(options,'$.DurationSeconds')>0
			THEN ?+json_extract(options,'$.DurationSeconds') ELSE deadline END
		WHERE chat=? AND id=? AND card IN (?,?) RETURNING card`, newCard, sentAt, sentAt, chat, id, oldCard, newCard).Scan(&bound)
}

// Each accepted user gets exactly one contiguous ticket. Capacity checks, ticket
// assignment and the count trigger run in the same SQLite write statement.
func (s *lotteryStore) Join(chat, id, uid int64, name string, now int64) (string, error) {
	result, err := s.db.Exec(`INSERT INTO lottery_entries(lottery,uid,name,ticket)
		SELECT id,?,?,entrants+1 FROM lotteries WHERE chat=? AND id=? AND `+activityOpen+`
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
		WHERE l.chat=? AND l.id=? AND e.uid=? AND `+activityOpen+`)`, chat, id, uid, now).Scan(&duplicate)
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
		WHEN ? AND (card=0 OR awaiting=1 OR ((deadline=0 OR deadline>?) AND (target=0 OR entrants<target) AND (comment_target=0 OR comments<comment_target)))
		THEN 'cancelled' ELSE 'drawn' END, awaiting=0 WHERE chat=? AND id=? AND state='open'
		AND (? OR (card>0 AND awaiting=0 AND ((deadline>0 AND deadline<=?) OR (target>0 AND entrants>=target) OR (comment_target>0 AND comments>=comment_target))))`,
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
		// The saved winners are final. Only an unfinished draw needs lookup progress.
		if _, err = tx.Exec("DELETE FROM lottery_avatar_checks WHERE lottery=?; DELETE FROM lottery_avatar_retries WHERE lottery=?", r.ID, r.ID); err != nil {
			return lotteryRecord{}, err
		}
	}
	if changed == 1 && r.State == "cancelled" && r.Options.PointCost > 0 {
		_, err = tx.Exec(`UPDATE lottery_accounts AS a SET balance=a.balance+?*(
			SELECT count(*) FROM lottery_point_spends WHERE lottery=? AND uid=a.uid)
			WHERE a.chat=? AND a.uid IN (SELECT uid FROM lottery_point_spends WHERE lottery=?)`,
			r.Options.PointCost, r.ID, r.Chat, r.ID)
		if err != nil {
			return lotteryRecord{}, err
		}
	}
	return r, tx.Commit()
}

func drawLotteryWinners(tx *sql.Tx, r *lotteryRecord) error {
	if len(r.Options.Prizes) > 0 && lotteryPrizeSlots(r.Options.Prizes) != r.Slots {
		return errors.New("lottery prize quantities differ from advertised slots")
	}
	tickets, err := eligibleLotteryTickets(tx, *r)
	if err != nil {
		return err
	}
	var awards []string
	for _, prize := range r.Options.Prizes {
		for range prize.Count {
			awards = append(awards, prize.Name)
		}
	}
	for i, ticket := range tickets {
		var w lotteryWinner
		if err := tx.QueryRow("SELECT uid,name FROM lottery_entries WHERE lottery=? AND ticket=?", r.ID, ticket).Scan(&w.UID, &w.Name); err != nil {
			return err
		}
		if len(awards) > 0 {
			w.Prize = awards[i]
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

func (s *lotteryStore) Due(chat, now, after int64) ([]int64, error) {
	return s.ids(`SELECT id FROM lotteries WHERE chat=? AND state='open' AND awaiting=0 AND card>0
		AND ((deadline>0 AND deadline<=?) OR (target>0 AND entrants>=target) OR (comment_target>0 AND comments>=comment_target))
		ORDER BY id<=?,id`, chat, now, after)
}

func (s *lotteryStore) Dirty(chat int64) ([]int64, error) {
	return s.ids(`SELECT id FROM lotteries WHERE chat=? AND awaiting=0 AND NOT (card=0 AND state='cancelled')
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
