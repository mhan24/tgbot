package main

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"
)

const lotteryPartnerSchema = `
CREATE TABLE IF NOT EXISTS lottery_signings (
	lottery INTEGER PRIMARY KEY REFERENCES lotteries(id),
	duration INTEGER NOT NULL,
	preview INTEGER NOT NULL,
	expires INTEGER NOT NULL,
	revision INTEGER NOT NULL DEFAULT 1,
	shown INTEGER NOT NULL DEFAULT 0,
	shown_state TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS lottery_partners (
	lottery INTEGER NOT NULL REFERENCES lotteries(id),
	chat INTEGER NOT NULL,
	token TEXT NOT NULL UNIQUE,
	decision TEXT NOT NULL DEFAULT '',
	signer INTEGER NOT NULL DEFAULT 0,
	card INTEGER NOT NULL DEFAULT 0,
	digest TEXT NOT NULL DEFAULT '',
	done INTEGER NOT NULL DEFAULT 0,
	problem INTEGER NOT NULL DEFAULT 0,
	retry_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(lottery,chat)
);
CREATE INDEX IF NOT EXISTS lottery_partner_queue ON lottery_partners(retry_at,lottery) WHERE decision='yes' AND done=0;
CREATE TRIGGER IF NOT EXISTS lottery_partner_notice AFTER UPDATE OF card,problem ON lottery_partners
WHEN (OLD.card=0)!=(NEW.card=0) OR OLD.problem!=NEW.problem
BEGIN UPDATE lottery_signings SET revision=revision+1 WHERE lottery=NEW.lottery; END;
CREATE TRIGGER IF NOT EXISTS lottery_anchor_notice AFTER UPDATE OF card ON lotteries
WHEN NEW.card>0 AND NEW.card!=OLD.card AND json_extract(NEW.options,'$.PublishSet')
BEGIN
 UPDATE lottery_partners SET card=NEW.card,done=1,problem=0 WHERE lottery=NEW.id AND decision='yes' AND
 chat=coalesce(nullif(json_extract(NEW.options,'$.PublishChat'),0),json_extract(NEW.options,'$.PublishChannel'));
END;
`

func (b *Bot) partnerChat(ref any) (M, error) {
	chat, err := b.lotteryPublishChat(ref, "")
	if err != nil {
		return nil, err
	}
	if num(chat["id"]) == b.group {
		return nil, errors.New("请选择主群以外的群或频道。")
	}
	return chat, nil
}

func (b *Bot) resolveLotteryPartners(value string) ([]int64, error) {
	fields := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == '，' || r == '\n' || r == ' ' || r == '\t' || r == '\r' })
	if len(fields) == 0 || len(fields) > 5 {
		return nil, errors.New("请填写 1 到 5 个群或频道的链接、数字 ID 或 @用户名。")
	}
	seen := make(map[int64]bool)
	var ids []int64
	for _, field := range fields {
		ref, err := lotteryChatAddress(field)
		if err != nil {
			return nil, err
		}
		chat, err := b.partnerChat(ref)
		if err != nil {
			return nil, err
		}
		id := num(chat["id"])
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (b *Bot) partnerApprovalText(r lotteryRecord) (string, error) {
	rows, err := b.db.Query("SELECT chat,token,decision,card,problem FROM lottery_partners WHERE lottery=? ORDER BY chat", r.ID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var text strings.Builder
	text.WriteString(lotteryPublicationStatus(r))
	for rows.Next() {
		var chat int64
		var token, decision string
		var card int64
		var problem bool
		if err := rows.Scan(&chat, &token, &decision, &card, &problem); err != nil {
			return "", err
		}
		label := strconv.FormatInt(chat, 10)
		switch {
		case chat == r.Options.PublishChat && r.Options.PublishChatLabel != "":
			label = r.Options.PublishChatLabel
		case chat == r.Options.PublishChannel && r.Options.PublishChannelLabel != "":
			label = r.Options.PublishChannelLabel
		}
		switch decision {
		case "yes":
			status := "已同意"
			if problem {
				status = "卡片同步失败，稍后自动重试"
			} else if card > 0 {
				status = "已发布"
			}
			fmt.Fprintf(&text, "\n\n%s %s", label, status)
		case "no":
			fmt.Fprintf(&text, "\n\n%s 已拒绝", label)
		default:
			if r.Awaiting && r.State == "open" {
				fmt.Fprintf(&text, "\n\n%s 待会签\nhttps://t.me/%s?start=sign_%s", label, b.username, token)
			}
		}
	}
	return text.String(), rows.Err()
}

type partnerRequest struct {
	lottery, chat, duration int64
}

func (b *Bot) signingRequest(token string) (partnerRequest, error) {
	var p partnerRequest
	err := b.db.QueryRow(`SELECT p.lottery,p.chat,s.duration FROM lottery_partners p
		JOIN lotteries l ON l.id=p.lottery JOIN lottery_signings s ON s.lottery=p.lottery
		WHERE p.token=? AND l.chat=? AND l.awaiting=1 AND l.state='open'
		AND p.decision='' AND s.expires>unixepoch()`, token, b.group).Scan(&p.lottery, &p.chat, &p.duration)
	return p, err
}

const stalePartnerRequest = "这份会签已处理、已取消或已过期。"

func (b *Bot) partnerStart(msg M, payload string) error {
	user, chat := obj(msg["from"]), obj(msg["chat"])
	uid := num(user["id"])
	if uid <= 0 || flag(user["is_bot"]) || chat["type"] != "private" || num(chat["id"]) != uid {
		return nil
	}
	token, ok := strings.CutPrefix(payload, "sign_")
	if !ok {
		return nil
	}
	p, err := b.signingRequest(token)
	if errors.Is(err, sql.ErrNoRows) {
		return b.lotteryReply(uid, stalePartnerRequest)
	}
	if err != nil {
		return err
	}
	member, err := b.member(p.chat, uid)
	if err != nil {
		return b.lotteryReply(uid, "暂时无法核实你的管理员身份，请检查机器人权限后重新打开链接。")
	}
	if !isAdmin(member) {
		return b.lotteryReply(uid, "只有这个目标群或频道的管理员可以查看和签署。")
	}
	target, err := b.partnerChat(p.chat)
	if err != nil {
		return b.lotteryReply(uid, html.EscapeString(err.Error()))
	}
	r, err := b.lotteries.Get(b.group, p.lottery)
	if err != nil {
		return err
	}
	title := html.EscapeString(str(target["title"]))
	text := fmt.Sprintf("<b>联合发布会签</b>\n目标：%s（%d）\n主群：%s（%d）\n\n%s", title, p.chat, html.EscapeString(b.groupLabel), b.group, lotteryText(r))
	text += "\n发布位置：" + lotteryPartnerList(r.publicationTargets())
	if r.Options.Pin {
		text += "\n报名卡发布后会在所选位置置顶。"
	}
	if p.duration > 0 {
		text += fmt.Sprintf("\n报名卡发布 %d 分钟后开奖。", p.duration/60)
	}
	text += "\n\n同意后，机器人会在这里发布报名卡，并在开奖时发消息公布结果。任何一方拒绝都会取消本场抽奖。"
	_, err = b.send(uid, text, M{"reply_markup": M{"inline_keyboard": [][]M{{{"text": "同意联合发布", "callback_data": "sign:yes:" + token}, {"text": "拒绝发布", "callback_data": "sign:no:" + token}}}}})
	return err
}

func (b *Bot) partnerCallback(q M) error {
	msg, user := obj(q["message"]), obj(q["from"])
	uid := num(user["id"])
	data := strings.Split(str(q["data"]), ":")
	if str(q["id"]) == "" {
		return nil
	}
	if uid <= 0 || flag(user["is_bot"]) || num(obj(msg["chat"])["id"]) != uid || obj(msg["chat"])["type"] != "private" || len(data) != 3 || data[0] != "sign" || (data[1] != "yes" && data[1] != "no") {
		return b.lotteryReceipt(q, "请在自己的机器人私聊中会签。")
	}
	p, err := b.signingRequest(data[2])
	if errors.Is(err, sql.ErrNoRows) {
		return b.lotteryReceipt(q, stalePartnerRequest)
	}
	if err != nil {
		return err
	}
	member, err := b.member(p.chat, uid)
	if err != nil {
		return b.lotteryReceipt(q, "暂时无法核实管理员身份，请稍后再试。")
	}
	if !isAdmin(member) {
		return b.lotteryReceipt(q, "请使用目标群或频道的管理员账号。")
	}
	// A removed bot can still accept a refusal. Consent requires current posting rights.
	if data[1] == "yes" {
		target, err := b.partnerChat(p.chat)
		if err != nil {
			return b.lotteryReceipt(q, err.Error())
		}
		r, err := b.lotteries.Get(b.group, p.lottery)
		if err != nil {
			return err
		}
		if !canAuthorizeLottery(member, target["type"] == "channel", r.Options.Pin) {
			return b.lotteryReceipt(q, "请由有权发布本场报名卡的管理员签署。若选择置顶，还需要该群的置顶权限或频道的编辑消息权限。")
		}
		if r.Options.Pin {
			if err = b.validateLotteryPin(p.chat); err != nil {
				return b.lotteryReceipt(q, err.Error())
			}
		}
	}
	err = b.lotteries.signPartner(b.group, p, data[2], uid, data[1], time.Now().Unix())
	if errors.Is(err, sql.ErrNoRows) {
		return b.lotteryReceipt(q, stalePartnerRequest)
	}
	if err != nil {
		return err
	}
	text := "已同意联合发布"
	if data[1] == "no" {
		text = "已拒绝发布，本场抽奖已取消"
	}
	b.lotteryReceipt(q, text)
	return b.closeDraftPrompt(lotteryDraft{Chat: uid, Prompt: num(msg["message_id"])}, fmt.Sprintf("抽奖 #%d：%s。", p.lottery, text))
}

func (s *lotteryStore) signPartner(group int64, p partnerRequest, token string, uid int64, decision string, now int64) error {
	if uid <= 0 || (decision != "yes" && decision != "no") {
		return sql.ErrNoRows
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRow(`UPDATE lottery_partners SET decision=?,signer=? WHERE token=? AND chat=? AND lottery=? AND decision=''
		AND EXISTS(SELECT 1 FROM lotteries l JOIN lottery_signings s ON s.lottery=l.id
		WHERE l.id=lottery_partners.lottery AND l.chat=? AND l.awaiting=1 AND l.state='open' AND s.expires>?)
		RETURNING lottery`, decision, uid, token, p.chat, p.lottery, group, now).Scan(&id)
	if err != nil {
		return err
	}
	if decision == "no" {
		_, err = tx.Exec("UPDATE lotteries SET awaiting=0,state='cancelled' WHERE id=?", id)
	} else {
		_, err = tx.Exec(`UPDATE lotteries SET awaiting=0 WHERE id=?
			AND NOT EXISTS(SELECT 1 FROM lottery_partners WHERE lottery=? AND decision!='yes')`, id, id)
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE lottery_signings SET revision=revision+1 WHERE lottery=?", id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *lotteryStore) PartnerCard(group, id, chat, card int64) (bool, error) {
	var ok bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM lottery_partners p JOIN lotteries l ON l.id=p.lottery
		WHERE l.chat=? AND l.awaiting=0 AND l.card>0 AND p.lottery=? AND p.chat=? AND p.card=? AND p.card>0 AND p.decision='yes')`, group, id, chat, card).Scan(&ok)
	return ok, err
}

func (b *Bot) partnerKeywordMessage(msg M) (bool, error) {
	chat, user := obj(msg["chat"]), obj(msg["from"])
	id, uid := num(chat["id"]), num(user["id"])
	if id >= 0 || id == b.group || uid <= 0 || uid == b.botID || !originalLotteryMessage(msg) ||
		(chat["type"] != "supergroup" && chat["type"] != "group") {
		return false, nil
	}
	keyword, err := lotteryKeyword(str(msg["text"]))
	if err != nil {
		return false, nil
	}
	r, err := b.lotteries.ByKeyword(b.group, keyword, time.Now().Unix())
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var eligible bool
	err = b.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM lottery_partners WHERE lottery=? AND chat=? AND decision='yes' AND card>0 AND card<?)`,
		r.ID, id, num(msg["message_id"])).Scan(&eligible)
	if err != nil || !eligible {
		return false, err
	}
	pending, err := b.verification.Pending(uid)
	if err != nil || pending {
		return true, err
	}
	return true, b.lotteryKeywordEntry(r, msg)
}

type partnerDelivery struct {
	chat, card int64
	digest     string
}

func telegramEditError(err error, descriptions ...string) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 400 {
		return false
	}
	for _, description := range descriptions {
		if strings.Contains(strings.ToLower(apiErr.Description), description) {
			return true
		}
	}
	return false
}

func (b *Bot) partnerCardText(r lotteryRecord) string {
	text := lotteryText(r)
	if r.State == "open" {
		if link := lotteryCardLink(r.PublicationChat(), r.Card); link != "" {
			text += fmt.Sprintf("\n\n报名者须为主群成员。<a href=\"%s\">查看首发报名卡</a>", link)
		} else {
			text += "\n\n报名者须为主群成员。"
		}
	}
	return text
}

func (b *Bot) updatePartnerCard(r lotteryRecord, p partnerDelivery) error {
	if r.State == "cancelled" && p.card == 0 {
		_, err := b.db.Exec("UPDATE lottery_partners SET done=1,problem=0,retry_at=0 WHERE lottery=? AND chat=? AND card=0", r.ID, p.chat)
		return err
	}
	body := b.partnerCardText(r)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	if p.digest == digest && p.card > 0 {
		return nil
	}
	card := p.card
	keyboard := b.lotteryMarkup(r)
	if card > 0 {
		_, err := b.call("editMessageText", M{"chat_id": p.chat, "message_id": card, "text": body, "parse_mode": "HTML", "reply_markup": keyboard})
		switch {
		case err == nil, telegramEditError(err, "message is not modified"):
		case telegramEditError(err, "message to edit not found", "message can't be edited"):
			card = 0
		default:
			return err
		}
	}
	if card == 0 {
		message, err := b.send(p.chat, body, M{"reply_markup": keyboard})
		if err != nil {
			return err
		}
		card = num(message["message_id"])
		if card <= 0 {
			return errors.New("Telegram returned no partner card message ID")
		}
	}
	_, err := b.db.Exec(`UPDATE lottery_partners SET card=?,digest=?,done=?,problem=0,retry_at=0 WHERE lottery=? AND chat=? AND card=?`,
		card, digest, r.State != "open", r.ID, p.chat, p.card)
	return err
}

func (b *Bot) syncPartnerCards(r lotteryRecord, now int64) error {
	rows, err := b.db.Query(`SELECT chat,card,digest FROM lottery_partners AS p WHERE lottery=? AND decision='yes' AND done=0 AND retry_at<=?
		AND NOT EXISTS(SELECT 1 FROM lottery_card_limits c WHERE c.chat=p.chat AND c.retry_at>?) ORDER BY chat`, r.ID, now, now)
	if err != nil {
		return err
	}
	var partners []partnerDelivery
	for rows.Next() {
		var p partnerDelivery
		if err := rows.Scan(&p.chat, &p.card, &p.digest); err != nil {
			rows.Close()
			return err
		}
		partners = append(partners, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var first error
	for _, p := range partners {
		if err := b.updatePartnerCard(r, p); err != nil {
			var api *APIError
			if errors.As(err, &api) {
				wait := max(api.RetryAfter, 30)
				if api.Permanent() {
					wait = max(wait, 300)
				}
				retryAt := time.Now().Unix() + int64(wait)
				if api.Code == 429 {
					err = b.lotteries.delayCards(p.chat, retryAt)
				}
				_, saveErr := b.db.Exec("UPDATE lottery_partners SET retry_at=?,problem=1 WHERE lottery=? AND chat=?", retryAt, r.ID, p.chat)
				err = errors.Join(err, saveErr)
			}
			if first == nil {
				first = err
			}
		}
	}
	return first
}

func (b *Bot) syncPartnerNotice(r lotteryRecord) error {
	var rev, prompt int64
	err := b.db.QueryRow(`SELECT revision,preview FROM lottery_signings WHERE lottery=? AND (shown!=revision OR shown_state!=?)
		AND NOT EXISTS(SELECT 1 FROM lottery_card_limits WHERE chat=? AND retry_at>unixepoch())`, r.ID, r.State, r.SourceChat).Scan(&rev, &prompt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	body, err := b.partnerApprovalText(r)
	if err != nil {
		return err
	}
	_, err = b.call("editMessageText", M{"chat_id": r.SourceChat, "message_id": prompt, "text": body, "link_preview_options": M{"is_disabled": true}})
	if err != nil && !telegramEditError(err, "message is not modified", "message to edit not found", "message can't be edited") {
		var api *APIError
		if !errors.As(err, &api) {
			return err
		}
		if api.Code == 429 {
			return b.lotteries.delayCards(r.SourceChat, time.Now().Add(telegramRetryDelay(err, 5*time.Second)).Unix())
		}
		if api.Code != 403 {
			return err
		}
	}
	_, err = b.db.Exec("UPDATE lottery_signings SET shown=?,shown_state=? WHERE lottery=?", rev, r.State, r.ID)
	return err
}

// Each destination records its own receipt so retries can skip acknowledged copies.
func (b *Bot) syncLotteryPartners() error {
	now := time.Now().Unix()
	_, err := b.db.Exec(`UPDATE lotteries SET awaiting=0,state='cancelled' WHERE chat=? AND awaiting=1 AND state='open'
		AND id IN (SELECT lottery FROM lottery_signings WHERE expires<=?)`, b.group, now)
	if err != nil {
		return err
	}
	ids, err := b.lotteries.ids(`SELECT s.lottery FROM lottery_signings s JOIN lotteries l ON l.id=s.lottery
		WHERE l.chat=? AND (s.shown!=s.revision OR s.shown_state!=l.state)
		AND NOT EXISTS(SELECT 1 FROM lottery_card_limits WHERE chat=l.source_chat AND retry_at>?)`, b.group, now)
	if err != nil {
		return err
	}
	var first error
	for _, id := range ids {
		r, err := b.lotteries.Get(b.group, id)
		if err == nil {
			err = b.syncPartnerNotice(r)
		}
		if err != nil && first == nil {
			first = err
		}
	}
	ids, err = b.lotteries.ids(`SELECT DISTINCT p.lottery FROM lottery_partners p JOIN lotteries l ON l.id=p.lottery
		WHERE l.chat=? AND l.card>0 AND l.awaiting=0 AND p.decision='yes' AND p.done=0 AND p.retry_at<=?`, b.group, now)
	if err != nil {
		return errors.Join(first, err)
	}
	for _, id := range ids {
		r, err := b.lotteries.Get(b.group, id)
		if err == nil {
			err = b.syncPartnerCards(r, now)
		}
		if err != nil && first == nil {
			first = err
		}
	}
	return first
}
