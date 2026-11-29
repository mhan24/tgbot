package main

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

// The Telegram mock numbers sent messages starting at one, just as its sendMessage response reports.
func (f *lotteryChatTest) wizardPrompt(chat int64) (M, int64) {
	f.t.Helper()
	sent := f.api.requests["sendMessage"]
	for i := len(sent) - 1; i >= 0; i-- {
		if num(sent[i]["chat_id"]) == chat {
			return sent[i], int64(i + 1)
		}
	}
	f.t.Fatalf("no prompt sent to chat %d", chat)
	return nil, 0
}

func wizardButton(msg M, labels ...string) string {
	rows, _ := obj(msg["reply_markup"])["inline_keyboard"].([][]M)
	for _, row := range rows {
		for _, button := range row {
			for _, label := range labels {
				if strings.Contains(str(button["text"]), label) {
					return str(button["callback_data"])
				}
			}
		}
	}
	return ""
}

func (f *lotteryChatTest) wizardReply(uid, chat, prompt int64, text string) {
	f.t.Helper()
	if prompt == 0 {
		f.command(uid, chat, text)
		return
	}
	kind := "supergroup"
	if chat == uid {
		kind = "private"
	}
	f.route(M{"message": M{
		"message_id": 1000 + f.seq, "chat": M{"id": chat, "type": kind}, "from": M{"id": uid}, "text": text,
		"reply_to_message": M{"message_id": prompt, "from": M{"id": f.b.botID, "is_bot": true}, "text": f.api.requests["sendMessage"][prompt-1]["text"]},
	}})
}

func (f *lotteryChatTest) wizardClick(chat, uid, message int64, data string) {
	f.t.Helper()
	if data == "" {
		f.t.Fatal("expected button was missing its callback data")
	}
	kind := "supergroup"
	if chat > 0 {
		kind = "private"
	}
	id := fmt.Sprintf("cb-%d", f.seq)
	f.route(M{"callback_query": M{"id": id, "from": M{"id": uid}, "data": data,
		"message": M{"message_id": message, "chat": M{"id": chat, "type": kind}, "from": M{"id": f.b.botID, "is_bot": true}},
	}})
	acks := f.api.requests["answerCallbackQuery"]
	if len(acks) == 0 || acks[len(acks)-1]["callback_query_id"] != id {
		f.t.Fatal("button press was not acknowledged")
	}
}

func (f *lotteryChatTest) wizardPublished(want int) {
	f.t.Helper()
	var count int
	if err := f.b.db.QueryRow("SELECT count(*) FROM lotteries").Scan(&count); err != nil || count != want {
		f.t.Fatalf("published %d lotteries, want %d, err %v", count, want, err)
	}
	cards := 0
	for _, message := range f.api.requests["sendMessage"] {
		if wizardButton(message, "报名抽奖") != "" {
			if num(message["chat_id"]) != f.b.group {
				f.t.Fatalf("join card sent outside target group: %v", message)
			}
			cards++
		}
	}
	if cards != want {
		f.t.Fatalf("sent %d join cards, want %d", cards, want)
	}
}

type wizardMembership struct {
	Telegram
	uid    int64
	status string
}

func (api wizardMembership) Call(method string, args M) (any, error) {
	if method == "getChatMember" && num(args["user_id"]) == api.uid {
		return M{"status": api.status}, nil
	}
	return api.Telegram.Call(method, args)
}

func TestLotteryWizard(t *testing.T) {
	for _, tc := range []struct {
		name, mode, condition string
		private, cancel       bool
	}{
		{"private timed", "定时", "30m", true, false},
		{"group threshold", "满员", "25", false, false},
		{"cancel at preview", "定时", "30m", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLotteryChatTest(t)
			chat := f.b.group
			if tc.private {
				chat = 1
			}
			f.command(1, chat, "/create")
			prize, prizePrompt := f.wizardPrompt(chat)
			if !tc.private {
				if !flag(obj(prize["reply_markup"])["force_reply"]) {
					t.Fatal("group prize prompt did not open a Telegram reply")
				}
				f.b.api = wizardMembership{f.api, 44, "administrator"}
				f.wizardReply(44, chat, prizePrompt, "别人的奖品")
				f.command(1, chat, "无关的群聊消息")
			}
			reply := func(prompt int64, text string) {
				if tc.private {
					prompt = 0
				}
				f.wizardReply(1, chat, prompt, text)
			}
			reply(prizePrompt, "礼盒 <双人份>")
			_, slotsPrompt := f.wizardPrompt(chat)
			if slotsPrompt == prizePrompt {
				t.Fatal("entering a prize did not advance to the next prompt")
			}
			if !tc.private {
				f.wizardReply(1, chat, prizePrompt, "3")
			}
			reply(slotsPrompt, "0")
			_, slotsPrompt = f.wizardPrompt(chat)
			reply(slotsPrompt, "2")
			mode, modePrompt := f.wizardPrompt(chat)
			modeData := wizardButton(mode, tc.mode)
			f.wizardClick(chat, 1, modePrompt, modeData)
			_, conditionPrompt := f.wizardPrompt(chat)
			if !tc.private {
				reply(conditionPrompt, "1")
				_, conditionPrompt = f.wizardPrompt(chat)
			}
			reply(conditionPrompt, tc.condition)
			preview, previewID := f.wizardPrompt(chat)
			if !strings.Contains(str(preview["text"]), "礼盒 &lt;双人份&gt;") {
				t.Fatalf("preview did not show the escaped prize: %v", preview["text"])
			}
			publish := wizardButton(preview, "发布")
			if publish == "" {
				t.Fatal("missing publish button at preview")
			}
			f.wizardPublished(0)

			f.b.ads.Close()
			if err := f.b.db.Close(); err != nil {
				t.Fatal(err)
			}
			f.start()
			if tc.cancel {
				f.b.api = wizardMembership{f.api, 1, "member"}
				f.wizardClick(chat, 1, previewID, publish)
				f.wizardPublished(0)
				f.b.api = f.api
				f.wizardClick(chat, 1, previewID, wizardButton(preview, "取消", "放弃"))
				f.wizardClick(chat, 1, previewID, publish)
				f.tick()
				f.wizardPublished(0)
				return
			}
			if !tc.private {
				f.b.api = wizardMembership{f.api, 44, "administrator"}
				f.wizardClick(chat, 44, previewID, publish)
				f.wizardClick(-777, 1, previewID, publish)
				f.wizardClick(chat, 1, modePrompt, publish)
				f.wizardPublished(0)
			}
			expectedPrize := "礼盒 <双人份>"
			if tc.private {
				f.wizardClick(chat, 1, previewID, wizardButton(preview, "重新填写"))
				f.wizardClick(chat, 1, previewID, publish)
				f.wizardPublished(0)
				expectedPrize = "更换后的奖品"
				f.command(1, chat, expectedPrize)
				f.command(1, chat, "2")
				mode, modePrompt = f.wizardPrompt(chat)
				f.wizardClick(chat, 1, modePrompt, wizardButton(mode, "定时"))
				f.command(1, chat, "30")
				preview, previewID = f.wizardPrompt(chat)
				publish = wizardButton(preview, "发布")
			}
			started := time.Now()
			f.wizardClick(chat, 1, previewID, publish)
			f.wizardClick(chat, 1, previewID, publish)
			f.tick()
			f.wizardPublished(1)
			r, err := f.b.lotteries.Latest(f.b.group)
			if err != nil || r.Prize != expectedPrize || r.Slots != 2 {
				t.Fatalf("published wrong draft: %+v, %v", r, err)
			}
			if tc.private && (r.Target != 0 || r.Deadline < started.Add(30*time.Minute).Unix() || r.Deadline > time.Now().Add(30*time.Minute).Unix()) {
				t.Errorf("wrong timed draw: %+v", r)
			}
			if !tc.private && (r.Target != 25 || r.Deadline != 0) {
				t.Errorf("wrong participant threshold: %+v", r)
			}
		})
	}
}

func TestLotteryWizardEarlyCancel(t *testing.T) {
	f := newLotteryChatTest(t)
	live := f.create(f.b.group, "2人")
	f.command(1, f.b.group, "/create")
	_, firstPrompt := f.wizardPrompt(f.b.group)
	f.command(1, f.b.group, "/cancel")
	f.wizardReply(1, f.b.group, firstPrompt, "已放弃的奖品")
	f.tick()
	f.wizardPublished(1)
	r, err := f.b.lotteries.ByCard(f.b.group, live.msg)
	if err != nil || r.State != "open" {
		t.Fatalf("discarding a draft affected the live draw: %+v, %v", r, err)
	}
	if _, err := f.b.lotteries.Draft(f.b.group, 1); err != sql.ErrNoRows {
		t.Fatalf("cancelled draft still active: %v", err)
	}
}

func TestLotteryWizardRetryPublishing(t *testing.T) {
	f := newLotteryChatTest(t)
	for _, text := range []string{"/create", "礼盒", "1"} {
		f.command(1, 1, text)
	}
	mode, prompt := f.wizardPrompt(1)
	f.wizardClick(1, 1, prompt, wizardButton(mode, "定时"))
	f.command(1, 1, "30")
	preview, prompt := f.wizardPrompt(1)
	confirm := M{"update_id": f.seq + 1, "callback_query": M{
		"id": "confirm", "from": M{"id": 1}, "data": wizardButton(preview, "发布"),
		"message": M{"message_id": prompt, "chat": M{"id": 1, "type": "private"}, "from": M{"id": f.b.botID, "is_bot": true}},
	}}
	f.api.errors = map[string]error{"sendMessage": &APIError{Code: 503, Description: "Service Unavailable"}}
	if err := f.b.checkpoint(confirm, 0); err == nil {
		t.Fatal("Telegram failed to deliver the card, but the update was acknowledged")
	}
	var number int64
	if err := f.b.db.QueryRow("SELECT id FROM lotteries WHERE card=0").Scan(&number); err != nil {
		t.Fatalf("no durable raffle awaiting publication: %v", err)
	}
	attempts := len(f.api.requests["sendMessage"])
	delete(f.api.errors, "sendMessage")
	if err := f.b.checkpoint(confirm, 0); err != nil {
		t.Fatal(err)
	}
	r, err := f.b.lotteries.Latest(f.b.group)
	if err != nil || r.ID != number || r.Card == 0 {
		t.Fatalf("publication did not recover the confirmed raffle #%d: %+v, %v", number, r, err)
	}
	f.tick()
	sent := f.api.requests["sendMessage"][attempts:]
	if len(sent) != 1 || num(sent[0]["chat_id"]) != f.b.group || wizardButton(sent[0], "报名抽奖") == "" {
		t.Fatalf("recovery should deliver exactly one group card: %v", sent)
	}
	var rows int
	if err := f.b.db.QueryRow("SELECT count(*) FROM lotteries").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("retry left %d raffles: %v", rows, err)
	}
	for _, edit := range f.api.requests["editMessageText"] {
		if num(edit["chat_id"]) == 1 && num(edit["message_id"]) == prompt && strings.Contains(str(edit["text"]), fmt.Sprintf("#%d", number)) {
			return
		}
	}
	t.Fatal("original preview never showed the final raffle number")
}
