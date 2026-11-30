package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
)

func TestAISearchAndModelMessages(t *testing.T) {
	var judged, searched, answered int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p M
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
			return
		}
		switch r.URL.Path {
		case "/judge":
			judged++
			if r.Header.Get("Authorization") != "Bearer judge" || str(p["state"]) != "这是真的吗？\n今天的新闻" {
				t.Errorf("judge payload %v", p)
			}
			fmt.Fprint(w, `{"answers":{"needs_web_search":{"noul":0.81}}}`)
		case "/search":
			searched++
			if r.Header.Get("x-api-key") != "search" || str(p["query"]) != "这是真的吗？\n今天的新闻" {
				t.Errorf("search payload: %v", p)
			}
			fmt.Fprint(w, `{"results":[{"url":"https://example.org","text":"今天的消息"}]}`)
		case "/chat/completions":
			answered++
			if r.Header.Get("Authorization") != "Bearer chat" || !strings.Contains(fmt.Sprint(p["messages"]), "https://example.org") {
				t.Errorf("chat payload %v", p)
			}
			var supplied strings.Builder
			for _, entry := range list(p["messages"]) {
				m := obj(entry)
				s := str(m["content"])
				if m["role"] == "user" {
					supplied.WriteString(s)
				} else if strings.Contains(s, "@member") || strings.Contains(s, "https://example.org") {
					t.Error("external data placed in system prompt")
				}
			}
			if !strings.Contains(supplied.String(), "@member") || !strings.Contains(supplied.String(), "https://example.org") {
				t.Error("missing user-level context")
			}
			fmt.Fprint(w, `{"model":"served-model","choices":[{"message":{"content":"#include <今天> 2**10 __init__"}}]}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	a := newAI(map[string]string{"AI_API_BASE": server.URL, "AI_API_KEY": "chat", "EXA_API_KEY": "search", "TYPESAFE_API_KEY": "judge"})
	a.judgeURL, a.searchURL = server.URL+"/judge", server.URL+"/search"
	parts, err := a.Ask("这是真的吗？", aiHistory{quote: "今天的新闻", lines: []string{"[引用] @member：今天的新闻", "[聊天] 另一位成员的发言"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"#include <今天> 2**10 __init__", "served-model", "需要联网 0.81", "已联网（1 条结果）"} {
		if !strings.Contains(parts[0], s) {
			t.Errorf("missing %s in %q", s, parts)
		}
	}
	if judged != 1 || searched != 1 || answered != 1 {
		t.Fatalf("calls: %d %d %d", judged, searched, answered)
	}
}

func TestAIImageFallbackAndEmptyAnswer(t *testing.T) {
	count := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count++
		var p M
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
			return
		}
		messages := fmt.Sprint(p["messages"])
		switch count {
		case 1:
			if !strings.Contains(messages, "data:image/png;base64,") {
				t.Error("missing image")
			}
			w.WriteHeader(422)
		case 2:
			if strings.Contains(messages, "image_url") {
				t.Error("image sent twice")
			}
			fmt.Fprint(w, `{"choices":[]}`)
		case 3:
			if !strings.Contains(messages, "最终回答") {
				t.Error("no final-answer request")
			}
			fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
		default:
			t.Error("unexpected retry")
		}
	}))
	defer s.Close()
	a := newAI(map[string]string{"AI_API_BASE": s.URL})
	got, err := a.Ask("图片", aiHistory{}, []byte{0x89, 'P', 'N', 'G'})
	if err != nil || len(got) != 1 || !strings.Contains(got[0], "附图未被模型识别") || count != 3 {
		t.Fatalf("%v %v", got, err)
	}
}

func TestAIUnsafeVerdictsNeverModerate(t *testing.T) {
	for _, prob := range []string{`"NaN"`, `null`, `"oops"`, `1.5`, `-1`} {
		t.Run(prob, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"answers":{"is_ad_profile":{"noul":%s},"is_ad":{"noul":%s}}}`, prob, prob)
			}))
			defer s.Close()
			a := newAI(map[string]string{"TYPESAFE_API_KEY": "x"})
			a.judgeURL = s.URL
			if _, ok := a.ProfileAdScore("名字", "简介"); ok {
				t.Fatal("accepted invalid profile verdict")
			}
			if _, err := a.AdScore("hello"); err == nil {
				t.Fatal("accepted invalid message verdict")
			}
		})
	}
}

func TestAdScorePreservesRetryAfter(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		http.Error(w, "temporarily unavailable", http.StatusTooManyRequests)
	}))
	defer s.Close()
	a := newAI(map[string]string{"TYPESAFE_API_KEY": "x"})
	a.judgeURL = s.URL
	_, err := a.AdScore("hello")
	if got := httpRetryDelay(err, time.Second); got != 2*time.Minute {
		t.Fatalf("retry delay = %s, want 2m", got)
	}
}

func TestAISplitKeepsPlainTextAndUTF16(t *testing.T) {
	input := strings.Repeat("🔥<&字", 950)
	var decoded strings.Builder
	parts := splitAIAnswer(input, 3500)
	if len(parts) != 2 {
		t.Fatalf("got %d parts for 4750 UTF-16 units", len(parts))
	}
	for _, s := range parts {
		if len(utf16.Encode([]rune(s))) > 3500 {
			t.Fatal("oversize output")
		}
		decoded.WriteString(s)
	}
	if decoded.String() != input {
		t.Fatal("split corrupted text")
	}
}

func TestAIBudgetPreventsRetry(t *testing.T) {
	n := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(429)
	}))
	defer s.Close()
	a := newAI(map[string]string{"AI_API_BASE": s.URL})
	_, err := a.chat(nil, time.Now().Add(time.Minute))
	if err == nil || !strings.Contains(err.Error(), "限流") || n != 1 {
		t.Fatalf("calls=%d, error=%v", n, err)
	}
}

func TestChatAIHandlesUTF16AndConversation(t *testing.T) {
	c := newChatAI(&Bot{group: -1, botID: 3, username: "Robot", ai: newAI(map[string]string{"AI_API_KEY": "fixture"})})
	msg := M{"message_id": 2, "from": M{"id": 8, "first_name": "甲"}, "chat": M{"id": -1}, "text": "😀 @ROBOT 怎么样", "entities": []any{M{"type": "mention", "offset": 3, "length": 6}}}
	if got, ok := c.MentionQuestion(msg); !ok || got != "😀 怎么样" {
		t.Fatalf("mention %q %v", got, ok)
	}
	msg["entities"] = []any{M{"type": "text_mention", "offset": 1, "length": 2, "user": M{"id": 3}}}
	if _, ok := c.MentionQuestion(msg); ok {
		t.Fatal("accepted mid-surrogate entity")
	}
	c.remember(msg, false)
	c.remember(M{"message_id": 4, "message_thread_id": 7, "is_topic_message": true, "chat": M{"id": -1}, "from": M{"id": 8}, "text": "其他话题的发言"}, false)
	msg = M{"message_id": 3, "chat": M{"id": -1}, "reply_to_message": M{"message_id": 1, "caption": "风景", "from": M{"first_name": "乙"}, "photo": []any{M{"file_id": "small"}, M{"file_id": "large"}}}}
	msg["text"], msg["from"] = "当前提问", M{"id": 8}
	c.remember(msg, false)
	history := c.history(msg)
	got := strings.Join(history.lines, "\n")
	if strings.Contains(got, "其他话题") || strings.Contains(got, "当前提问") || history.quote != "（图片） 风景" {
		t.Fatalf("unexpected history %v", history)
	}
	for _, s := range []string{"乙：（图片） 风景", "甲：😀"} {
		if !strings.Contains(got, s) {
			t.Errorf("missing %s in %q", s, got)
		}
	}
	if id, ok := aiImageID(obj(msg["reply_to_message"])); id != "large" || !ok {
		t.Errorf("file=%s", id)
	}
	if id, ok := aiImageID(M{"document": M{"file_size": maxAIImageBytes + 1, "mime_type": "image/jpeg", "file_id": "oversize"}}); id != "" || !ok {
		t.Error("oversize document")
	}
	if id, ok := aiImageID(M{"document": M{"mime_type": "image/png", "file_id": "unknown_size"}}); id != "unknown_size" || !ok {
		t.Error("image document with optional file_size omitted was lost")
	}
	if id, _ := aiImageID(M{"photo": []any{M{"file_id": "small"}, M{"file_id": "oversize", "file_size": maxAIImageBytes + 1}}}); id != "small" {
		t.Error("did not use smaller photo")
	}
}

func TestAIUsesOnlySelectedQuote(t *testing.T) {
	chat := newChatAI(&Bot{group: -1, ai: newAI(map[string]string{"AI_API_KEY": "fixture"})})
	original := M{"message_id": 1, "chat": M{"id": -1}, "from": M{"id": 7}, "text": "前文，选中的这句话，后文。"}
	chat.remember(original, false)
	request := M{"message_id": 2, "reply_to_message": original, "quote": M{"text": "选中的这句话", "is_manual": true}}
	history := chat.history(request)
	if history.quote != "选中的这句话" || len(history.lines) != 1 || history.lines[0] != "[引用] 成员：选中的这句话" {
		t.Fatalf("selected quote expanded: %#v", history)
	}
	request["quote"] = M{"text": ""}
	if history = chat.history(request); history.quote != "" || len(history.lines) != 0 {
		t.Fatalf("empty partial quote expanded: %#v", history)
	}
}

func TestAIHistoryAfterEditsAndModeration(t *testing.T) {
	f := makeVerificationFixture(t)
	b := f.v.b
	b.ai.key = "fixture"
	message := func(update string, id int, text string) {
		t.Helper()
		msg := M{"message_id": id, "chat": M{"id": b.group}, "from": M{"id": 7}, "text": text}
		if update == "edited_message" {
			msg["edit_date"] = time.Now().Unix()
		}
		if err := b.handle(M{update: msg}); err != nil {
			t.Fatal(err)
		}
	}
	message("message", 10, "旧正文")
	message("message", 11, "正常发言")
	message("edited_message", 10, "修正后的发言")
	message("edited_message", 9, "未收录的旧消息")
	history := func() string { return strings.Join(b.chatAI.history(M{"message_id": 12}).lines, "\n") }
	if got := history(); got != "[聊天] 成员：修正后的发言\n[聊天] 成员：正常发言" {
		t.Fatalf("unexpected context after edit: %q", got)
	}
	message("edited_message", 10, "/help")
	if err := b.ads.punish(t.Context(), adJob{id: 11, uid: 7}, 1); err != nil {
		t.Fatal(err)
	}
	if got := history(); got != "" {
		t.Fatalf("retained withdrawn or removed text: %q", got)
	}
}

func TestChatAIShutdownCancelsActiveAndQueuedReplies(t *testing.T) {
	modelStarted := make(chan struct{}, 3)
	var reactions, replies atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/chat/completions":
			modelStarted <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
				t.Error("model request was not cancelled")
			}
		case "/setMessageReaction":
			reactions.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/sendMessage":
			replies.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"chat":{"id":-1}}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	api := NewTelegram("fixture")
	api.base = srv.URL + "/"
	a := newAI(map[string]string{"AI_API_KEY": "fixture", "AI_API_BASE": srv.URL})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.ctx = ctx
	c := newChatAI(&Bot{ai: a, api: api, group: -1})
	for id := 1; id <= 3; id++ {
		msg := M{"message_id": id, "from": M{"id": id}, "chat": M{"id": -1}}
		if err := c.Reply(msg, "一个问题"); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		select {
		case <-modelStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("model worker did not start")
		}
	}
	cancel()
	c.workers.Wait()
	if c.running != 0 || len(modelStarted) != 0 || replies.Load() != 0 || reactions.Load() != 2 {
		t.Fatalf("running=%d extra model requests=%d replies=%d reactions=%d", c.running, len(modelStarted), replies.Load(), reactions.Load())
	}
}

func TestAIReplyRetainsAnswerDuringFloodWait(t *testing.T) {
	var sends, models atomic.Int32
	var rejectedAt time.Time
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chat/completions":
			models.Add(1)
			fmt.Fprint(w, `{"choices":[{"message":{"content":"回答"}}]}`)
		case "/sendMessage":
			var body M
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !strings.HasPrefix(str(body["text"]), "回答") || body["parse_mode"] != nil || num(body["message_thread_id"]) != 42 {
				t.Error("answer was lost or moved to a different topic", body, err)
			}
			if sends.Add(1) == 1 {
				rejectedAt = time.Now()
				w.WriteHeader(429)
				fmt.Fprint(w, `{"ok":false,"parameters":{"retry_after":1}}`)
				return
			}
			if time.Since(rejectedAt) < time.Second {
				t.Error("answer retried before Telegram's flood wait elapsed")
			}
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":11,"chat":{"id":-1}}}`)
		default:
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		}
	}))
	defer s.Close()
	a := newAI(map[string]string{"AI_API_BASE": s.URL, "AI_API_KEY": "fixture"})
	api := NewTelegram("fixture")
	api.base = s.URL + "/"
	c := newChatAI(&Bot{ai: a, api: api})
	if err := c.Reply(M{"chat": M{"id": -1}, "message_id": 10, "message_thread_id": 42, "is_topic_message": true, "from": M{"id": 7}}, "怎么处理"); err != nil {
		t.Fatal(err)
	}
	c.workers.Wait()
	if sends.Load() != 2 || models.Load() != 1 {
		t.Fatalf("reply attempts %d, model calls %d", sends.Load(), models.Load())
	}
}

func TestChatAIRepliesToOrdinaryThread(t *testing.T) {
	const question = "这段代码有什么问题？\nif ready:\n    run('a  b')"
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeObject(r.Body)
		messages := list(p["messages"])
		if err != nil || len(messages) == 0 || str(obj(messages[len(messages)-1])["content"]) != question {
			t.Errorf("question changed before model request: %v, %v", p, err)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer model.Close()
	api := &verificationTelegram{requests: map[string][]M{}}
	cfg := map[string]string{"AI_API_BASE": model.URL, "AI_API_KEY": "fixture", "AI_THINKING_STICKER": "sticker"}
	c := newChatAI(&Bot{ai: newAI(cfg), api: api, cfg: cfg, username: "PrimaryBot", aliases: []string{"Bottestbot"}})
	msg := M{"chat": M{"id": -1}, "message_id": 11, "message_thread_id": 10, "from": M{"id": 7},
		"text": "@BOTTESTBOT " + question, "entities": []any{M{"type": "mention", "offset": 0, "length": 11}}}
	q, mentioned := c.MentionQuestion(msg)
	if !mentioned {
		t.Fatal("unrecognized bot mention")
	}
	if err := c.Reply(msg, q); err != nil {
		t.Fatal(err)
	}
	c.workers.Wait()
	for _, method := range []string{"sendSticker", "sendMessage"} {
		calls := api.requests[method]
		if len(calls) != 1 || calls[0]["message_thread_id"] != nil || num(obj(calls[0]["reply_parameters"])["message_id"]) != 11 {
			t.Fatalf("%s: %v", method, calls)
		}
	}
}

func TestChatAIOversizeAttachmentDoesNotSubstituteQuotedImage(t *testing.T) {
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeObject(r.Body)
		messages := list(p["messages"])
		if err != nil || len(messages) < 2 || obj(messages[len(messages)-1])["content"] != "这张图？" ||
			!strings.Contains(str(obj(messages[len(messages)-2])["content"]), "看不到图片") {
			t.Error("model did not receive the missing-image context", err)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"看不到图片"}}]}`)
	}))
	defer model.Close()
	api := &verificationTelegram{requests: map[string][]M{}}
	c := newChatAI(&Bot{ai: newAI(map[string]string{"AI_API_BASE": model.URL, "AI_API_KEY": "fixture"}), api: api})
	msg := M{"chat": M{"id": -1}, "message_id": 12, "from": M{"id": 7},
		"document":         M{"file_id": "current", "mime_type": "image/png", "file_size": maxAIImageBytes + 1},
		"reply_to_message": M{"photo": []any{M{"file_id": "other"}}}}
	if err := c.Reply(msg, "这张图？"); err != nil {
		t.Fatal(err)
	}
	c.workers.Wait()
	if len(api.requests["getFile"]) != 0 || len(api.requests["sendMessage"]) != 1 {
		t.Fatal("queried a different image or failed to answer")
	}
}
