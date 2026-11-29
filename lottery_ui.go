package main

import (
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const lotteryUsage = "管理员可以在群里或机器人私聊中发起抽奖，成员在群内卡片报名。\n\n" +
	"/create 30m 2 月卡\n30 分钟后抽出 2 人。时间单位可用 m（分钟）、h（小时）或 d（天）。\n\n" +
	"/create 20人 2 月卡\n报满 20 人后抽出 2 人。每人可报名一次。\n\n" +
	"也可以回复这条提示，填写 30m 2 月卡。\n发送 /winlist 查看最近的抽奖，或用 /winlist 编号 查询进度或中奖名单。"

func parseLottery(args []string, now time.Time) (prize string, slots int, deadline, target int64, err error) {
	if len(args) < 3 {
		return "", 0, 0, 0, errors.New(lotteryUsage)
	}
	prize = strings.TrimSpace(strings.Join(args[2:], " "))
	if prize == "" || utf8.RuneCountInString(prize) > 100 {
		return "", 0, 0, 0, errors.New("奖品名称请填写 1 到 100 个字。")
	}
	n, parseErr := strconv.ParseUint(args[1], 10, 8)
	if parseErr != nil || n < 1 || n > 20 {
		return "", 0, 0, 0, errors.New("中奖名额请填写 1 到 20 之间的整数。")
	}
	slots = int(n)
	when := args[0]
	if count, ok := strings.CutSuffix(when, "人"); ok {
		n, err := strconv.ParseUint(count, 10, 16)
		if err != nil || n < 2 || n > 10000 {
			return "", 0, 0, 0, errors.New("人数开奖请填写 2 到 10000 人，例如 20人。")
		}
		if slots > int(n) {
			return "", 0, 0, 0, errors.New("中奖名额不能超过开奖所需的报名人数。")
		}
		return prize, slots, 0, int64(n), nil
	}
	unit := time.Minute
	switch {
	case strings.HasSuffix(when, "m"):
	case strings.HasSuffix(when, "h"):
		unit = time.Hour
	case strings.HasSuffix(when, "d"):
		unit = 24 * time.Hour
	default:
		return "", 0, 0, 0, errors.New("请选择开奖条件，例如 30m、2h、3d 或 20人。")
	}
	count, parseErr := strconv.ParseUint(when[:len(when)-1], 10, 32)
	if parseErr != nil || count == 0 || count > uint64(30*24*time.Hour/unit) {
		return "", 0, 0, 0, errors.New("定时开奖请填写 1 分钟到 30 天之间的整数时长，例如 30m。")
	}
	return prize, slots, now.Add(time.Duration(count) * unit).Unix(), 0, nil
}

func lotteryText(r lotteryRecord) string {
	var text strings.Builder
	fmt.Fprintf(&text, "🎁 <b>%s</b>\n抽奖 #%d\n\n中奖名额：%d 人\n报名人数：%d 人\n",
		html.EscapeString(r.Prize), r.ID, r.Slots, r.Count)
	if r.Target > 0 {
		fmt.Fprintf(&text, "开奖条件：报满 %d 人", r.Target)
	} else {
		when := time.Unix(r.Deadline, 0).In(time.FixedZone("Asia/Shanghai", 8*3600))
		fmt.Fprintf(&text, "开奖时间：%s（北京时间）", when.Format("2006-01-02 15:04:05"))
	}
	switch r.State {
	case "open":
		text.WriteString("\n\n报名中，每人可报名一次。")
	case "cancelled":
		text.WriteString("\n\n本次抽奖已取消。")
	case "drawn":
		if len(r.Winners) == 0 {
			text.WriteString("\n\n已开奖。无人报名，本次没有中奖者。")
			break
		}
		text.WriteString("\n\n已开奖。🏆 <b>中奖名单</b>")
		for i, winner := range r.Winners {
			name := clipRunes(strings.Join(strings.Fields(winner.Name), " "), 20)
			fmt.Fprintf(&text, "\n%d. %s", i+1, adMemberLink(winner.UID, M{"first_name": name}))
		}
	}
	return text.String()
}

func lotteryKeyboard(r lotteryRecord) M {
	rows := [][]M{}
	if r.State == "open" {
		rows = append(rows, []M{{"text": "🎟 报名抽奖", "callback_data": fmt.Sprintf("lottery:join:%d", r.ID)}})
	}
	return M{"inline_keyboard": rows}
}
