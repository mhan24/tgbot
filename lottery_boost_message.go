package main

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Telegram numbers messages separately in every chat. Resolve replies and the
// publication boundary against the actual card in the chat that received the text.
func (s *lotteryStore) messageBoostDraws(group, chat, user, message, reply, now int64) ([]int64, error) {
	return s.ids(`WITH visible AS (
		SELECT id,`+lotteryMessageCardSQL+` AS source_card
		FROM lotteries WHERE chat=? AND `+activityOpen+` AND json_extract(options,'$.PointCost')>0
	)
	SELECT id FROM visible WHERE source_card>0 AND source_card<? AND (?=0 OR source_card=?)
	AND (?!=0 OR EXISTS(SELECT 1 FROM lottery_entries WHERE lottery=visible.id AND uid=?))
	LIMIT 2`, chat, message, chat, chat, group, now, message, reply, reply, reply, user)
}

func (b *Bot) lotteryBoostMessage(msg M, keywordMatched bool) (bool, error) {
	user, where := obj(msg["from"]), obj(msg["chat"])
	chat, uid, id := num(where["id"]), num(user["id"]), num(msg["message_id"])
	if strings.TrimSpace(str(msg["text"])) != "喜+1" || chat >= 0 || (where["type"] != "group" && where["type"] != "supergroup") ||
		uid <= 0 || uid == b.botID || id <= 0 || msg["external_reply"] != nil || !originalLotteryMessage(msg) {
		return false, nil
	}
	reply := obj(msg["reply_to_message"])
	card := num(reply["message_id"])
	if reply != nil && (card <= 0 || card >= id || reply["chat"] != nil && num(obj(reply["chat"])["id"]) != chat) {
		return !keywordMatched, nil
	}
	say := func(text string) (bool, error) {
		_, err := b.send(chat, text, topicParams(msg), M{"reply_parameters": M{"message_id": id, "allow_sending_without_reply": true}, "disable_notification": true})
		return true, err
	}
	// A send failure or restart can replay a paid message after its draw closed.
	receipt := fmt.Sprintf("msg:%d:%d", chat, id)
	var paidDraw, cost int64
	var state string
	err := b.db.QueryRow(`SELECT l.id,json_extract(l.options,'$.PointCost'),l.state FROM lottery_point_spends p
		JOIN lotteries l ON l.id=p.lottery WHERE p.receipt=? AND p.uid=? AND l.chat=?`, receipt, uid, b.group).Scan(&paidDraw, &cost, &state)
	if err == nil {
		if state == "cancelled" {
			return say(fmt.Sprintf("抽奖 #%d 已取消，本次加权花费的 %d 积分已退回。", paidDraw, cost))
		}
		return say(fmt.Sprintf("抽奖 #%d：本次加权成功，已扣除 %d 积分。", paidDraw, cost))
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return true, err
	}
	if keywordMatched && reply == nil {
		return false, nil
	}
	draws, err := b.lotteries.messageBoostDraws(b.group, chat, uid, id, card, time.Now().Unix())
	if err != nil || len(draws) == 0 {
		return !keywordMatched, err
	}
	pending, err := b.verification.Pending(uid)
	if err != nil || pending {
		return true, err
	}
	present, err := b.activeMember(b.group, uid)
	if err != nil {
		return true, err
	}
	if !present {
		return true, nil
	}
	if len(draws) > 1 {
		return say("你参加了多场积分加权抽奖。请回复要加权的报名卡发送「喜+1」。")
	}
	r, err := b.lotteries.Get(b.group, draws[0])
	if err != nil {
		return true, err
	}
	message, err := b.lotteries.boost(r, uid, receipt, time.Now().Unix())
	if err != nil {
		return true, err
	}
	return say(fmt.Sprintf("抽奖 #%d：%s", r.ID, message))
}
