package main

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"strings"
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
			if r.Header.Get("Authorization") != "Bearer judge" || !strings.Contains(str(p["state"]), "引用") {
				t.Errorf("judge payload %v", p)
			}
			fmt.Fprint(w, `{"answers":{"needs_web_search":{"noul":0.81}}}`)
		case "/search":
			searched++
			if r.Header.Get("x-api-key") != "search" || !strings.Contains(str(p["query"]), "引用") {
				t.Errorf("search payload: %v", p)
			}
			fmt.Fprint(w, `{"results":[{"url":"https://example.org","text":"今天的消息"}]}`)
		case "/chat/completions":
			answered++
			if r.Header.Get("Authorization") != "Bearer chat" || !strings.Contains(fmt.Sprint(p["messages"]), "https://example.org") {
				t.Errorf("chat payload %v", p)
			}
			fmt.Fprint(w, `{"model":"served-model","choices":[{"message":{"content":"**<今天>**"}}]}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	a := newAI(map[string]string{"AI_API_BASE": server.URL, "AI_API_KEY": "chat", "EXA_API_KEY": "search", "TYPESAFE_API_KEY": "judge"})
	a.judgeURL, a.searchURL = server.URL+"/judge", server.URL+"/search"
	parts, err := a.Ask("这是真的吗？", []string{"[引用] 今天的新闻"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"&lt;今天&gt;", "served-model", "需要联网 0.81", "已联网（1 条结果）"} {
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
	got, err := a.Ask("图片", nil, []byte{0x89, 'P', 'N', 'G'})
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
			if _, ok := a.AdScore("hello"); ok {
				t.Fatal("accepted invalid message verdict")
			}
		})
	}
}

func TestAISplitKeepsUTF16AndEntities(t *testing.T) {
	input := strings.Repeat("🔥<&字", 950)
	var decoded strings.Builder
	for _, s := range splitAIAnswer(input, 3500) {
		if len(utf16.Encode([]rune(s))) > 3500 {
			t.Fatal("oversize escaped output")
		}
		decoded.WriteString(html.UnescapeString(s))
	}
	if decoded.String() != input {
		t.Fatal("split corrupted text")
	}
}

func TestAIBudgetPreventsRetry(t *testing.T) {
	n := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n++; w.WriteHeader(429) }))
	defer s.Close()
	a := newAI(map[string]string{"AI_API_BASE": s.URL})
	_, err := a.chat(nil, time.Now().Add(time.Second))
	if err == nil || !strings.Contains(err.Error(), "限流") || n != 1 {
		t.Fatalf("calls=%d, error=%v", n, err)
	}
}

func TestChatAIHandlesUTF16AndConversation(t *testing.T) {
	c := newChatAI(&Bot{group: -1, botID: 3, username: "Robot"})
	msg := M{"message_id": 2, "from": M{"id": 8, "first_name": "甲"}, "chat": M{"id": -1}, "text": "😀 @ROBOT 怎么样", "entities": []any{M{"type": "mention", "offset": 3, "length": 6}}}
	if got, ok := c.MentionQuestion(msg); !ok || got != "😀 怎么样" {
		t.Fatalf("mention %q %v", got, ok)
	}
	msg["entities"] = []any{M{"type": "text_mention", "offset": 1, "length": 2, "user": M{"id": 3}}}
	if _, ok := c.MentionQuestion(msg); ok {
		t.Fatal("accepted mid-surrogate entity")
	}
	c.Remember(msg)
	msg = M{"message_id": 3, "chat": M{"id": -1}, "reply_to_message": M{"message_id": 1, "caption": "风景", "from": M{"first_name": "乙"}, "photo": []any{M{"file_id": "small"}, M{"file_id": "large"}}}}
	got := strings.Join(c.history(msg), "\n")
	for _, s := range []string{"乙：（图片） 风景", "甲：😀"} {
		if !strings.Contains(got, s) {
			t.Errorf("missing %s in %q", s, got)
		}
	}
	if id := aiImageID(obj(msg["reply_to_message"])); id != "large" {
		t.Errorf("file=%s", id)
	}
	if id := aiImageID(M{"document": M{"file_size": maxAIImageBytes + 1, "mime_type": "image/jpeg", "file_id": "oversize"}}); id != "" {
		t.Error("oversize document")
	}
}
