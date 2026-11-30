package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type lotteryOptions struct {
	DurationSeconds                                              int64 `json:",omitempty"`
	Prizes                                                       []lotteryPrize
	MinMessages, MinPoints, MinInvites, PointCost, CommentTarget int
	RequireChannel                                               bool
	Partners                                                     []int64
	PublishSet, Pin                                              bool
	PublishChat, PublishChannel                                  int64
	PublishChatLabel, PublishChannelLabel                        string
}

func lotteryRulesText(r lotteryRecord) string {
	o := r.Options
	var lines []string
	if o.RequireChannel {
		lines = append(lines, "报名须关注本群关联频道")
	}
	if o.MinMessages > 0 {
		lines = append(lines, fmt.Sprintf("报名须在活动期间于主群有效发言 %d 次", o.MinMessages))
	}
	if o.MinPoints > 0 {
		lines = append(lines, fmt.Sprintf("报名须累计获得 %d 积分", o.MinPoints))
	}
	if o.MinInvites > 0 {
		lines = append(lines, fmt.Sprintf("报名须通过个人链接邀请 %d 位新成员入群", o.MinInvites))
	}
	if o.PointCost > 0 {
		lines = append(lines, fmt.Sprintf("报名后每花 %d 积分，本人的抽奖权重翻倍", o.PointCost))
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n\n" + strings.Join(lines, "\n")
}

func lotteryPartnerList(ids []int64) string {
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(names, "、")
}

func (b *Bot) lotteryMarkup(r lotteryRecord) M {
	rows := [][]M{}
	if r.State != "open" || r.Awaiting || lotteryDue(r, time.Now().Unix()) {
		return M{"inline_keyboard": rows}
	}
	if r.Keyword == "" {
		rows = append(rows, []M{{"text": "🎟 报名抽奖", "callback_data": fmt.Sprintf("lottery:join:%d", r.ID)}})
	}
	if r.Options.RequireChannel && b.channelURL != "" {
		rows = append(rows, []M{{"text": "关注关联频道", "url": b.channelURL}})
	}
	if r.Options.MinInvites > 0 {
		rows = append(rows, []M{{"text": "获取我的邀请链接", "url": fmt.Sprintf("https://t.me/%s?start=getref_%d", b.username, r.ID)}})
	}
	if r.Options.PointCost > 0 {
		rows = append(rows, []M{{"text": fmt.Sprintf("用 %d 积分将权重翻倍", r.Options.PointCost), "callback_data": fmt.Sprintf("lottery:boost:%d", r.ID)}})
	}
	return M{"inline_keyboard": rows}
}
