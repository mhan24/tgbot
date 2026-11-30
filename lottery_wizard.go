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
		text, example = "想抽什么奖品？单种奖品直接发名称。多种奖品每行填一种，例如：\n月卡 × 2\n年卡 × 1\n随时发送 /cancel 可放弃草稿。", "月卡"
	case "slots":
		text, example = "要抽几位中奖者？请输入 1 到 20 之间的整数。", "2"
	case "entry":
		text = "成员怎么报名？"
		buttons = [][]M{{draftButton("按钮报名", "button"), draftButton("口令报名", "keyword")}, {draftButton("放弃草稿", "discard")}}
	case "keyword":
		text, example = "请发一个报名口令。成员在群里单独发送这句口令即可报名。", "好运来"
	case "mode":
		text = "什么时候开奖？"
		buttons = [][]M{{draftButton("定时开奖", "timed"), draftButton("满员开奖", "count")}, {draftButton("留言达量开奖", "comments"), draftButton("放弃草稿", "discard")}}
	case "condition":
		if next.Mode == "timed" {
			text, example = "发布多久后开奖？直接发数字表示分钟，也可以发 2h（两小时）或 1d（一天）。", "30"
		} else if next.Mode == "comments" {
			text, example = "主群累计多少条有效留言后开奖？请输入 1 至 1000000。报名口令和命令不计入。", "100"
		} else {
			text, example = fmt.Sprintf("报满多少人时开奖？请输入 %d 到 10000 之间的整数。", max(2, next.Slots)), "20"
		}
	case "pubgroup":
		text = "发布到哪个群？请发送群地址，例如 https://t.me/examplegroup，也可以填写 @用户名或负数群 ID。在群里操作时请回复本条提示。"
		buttons = [][]M{{draftButton("使用主群", "pubhome")}}
		if next.Keyword == "" {
			buttons[0] = append(buttons[0], draftButton("不发到群", "pubnogroup"))
		} else {
			text += "\n口令抽奖需要一个群，供成员发送口令。"
		}
	case "pubchannel":
		text = "发布到哪个频道？请发送频道地址，例如 https://t.me/examplechannel，也可以填写 @用户名、负数频道 ID，或转发该频道的原帖。在群里操作时请回复本条提示。"
		buttons = [][]M{{draftButton("使用关联频道", "pubconfigured")}}
		if next.Options.PublishChat != 0 {
			buttons[0] = append(buttons[0], draftButton("不发到频道", "pubnochannel"))
		} else {
			text += "\n你已跳过发布群，请选择一个频道，或返回选择群。"
		}
		buttons = append(buttons, []M{draftButton("返回选择群", "pubbackgroup")})
	case "pubpin":
		text = publicationSummary(next.Options) + "\n\n要在发布的群和频道置顶报名卡吗？"
		buttons = [][]M{{draftButton("置顶报名卡", "pubpinyes"), draftButton("不置顶", "pubpinno")}, {draftButton("返回选择频道", "pubbackchannel")}}
	case "preview":
		when := "报满 " + strings.TrimSuffix(next.Condition, "人") + " 人时"
		if next.Mode == "timed" {
			units := strings.NewReplacer("m", " 分钟", "h", " 小时", "d", " 天")
			when = "发布 " + units.Replace(next.Condition) + "后"
		} else if next.Mode == "comments" {
			when = fmt.Sprintf("主群达到 %d 条有效留言时", next.Options.CommentTarget)
		}
		entry := "点击报名按钮"
		if next.Keyword != "" {
			entry = "在群里发送口令 <code>" + html.EscapeString(next.Keyword) + "</code>"
		}
		prizes := html.EscapeString(next.Prize)
		if len(next.Options.Prizes) > 0 {
			prizes = "\n" + lotteryPrizeList(next.Options.Prizes)
		}
		text = fmt.Sprintf("<b>抽奖预览</b>\n奖品：%s\n中奖名额：%d 人\n报名：%s\n开奖：%s\n报名资格：%s 的成员%s",
			prizes, next.Slots, entry, when, html.EscapeString(b.groupLabel), lotteryRulesText(lotteryRecord{Options: next.Options}))
		text += "\n" + lotteryAvatarRule + "\n\n" + publicationSummary(next.Options)
		if next.Options.Pin {
			text += "\n置顶报名卡：是"
		} else {
			text += "\n置顶报名卡：否"
		}
		if len(next.Options.Partners) > 0 {
			text += "\n联合发布（待各方签署）：" + lotteryPartnerList(next.Options.Partners)
		}
		buttons = [][]M{{draftButton("确认发布", "publish")}, {draftButton("修改发布地址和置顶", "pubedit")}, {draftButton("参与条件与积分", "rules"), draftButton("联合发布", "partners")}, {draftButton("重新填写", "edit"), draftButton("放弃草稿", "discard")}}
	case "rules":
		text = "选择要设置的报名条件或积分玩法。修改后可继续添加其他条件。"
		text += lotteryRulesText(lotteryRecord{Options: next.Options})
		subscribe := "开启频道关注要求"
		if next.Options.RequireChannel {
			subscribe = "关闭频道关注要求"
		}
		buttons = [][]M{{draftButton("个人发言门槛", "minmsg"), draftButton("历史积分门槛", "minpoints")}, {draftButton("邀请新成员", "invites"), draftButton("消耗积分加权", "cost")}, {draftButton(subscribe, "channel"), draftButton("返回预览", "preview")}}
	case "minmsg", "minpoints", "invites", "cost":
		text = map[string]string{"minmsg": "每位成员报名之前，活动期间至少要在主群有效发言几次？", "minpoints": "报名至少需要多少历史累计积分？", "invites": "报名要通过专属邀请链接邀请多少位新成员？", "cost": "每次将自己的抽奖权重翻倍，要花费多少积分？"}[next.Step] + "\n输入整数，填 0 可关闭。"
		example = "5"
	case "partners":
		text, example = "请发送额外参与联合发布的群或频道地址，可填 t.me 链接、@用户名或数字 ID。多个地址用空格或换行分隔，最多 5 个。确认后请将会签链接发给相应管理员。输入 0 可清空。", "@examplechannel"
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
		(reply != nil && num(obj(reply["from"])["id"]) != b.botID) || (msg["text"] == nil && msg["forward_origin"] == nil) {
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
	if value == "" && msg["text"] == nil && d.Step != "pubgroup" && d.Step != "pubchannel" {
		return false, nil
	}
	next := d
	switch d.Step {
	case "prize":
		if isLotteryPrizeList(value) {
			next.Options.Prizes, err = parseLotteryPrizes(value)
			if err == nil {
				next.Prize = next.Options.Prizes[0].Name
				next.Slots = lotteryPrizeSlots(next.Options.Prizes)
				next.Step = "entry"
			}
		} else {
			next.Prize, err = lotteryPrizeName(value)
			next.Step = "slots"
		}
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
		if d.Mode == "comments" {
			next.Options.CommentTarget, err = lotteryNumber(value, 1, 1000000)
			next.Condition = strconv.Itoa(next.Options.CommentTarget) + "条"
		} else if d.Mode == "count" {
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
		if d.Mode != "comments" {
			_, _, _, _, err = parseLottery([]string{next.Condition, strconv.Itoa(d.Slots), d.Prize}, time.Now())
		}
		next.Step = "pubgroup"
	case "pubgroup", "pubchannel":
		kind := "group"
		if d.Step == "pubchannel" {
			kind = "channel"
		}
		if msg["forward_origin"] != nil {
			source, ok := lotteryForwardedTarget(msg, kind)
			if !ok {
				return true, b.promptDraft(d, d, "无法从这条转发确认目标，请直接发送当前步骤所需的地址或数字 ID。")
			}
			value = source
		}
		var target lotteryTarget
		target, err = b.resolveLotteryTarget(value, kind)
		if err == nil {
			if kind == "group" {
				next.Options.PublishChat, next.Options.PublishChatLabel, next.Step = target.ID, target.Label, "pubchannel"
			} else {
				next.Options.PublishChannel, next.Options.PublishChannelLabel, next.Step = target.ID, target.Label, "pubpin"
			}
		}
	case "minmsg", "minpoints", "invites", "cost":
		var n int
		n, err = lotteryNumber(value, 0, 1000000)
		switch d.Step {
		case "minmsg":
			next.Options.MinMessages = n
		case "minpoints":
			next.Options.MinPoints = n
		case "invites":
			next.Options.MinInvites = n
		case "cost":
			next.Options.PointCost = n
		}
		next.Step = "rules"
	case "partners":
		next.Options.Partners = nil
		if value != "0" {
			next.Options.Partners, err = b.resolveLotteryPartners(value)
		}
		next.Step = "preview"
	default:
		return false, nil
	}
	if err != nil {
		return true, b.promptDraft(d, d, err.Error())
	}
	return true, b.promptDraft(d, next, "")
}

func isLotteryPrizeList(value string) bool {
	if strings.Contains(value, "\n") {
		return true
	}
	_, count, found := strings.Cut(value, "×")
	if !found {
		_, count, found = strings.Cut(value, "*")
	}
	if !found {
		return false
	}
	_, err := strconv.Atoi(strings.TrimSpace(count))
	return err == nil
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
	case d.Step == "pubgroup" && action == "pubhome":
		next.Options.PublishChat, next.Options.PublishChatLabel, next.Step = b.group, b.groupLabel, "pubchannel"
	case d.Step == "pubgroup" && d.Keyword == "" && action == "pubnogroup":
		next.Options.PublishChat, next.Options.PublishChatLabel, next.Step = 0, "", "pubchannel"
	case d.Step == "pubchannel" && action == "pubconfigured":
		target, err := b.resolveLotteryTarget(strconv.FormatInt(b.channel, 10), "channel")
		if err != nil {
			return b.draftHint(q, d, err)
		}
		next.Options.PublishChannel, next.Options.PublishChannelLabel, next.Step = target.ID, target.Label, "pubpin"
	case d.Step == "pubchannel" && d.Options.PublishChat != 0 && action == "pubnochannel":
		next.Options.PublishChannel, next.Options.PublishChannelLabel, next.Step = 0, "", "pubpin"
	case (d.Step == "pubchannel" && action == "pubbackgroup") || (d.Step == "preview" && action == "pubedit"):
		next.Step = "pubgroup"
	case d.Step == "pubpin" && action == "pubbackchannel":
		next.Step = "pubchannel"
	case d.Step == "pubpin" && (action == "pubpinyes" || action == "pubpinno"):
		next.Options.Pin = action == "pubpinyes"
		if next.Options.Pin {
			if err := b.checkDraftPins(next.Options); err != nil {
				return b.draftHint(q, d, err)
			}
		}
		next.Options.PublishSet, next.Step = true, "preview"
	case d.Step == "entry" && action == "button":
		next.Step, next.Keyword = "mode", ""
	case d.Step == "entry" && action == "keyword":
		next.Step = "keyword"
	case d.Step == "mode" && (action == "timed" || action == "count" || action == "comments"):
		next.Step, next.Mode = "condition", action
	case d.Step == "preview" && (action == "rules" || action == "partners"):
		next.Step = action
	case d.Step == "rules" && (action == "minmsg" || action == "minpoints" || action == "cost" || action == "invites" || action == "preview"):
		next.Step = action
	case d.Step == "rules" && action == "channel":
		next.Options.RequireChannel = !d.Options.RequireChannel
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
		if !d.Options.PublishSet {
			b.lotteryReceipt(q, "请先选择发布地址和置顶方式。")
			next.Step = "pubgroup"
			return b.promptDraft(d, next, "")
		}
		approvals, err := b.publicationApprovals(d.Options, owner)
		if err != nil {
			return b.draftHint(q, d, err)
		}
		r, err := b.lotteries.ConfirmDraft(b.group, d, time.Now(), approvals)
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

func (b *Bot) draftHint(q M, d lotteryDraft, err error) error {
	b.lotteryReceipt(q, err.Error())
	return b.promptDraft(d, d, err.Error())
}

func (b *Bot) deliverConfirmedDraft(q M, d lotteryDraft, r lotteryRecord) error {
	b.lotteryReceipt(q, fmt.Sprintf("已确认抽奖 #%d", r.ID))
	var publishErr, pinErr error
	if !r.Awaiting && r.State == "open" && r.Card == 0 {
		publishErr = b.publishLottery(r)
		if publishErr == nil {
			var err error
			r, err = b.lotteries.Get(r.Chat, r.ID)
			if err != nil {
				return err
			}
			if r.Card > 0 && r.HasPublicationNotice() {
				publishErr = b.syncPartnerCards(r, time.Now().Unix())
			}
		}
		if r.Options.Pin {
			pinErr = b.syncLotteryPins()
		}
	}
	var text string
	switch {
	case r.HasPublicationNotice():
		var err error
		text, err = b.partnerApprovalText(r)
		if err != nil {
			return errors.Join(publishErr, pinErr, err)
		}
	case publishErr != nil || r.Card == 0 && r.State == "open":
		text = fmt.Sprintf("抽奖 #%d 的报名卡暂未发出，机器人会自动重试。", r.ID)
	default:
		text = fmt.Sprintf("已确认发布抽奖 #%d。发送 /winlist %d 查看进度。", r.ID, r.ID)
	}
	return errors.Join(publishErr, pinErr, b.closeDraftPrompt(d, text))
}

func publicationSummary(o lotteryOptions) string {
	label := func(id int64, name string) string {
		if id == 0 {
			return "不发布"
		}
		if name == "" {
			return strconv.FormatInt(id, 10)
		}
		return html.EscapeString(name)
	}
	return "发布群：" + label(o.PublishChat, o.PublishChatLabel) + "\n发布频道：" + label(o.PublishChannel, o.PublishChannelLabel)
}

func (b *Bot) checkDraftPins(o lotteryOptions) error {
	seen := map[int64]bool{}
	for _, chat := range append([]int64{o.PublishChat, o.PublishChannel}, o.Partners...) {
		if chat != 0 && !seen[chat] {
			if err := b.validateLotteryPin(chat); err != nil {
				return err
			}
			seen[chat] = true
		}
	}
	return nil
}

func lotteryNumber(value string, low, high int) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n < low || n > high {
		return 0, fmt.Errorf("请输入 %d 到 %d 之间的整数。", low, high)
	}
	return n, nil
}

func (b *Bot) closeDraftPrompt(d lotteryDraft, text string) error {
	_, err := b.call("editMessageText", M{"chat_id": d.Chat, "message_id": d.Prompt, "text": text})
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Code == 400 && strings.Contains(strings.ToLower(apiErr.Description), "message is not modified") {
		return nil
	}
	return err
}
