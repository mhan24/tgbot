package main

import (
	"database/sql"
	"errors"
	"fmt"
	"html"
	"log"
	"strconv"
	"strings"
	"time"
)

func (b *Bot) lotteryReply(chat int64, text string) error {
	_, err := b.send(chat, text)
	return err
}

func (b *Bot) lotteryCommand(msg M, command string, args []string) error {
	user := obj(msg["from"])
	uid := num(user["id"])
	chat := num(obj(msg["chat"])["id"])
	private := obj(msg["chat"])["type"] == "private"
	if uid <= 0 || flag(user["is_bot"]) || (private && uid != chat) || (!private && chat != b.group) {
		return nil
	}
	if command != "/winlist" || private {
		member, err := b.member(b.group, uid)
		if err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.Permanent() {
				return b.commandReply(msg, "无法确认你的群成员身份，请在目标群中使用此命令。")
			}
			return err
		}
		if command != "/winlist" && !isAdmin(member) {
			return b.commandReply(msg, "只有群主或管理员可以发起和取消抽奖。")
		}
		if !active(member) {
			return b.commandReply(msg, "请加入本群后再查询抽奖。")
		}
		if private && command == "/winlist" {
			pending, err := b.verification.Pending(uid)
			if err != nil {
				return err
			}
			if pending {
				return b.commandReply(msg, "请先完成入群验证。")
			}
		}
	}
	if command == "/create" {
		return b.createLottery(msg, chat, args)
	}
	if len(args) == 0 && msg["external_reply"] != nil {
		return b.commandReply(msg, "跨聊天或跨话题回复时，请在 "+command+" 后填写抽奖编号。")
	}
	if command == "/cancel" && len(args) == 0 {
		d, err := b.lotteries.Draft(chat, uid)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		reply := obj(msg["reply_to_message"])
		if err == nil && (reply == nil || num(reply["message_id"]) == d.Prompt) {
			if err := b.lotteries.CancelDraft(d); err != nil {
				return err
			}
			return b.commandReply(msg, "已放弃抽奖草稿。")
		}
	}

	var r lotteryRecord
	var err error
	switch {
	case len(args) == 1:
		id, parseErr := strconv.ParseInt(strings.TrimPrefix(args[0], "#"), 10, 64)
		if parseErr != nil || id <= 0 {
			return b.commandReply(msg, "请填写抽奖卡片上的数字编号。")
		}
		r, err = b.lotteries.Get(b.group, id)
	case len(args) == 0 && !private && msg["reply_to_message"] != nil:
		r, err = b.lotteries.ByCard(b.group, num(obj(msg["reply_to_message"])["message_id"]))
	case len(args) == 0 && command == "/winlist":
		r, err = b.lotteries.Latest(b.group)
	default:
		return b.commandReply(msg, "用 /winlist 编号 查询，或用 /cancel 编号 取消。")
	}
	if errors.Is(err, sql.ErrNoRows) {
		return b.commandReply(msg, "没有找到这场抽奖，请核对卡片上的编号。")
	}
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	if r.State == "open" && (command == "/cancel" || lotteryDue(r, now)) {
		r, err = b.finishLottery(r, command == "/cancel", now)
		if err != nil {
			return err
		}
		if lotteryDue(r, now) {
			return b.commandReply(msg, lotteryAvatarChecking)
		}
		if command == "/cancel" {
			if err := b.publishLottery(r); err != nil {
				return err
			}
		}
	}
	if command == "/winlist" {
		if r.State == "open" && !r.Awaiting && r.Card == 0 {
			return b.commandReply(msg, fmt.Sprintf("抽奖 #%d 的报名卡待发布，发出后开放报名。", r.ID))
		}
		return b.commandReply(msg, lotteryText(r))
	}
	if r.State == "drawn" {
		return b.commandReply(msg, fmt.Sprintf("抽奖 #%d 已开奖，可用 /winlist %d 查看。", r.ID, r.ID))
	}
	return b.commandReply(msg, fmt.Sprintf("抽奖 #%d 已取消。", r.ID))
}

func (b *Bot) createLottery(msg M, chat int64, args []string) error {
	var prize string
	var slots int
	var target int64
	if len(args) > 0 {
		var err error
		prize, slots, _, target, err = parseLottery(args, time.Now())
		if err != nil {
			return b.commandReply(msg, err.Error())
		}
	}
	d, err := b.lotteries.StartDraft(chat, num(obj(msg["from"])["id"]), num(msg["message_id"]))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || d.Prompt != 0 {
		return err
	}
	next := d
	if len(args) > 0 {
		next.Step, next.Prize, next.Slots, next.Condition, next.Mode = "pubgroup", prize, slots, args[0], "timed"
		if target > 0 {
			next.Mode = "count"
		}
	}
	return b.promptDraft(d, next, "")
}

func lotteryDue(r lotteryRecord, now int64) bool {
	return r.Card > 0 && !r.Awaiting && r.State == "open" && (r.Deadline > 0 && now >= r.Deadline || r.Target > 0 && int64(r.Count) >= r.Target || r.Options.CommentTarget > 0 && r.Comments >= r.Options.CommentTarget)
}

func (b *Bot) finishLottery(r lotteryRecord, cancel bool, now int64) (lotteryRecord, error) {
	if lotteryDue(r, now) {
		ready, err := b.checkLotteryAvatars(r, now)
		if err != nil || !ready {
			return r, err
		}
	}
	return b.lotteries.Finish(r.Chat, r.ID, cancel, now)
}

func (b *Bot) lotteryReceipt(q M, text string) error {
	// Telegram can expire a receipt after the underlying action already succeeded.
	if _, err := b.call("answerCallbackQuery", M{"callback_query_id": q["id"], "text": text}); err != nil {
		log.Printf("lottery callback receipt: %v", err)
	}
	return nil
}

func (b *Bot) lotteryCallback(q M) error {
	raw, ok := strings.CutPrefix(str(q["data"]), "lottery:join:")
	if !ok || str(q["id"]) == "" {
		return nil
	}
	answer := func(text string) error {
		return b.lotteryReceipt(q, text)
	}
	id, parseErr := strconv.ParseInt(raw, 10, 64)
	msg, user := obj(q["message"]), obj(q["from"])
	uid, card := num(user["id"]), num(msg["message_id"])
	chat := num(obj(msg["chat"])["id"])
	if parseErr != nil || id <= 0 || uid <= 0 || flag(user["is_bot"]) || uid == b.botID || card <= 0 {
		return answer("请打开这场抽奖的原报名卡。")
	}
	r, err := b.lotteries.Get(b.group, id)
	if errors.Is(err, sql.ErrNoRows) {
		return answer("请打开这场抽奖的原报名卡。")
	}
	if err != nil {
		return err
	}
	if chat != r.PublicationChat() || card != r.Card {
		ok, err := b.lotteries.PartnerCard(b.group, id, chat, card)
		if err != nil {
			return err
		}
		if !ok {
			return answer("请在已签署的群或频道原卡片上报名。")
		}
	}
	if r.State != "open" || r.Awaiting || lotteryDue(r, time.Now().Unix()) {
		return answer("报名已结束。可在原卡片查看结果，也可私聊机器人发送 /winlist 编号。")
	}
	if r.Keyword != "" {
		return answer("请在发布这场抽奖的群里发送卡片上的口令。")
	}
	pending, err := b.verification.Pending(uid)
	if err != nil {
		return err
	}
	if pending {
		return answer("请先完成入群验证，再回来报名。")
	}
	result, err := b.joinLotteryMember(r, user)
	if result == "unavailable" {
		return answer("暂时无法确认群成员身份，请稍后再试。")
	}
	if err != nil {
		return err
	}
	switch result {
	case "ineligible":
		return answer("请先加入主群，再回来报名。")
	case "joined":
		return answer("报名成功！开奖后，机器人会在这里发消息公布结果。")
	case "duplicate":
		return answer("你已经报名了，每人只有一个名额。")
	case "closed":
		return answer("报名已结束。可在原卡片查看结果，也可私聊机器人发送 /winlist 编号。")
	default:
		return answer(result)
	}
}

func (b *Bot) joinLotteryMember(r lotteryRecord, user M) (string, error) {
	uid := num(user["id"])
	present, err := b.activeMember(r.Chat, uid)
	if err != nil {
		return "unavailable", err
	}
	if !present {
		return "ineligible", nil
	}
	if r.Options.RequireChannel {
		subscribed, err := b.activeMember(b.channel, uid)
		if err != nil {
			return "unavailable", err
		}
		if !subscribed {
			return "请先关注主群关联频道后再报名。", nil
		}
	}
	if r.Options.MinMessages > 0 || r.Options.MinPoints > 0 || r.Options.MinInvites > 0 {
		if missing, err := b.lotteries.ActivityRequirement(r, uid); missing != "" || err != nil {
			return missing, err
		}
	}
	name := strings.TrimSpace(str(user["first_name"]) + " " + str(user["last_name"]))
	if name == "" {
		name = str(user["username"])
	}
	return b.lotteries.Join(r.Chat, r.ID, uid, clipRunes(name, 64), time.Now().Unix())
}

func originalLotteryMessage(msg M) bool {
	return msg["sender_chat"] == nil && msg["via_bot"] == nil && msg["edit_date"] == nil &&
		!forwardedMessage(msg) && !flag(obj(msg["from"])["is_bot"])
}

func (b *Bot) matchLotteryKeyword(msg M) (lotteryRecord, error) {
	chat, user := obj(msg["chat"]), obj(msg["from"])
	where, uid, message := num(chat["id"]), num(user["id"]), num(msg["message_id"])
	keyword, err := lotteryKeyword(str(msg["text"]))
	if err != nil || !originalLotteryMessage(msg) || where >= 0 || uid <= 0 || uid == b.botID || message <= 0 ||
		(where != b.group && chat["type"] != "group" && chat["type"] != "supergroup") {
		return lotteryRecord{}, nil
	}
	r, err := b.lotteries.ByKeyword(b.group, where, message, keyword, time.Now().Unix())
	if errors.Is(err, sql.ErrNoRows) {
		return lotteryRecord{}, nil
	}
	return r, err
}

func (b *Bot) lotteryPlayMessage(msg M, keyword lotteryRecord) (bool, error) {
	if handled, err := b.lotteryBoostMessage(msg, keyword.ID != 0); handled || err != nil {
		return handled, err
	}
	if keyword.ID == 0 {
		return false, nil
	}
	pending, err := b.verification.Pending(num(obj(msg["from"])["id"]))
	if err != nil || pending {
		return true, err
	}
	return true, b.lotteryKeywordEntry(keyword, msg)
}

func (b *Bot) lotteryKeywordEntry(r lotteryRecord, msg M) error {
	status, err := b.joinLotteryMember(r, obj(msg["from"]))
	if err == nil && status == "joined" {
		// A chat may disable reactions. The ticket is already saved in SQLite.
		_, _ = b.api.Call("setMessageReaction", M{"chat_id": num(obj(msg["chat"])["id"]), "message_id": msg["message_id"], "reaction": []M{{"type": "emoji", "emoji": "👍"}}})
	} else if err == nil && status != "closed" && status != "duplicate" && status != "ineligible" {
		_, err = b.send(num(obj(msg["chat"])["id"]), status, M{"reply_parameters": M{"message_id": msg["message_id"], "allow_sending_without_reply": true}})
	}
	return err
}

func (b *Bot) publishLottery(r lotteryRecord) error {
	if r.Awaiting || r.State == "cancelled" && r.Card == 0 {
		return nil
	}
	chat := r.PublicationChat()
	var limited bool
	if err := b.db.QueryRow("SELECT EXISTS(SELECT 1 FROM lottery_card_limits WHERE chat=? AND retry_at>unixepoch())", chat).Scan(&limited); err != nil {
		return err
	}
	if limited {
		return b.reportLotteryPublication(r, true)
	}
	err := b.sendLotteryCard(r)
	failed := err != nil
	var api *APIError
	if errors.As(err, &api) && (api.chatUnavailable() || api.Code == 429) {
		minimum := 5 * time.Second
		if api.chatUnavailable() {
			minimum = 5 * time.Minute
			log.Printf("lottery %d publication to %d: %v", r.ID, chat, err)
		}
		err = b.lotteries.delayCards(chat, time.Now().Add(telegramRetryDelay(err, minimum)).Unix())
	}
	return errors.Join(err, b.reportLotteryPublication(r, failed))
}

func (b *Bot) sendLotteryCard(r lotteryRecord) error {
	text, keyboard := lotteryText(r), b.lotteryMarkup(r)
	chat := r.PublicationChat()
	if chat != b.group {
		text += "\n\n报名须为主群成员：" + html.EscapeString(b.groupLabel)
	}
	if r.Card != 0 {
		_, err := b.call("editMessageText", M{"chat_id": chat, "message_id": r.Card, "parse_mode": "HTML", "text": text, "reply_markup": keyboard})
		if err == nil || telegramEditError(err, "message is not modified") {
			return b.lotteries.Published(r.Chat, r.ID, r.State, r.Count)
		}
		if !telegramEditError(err, "message to edit not found", "message can't be edited") {
			return err
		}
	}
	card, err := b.send(chat, text, M{"reply_markup": keyboard})
	if err != nil {
		return err
	}
	sentAt := num(card["date"])
	if sentAt <= 0 {
		sentAt = time.Now().Unix()
	}
	if err = b.lotteries.ReplaceCard(r.Chat, r.ID, r.Card, num(card["message_id"]), sentAt); err != nil {
		return err
	}
	return b.lotteries.Published(r.Chat, r.ID, r.State, r.Count)
}

func (b *Bot) lotteryTick() error {
	now := time.Now().Unix()
	ids, err := b.lotteries.Due(b.group, now, b.lastLotteryChecked)
	if err != nil {
		return err
	}
	var firstErr error
	// Resume at the next draw if checking profiles consumes this tick's budget.
	checkUntil := time.Now().Add(3 * time.Second)
	for _, id := range ids {
		b.lastLotteryChecked = id
		r, err := b.lotteries.Get(b.group, id)
		if err == nil {
			_, err = b.finishLottery(r, false, now)
		}
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("lottery %d draw: %w", id, err)
		}
		if time.Now().After(checkUntil) {
			break
		}
	}
	ids, err = b.lotteries.Dirty(b.group)
	if err != nil {
		return err
	}
	for _, id := range ids {
		r, err := b.lotteries.Get(b.group, id)
		if err == nil {
			err = b.publishLottery(r)
		}
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("lottery %d publication: %w", id, err)
		}
	}
	return errors.Join(firstErr, b.syncLotteryPartners(), b.syncLotteryAnnouncements(), b.syncLotteryPins(), b.closeLotteryInviteLinks())
}
