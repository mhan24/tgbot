package main

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Enqueue in the same transaction that binds the Telegram message. Replacing a
// deleted card resets its receipt without disturbing any other pinned messages.
const lotteryPinSchema = `
CREATE TABLE IF NOT EXISTS lottery_pins (
	lottery INTEGER NOT NULL REFERENCES lotteries(id),
	chat INTEGER NOT NULL,
	card INTEGER NOT NULL,
	pinned INTEGER NOT NULL DEFAULT 0,
	retry_at INTEGER NOT NULL DEFAULT 0,
	problem TEXT NOT NULL DEFAULT '',
	reported TEXT NOT NULL DEFAULT '',
	report_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(lottery,chat)
);
CREATE INDEX IF NOT EXISTS lottery_pin_due ON lottery_pins(retry_at) WHERE pinned=0;
CREATE INDEX IF NOT EXISTS lottery_pin_reports ON lottery_pins(report_at) WHERE problem!=reported;
CREATE TRIGGER IF NOT EXISTS lottery_pin_anchor AFTER UPDATE OF card ON lotteries
WHEN NEW.card>0 AND NEW.card!=OLD.card AND NEW.state='open' AND NEW.awaiting=0
AND json_extract(NEW.options,'$.Pin')=1
BEGIN
	INSERT INTO lottery_pins(lottery,chat,card)
	SELECT id,` + lotteryCardChatSQL + `,card FROM lotteries WHERE id=NEW.id
	ON CONFLICT(lottery,chat) DO UPDATE SET card=excluded.card,pinned=0,retry_at=0,problem=reported,report_at=0 WHERE lottery_pins.card!=excluded.card;
END;
CREATE TRIGGER IF NOT EXISTS lottery_pin_copy AFTER UPDATE OF card ON lottery_partners
WHEN NEW.card>0 AND NEW.card!=OLD.card AND NEW.decision='yes' AND EXISTS(
	SELECT 1 FROM lotteries WHERE id=NEW.lottery AND state='open' AND awaiting=0 AND json_extract(options,'$.Pin')=1
)
BEGIN
	INSERT INTO lottery_pins(lottery,chat,card) VALUES(NEW.lottery,NEW.chat,NEW.card)
	ON CONFLICT(lottery,chat) DO UPDATE SET card=excluded.card,pinned=0,retry_at=0,problem=reported,report_at=0 WHERE lottery_pins.card!=excluded.card;
END;
`

func (b *Bot) validateLotteryPin(chat int64) error {
	info, err := b.call("getChat", M{"chat_id": chat})
	if err != nil {
		return fmt.Errorf("暂时无法读取目标 %d 的置顶权限，请检查机器人是否已加入，再重试。", chat)
	}
	kind := str(obj(info)["type"])
	if num(obj(info)["id"]) != chat || flag(obj(info)["is_direct_messages"]) || (kind != "group" && kind != "supergroup" && kind != "channel") {
		return fmt.Errorf("目标 %d 须为群或频道，才能置顶报名卡。", chat)
	}
	member, err := b.member(chat, b.botID)
	if err != nil {
		return fmt.Errorf("暂时无法核对机器人在 %d 的管理员权限，请重试。", chat)
	}
	return lotteryPinPermission(chat, kind, member)
}

func lotteryPinPermission(chat int64, kind string, member M) error {
	if member["status"] == "creator" {
		return nil
	}
	if kind == "channel" {
		if !isAdmin(member) || !flag(member["can_edit_messages"]) {
			return fmt.Errorf("请在频道 %d 授予机器人管理员的「编辑消息」权限，以便置顶报名卡。", chat)
		}
	} else if !isAdmin(member) || !flag(member["can_pin_messages"]) {
		return fmt.Errorf("请在群 %d 授予机器人管理员的「置顶消息」权限，以便置顶报名卡。", chat)
	}
	return nil
}

func (b *Bot) syncLotteryPins() error {
	const batch = 8
	for range batch {
		now := time.Now().Unix()
		var lottery, chat, card int64
		err := b.db.QueryRow(`UPDATE lottery_pins SET retry_at=? WHERE rowid=(
			SELECT p.rowid FROM lottery_pins p WHERE p.pinned=0 AND p.retry_at<=?
			AND EXISTS (SELECT 1 FROM lotteries WHERE id=p.lottery AND chat=? AND `+activityOpen+`)
			AND NOT EXISTS (SELECT 1 FROM lottery_card_limits WHERE chat=p.chat AND retry_at>unixepoch())
			ORDER BY p.retry_at,p.rowid LIMIT 1) RETURNING lottery,chat,card`,
			now+60, now, b.group, now).Scan(&lottery, &chat, &card)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		// Persist the server's retry_after instead of sleeping in the update loop.
		result, pinErr := b.api.Call("pinChatMessage", M{"chat_id": chat, "message_id": card, "disable_notification": true})
		done := pinErr == nil && flag(result) || telegramEditError(pinErr, "message is already pinned", "message is not modified", "chat_not_modified")
		problem := ""
		retry := int64(0)
		if !done {
			problem = "Telegram 暂未完成置顶，机器人会在活动期间重试。"
			delay := 30
			var api *APIError
			if errors.As(pinErr, &api) {
				if api.Permanent() {
					delay = 300
					problem = "请核对卡片是否还在，并检查机器人的管理员权限：群需要「置顶消息」，频道需要「编辑消息」。活动期间会自动重试。"
				}
				delay = max(delay, api.RetryAfter)
			}
			retry = time.Now().Unix() + int64(delay)
			if api != nil && api.Code == 429 {
				if err := b.lotteries.delayCards(chat, retry); err != nil {
					return err
				}
			}
		}
		if telegramEditError(pinErr, "message to pin not found") {
			// The normal publication loop will edit the missing card, then replace it.
			if _, err = b.db.Exec("UPDATE lotteries SET shown_count=-1 WHERE id=? AND "+lotteryCardChatSQL+"=? AND card=?", lottery, chat, card); err != nil {
				return err
			}
			if _, err = b.db.Exec("UPDATE lottery_partners SET digest='' WHERE lottery=? AND chat=? AND card=?", lottery, chat, card); err != nil {
				return err
			}
			problem = "原报名卡已删除，机器人会重新发布并置顶。"
		}
		if _, err = b.db.Exec(`UPDATE lottery_pins SET pinned=?,retry_at=?,problem=? WHERE lottery=? AND chat=? AND card=?`, done, retry, problem, lottery, chat, card); err != nil {
			return err
		}
	}
	for range batch {
		now := time.Now().Unix()
		var lottery, chat, card, origin, source int64
		var problem string
		err := b.db.QueryRow(`UPDATE lottery_pins SET report_at=? WHERE rowid=(
			SELECT p.rowid FROM lottery_pins p
			JOIN (SELECT id,source_chat FROM lotteries WHERE chat=? AND `+activityOpen+`) l ON l.id=p.lottery
			WHERE p.problem!=p.reported AND p.report_at<=?
			AND NOT EXISTS (SELECT 1 FROM lottery_card_limits WHERE chat=l.source_chat AND retry_at>unixepoch())
			ORDER BY p.report_at,p.rowid LIMIT 1)
			RETURNING lottery,chat,card,problem,(SELECT source_chat FROM lotteries WHERE id=lottery_pins.lottery),
			(SELECT source FROM lotteries WHERE id=lottery_pins.lottery)`, now+60, b.group, now, now).Scan(&lottery, &chat, &card, &problem, &origin, &source)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		text := fmt.Sprintf("抽奖 #%d 的报名卡已在 %d 成功置顶。", lottery, chat)
		if problem != "" {
			text = fmt.Sprintf("抽奖 #%d 的报名卡已发到 %d，置顶尚未成功。%s", lottery, chat, problem)
		}
		_, err = b.send(origin, text, M{"disable_notification": true, "reply_parameters": M{"message_id": source, "allow_sending_without_reply": true}})
		if err != nil {
			delay := 60
			var api *APIError
			if errors.As(err, &api) {
				if api.Permanent() {
					delay = 3600
				}
				delay = max(delay, api.RetryAfter)
			}
			retryAt := time.Now().Unix() + int64(delay)
			if api != nil && api.Code == 429 {
				if err := b.lotteries.delayCards(origin, retryAt); err != nil {
					return err
				}
			}
			_, err = b.db.Exec("UPDATE lottery_pins SET report_at=? WHERE lottery=? AND chat=? AND card=?", retryAt, lottery, chat, card)
		} else {
			_, err = b.db.Exec("UPDATE lottery_pins SET reported=?,report_at=0 WHERE lottery=? AND chat=? AND card=?", problem, lottery, chat, card)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
