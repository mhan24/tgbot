package main

import (
	"database/sql"
	"errors"
	"strconv"
	"time"
)

type lotteryDraft struct {
	Chat, Owner, Source, Prompt           int64
	Step, Prize, Mode, Condition, Keyword string
	Slots                                 int
}

var errLotteryKeywordInUse = errors.New("本群已有抽奖使用这个口令，请换一个。")

const draftSelect = `SELECT chat,owner,source,prompt,step,prize,slots,mode,draw_when,keyword FROM lottery_drafts
	WHERE chat=? AND owner=? AND step!='closed' AND updated > unixepoch()-86400`
const draftMatch = ` WHERE chat=? AND owner=? AND source=? AND step=? AND prompt=?
	AND step!='closed' AND updated > unixepoch()-86400`

func scanDraft(row *sql.Row) (lotteryDraft, error) {
	var d lotteryDraft
	err := row.Scan(&d.Chat, &d.Owner, &d.Source, &d.Prompt, &d.Step, &d.Prize, &d.Slots, &d.Mode, &d.Condition, &d.Keyword)
	return d, err
}

func (s *lotteryStore) StartDraft(chat, owner, source int64) (lotteryDraft, error) {
	// Telegram message IDs increase within a chat. An older /create retry must
	// never replace a newer draft or reopen one already discarded or confirmed.
	_, err := s.db.Exec(`INSERT INTO lottery_drafts(chat,owner,source) VALUES(?,?,?)
		ON CONFLICT(chat,owner) DO UPDATE SET source=excluded.source, prompt=0,
		step='prize', prize='', slots=0, mode='', draw_when='', keyword='', updated=unixepoch()
		WHERE excluded.source>lottery_drafts.source`, chat, owner, source)
	if err != nil {
		return lotteryDraft{}, err
	}
	return scanDraft(s.db.QueryRow(draftSelect+" AND source=?", chat, owner, source))
}

func (s *lotteryStore) Draft(chat, owner int64) (lotteryDraft, error) {
	return scanDraft(s.db.QueryRow(draftSelect, chat, owner))
}

func (s *lotteryStore) SaveDraft(old, next lotteryDraft) error {
	var prompt int64
	return s.db.QueryRow(`UPDATE lottery_drafts SET step=?,prompt=?,prize=?,slots=?,mode=?,draw_when=?,keyword=?,updated=unixepoch()`+
		draftMatch+" RETURNING prompt", next.Step, next.Prompt, next.Prize, next.Slots, next.Mode, next.Condition, next.Keyword,
		old.Chat, old.Owner, old.Source, old.Step, old.Prompt).Scan(&prompt)
}

func (s *lotteryStore) CancelDraft(d lotteryDraft) error {
	var source int64
	return s.db.QueryRow("UPDATE lottery_drafts SET step='closed'"+draftMatch+" RETURNING source",
		d.Chat, d.Owner, d.Source, d.Step, d.Prompt).Scan(&source)
}

func (s *lotteryStore) ConfirmDraft(group int64, d lotteryDraft, now time.Time) (lotteryRecord, error) {
	if d.Step != "preview" || d.Prompt <= 0 || (d.Chat != group && d.Chat != d.Owner) {
		return lotteryRecord{}, sql.ErrNoRows
	}
	tx, err := s.db.Begin()
	if err != nil {
		return lotteryRecord{}, err
	}
	defer tx.Rollback()
	// Claim this exact preview and insert the unpublished group card together.
	// If delivery fails after commit, the ordinary lottery queue will retry.
	err = tx.QueryRow("UPDATE lottery_drafts SET step='closed'"+draftMatch+" RETURNING prize,slots,draw_when,keyword",
		d.Chat, d.Owner, d.Source, d.Step, d.Prompt).Scan(&d.Prize, &d.Slots, &d.Condition, &d.Keyword)
	if err != nil {
		return lotteryRecord{}, err
	}
	prize, slots, deadline, target, err := parseLottery([]string{d.Condition, strconv.Itoa(d.Slots), d.Prize}, now)
	if err != nil {
		return lotteryRecord{}, err
	}
	if _, err = tx.Exec(lotteryInsert, group, d.Chat, d.Source, prize, slots, deadline, target, d.Keyword); err != nil {
		return lotteryRecord{}, err
	}
	r, err := scanLottery(tx.QueryRow(lotteryBySource, group, d.Chat, d.Source))
	if errors.Is(err, sql.ErrNoRows) {
		// The insert conflicted with another open draw's keyword, not this source.
		return lotteryRecord{}, errLotteryKeywordInUse
	}
	if err != nil {
		return lotteryRecord{}, err
	}
	return r, tx.Commit()
}

func (s *lotteryStore) ConfirmedDraft(group, chat, owner, prompt int64) (lotteryRecord, error) {
	return scanLottery(s.db.QueryRow(lotterySelect+`WHERE chat=? AND (source_chat,source)=(
		SELECT chat,source FROM lottery_drafts WHERE chat=? AND owner=? AND prompt=? AND step='closed')`,
		group, chat, owner, prompt))
}
