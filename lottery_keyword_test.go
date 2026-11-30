package main

import (
	"html"
	"strconv"
	"strings"
	"testing"
	"time"
)

func (f *lotteryChatTest) keywordCard(keyword string) testDrawCard {
	f.t.Helper()
	d, err := f.b.lotteries.StartDraft(1, 1, 73)
	if err != nil {
		f.t.Fatal(err)
	}
	preview := d
	preview.Step, preview.Prompt = "preview", 74
	preview.Prize, preview.Slots = "月卡", 2
	preview.Mode, preview.Condition, preview.Keyword = "count", "2人", keyword
	if err := f.b.lotteries.SaveDraft(d, preview); err != nil {
		f.t.Fatal(err)
	}
	r, err := f.b.lotteries.ConfirmDraft(f.b.group, preview, time.Now(), nil)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.b.publishLottery(r); err != nil {
		f.t.Fatal(err)
	}
	return testDrawCard{strconv.FormatInt(r.ID, 10), int64(len(f.api.requests["sendMessage"]))}
}

func TestLotteryGroupKeywordEntries(t *testing.T) {
	f := newLotteryChatTest(t)
	group := f.b.group
	button := f.create(group, "2人")
	const keyword = "一起拿 <VIP>"
	card := f.keywordCard(keyword)
	msg := f.api.requests["sendMessage"][card.msg-1]
	if num(msg["chat_id"]) != group || !strings.Contains(str(msg["text"]), html.EscapeString(keyword)) || wizardButton(msg, "报名抽奖") != "" {
		t.Fatalf("unexpected keyword card: %v", msg)
	}

	f.command(21, group, "请发送 "+keyword)
	f.command(22, group, strings.ToLower(keyword))
	f.command(23, -777, keyword)
	f.command(24, 24, keyword)
	f.route(M{"chat_join_request": M{"chat": M{"id": group}, "from": M{"id": 97}, "user_chat_id": 97}})
	f.command(97, group, keyword)
	f.command(98, group, keyword) // No longer a member.
	f.click(card, 25, group, card.msg)
	for _, source := range []string{"edited_message", "sender_chat", "bot", "caption", "forward", "via_bot", "before publication"} {
		msg := M{"message_id": 1000 + f.seq, "chat": M{"id": group, "type": "supergroup"}, "from": M{"id": 26}, "text": keyword}
		update := "message"
		switch source {
		case "edited_message":
			update = "edited_message"
		case "sender_chat":
			msg["sender_chat"] = M{"id": group}
		case "bot":
			msg["from"] = M{"id": 27, "is_bot": true}
		case "via_bot":
			msg["via_bot"] = M{"id": 37, "is_bot": true}
		case "caption":
			delete(msg, "text")
			msg["caption"] = keyword
		case "forward":
			msg["forward_origin"] = M{"type": "user", "sender_user": M{"id": 28}}
		case "before publication":
			msg["message_id"] = card.msg - 1
		}
		f.route(M{update: msg})
	}
	assertCount := func(card testDrawCard, want int) {
		t.Helper()
		got, err := f.b.lotteries.ByCard(group, card.msg)
		if err != nil || got.Count != want {
			t.Fatalf("card %d has %d entries; want %d: %v", card.msg, got.Count, want, err)
		}
	}
	assertCount(card, 0)

	f.api.errors = map[string]error{"setMessageReaction": &APIError{Code: 400, Description: "REACTION_INVALID"}}
	firstMessage := 1000 + f.seq
	f.command(11, group, "  "+keyword+"  ")
	delete(f.api.errors, "setMessageReaction")
	f.command(11, group, keyword)
	reactions := f.api.requests["setMessageReaction"]
	if len(reactions) != 1 || num(reactions[0]["chat_id"]) != group || num(reactions[0]["message_id"]) != firstMessage {
		t.Fatalf("expected a single reaction attempt on the first eligible message: %v", reactions)
	}
	assertCount(card, 1)
	assertCount(button, 0)
	f.click(button, 33, group, button.msg)
	assertCount(button, 1)
	f.command(12, group, keyword)
	f.tick()
	f.command(13, group, keyword)
	assertCount(card, 2)
	result := f.finalCard(card, "中奖名单")
	for _, winner := range []string{"tg://user?id=11\"", "tg://user?id=12\""} {
		if !strings.Contains(result, winner) {
			t.Fatalf("winner missing from settled draw: %s", result)
		}
	}
}

func TestLotteryKeywordModeration(t *testing.T) {
	f := newLotteryChatTest(t)
	const keyword = "群庆快乐"
	f.keywordCard(keyword)
	f.b.ai.key, f.b.ai.typesafeKey = "test", "test"
	// Inspect queued moderation jobs directly instead of starting the HTTP workers.
	f.b.ads.start.Do(func() {})

	f.command(11, f.b.group, keyword)
	if f.b.ads.Busy() || len(f.b.chatAI.recent) != 0 {
		t.Fatal("plain keyword was submitted for moderation or added to chat history")
	}
	id := 1000 + f.seq
	f.route(M{"message": M{
		"message_id": id, "chat": M{"id": f.b.group, "type": "supergroup"}, "from": M{"id": 12}, "text": keyword,
		"entities": []any{M{"type": "text_link", "offset": 0, "length": 4, "url": "https://example.com/"}},
	}})
	var queued bool
	if err := f.b.db.QueryRow("SELECT EXISTS(SELECT 1 FROM ad_pending_checks WHERE chat=? AND message=? AND score<0)", f.b.group, id).Scan(&queued); err != nil || !queued {
		t.Fatal("keyword with hidden link bypassed moderation", err)
	}
	f.command(13, f.b.group, "今天读完了这本书。")
	if history := f.b.chatAI.recent; len(history) != 1 || history[0].id == id {
		t.Fatalf("expected only the ordinary message in chat history: %v", history)
	}
}
