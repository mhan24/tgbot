package main

import (
	"fmt"
	"strings"
	"time"
)

// Telegram numbers messages separately in every chat. Resolve replies and the
// publication boundary against the actual card in the chat that received the text.
func (s *lotteryStore) messageBoostDraws(group, chat, user, message, reply, now int64) ([]int64, error) {
	return s.ids(`WITH visible AS (
		SELECT id, CASE WHEN `+lotteryCardChatSQL+`=? THEN card ELSE
			(SELECT card FROM lottery_partners WHERE lottery=lotteries.id AND chat=? AND decision='yes') END AS source_card
		FROM lotteries WHERE chat=? AND `+activityOpen+` AND json_extract(options,'$.PointCost')>0
	)
	SELECT id FROM visible WHERE source_card>0 AND source_card<? AND (?=0 OR source_card=?)
	AND (?!=0 OR EXISTS(SELECT 1 FROM lottery_entries WHERE lottery=visible.id AND uid=?))
	LIMIT 2`, chat, chat, group, now, message, reply, reply, reply, user)
}

func (b *Bot) lotteryBoostMessage(msg M) (bool, error) {
	user, where := obj(msg["from"]), obj(msg["chat"])
	chat, uid, id := num(where["id"]), num(user["id"]), num(msg["message_id"])
	if strings.TrimSpace(str(msg["text"])) != "喜+1" || chat >= 0 || (where["type"] != "group" && where["type"] != "supergroup") ||
		uid <= 0 || uid == b.botID || id <= 0 || flag(user["is_bot"]) || msg["sender_chat"] != nil || msg["via_bot"] != nil ||
		msg["forward_origin"] != nil || msg["forward_date"] != nil || msg["external_reply"] != nil || msg["edit_date"] != nil || flag(msg["is_automatic_forward"]) {
		return false, nil
	}
	reply := obj(msg["reply_to_message"])
	card := num(reply["message_id"])
	if reply != nil && (card <= 0 || card >= id || reply["chat"] != nil && num(obj(reply["chat"])["id"]) != chat) {
		return true, nil
	}
	draws, err := b.lotteries.messageBoostDraws(b.group, chat, uid, id, card, time.Now().Unix())
	if err != nil || len(draws) == 0 {
		return true, err
	}
	say := func(text string) (bool, error) {
		_, err := b.send(chat, text, M{"reply_parameters": M{"message_id": id, "allow_sending_without_reply": true}, "disable_notification": true})
		return true, err
	}
	pending, err := b.verification.Pending(uid)
	if err != nil || pending {
		return true, err
	}
	member, err := b.member(b.group, uid)
	if err != nil {
		return true, err
	}
	if !active(member) {
		return true, nil
	}
	if len(draws) > 1 {
		return say("你参加了多场积分加权抽奖。请回复要加权的报名卡发送「喜+1」。")
	}
	r, err := b.lotteries.Get(b.group, draws[0])
	if err != nil {
		return true, err
	}
	message, err := b.lotteries.boost(r, uid, fmt.Sprintf("msg:%d:%d", chat, id), time.Now().Unix())
	if err != nil {
		return true, err
	}
	return say(fmt.Sprintf("抽奖 #%d：%s", r.ID, message))
}
