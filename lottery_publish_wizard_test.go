package main

import (
	"strings"
	"testing"
)

type publicationWizardTelegram struct {
	*targetOwnerMock
	canPin, canEdit bool
}

func (a *publicationWizardTelegram) Call(method string, p M) (any, error) {
	if method == "getChat" {
		switch p["chat_id"] {
		case "@shopgroup", a.group:
			return M{"id": a.group, "type": "supergroup", "username": "shopgroup", "title": "商店群"}, nil
		case "@shopnews", a.channel:
			return M{"id": a.channel, "type": "channel", "username": "shopnews", "title": "商店公告"}, nil
		}
	}
	if method == "getChatMember" && num(p["user_id"]) == 10009 {
		switch num(p["chat_id"]) {
		case a.group:
			return M{"status": "administrator", "can_pin_messages": a.canPin}, nil
		case a.channel:
			return M{"status": "administrator", "can_post_messages": true, "can_edit_messages": a.canEdit}, nil
		}
	}
	return a.targetOwnerMock.Call(method, p)
}

func TestLotteryWizardPublishesAndPinsSelectedCards(t *testing.T) {
	f := newLotteryChatTest(t)
	a := &publicationWizardTelegram{targetOwnerMock: makeTargetOwnerMock(f)}
	a.owned[a.group], a.owned[a.channel] = true, true
	f.b.api = a
	expectStep := func(step string) {
		t.Helper()
		d, err := f.b.lotteries.Draft(1, 1)
		if err != nil || d.Step != step {
			t.Fatalf("expected draft step %s, got %s (%v)", step, d.Step, err)
		}
	}
	forward := func(text string) {
		t.Helper()
		m := M{"message_id": 1000 + f.seq, "chat": M{"id": 1, "type": "private"}, "from": M{"id": 1},
			"forward_origin": M{"type": "channel", "chat": M{"type": "channel", "id": a.channel}, "message_id": 23}}
		if text != "" {
			m["text"] = text
		} else {
			m["photo"] = []M{{"file_id": "photo"}}
			m["via_bot"] = M{"id": 99, "is_bot": true}
		}
		f.route(M{"message": m})
	}
	expectDenied := func(action, permission, step string) {
		t.Helper()
		f.wizardChoose(1, action)
		replies := f.api.requests["answerCallbackQuery"]
		if !strings.Contains(str(replies[len(replies)-1]["text"]), permission) {
			t.Fatalf("missing permission feedback for %s: %v", action, replies[len(replies)-1])
		}
		expectStep(step)
		f.wizardPublished(0)
	}

	f.command(1, 1, "/create 30m 1 礼盒")
	f.command(1, 1, "https://t.me/shopnews/23")
	expectStep("pubgroup")
	forward("@shopgroup")
	expectStep("pubgroup")
	f.command(1, 1, "https://t.me/shopgroup")
	f.command(1, 1, "https://t.me/shopgroup/13")
	expectStep("pubchannel")
	f.command(1, 1, "https://t.me/shopnews/23")
	expectStep("pubpin")
	expectDenied("置顶报名卡", "置顶消息", "pubpin")
	a.canPin = true
	expectDenied("置顶报名卡", "编辑消息", "pubpin")
	a.canEdit = true
	f.wizardChoose(1, "不置顶")
	f.wizardChoose(1, "修改发布地址和置顶")
	f.command(1, 1, "https://t.me/shopgroup")
	forward("/cancel")
	expectStep("pubpin")
	f.wizardChoose(1, "不置顶")
	f.wizardChoose(1, "修改发布地址和置顶")
	f.command(1, 1, "https://t.me/shopgroup")
	forward("")
	expectStep("pubpin")
	f.wizardChoose(1, "置顶报名卡")
	preview, _ := f.wizardPrompt(1)
	for _, want := range []string{"@shopgroup", "@shopnews", "置顶报名卡：是", "礼盒"} {
		if !strings.Contains(str(preview["text"]), want) {
			t.Fatalf("missing %q in preview: %v", want, preview)
		}
	}
	a.canEdit = false
	expectDenied("确认发布", "编辑消息", "preview")
	a.canEdit = true
	preview, prompt := f.wizardPrompt(1)
	confirm := wizardButton(preview, "确认发布")
	f.wizardClick(1, 1, prompt, confirm)
	f.tick()
	f.wizardClick(1, 1, prompt, confirm)
	f.tick()

	r, err := f.b.lotteries.Latest(f.b.group)
	if err != nil || r.Options.PublishChat != a.group || r.Options.PublishChannel != a.channel || !r.Options.Pin {
		t.Fatalf("wrong published settings: %+v, %v", r, err)
	}
	// The Telegram fixture assigns the send's index as its outgoing message ID.
	cards := map[int64]int64{}
	for i, req := range f.api.requests["sendMessage"] {
		if wizardButton(req, "报名抽奖") == "" {
			continue
		}
		chat := num(req["chat_id"])
		if cards[chat] != 0 || (chat != a.group && chat != a.channel) {
			t.Fatalf("unexpected registration card for chat %d: %v", chat, req)
		}
		cards[chat] = int64(i + 1)
	}
	if len(cards) != 2 || cards[a.group] != r.Card {
		t.Fatalf("registration cards %v, anchor %d", cards, r.Card)
	}
	for _, req := range f.api.requests["pinChatMessage"] {
		chat, id := num(req["chat_id"]), num(req["message_id"])
		if id <= 0 || cards[chat] != id || !flag(req["disable_notification"]) {
			t.Fatalf("unexpected pin %v; remaining registration cards %v", req, cards)
		}
		delete(cards, chat)
	}
	if len(cards) != 0 {
		t.Fatalf("unpinned registration cards %v", cards)
	}
}
