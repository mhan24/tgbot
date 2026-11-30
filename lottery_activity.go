package main

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

const lotteryActivitySchema = `
CREATE TABLE IF NOT EXISTS lottery_accounts (
	chat INTEGER NOT NULL, uid INTEGER NOT NULL, last_id INTEGER NOT NULL, last_at INTEGER NOT NULL,
	last_text BLOB NOT NULL, earned INTEGER NOT NULL, balance INTEGER NOT NULL CHECK(balance>=0),
	PRIMARY KEY(chat,uid)
);
CREATE TABLE IF NOT EXISTS lottery_speakers (
	lottery INTEGER NOT NULL, uid INTEGER NOT NULL, messages INTEGER NOT NULL, PRIMARY KEY(lottery,uid)
);
CREATE TABLE IF NOT EXISTS lottery_entry_weights (
	lottery INTEGER NOT NULL, uid INTEGER NOT NULL, boosts INTEGER NOT NULL CHECK(boosts>=1), PRIMARY KEY(lottery,uid)
);
CREATE TABLE IF NOT EXISTS lottery_point_spends (
	receipt TEXT PRIMARY KEY, lottery INTEGER NOT NULL, uid INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS lottery_spends_by_draw ON lottery_point_spends(lottery,uid);
CREATE TABLE IF NOT EXISTS lottery_invite_links (lottery INTEGER PRIMARY KEY, link TEXT NOT NULL UNIQUE, revoke_after INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS lottery_referrals (
	chat INTEGER NOT NULL, uid INTEGER NOT NULL, lottery INTEGER NOT NULL, inviter INTEGER NOT NULL CHECK(inviter!=uid),
	requested INTEGER NOT NULL DEFAULT 0, credited INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(chat,uid)
);
CREATE INDEX IF NOT EXISTS lottery_inviter ON lottery_referrals(lottery,inviter) WHERE credited=1;
CREATE TABLE IF NOT EXISTS lottery_known_members (chat INTEGER NOT NULL, uid INTEGER NOT NULL, present INTEGER NOT NULL, PRIMARY KEY(chat,uid));
`

const activityOpen = `state='open' AND awaiting=0 AND card>0 AND (deadline=0 OR deadline>?)
	AND (target=0 OR entrants<target) AND (comment_target=0 OR comments<comment_target)`

const activityStarted = `(CASE WHEN ` + lotteryCardChatSQL + `=chat THEN
	coalesce((SELECT min(card) FROM lottery_card_changes WHERE lottery=lotteries.id AND chat=lotteries.chat),card)<?
	ELSE published_at>0 AND published_at<=? END)`

func (b *Bot) recordLotteryMessage(msg M) error {
	user := obj(msg["from"])
	uid, chat, id, at := num(user["id"]), num(obj(msg["chat"])["id"]), num(msg["message_id"]), num(msg["date"])
	text := strings.TrimSpace(str(msg["text"]))
	if chat != b.group || uid <= 0 || uid == b.botID || !originalLotteryMessage(msg) ||
		text == "" || strings.HasPrefix(text, "/") || id <= 0 || at <= 0 {
		return nil
	}
	// Discussion groups may allow nonmembers to speak. Check the first message,
	// then rely on membership updates and previously verified accounts.
	var present bool
	err := b.db.QueryRow(`SELECT present FROM lottery_known_members WHERE chat=? AND uid=?
		UNION ALL SELECT 1 FROM lottery_accounts WHERE chat=? AND uid=? LIMIT 1`, chat, uid, chat, uid).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		present, err = b.activeMember(chat, uid)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if !present {
		return nil
	}
	return b.lotteries.recordActivity(chat, uid, id, at, text)
}

func (s *lotteryStore) recordActivity(chat, uid, msgID, at int64, text string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	hash := sha256.Sum256([]byte(strings.ToLower(strings.Join(strings.Fields(text), " "))))
	// A replayed update, a burst, or an immediately repeated message earns no points.
	res, err := tx.Exec(`INSERT INTO lottery_accounts(chat,uid,last_id,last_at,last_text,earned,balance) VALUES(?,?,?,?,?,1,1)
		ON CONFLICT(chat,uid) DO UPDATE SET last_id=excluded.last_id,last_at=excluded.last_at,last_text=excluded.last_text,
		earned=earned+1,balance=balance+1 WHERE excluded.last_id>last_id AND excluded.last_at>=last_at+30
		AND (excluded.last_text!=last_text OR excluded.last_at>=last_at+86400)`, chat, uid, msgID, at, hash[:])
	if err != nil {
		return err
	}
	changed, err := res.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO lottery_speakers(lottery,uid,messages)
		SELECT id,?,1 FROM lotteries WHERE chat=? AND `+activityStarted+` AND `+activityOpen+`
		AND json_extract(options,'$.MinMessages')>0 ON CONFLICT(lottery,uid) DO UPDATE SET messages=messages+1`, uid, chat, msgID, at, at); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE lotteries SET comments=comments+1, shown_count=-1
		WHERE chat=? AND `+activityStarted+`
		AND comment_target>0 AND `+activityOpen, chat, msgID, at, at); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *lotteryStore) ActivityRequirement(r lotteryRecord, uid int64) (string, error) {
	o := r.Options
	if o.MinMessages+o.MinPoints+o.MinInvites == 0 {
		return "", nil
	}
	var messages, points, invites int
	err := s.db.QueryRow(`SELECT
		coalesce((SELECT messages FROM lottery_speakers WHERE lottery=? AND uid=?),0),
		coalesce((SELECT earned FROM lottery_accounts WHERE chat=? AND uid=?),0),
		(SELECT count(*) FROM lottery_referrals WHERE lottery=? AND inviter=? AND credited=1)`,
		r.ID, uid, r.Chat, uid, r.ID, uid).Scan(&messages, &points, &invites)
	if err != nil {
		return "", err
	}
	switch {
	case messages < o.MinMessages:
		return fmt.Sprintf("活动期间的有效发言为 %d/%d 条。", messages, o.MinMessages), nil
	case points < o.MinPoints:
		return fmt.Sprintf("累计发言积分为 %d/%d 分。", points, o.MinPoints), nil
	case invites < o.MinInvites:
		return fmt.Sprintf("本场已邀请 %d/%d 位新成员。请使用卡片上的个人邀请链接。", invites, o.MinInvites), nil
	}
	return "", nil
}

func (b *Bot) lotteryPoints(msg M) error {
	uid, chat := num(obj(msg["from"])["id"]), num(obj(msg["chat"])["id"])
	if uid <= 0 || (chat != uid && chat != b.group) || flag(obj(msg["from"])["is_bot"]) {
		return nil
	}
	var earned, balance int
	err := b.db.QueryRow("SELECT earned,balance FROM lottery_accounts WHERE chat=? AND uid=?", b.group, uid).Scan(&earned, &balance)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return b.commandReply(msg, fmt.Sprintf("你的发言积分：累计 %d 分，可用 %d 分。每条有效群发言积 1 分，同一人每 30 秒最多计一次。", earned, balance))
}

func (s *lotteryStore) boost(r lotteryRecord, uid int64, receipt string, now int64) (string, error) {
	if r.Options.PointCost <= 0 || receipt == "" {
		return "本场未启用积分加权。", nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	// Claim the callback before deducting. Telegram may redeliver it after a successful commit.
	res, err := tx.Exec(`INSERT INTO lottery_point_spends(receipt,lottery,uid) VALUES(?,?,?) ON CONFLICT DO NOTHING`, receipt, r.ID, uid)
	if err != nil {
		return "", err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "这次积分操作已处理。", nil
	}
	var available bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM lotteries WHERE id=? AND `+activityOpen+`
		AND EXISTS(SELECT 1 FROM lottery_entries WHERE lottery=? AND uid=?))`, r.ID, now, r.ID, uid).Scan(&available)
	if err != nil {
		return "", err
	}
	if !available {
		return "请先报名，并在开奖前使用积分。", nil
	}
	res, err = tx.Exec("UPDATE lottery_accounts SET balance=balance-? WHERE chat=? AND uid=? AND balance>=?", r.Options.PointCost, r.Chat, uid, r.Options.PointCost)
	if err != nil {
		return "", err
	}
	n, err = res.RowsAffected()
	if err != nil {
		return "", err
	}
	if n == 0 {
		return fmt.Sprintf("可用积分不足，本次需 %d 分。", r.Options.PointCost), nil
	}
	var boosts int64
	err = tx.QueryRow(`INSERT INTO lottery_entry_weights(lottery,uid,boosts) VALUES(?,?,1)
		ON CONFLICT(lottery,uid) DO UPDATE SET boosts=boosts+1 RETURNING boosts`, r.ID, uid).Scan(&boosts)
	if err != nil {
		return "", err
	}
	weight := fmt.Sprintf("2^%d", boosts)
	if boosts < 63 {
		weight = strconv.FormatInt(int64(1)<<boosts, 10)
	}
	return fmt.Sprintf("已用 %d 分，累计翻倍 %d 次，本场权重为 %s。", r.Options.PointCost, boosts, weight), tx.Commit()
}

func (b *Bot) lotteryActivityCallback(q M) error {
	raw, ok := strings.CutPrefix(str(q["data"]), "lottery:boost:")
	uid := num(obj(q["from"])["id"])
	if !ok || str(q["id"]) == "" {
		return nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	msg := obj(q["message"])
	chat, card := num(obj(msg["chat"])["id"]), num(msg["message_id"])
	if err != nil || id <= 0 || uid <= 0 || flag(obj(q["from"])["is_bot"]) || card <= 0 {
		return b.lotteryReceipt(q, "请使用抽奖卡片上的按钮。")
	}
	r, err := b.lotteries.Get(b.group, id)
	if errors.Is(err, sql.ErrNoRows) {
		return b.lotteryReceipt(q, "找不到这场抽奖。")
	}
	if err != nil {
		return err
	}
	valid := chat == r.PublicationChat() && card == r.Card
	if !valid {
		valid, err = b.lotteries.PartnerCard(r.Chat, r.ID, chat, card)
		if err != nil {
			return err
		}
	}
	if !valid {
		return b.lotteryReceipt(q, "请在已发布的抽奖卡片上操作。")
	}
	present, err := b.activeMember(b.group, uid)
	if err != nil {
		return b.lotteryReceipt(q, "暂时无法确认群成员身份，请稍后再试。")
	}
	if !present {
		return b.lotteryReceipt(q, "只有本群成员可以使用积分。")
	}
	pending, err := b.verification.Pending(uid)
	if err != nil {
		return err
	}
	if pending {
		return b.lotteryReceipt(q, "请先完成入群验证。")
	}
	text, err := b.lotteries.boost(r, uid, str(q["id"]), time.Now().Unix())
	if err != nil {
		return err
	}
	return b.lotteryReceipt(q, text)
}

func (b *Bot) lotteryActivityStart(uid int64, payload string) (bool, error) {
	const ended = "这场抽奖的邀请已结束。"
	isOwner := strings.HasPrefix(payload, "getref_")
	if !isOwner && !strings.HasPrefix(payload, "ref_") {
		return false, nil
	}
	reply := func(text string) (bool, error) { return true, b.lotteryReply(uid, text) }
	parts := strings.Split(payload, "_")
	if uid <= 0 || (isOwner && len(parts) != 2) || (!isOwner && len(parts) != 3) {
		return reply("邀请链接无效。")
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || id <= 0 {
		return reply("邀请链接无效。")
	}
	r, err := b.lotteries.Get(b.group, id)
	if errors.Is(err, sql.ErrNoRows) {
		return reply("找不到这场抽奖。")
	}
	if err != nil {
		return true, err
	}
	if r.Card == 0 || r.State != "open" || r.Options.MinInvites <= 0 || lotteryDue(r, time.Now().Unix()) {
		return reply(ended)
	}
	member, err := b.member(b.group, uid)
	if err != nil && !telegramErrorIs(err, 400, "user not found", "user_not_participant") {
		return reply("暂时无法确认群成员身份，请稍后再试。")
	}
	if isOwner {
		if !active(member) {
			return reply("请先加入本群，再领取自己的邀请链接。")
		}
		pending, err := b.verification.Pending(uid)
		if err != nil {
			return true, err
		}
		if pending {
			return reply("请先完成本群入群验证。")
		}
		var invites int
		err = b.db.QueryRow("SELECT count(*) FROM lottery_referrals WHERE lottery=? AND inviter=? AND credited=1", id, uid).Scan(&invites)
		if err != nil {
			return true, err
		}
		if lotteryDue(r, time.Now().Unix()) {
			return reply(ended)
		}
		return reply(fmt.Sprintf("抽奖 #%d：已邀请 %d/%d 位新成员。请把你的专属链接发给好友，好友需从链接申请入群并完成验证。\nhttps://t.me/%s?start=ref_%d_%d", id, invites, r.Options.MinInvites, b.username, id, uid))
	}
	inviter, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || inviter <= 0 || inviter == uid {
		return reply("请使用其他群成员分享的邀请链接。")
	}
	if active(member) || str(member["status"]) == "kicked" {
		return reply("本次邀请只统计首次加入本群的新成员。")
	}
	inGroup, err := b.activeMember(b.group, inviter)
	if err != nil {
		return reply("暂时无法确认邀请人身份，请稍后再试。")
	}
	if !inGroup {
		return reply("邀请人已不在本群。")
	}
	pending, err := b.verification.Pending(inviter)
	if err != nil {
		return true, err
	}
	if pending {
		return reply("邀请人需要先完成本群入群验证。")
	}
	var seen bool
	err = b.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM lottery_known_members WHERE chat=? AND uid=?
		UNION ALL SELECT 1 FROM lottery_accounts WHERE chat=? AND uid=?
		UNION ALL SELECT 1 FROM lottery_entries e JOIN lotteries l ON e.lottery=l.id WHERE l.chat=? AND e.uid=?
		UNION ALL SELECT 1 FROM verification WHERE uid=? AND state='passed')`, b.group, uid, b.group, uid, b.group, uid, uid).Scan(&seen)
	if err != nil {
		return true, err
	}
	if seen {
		return reply("你已有本群的成员记录，本次邀请只统计新成员。")
	}
	if lotteryDue(r, time.Now().Unix()) {
		return reply(ended)
	}
	link, err := b.lotteryGroupInvite(r)
	if err != nil {
		return true, err
	}
	now := time.Now().Unix()
	if lotteryDue(r, now) {
		// A newly created link is already recorded for revocation after the draw.
		return reply(ended)
	}
	var boundLottery, boundInviter int64
	err = b.db.QueryRow(`INSERT INTO lottery_referrals(chat,uid,lottery,inviter) VALUES(?,?,?,?)
		ON CONFLICT(chat,uid) DO UPDATE SET lottery=excluded.lottery,inviter=excluded.inviter,requested=0
		WHERE credited=0 AND NOT EXISTS(SELECT 1 FROM lotteries WHERE id=lottery_referrals.lottery AND `+activityOpen+`)
		RETURNING lottery,inviter`, b.group, uid, id, inviter, now).Scan(&boundLottery, &boundInviter)
	if errors.Is(err, sql.ErrNoRows) {
		err = b.db.QueryRow("SELECT lottery,inviter FROM lottery_referrals WHERE chat=? AND uid=?", b.group, uid).Scan(&boundLottery, &boundInviter)
	}
	if err != nil {
		return true, err
	}
	if boundLottery != id || boundInviter != inviter {
		return reply("你已接受其他邀请，请从先前收到的链接申请入群。")
	}
	_, err = b.send(uid, "点击下方按钮申请入群，完成入群验证后，你的邀请人将获得一次有效邀请。", M{"reply_markup": M{"inline_keyboard": [][]M{{{"text": "申请入群", "url": link}}}}})
	return true, err
}

func (b *Bot) lotteryGroupInvite(r lotteryRecord) (string, error) {
	var link string
	err := b.db.QueryRow("SELECT link FROM lottery_invite_links WHERE lottery=?", r.ID).Scan(&link)
	if !errors.Is(err, sql.ErrNoRows) {
		return link, err
	}
	args := M{"chat_id": r.Chat, "name": fmt.Sprintf("抽奖 #%d", r.ID), "creates_join_request": true}
	if r.Deadline > 0 {
		args["expire_date"] = r.Deadline
	}
	result, err := b.call("createChatInviteLink", args)
	if err != nil {
		return "", err
	}
	invite := obj(result)
	link = str(invite["invite_link"])
	address := channelAddress.FindStringSubmatch(link)
	if address == nil || address[2] == "" || invite["creates_join_request"] != true ||
		invite["is_revoked"] != false || invite["is_primary"] != false {
		return "", errors.New("Telegram did not confirm an active join-request invite link")
	}
	_, err = b.db.Exec("INSERT INTO lottery_invite_links(lottery,link) VALUES(?,?)", r.ID, link)
	return link, err
}

func (b *Bot) lotteryReferralRequest(req M) error {
	chat, uid := num(obj(req["chat"])["id"]), num(obj(req["from"])["id"])
	if chat != b.group || uid <= 0 || flag(obj(req["from"])["is_bot"]) {
		return nil
	}
	link := str(obj(req["invite_link"])["invite_link"])
	_, err := b.db.Exec(`UPDATE lottery_referrals SET requested=EXISTS(
		SELECT 1 FROM lottery_invite_links WHERE lottery=lottery_referrals.lottery AND link=?)
		WHERE chat=? AND uid=? AND credited=0`, link, chat, uid)
	return err
}

func (b *Bot) lotteryMembershipEvent(event M) error {
	chat := num(obj(event["chat"])["id"])
	old, newMember := obj(event["old_chat_member"]), obj(event["new_chat_member"])
	user := obj(newMember["user"])
	uid := num(user["id"])
	if chat != b.group || uid <= 0 || flag(user["is_bot"]) || (!active(old) && !active(newMember)) {
		return nil
	}
	tx, err := b.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec("INSERT OR IGNORE INTO lottery_known_members(chat,uid,present) VALUES(?,?,?)", chat, uid, active(newMember))
	if err != nil {
		return err
	}
	fresh, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if fresh == 0 {
		_, err = tx.Exec("UPDATE lottery_known_members SET present=? WHERE chat=? AND uid=?", active(newMember), chat, uid)
		if err != nil {
			return err
		}
	}
	if fresh == 1 && !active(old) && active(newMember) {
		// The membership transition is the approval receipt even if the bot lost
		// the API response before it could persist the approval flag.
		link := str(obj(event["invite_link"])["invite_link"])
		_, err = tx.Exec(`UPDATE lottery_referrals SET credited=1 WHERE chat=? AND uid=? AND requested=1 AND credited=0
			AND EXISTS(SELECT 1 FROM verification WHERE uid=? AND kind='request' AND state='passed')
			AND (?='' OR EXISTS(SELECT 1 FROM lottery_invite_links WHERE lottery=lottery_referrals.lottery AND link=?))
			AND EXISTS(SELECT 1 FROM lotteries WHERE id=lottery_referrals.lottery AND `+activityOpen+`)`, chat, uid, uid, link, link, time.Now().Unix())
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (b *Bot) closeLotteryInviteLinks() error {
	var id, chat int64
	var link string
	now := time.Now().Unix()
	err := b.db.QueryRow(`SELECT l.id,l.chat,i.link FROM lottery_invite_links i JOIN lotteries l ON l.id=i.lottery
		WHERE l.chat=? AND l.state!='open' AND i.revoke_after<=? ORDER BY i.revoke_after, l.id LIMIT 1`, b.group, now).Scan(&id, &chat, &link)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	result, err := b.call("revokeChatInviteLink", M{"chat_id": chat, "invite_link": link})
	if err == nil && (str(obj(result)["invite_link"]) != link || !flag(obj(result)["is_revoked"])) {
		err = errors.New("Telegram did not confirm revocation of the requested invite link")
	}
	if err != nil && !telegramErrorIs(err, 400, "invite_hash_expired", "invite_hash_invalid", "invite link is revoked", "invite link is expired") {
		wait := time.Minute
		if verificationPermanent(err) {
			wait = 24 * time.Hour
		}
		retryAt := time.Now().Add(telegramRetryDelay(err, wait)).Unix()
		log.Printf("postponed invite cleanup for lottery %d", id)
		_, err = b.db.Exec("UPDATE lottery_invite_links SET revoke_after=? WHERE lottery=? AND link=?", retryAt, id, link)
		return err
	}
	_, err = b.db.Exec("DELETE FROM lottery_invite_links WHERE lottery=? AND link=?", id, link)
	return err
}
