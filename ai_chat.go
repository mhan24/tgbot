package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

const maxAIImageBytes = 5 * 1024 * 1024

type historyEntry struct {
	id, thread   int64
	author, text string
}

type aiHistory struct {
	quote string   // Only explicitly quoted text is eligible for external search.
	lines []string // Same-topic context for the answer model.
}

type ChatAI struct {
	b       *Bot
	workers sync.WaitGroup
	recent  []historyEntry // Only accessed by the update loop, for the one managed group.
	mu      sync.Mutex
	last    map[int64]time.Time
	running int
	slots   chan struct{}
}

func newChatAI(b *Bot) *ChatAI {
	return &ChatAI{b: b, last: make(map[int64]time.Time), slots: make(chan struct{}, 2)}
}

func displayName(user M) string {
	name := strings.TrimSpace(str(user["first_name"]))
	if name == "" {
		name = "成员"
	}
	if username := strings.TrimSpace(str(user["username"])); username != "" {
		name += "（@" + username + "）"
	}
	return name
}

func (c *ChatAI) Remember(message M) {
	if !c.b.ai.Enabled() {
		return
	}
	sender := obj(message["from"])
	text := strings.TrimSpace(str(message["text"]))
	if num(obj(message["chat"])["id"]) != c.b.group || text == "" || strings.HasPrefix(text, "/") ||
		message["sender_chat"] != nil || flag(sender["is_bot"]) || num(sender["id"]) == c.b.botID {
		return
	}
	id := num(message["message_id"])
	if len(c.recent) > 0 && c.recent[len(c.recent)-1].id == id {
		return
	}
	c.recent = append(c.recent, historyEntry{id, num(message["message_thread_id"]), displayName(sender), clipRunes(text, 500)})
	if len(c.recent) > 10 {
		c.recent = c.recent[len(c.recent)-10:]
	}
}

func aiImageID(message M) string {
	photos := list(message["photo"])
	for i := len(photos) - 1; i >= 0; i-- {
		photo := obj(photos[i])
		if id := str(photo["file_id"]); id != "" && num(photo["file_size"]) <= maxAIImageBytes {
			return id
		}
	}
	doc := obj(message["document"])
	size := num(doc["file_size"])
	if strings.HasPrefix(str(doc["mime_type"]), "image/") && size > 0 && size <= maxAIImageBytes {
		return str(doc["file_id"])
	}
	return ""
}

func (c *ChatAI) history(message M) aiHistory {
	quoted := obj(message["reply_to_message"])
	quoteID, id := num(quoted["message_id"]), num(message["message_id"])
	thread := num(message["message_thread_id"])
	text := str(quoted["text"])
	if selection := obj(message["quote"]); selection != nil {
		text = str(selection["text"])
	} else {
		if text == "" {
			text = str(quoted["caption"])
		}
		if aiImageID(quoted) != "" {
			text = "（图片） " + text
		}
	}
	text = clipRunes(strings.TrimSpace(text), 500)
	var lines []string
	if text != "" {
		lines = append(lines, "[引用] "+displayName(obj(quoted["from"]))+"："+text)
	}
	var recent []string
	for _, entry := range c.recent {
		if entry.thread == thread && entry.id != quoteID && entry.id != id {
			recent = append(recent, "[聊天] "+entry.author+"："+entry.text)
		}
	}
	return aiHistory{quote: text, lines: append(lines, recent[max(0, len(recent)-5):]...)}
}

// Telegram entity positions are offsets in UTF-16, not byte indices in UTF-8.
func entitySpan(text string, offset, length int64) (int, int, bool) {
	if offset < 0 || length <= 0 || offset > int64(len(text)) || length > int64(len(text)) {
		return 0, 0, false
	}
	var units int64
	start := -1
	for i, r := range text {
		if units == offset {
			start = i
		}
		if units == offset+length && start >= 0 {
			return start, i, true
		}
		units += int64(utf16.RuneLen(r))
	}
	if units == offset+length && start >= 0 {
		return start, len(text), true
	}
	return 0, 0, false
}

func (c *ChatAI) MentionQuestion(message M) (string, bool) {
	text, ok := message["text"].(string)
	entities := list(message["entities"])
	if !ok {
		text = str(message["caption"])
		entities = list(message["caption_entities"])
	}
	var spans [][2]int
	for _, raw := range entities {
		e := obj(raw)
		start, end, ok := entitySpan(text, num(e["offset"]), num(e["length"]))
		if !ok {
			continue
		}
		match := false
		switch str(e["type"]) {
		case "mention":
			match = strings.EqualFold(text[start:end], "@"+c.b.username)
		case "text_mention":
			match = num(obj(e["user"])["id"]) == c.b.botID
		}
		if match {
			spans = append(spans, [2]int{start, end})
		}
	}
	if len(spans) == 0 {
		return "", false
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
	var out strings.Builder
	last := 0
	for _, s := range spans {
		if s[0] > last {
			prefix := text[last:s[0]]
			if strings.HasPrefix(text[s[1]:], " ") {
				prefix = strings.TrimRight(prefix, " ")
			}
			out.WriteString(prefix)
		}
		last = max(last, s[1])
	}
	out.WriteString(text[last:])
	question := strings.TrimSpace(out.String())
	if strings.Trim(question, " ，。,:：!！?？~～") == "" {
		return "", true
	}
	return question, true
}

func (c *ChatAI) call(method string, p M) (any, error) {
	if err := c.b.ai.ctx.Err(); err != nil {
		return nil, err
	}
	if client, ok := c.b.api.(interface {
		CallContext(context.Context, string, M) (any, error)
	}); ok {
		return client.CallContext(c.b.ai.ctx, method, p)
	}
	return c.b.call(method, p)
}

// A flood response explicitly rejects the send. Other transport failures can
// occur after delivery, so retrying them could duplicate an answer.
func (c *ChatAI) sendAnswer(p M) error {
	_, err := c.call("sendMessage", p)
	var api *APIError
	if !errors.As(err, &api) || api.Code != 429 {
		return err
	}
	select {
	case <-c.b.ai.ctx.Done():
		return c.b.ai.ctx.Err()
	case <-time.After(telegramRetryDelay(err, time.Second)):
		_, err = c.call("sendMessage", p)
		return err
	}
}

func (c *ChatAI) thinking(chat, id int64, reply M) bool {
	if id == 0 {
		return false
	}
	if sticker := strings.TrimSpace(c.b.cfg["AI_THINKING_STICKER"]); sticker != "" {
		args := M{"chat_id": chat, "sticker": sticker}
		for k, v := range reply {
			args[k] = v
		}
		_, err := c.call("sendSticker", args)
		if err == nil {
			return false
		}
	}
	_, err := c.call("setMessageReaction", M{"chat_id": chat, "message_id": id, "reaction": []M{{"type": "emoji", "emoji": "🤔"}}})
	return err == nil
}

func (c *ChatAI) image(id string) []byte {
	result, err := c.call("getFile", M{"file_id": id})
	info := obj(result)
	if err != nil || num(info["file_size"]) > maxAIImageBytes || str(info["file_path"]) == "" {
		return nil
	}
	path := str(info["file_path"])
	var data []byte
	if client, ok := c.b.api.(interface {
		DownloadContext(context.Context, string) ([]byte, error)
	}); ok {
		data, err = client.DownloadContext(c.b.ai.ctx, path)
	} else {
		data, err = c.b.api.Download(path)
	}
	if err != nil || len(data) > maxAIImageBytes {
		return nil
	}
	return data
}

func (c *ChatAI) admit(uid int64) string {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.last) > 500 {
		for key, last := range c.last {
			if now.Sub(last) >= time.Hour {
				delete(c.last, key)
			}
		}
	}
	if wait := 15*time.Second - now.Sub(c.last[uid]); wait > 0 {
		return fmt.Sprintf("提问太频繁，请 %d 秒后再试。", int(wait.Seconds())+1)
	}
	if c.running >= 8 {
		return "当前提问较多，请稍后再试。"
	}
	c.last[uid] = now
	c.running++
	return ""
}

func (c *ChatAI) Reply(message M, question string) error {
	chat, id := num(obj(message["chat"])["id"]), num(message["message_id"])
	uid := num(obj(message["from"])["id"])
	reply := topicParams(message)
	if id != 0 {
		reply["reply_parameters"] = M{"message_id": id, "allow_sending_without_reply": true}
	}
	refusal := ""
	switch {
	case strings.TrimSpace(question) == "":
		refusal = aiUsage
	case !c.b.ai.Enabled():
		refusal = aiNoKey
	default:
		refusal = c.admit(uid)
	}
	if refusal != "" {
		_, err := c.b.send(chat, refusal, reply)
		return err
	}
	history := c.history(message)
	imageID := aiImageID(message)
	if imageID == "" && obj(message["quote"]) == nil {
		imageID = aiImageID(obj(message["reply_to_message"]))
	}
	c.workers.Add(1)
	go func() {
		defer c.workers.Done()
		defer func() {
			c.mu.Lock()
			c.running--
			c.mu.Unlock()
		}()
		select {
		case <-c.b.ai.ctx.Done():
			return
		case c.slots <- struct{}{}:
		}
		defer func() { <-c.slots }()
		if c.b.ai.ctx.Err() != nil {
			return
		}
		reacted := c.thinking(chat, id, reply)
		var image []byte
		if imageID != "" {
			image = c.image(imageID)
			if len(image) == 0 {
				history.lines = append(history.lines, "图片下载失败，本次回答看不到图片内容。")
			}
		}
		parts, err := c.b.ai.Ask(question, history, image)
		if c.b.ai.ctx.Err() != nil {
			return
		}
		if err != nil {
			parts = []string{"⚠️ " + err.Error()}
		}
		for _, part := range parts {
			reply["chat_id"], reply["text"] = chat, part
			if err := c.sendAnswer(reply); err != nil {
				if c.b.ai.ctx.Err() != nil {
					return
				}
				log.Print("AI answer delivery failed")
				break
			}
		}
		if reacted {
			_, _ = c.call("setMessageReaction", M{"chat_id": chat, "message_id": id, "reaction": []M{}})
		}
	}()
	return nil
}
