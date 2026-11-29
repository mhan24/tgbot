package main

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

type unsubscribedTestMember struct {
	Telegram
	channel, uid int64
}

func (m unsubscribedTestMember) Call(method string, data M) (any, error) {
	if method == "getChatMember" && num(data["chat_id"]) == m.channel && num(data["user_id"]) == m.uid {
		return M{"status": "left"}, nil
	}
	return m.Telegram.Call(method, data)
}

func TestLotteryRulesWizardThroughSettlement(t *testing.T) {
	f := newLotteryChatTest(t)
	group := f.b.group
	start := time.Now().Unix() - 200
	speak := func(uid, at int64, text string) {
		f.route(M{"message": M{"message_id": 1000 + f.seq, "date": at, "chat": M{"id": group, "type": "supergroup"},
			"from": M{"id": uid}, "text": text}})
	}
	speak(11, start, "活动开始前的发言")
	f.command(1, 1, "/create")
	f.command(1, 1, "月卡 × 1\n年卡 × 1")
	f.wizardChoose(1, "按钮报名")
	f.wizardChoose(1, "留言达量")
	f.command(1, 1, "5")
	f.chooseHomePublication(1)
	f.wizardChoose(1, "参与条件与积分")
	for _, rule := range []struct{ button, value string }{
		{"个人发言门槛", "1"}, {"历史积分门槛", "2"}, {"消耗积分加权", "1"},
		{"邀请新成员", "3"}, {"邀请新成员", "0"},
	} {
		f.wizardChoose(1, rule.button)
		f.command(1, 1, rule.value)
	}
	f.wizardChoose(1, "开启频道关注要求")
	f.wizardChoose(1, "返回预览")
	preview, _ := f.wizardPrompt(1)
	for _, part := range []string{"月卡 × 1", "年卡 × 1", "2 人", "5 条", "关注", "有效发言 1", "2 积分"} {
		if !strings.Contains(str(preview["text"]), part) {
			t.Fatalf("draft preview is missing %q: %v", part, preview["text"])
		}
	}
	if strings.Contains(str(preview["text"]), "邀请") {
		t.Fatal("cleared invitation requirement remained on the preview")
	}
	f.wizardPublished(0)
	f.wizardChoose(1, "确认发布")
	f.wizardPublished(1)
	post, messageID := f.wizardPrompt(group)
	r, err := f.b.lotteries.ByCard(group, messageID)
	if err != nil || r.Slots != 2 || r.Comments != 0 || r.Options.CommentTarget != 5 || r.Options.MinInvites != 0 {
		t.Fatal(r, err)
	}
	card := testDrawCard{strconv.FormatInt(r.ID, 10), messageID}
	click := func(uid int64, want string) {
		t.Helper()
		f.click(card, uid, group, messageID)
		acks := f.api.requests["answerCallbackQuery"]
		if got := str(acks[len(acks)-1]["text"]); !strings.Contains(got, want) {
			t.Fatalf("uid %d receipt %q, expected %q", uid, got, want)
		}
	}
	click(11, "有效发言")
	speak(11, start+40, "我报名了")
	f.b.api = unsubscribedTestMember{f.api, f.b.channel, 11}
	click(11, "关注")
	f.b.api = f.api
	click(11, "报名成功")
	speak(12, start+41, "第一次留言")
	click(12, "累计发言积分")
	speak(12, start+75, "第二次留言")
	click(12, "报名成功")

	f.wizardClick(group, 11, messageID, wizardButton(post, "权重翻倍"))
	f.command(11, 11, "/points")
	points, _ := f.wizardPrompt(11)
	if !strings.Contains(str(points["text"]), "累计 2 分，可用 1 分") {
		t.Fatal(points["text"])
	}
	speak(30, start+80, "第四条")
	f.tick()
	r, err = f.b.lotteries.Get(group, r.ID)
	if err != nil || r.State != "open" || r.Comments != 4 || r.Count != 2 {
		t.Fatal("unexpected progress before final comment", r, err)
	}
	speak(31, start+81, "第五条")
	f.tick()
	r, err = f.b.lotteries.Get(group, r.ID)
	if err != nil || r.State != "drawn" || r.Comments != 5 || len(r.Winners) != 2 ||
		r.Winners[0].Prize != "月卡" || r.Winners[1].Prize != "年卡" ||
		r.Winners[0].UID+r.Winners[1].UID != 23 || r.Winners[0].UID == r.Winners[1].UID {
		t.Fatal("incorrect multi-prize comment draw", r, err)
	}
	result := f.finalCard(card, "中奖名单")
	if !strings.Contains(result, "月卡") || !strings.Contains(result, "年卡") || strings.Count(result, "tg://user?id=") != 2 {
		t.Fatal(result)
	}
}
