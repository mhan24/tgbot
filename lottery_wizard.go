package main

import (
	"database/sql"
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"
)

const draftButtonPrefix = "lottery:draft:"

func draftButton(label, action string) M {
	return M{"text": label, "callback_data": draftButtonPrefix + action}
}

func (b *Bot) promptDraft(old, next lotteryDraft, hint string) error {
	var text, example string
	var buttons [][]M
	switch next.Step {
	case "prize":
		text, example = "想抽什么奖品？请发奖品名称。\n随时发送 /cancel 可放弃草稿。", "月卡"
	case "slots":
		text, example = "要抽几位中奖者？请输入 1 到 20 之间的整数。", "2"
	case "entry":
		text = "成员怎么报名？"
		buttons = [][]M{{draftButton("按钮报名", "button"), draftButton("口令报名", "keyword")}, {draftButton("放弃草稿", "discard")}}
	case "keyword":
		text, example = "请发一个报名口令。成员在群里单独发送这句口令即可报名。", "好运来"
	case "mode":
		text = "什么时候开奖？"
		buttons = [][]M{{draftButton("定时开奖", "timed"), draftButton("满员开奖", "count")}, {draftButton("放弃草稿", "discard")}}
	case "condition":
		if next.Mode == "timed" {
			text, example = "发布多久后开奖？直接发数字表示分钟，也可以发 2h（两小时）或 1d（一天）。", "30"
		} else {
			text, example = fmt.Sprintf("报满多少人时开奖？请输入 %d 到 10000 之间的整数。", max(2, next.Slots)), "20"
		}
	case "preview":
		when := "报满 " + strings.TrimSuffix(next.Condition, "人") + " 人时"
		if next.Mode == "timed" {
			units := strings.NewReplacer("m", " 分钟", "h", " 小时", "d", " 天")
			when = "发布 " + units.Replace(next.Condition) + "后"
		}
		entry := "点击报名按钮"
		if next.Keyword != "" {
			entry = "在群里发送口令 <code>" + html.EscapeString(next.Keyword) + "</code>"
		}
		text = fmt.Sprintf("<b>抽奖预览</b>\n奖品：%s\n中奖名额：%d 人\n报名：%s\n开奖：%s\n发布到：%s",
			html.EscapeString(next.Prize), next.Slots, entry, when, html.EscapeString(b.groupLabel))
		buttons = [][]M{{draftButton("确认发布", "publish")}, {draftButton("重新填写", "edit"), draftButton("放弃草稿", "discard")}}
	default:
		return fmt.Errorf("unknown lottery draft step %q", next.Step)
	}
	if hint != "" {
		text = html.EscapeString(hint) + "\n\n" + text
	}
	markup := M{"inline_keyboard": buttons}
	if buttons == nil {
		markup = M{"force_reply": true, "selective": true, "input_field_placeholder": example}
	}
	message, err := b.send(next.Chat, text, M{
		"reply_markup": markup, "reply_parameters": M{"message_id": next.Source, "allow_sending_without_reply": true},
	})
	if err != nil {
		return err
	}
	next.Prompt = num(message["message_id"])
	if next.Prompt <= 0 {
		return errors.New("Telegram returned no lottery prompt message ID")
	}
	return b.lotteries.SaveDraft(old, next)
}

func (b *Bot) draftInput(msg M, private bool) (bool, error) {
	chat, owner := num(obj(msg["chat"])["id"]), num(obj(msg["from"])["id"])
	reply := obj(msg["reply_to_message"])
	if owner <= 0 || flag(obj(msg["from"])["is_bot"]) || (private && owner != chat) || (!private && reply == nil) ||
		(reply != nil && num(obj(reply["from"])["id"]) != b.botID) || msg["text"] == nil {
		return false, nil
	}
	d, err := b.lotteries.Draft(chat, owner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if d.Prompt == 0 || num(msg["message_id"]) <= d.Prompt || (reply != nil && num(reply["message_id"]) != d.Prompt) {
		return false, nil
	}
	value := strings.TrimSpace(str(msg["text"]))
	next := d
	switch d.Step {
	case "prize":
		next.Prize, err = lotteryPrize(value)
		next.Step = "slots"
	case "slots":
		next.Slots, err = lotterySlots(value)
		next.Step = "entry"
	case "keyword":
		next.Keyword, err = lotteryKeyword(value)
		next.Step = "mode"
		if next.Condition != "" {
			next.Step = "preview"
		}
	case "condition":
		if d.Mode == "count" {
			next.Condition = strings.TrimSuffix(value, "人") + "人"
		} else {
			next.Condition = strings.ToLower(value)
			if strings.HasSuffix(next.Condition, "人") {
				return true, b.promptDraft(d, d, "定时开奖请填写时长。")
			}
			if _, e := strconv.ParseUint(next.Condition, 10, 32); e == nil {
				next.Condition += "m"
			}
		}
		_, _, _, _, err = parseLottery([]string{next.Condition, strconv.Itoa(d.Slots), d.Prize}, time.Now())
		next.Step = "preview"
	default:
		return false, nil
	}
	if err != nil {
		return true, b.promptDraft(d, d, err.Error())
	}
	return true, b.promptDraft(d, next, "")
}

func (b *Bot) draftCallback(q M, action string) error {
	const stale = "请使用自己这份草稿的最新按钮，或发送 /create 重新开始。"
	msg, user := obj(q["message"]), obj(q["from"])
	chat, owner := num(obj(msg["chat"])["id"]), num(user["id"])
	if str(q["id"]) == "" {
		return nil
	}
	if owner <= 0 || flag(user["is_bot"]) || (chat != b.group && chat != owner) {
		return b.lotteryReceipt(q, stale)
	}
	d, err := b.lotteries.Draft(chat, owner)
	if errors.Is(err, sql.ErrNoRows) {
		if action == "publish" && num(msg["message_id"]) > 0 {
			prompt := num(msg["message_id"])
			r, err := b.lotteries.ConfirmedDraft(b.group, chat, owner, prompt)
			if err == nil {
				return b.deliverConfirmedDraft(q, lotteryDraft{Chat: chat, Prompt: prompt}, r)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		return b.lotteryReceipt(q, stale)
	}
	if err != nil {
		return err
	}
	if d.Prompt <= 0 || d.Prompt != num(msg["message_id"]) {
		return b.lotteryReceipt(q, stale)
	}
	next := d
	switch {
	case d.Step == "entry" && action == "button":
		next.Step, next.Keyword = "mode", ""
	case d.Step == "entry" && action == "keyword":
		next.Step = "keyword"
	case d.Step == "mode" && (action == "timed" || action == "count"):
		next.Step, next.Mode = "condition", action
	case d.Step == "preview" && action == "edit":
		next = lotteryDraft{Chat: d.Chat, Owner: d.Owner, Source: d.Source, Step: "prize"}
	case (d.Step == "entry" || d.Step == "preview" || d.Step == "mode") && action == "discard":
		if err := b.lotteries.CancelDraft(d); err != nil {
			return err
		}
		b.lotteryReceipt(q, "已放弃草稿")
		return b.closeDraftPrompt(d, "已放弃抽奖草稿。")
	case d.Step == "preview" && action == "publish":
		admin, err := b.admin(owner)
		if err != nil {
			return b.lotteryReceipt(q, "暂时无法确认管理员身份，请稍后再试。")
		}
		if !admin {
			return b.lotteryReceipt(q, "只有本群管理员可以发布抽奖。")
		}
		r, err := b.lotteries.ConfirmDraft(b.group, d, time.Now())
		if errors.Is(err, errLotteryKeywordInUse) {
			b.lotteryReceipt(q, "口令已被占用")
			next.Step = "keyword"
			return b.promptDraft(d, next, err.Error())
		}
		if err != nil {
			return err
		}
		return b.deliverConfirmedDraft(q, d, r)
	default:
		return b.lotteryReceipt(q, stale)
	}
	b.lotteryReceipt(q, "")
	return b.promptDraft(d, next, "")
}

func (b *Bot) deliverConfirmedDraft(q M, d lotteryDraft, r lotteryRecord) error {
	b.lotteryReceipt(q, fmt.Sprintf("已确认抽奖 #%d", r.ID))
	err := b.closeDraftPrompt(d, fmt.Sprintf("已确认发布抽奖 #%d。发送 /winlist %d 查看进度。", r.ID, r.ID))
	if r.Card == 0 {
		return errors.Join(err, b.publishLottery(r))
	}
	return err
}

func (b *Bot) closeDraftPrompt(d lotteryDraft, text string) error {
	_, err := b.call("editMessageText", M{"chat_id": d.Chat, "message_id": d.Prompt, "text": text})
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Code == 400 && strings.Contains(strings.ToLower(apiErr.Description), "message is not modified") {
		return nil
	}
	return err
}
