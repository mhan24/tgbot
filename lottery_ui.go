package main

import (
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const lotteryUsage = "发送 /create 可以分步创建抽奖。也可用完整命令预填抽奖，再选发布位置，例如 /create 30m 2 月卡 或 /create 20人 2 月卡。"
const lotteryAvatarRule = "开奖时，只有头像对机器人可见的报名者才有机会中奖。"
const lotteryAvatarChecking = "报名已截止，正在核对报名者的头像，核对完成后公布结果。"

func lotteryKeyword(value string) (string, error) {
	keyword := strings.TrimSpace(value)
	if keyword == "" || utf8.RuneCountInString(keyword) > 64 || strings.HasPrefix(keyword, "/") ||
		strings.IndexFunc(keyword, unicode.IsControl) >= 0 || strings.ContainsAny(keyword, "\u2028\u2029") {
		return "", errors.New("请填写 1 到 64 个字的单行口令，开头请避开 /。")
	}
	return keyword, nil
}

func lotteryPrizeName(value string) (string, error) {
	prize := strings.TrimSpace(value)
	if prize == "" || utf8.RuneCountInString(prize) > 100 {
		return "", errors.New("奖品名称请填写 1 到 100 个字。")
	}
	return prize, nil
}

func lotterySlots(value string) (int, error) {
	n, err := strconv.ParseUint(value, 10, 8)
	if err != nil || n < 1 || n > 20 {
		return 0, errors.New("中奖名额请填写 1 到 20 之间的整数。")
	}
	return int(n), nil
}

func parseLottery(args []string, now time.Time) (prize string, slots int, deadline, target int64, err error) {
	if len(args) < 3 {
		return "", 0, 0, 0, errors.New(lotteryUsage)
	}
	prize, err = lotteryPrizeName(strings.Join(args[2:], " "))
	if err != nil {
		return "", 0, 0, 0, err
	}
	slots, err = lotterySlots(args[1])
	if err != nil {
		return "", 0, 0, 0, err
	}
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
	if len(r.Options.Prizes) == 0 {
		fmt.Fprintf(&text, "🎁 <b>%s</b>\n", html.EscapeString(r.Prize))
	} else {
		text.WriteString("🎁 <b>群抽奖</b>\n")
		if r.State != "drawn" || len(r.Winners) == 0 {
			text.WriteString(lotteryPrizeList(r.Options.Prizes))
			text.WriteString("\n")
		}
	}
	fmt.Fprintf(&text, "抽奖 #%d\n\n中奖名额：%d 人\n报名人数：%d 人\n", r.ID, r.Slots, r.Count)
	switch {
	case r.Options.CommentTarget > 0:
		fmt.Fprintf(&text, "开奖条件：有效留言达到 %d 条（当前 %d 条）", r.Options.CommentTarget, r.Comments)
	case r.Target > 0:
		fmt.Fprintf(&text, "开奖条件：报满 %d 人", r.Target)
	case r.Awaiting:
		text.WriteString("开奖时间：全部会签并发布报名卡后开始计时")
	case r.Card == 0 && r.Options.DurationSeconds > 0:
		fmt.Fprintf(&text, "开奖时间：报名卡发布 %d 分钟后", r.Options.DurationSeconds/60)
	default:
		when := time.Unix(r.Deadline, 0).In(time.FixedZone("Asia/Shanghai", 8*3600))
		fmt.Fprintf(&text, "开奖时间：%s（北京时间）", when.Format("2006-01-02 15:04:05"))
	}
	text.WriteString(lotteryRulesText(r))
	switch r.State {
	case "open":
		text.WriteString("\n" + lotteryAvatarRule)
		if lotteryDue(r, time.Now().Unix()) {
			text.WriteString("\n\n" + lotteryAvatarChecking)
		} else if r.Awaiting {
			text.WriteString("\n\n等待合作群或频道的管理员确认。全部确认后开放报名。")
		} else if r.Keyword != "" {
			fmt.Fprintf(&text, "\n\n在参与本场抽奖的群里单独发送以下口令即可报名，每人限一次。\n<code>%s</code>", html.EscapeString(r.Keyword))
		} else {
			text.WriteString("\n\n报名中，每人可报名一次。")
		}
	case "cancelled":
		text.WriteString("\n\n本次抽奖已取消。")
	case "drawn":
		if len(r.Winners) == 0 {
			if r.Count == 0 {
				text.WriteString("\n\n已开奖。无人报名，本次没有中奖者。")
			} else {
				text.WriteString("\n\n已开奖。机器人未看到任何报名者的头像，本次无人中奖。")
			}
			break
		}
		text.WriteString("\n\n已开奖。🏆 <b>中奖名单</b>")
		if len(r.Options.Prizes) == 0 {
			for i, winner := range r.Winners {
				writeLotteryWinner(&text, i, winner)
			}
			if len(r.Winners) < r.Slots {
				fmt.Fprintf(&text, "\n剩余 %d 份未抽出", r.Slots-len(r.Winners))
			}
			break
		}
		for _, prize := range r.Options.Prizes {
			fmt.Fprintf(&text, "\n\n<b>%s</b> × %d", html.EscapeString(prize.Name), prize.Count)
			awarded := 0
			for i, winner := range r.Winners {
				if winner.Prize == prize.Name {
					writeLotteryWinner(&text, i, winner)
					awarded++
				}
			}
			if awarded < prize.Count {
				fmt.Fprintf(&text, "\n剩余 %d 份未抽出", prize.Count-awarded)
			}
		}
	}
	return text.String()
}

func writeLotteryWinner(text *strings.Builder, i int, winner lotteryWinner) {
	name := clipRunes(strings.Join(strings.Fields(winner.Name), " "), 20)
	fmt.Fprintf(text, "\n%d. %s", i+1, adMemberLink(winner.UID, M{"first_name": name}))
}
