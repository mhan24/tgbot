package main

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type lotteryTestTelegram struct{ verificationTelegram }

func (a *lotteryTestTelegram) Call(method string, p M) (any, error) {
	if method == "getChatMember" {
		switch num(p["user_id"]) {
		case 1, 10009:
			return M{"status": "administrator"}, nil
		case 98:
			return M{"status": "left"}, nil
		default:
			return M{"status": "member"}, nil
		}
	}
	return a.verificationTelegram.Call(method, p)
}

type lotteryChatTest struct {
	t    *testing.T
	path string
	b    *Bot
	api  *lotteryTestTelegram
	seq  int64
}

func newLotteryChatTest(t *testing.T) *lotteryChatTest {
	t.Helper()
	api := &lotteryTestTelegram{verificationTelegram{requests: map[string][]M{}}}
	f := &lotteryChatTest{t: t, path: filepath.Join(t.TempDir(), "bot.sqlite3"), api: api}
	f.start()
	return f
}

func (f *lotteryChatTest) start() {
	f.t.Helper()
	db, err := openDB(f.path, false)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { db.Close() })
	b, err := newBot(db, verificationTestConfig(), f.api)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(b.ads.Close)
	b.username, b.botID = "drawbot", 10009
	f.b = b
}

func (f *lotteryChatTest) route(update M) {
	f.t.Helper()
	f.seq++
	update["update_id"] = f.seq
	if err := f.b.checkpoint(update, 0); err != nil {
		f.t.Fatal(err)
	}
}

func (f *lotteryChatTest) command(uid, chat int64, text string) {
	f.t.Helper()
	kind := "supergroup"
	if chat == uid {
		kind = "private"
	}
	f.route(M{"message": M{"message_id": 1000 + f.seq, "chat": M{"id": chat, "type": kind}, "from": M{"id": uid, "first_name": "admin"}, "text": text}})
}

type testDrawCard struct {
	id  string
	msg int64
}

func TestLotteryCommandsRequireNumberForExternalReply(t *testing.T) {
	f := newLotteryChatTest(t)
	card := f.create(f.b.group, "3人")
	f.command(1, f.b.group, "/create")
	msg := M{"chat": M{"id": f.b.group, "type": "supergroup"}, "from": M{"id": 1}, "is_topic_message": true,
		"message_thread_id": 78, "external_reply": M{"chat": M{"id": -77}, "message_id": card.msg}}
	for _, cmd := range []string{"/winlist", "/cancel", "/winlist " + card.id, "/cancel " + card.id} {
		msg["text"], msg["message_id"] = cmd, 1000+f.seq
		f.route(M{"message": msg})
		sends := f.api.requests["sendMessage"]
		last := sends[len(sends)-1]
		want := "编号"
		if strings.Contains(cmd, " ") {
			want = "抽奖 #" + card.id
		}
		if !strings.Contains(str(last["text"]), want) || num(last["message_thread_id"]) != 78 {
			t.Errorf("%s: unexpected reply %v", cmd, last)
		}
		d, err := f.b.lotteries.Draft(f.b.group, 1)
		if err != nil || d.Step != "prize" {
			t.Fatalf("%s discarded an unrelated draft: %s, %v", cmd, d.Step, err)
		}
		draw, err := f.b.lotteries.ByCard(f.b.group, card.msg)
		if err != nil || (draw.State == "cancelled") != (cmd == "/cancel "+card.id) {
			t.Fatalf("%s: draw state=%q, err=%v", cmd, draw.State, err)
		}
	}
}

func (f *lotteryChatTest) create(chat int64, condition string) testDrawCard {
	f.t.Helper()
	sent := len(f.api.requests["sendMessage"])
	f.command(1, chat, "/create "+condition+" 1 周边礼盒")
	f.chooseHomePublication(chat)
	f.wizardChoose(chat, "确认发布")
	for i, p := range f.api.requests["sendMessage"][sent:] {
		if p["chat_id"] != f.b.group {
			continue
		}
		rows, _ := obj(p["reply_markup"])["inline_keyboard"].([][]M)
		for _, row := range rows {
			for _, btn := range row {
				if id, ok := strings.CutPrefix(str(btn["callback_data"]), "lottery:join:"); ok {
					return testDrawCard{id, int64(sent + i + 1)}
				}
			}
		}
	}
	f.t.Fatal("creation did not publish a join button in the configured group")
	return testDrawCard{}
}

func (f *lotteryChatTest) click(card testDrawCard, uid, chat, message int64) {
	f.t.Helper()
	acks := len(f.api.requests["answerCallbackQuery"])
	callbackID := strconv.FormatInt(2000+f.seq, 10)
	f.route(M{"callback_query": M{
		"id": callbackID, "from": M{"id": uid, "first_name": fmt.Sprintf("member%d", uid)},
		"data":    "lottery:join:" + card.id,
		"message": M{"message_id": message, "chat": M{"id": chat, "type": "supergroup"}, "from": M{"id": f.b.botID, "is_bot": true}},
	}})
	log := f.api.requests["answerCallbackQuery"]
	if len(log) != acks+1 || log[acks]["callback_query_id"] != callbackID {
		f.t.Fatalf("missing callback acknowledgement for %s", callbackID)
	}
}

func (f *lotteryChatTest) tick() {
	f.t.Helper()
	if err := f.b.lotteryTick(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *lotteryChatTest) finalCard(card testDrawCard, stateText string) string {
	f.t.Helper()
	for _, p := range f.api.requests["editMessageText"] {
		if num(p["chat_id"]) != f.b.group || num(p["message_id"]) != card.msg || !strings.Contains(str(p["text"]), stateText) {
			continue
		}
		rows, ok := obj(p["reply_markup"])["inline_keyboard"].([][]M)
		if !ok || len(rows) != 0 {
			f.t.Fatal("final card still enables joining")
		}
		return str(p["text"])
	}
	f.t.Fatalf("no final edit on original card %d (%s)", card.msg, stateText)
	return ""
}

func TestLotteryGroupRoutingAndJoining(t *testing.T) {
	f := newLotteryChatTest(t)
	f.command(22, f.b.group, "/create 3人 1 禁止发布")
	f.command(22, 22, "/create 3人 1 禁止发布")
	var rows int
	if err := f.b.db.QueryRow("SELECT COUNT(*) FROM lotteries").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("non-admin creation left %d lotteries: %v", rows, err)
	}
	card := f.create(f.b.group, "3人")
	f.route(M{"chat_join_request": M{"chat": M{"id": f.b.group}, "from": M{"id": 97}, "user_chat_id": 97}})
	f.click(card, 97, f.b.group, card.msg)     // A verification challenge is still pending.
	f.click(card, 98, f.b.group, card.msg)     // Outside the group.
	f.click(card, 96, -777, card.msg)          // Forwarded to another group.
	f.click(card, 95, f.b.group, card.msg+400) // Another copy within the same group.
	f.click(card, 11, f.b.group, card.msg)
	f.click(card, 11, f.b.group, card.msg)
	f.click(card, 12, f.b.group, card.msg)
	f.tick()
	for _, p := range f.api.requests["editMessageText"] {
		if strings.Contains(str(p["text"]), "中奖名单") {
			t.Fatal("ineligible or duplicate user triggered an early draw")
		}
	}
	f.click(card, 13, f.b.group, card.msg)
	f.tick()
	text := f.finalCard(card, "中奖名单")
	if !strings.Contains(text, "报名人数：3 人") || strings.Count(text, "tg://user?id=") != 1 || !(strings.Contains(text, "member11") || strings.Contains(text, "member12") || strings.Contains(text, "member13")) {
		t.Fatalf("unexpected winner or entry count: %s", text)
	}
	f.click(card, 14, f.b.group, card.msg)
	for _, command := range []string{"/winlist", "/winlist " + card.id} {
		before := len(f.api.requests["sendMessage"])
		f.command(21, f.b.group, command)
		sent := f.api.requests["sendMessage"]
		if len(sent) <= before || !strings.Contains(str(sent[len(sent)-1]["text"]), "中奖名单") || !strings.Contains(str(sent[len(sent)-1]["text"]), "周边礼盒") {
			t.Fatalf("missing result for %s: %v", command, sent[before:])
		}
	}
}

func TestLotteryPrivateAdminCancelAndRestart(t *testing.T) {
	f := newLotteryChatTest(t)
	cancelled := f.create(1, "3人")
	f.command(22, f.b.group, "/cancel "+cancelled.id)
	f.click(cancelled, 11, f.b.group, cancelled.msg)
	f.command(1, 1, "/cancel "+cancelled.id)
	f.tick()
	if text := f.finalCard(cancelled, "已取消"); !strings.Contains(text, "报名人数：1 人") {
		t.Fatalf("unauthorized cancellation blocked registration: %s", text)
	}

	timed := f.create(1, "1m")
	f.click(timed, 24, f.b.group, timed.msg)
	if _, err := f.b.db.Exec("UPDATE lotteries SET deadline=1 WHERE id=?", timed.id); err != nil {
		t.Fatal(err)
	}
	f.b.ads.Close()
	if err := f.b.db.Close(); err != nil {
		t.Fatal(err)
	}
	f.start()
	f.b.maintenance()
	if text := f.finalCard(timed, "中奖名单"); !strings.Contains(text, "member24") {
		t.Fatalf("restart lost the participant: %s", text)
	}
}

func TestLotteryRetryAfterResultCardDisappears(t *testing.T) {
	f := newLotteryChatTest(t)
	card := f.create(f.b.group, "2人")
	f.click(card, 11, f.b.group, card.msg)
	f.click(card, 12, f.b.group, card.msg)

	sent := len(f.api.requests["sendMessage"])
	edited := len(f.api.requests["editMessageText"])
	f.api.errors = map[string]error{"editMessageText": &APIError{Code: 503, Description: "Service Unavailable"}}
	if err := f.b.lotteryTick(); err == nil {
		t.Fatal("failed result edit was marked successful")
	}
	first := f.finalCard(card, "中奖名单")
	notices := f.api.requests["sendMessage"][sent:]
	if len(notices) != 1 || notices[0]["reply_markup"] != nil || num(notices[0]["chat_id"]) != f.b.group || !strings.Contains(str(notices[0]["text"]), "tg://user?id=") {
		t.Fatal("the result notice must still reach the group when the original card cannot be edited", notices)
	}

	f.api.errors["editMessageText"] = &APIError{Code: 400, Description: "Bad Request: message to edit not found"}
	beforeReplacement := len(f.api.requests["sendMessage"])
	f.tick()
	sends, edits := f.api.requests["sendMessage"], f.api.requests["editMessageText"][edited:]
	if len(edits) != 2 || edits[1]["text"] != first || len(sends) != beforeReplacement+1 || sends[beforeReplacement]["text"] != first || sends[beforeReplacement]["chat_id"] != f.b.group {
		t.Fatal("retry did not publish the original winners once in the group")
	}
	bound, err := f.b.lotteries.ByCard(f.b.group, int64(beforeReplacement+1))
	if err != nil || strconv.FormatInt(bound.ID, 10) != card.id || bound.State != "drawn" || len(bound.Winners) != 1 {
		t.Fatalf("replacement card was not bound to the finished draw: %+v, %v", bound, err)
	}
	f.tick()
	if len(f.api.requests["sendMessage"]) != len(sends) || len(f.api.requests["editMessageText"]) != edited+len(edits) {
		t.Fatal("finished replacement card was published again")
	}
}

func TestLotteryAvatarRuleOnExistingRegistrations(t *testing.T) {
	for _, command := range []string{"maintenance", "/winlist", "/cancel"} {
		t.Run(command, func(t *testing.T) {
			f := newLotteryChatTest(t)
			card := f.create(1, "3人")
			f.click(card, 11, f.b.group, card.msg)
			f.click(card, 12, f.b.group, card.msg)
			f.start() // The first two entries were already registered before startup.
			checks := 0
			f.b.api = avatarTestTelegram{Telegram: f.api, photo: func(uid int64) (any, error) {
				checks++
				if uid == 12 {
					return M{"total_count": 1, "photos": [][]M{{{"file_id": "visible-at-draw"}}}}, nil
				}
				return M{"total_count": 0, "photos": [][]M{}}, nil
			}}
			f.tick()
			f.click(card, 13, f.b.group, card.msg)
			if checks != 0 {
				t.Fatal("checked photos before settlement")
			}
			if command == "maintenance" {
				f.tick()
			} else {
				f.command(1, 1, command+" "+card.id)
			}
			r, err := f.b.lotteries.Latest(f.b.group)
			if err != nil || r.State != "drawn" || r.Count != 3 || len(r.Winners) != 1 || r.Winners[0].UID != 12 || checks != 3 {
				t.Fatalf("result %+v, err %v, photo checks %d", r, err, checks)
			}
			f.command(1, 1, "/winlist "+card.id)
			f.tick()
			if checks != 3 {
				t.Fatal("a published result was checked again")
			}
		})
	}
}

func TestCancelFinishedDrawDoesNotRepublishDeletedCard(t *testing.T) {
	f := newLotteryChatTest(t)
	card := f.create(1, "2人")
	f.click(card, 11, f.b.group, card.msg)
	f.click(card, 12, f.b.group, card.msg)
	f.tick()
	f.api.errors = map[string]error{"editMessageText": &APIError{Code: 400, Description: "message to edit not found"}}
	edits := len(f.api.requests["editMessageText"])
	sends := len(f.api.requests["sendMessage"])
	f.command(1, 1, "/cancel "+card.id)
	posts := f.api.requests["sendMessage"][sends:]
	if len(f.api.requests["editMessageText"]) != edits || len(posts) != 1 || num(posts[0]["chat_id"]) != 1 || !strings.Contains(str(posts[0]["text"]), "已开奖") {
		t.Fatal("cancel republished a finished draw or omitted the private status", posts)
	}
}
