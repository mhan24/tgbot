package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

const maxAIImageBytes = 5 * 1024 * 1024
const questionCooldown = 15 * time.Second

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

func (c *ChatAI) remember(message M, edited bool) {
	if !c.b.ai.Enabled() || num(obj(message["chat"])["id"]) != c.b.group {
		return
	}
	id := num(message["message_id"])
	index := slices.IndexFunc(c.recent, func(entry historyEntry) bool { return entry.id == id })
	if edited && index < 0 {
		return
	}
	sender := obj(message["from"])
	text := strings.TrimSpace(str(message["text"]))
	if text == "" || strings.HasPrefix(text, "/") ||
		message["sender_chat"] != nil || flag(sender["is_bot"]) || num(sender["id"]) == c.b.botID {
		if index >= 0 {
			c.recent = slices.Delete(c.recent, index, index+1)
		}
		return
	}
	entry := historyEntry{id, num(message["message_thread_id"]), displayName(sender), clipRunes(text, 500)}
	if index >= 0 {
		if edited {
			c.recent[index] = entry
		}
		return
	}
	c.recent = append(c.recent, entry)
	if len(c.recent) > 10 {
		c.recent = c.recent[len(c.recent)-10:]
	}
}

func (c *ChatAI) forget(id int64) {
	c.recent = slices.DeleteFunc(c.recent, func(entry historyEntry) bool { return entry.id == id })
}

func aiImageID(message M) (string, bool) {
	photos := list(message["photo"])
	for i := len(photos) - 1; i >= 0; i-- {
		photo := obj(photos[i])
		if id := str(photo["file_id"]); id != "" && num(photo["file_size"]) <= maxAIImageBytes {
			return id, true
		}
	}
	doc := obj(message["document"])
	if strings.HasPrefix(str(doc["mime_type"]), "image/") {
		if num(doc["file_size"]) <= maxAIImageBytes {
			return str(doc["file_id"]), true
		}
		return "", true
	}
	return "", len(photos) > 0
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
		if _, hasImage := aiImageID(quoted); hasImage {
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
		kind := str(e["type"])
		if kind != "mention" && !(kind == "text_mention" && num(obj(e["user"])["id"]) == c.b.botID) {
			continue
		}
		start, end, ok := entitySpan(text, num(e["offset"]), num(e["length"]))
		if !ok {
			continue
		}
		if kind == "mention" {
			name, ok := strings.CutPrefix(text[start:end], "@")
			if !ok || !c.b.matchesUsername(name) {
				continue
			}
		}
		spans = append(spans, [2]int{start, end})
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
	return c.b.callContext(c.b.ai.ctx, method, p)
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
	if wait := questionCooldown - now.Sub(c.last[uid]); wait > 0 {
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
	imageID, hasImage := aiImageID(message)
	if !hasImage && obj(message["quote"]) == nil {
		imageID, hasImage = aiImageID(obj(message["reply_to_message"]))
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
		}
		if hasImage && len(image) == 0 {
			history.lines = append(history.lines, "图片超过大小限制或下载失败，本次回答看不到图片内容。")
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
