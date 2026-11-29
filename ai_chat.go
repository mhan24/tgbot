package main

import (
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
	id           int64
	author, text string
}

type ChatAI struct {
	b       *Bot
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
	c.recent = append(c.recent, historyEntry{id, displayName(sender), clipRunes(text, 500)})
	if len(c.recent) > 10 {
		c.recent = c.recent[len(c.recent)-10:]
	}
}

func aiImageID(message M) string {
	if photos := list(message["photo"]); len(photos) > 0 {
		return str(obj(photos[len(photos)-1])["file_id"])
	}
	doc := obj(message["document"])
	size := num(doc["file_size"])
	if strings.HasPrefix(str(doc["mime_type"]), "image/") && size > 0 && size <= maxAIImageBytes {
		return str(doc["file_id"])
	}
	return ""
}

func (c *ChatAI) history(message M) []string {
	quoted := obj(message["reply_to_message"])
	id := num(quoted["message_id"])
	if id == 0 {
		id = num(message["message_id"])
	}
	text := str(quoted["text"])
	if text == "" {
		text = str(quoted["caption"])
	}
	text = clipRunes(strings.TrimSpace(text), 500)
	if aiImageID(quoted) != "" {
		text = strings.TrimSpace("（图片） " + text)
	}
	var lines []string
	if text != "" {
		lines = append(lines, "[引用] "+displayName(obj(quoted["from"]))+"："+text)
	}
	var recent []string
	for _, entry := range c.recent {
		if entry.id != id {
			recent = append(recent, "[聊天] "+entry.author+"："+entry.text)
		}
	}
	return append(lines, recent[max(0, len(recent)-5):]...)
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
			out.WriteString(text[last:s[0]])
		}
		last = max(last, s[1])
	}
	out.WriteString(text[last:])
	return strings.Trim(strings.Join(strings.Fields(out.String()), " "), " ，。,:：!！?？~～"), true
}

func (c *ChatAI) thinking(chat, id int64) bool {
	if id == 0 {
		return false
	}
	if sticker := strings.TrimSpace(c.b.cfg["AI_THINKING_STICKER"]); sticker != "" {
		_, err := c.b.call("sendSticker", M{"chat_id": chat, "sticker": sticker, "reply_to_message_id": id, "allow_sending_without_reply": true})
		if err == nil {
			return false
		}
	}
	_, err := c.b.call("setMessageReaction", M{"chat_id": chat, "message_id": id, "reaction": []M{{"type": "emoji", "emoji": "🤔"}}})
	return err == nil
}

func (c *ChatAI) image(id string) []byte {
	result, err := c.b.call("getFile", M{"file_id": id})
	info := obj(result)
	if err != nil || num(info["file_size"]) > maxAIImageBytes || str(info["file_path"]) == "" {
		return nil
	}
	data, err := c.b.api.Download(str(info["file_path"]))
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
		_, err := c.b.send(chat, refusal)
		return err
	}
	reacted := c.thinking(chat, id)
	history := c.history(message)
	imageID := aiImageID(message)
	if imageID == "" {
		imageID = aiImageID(obj(message["reply_to_message"]))
	}
	go func() {
		c.slots <- struct{}{}
		defer func() {
			<-c.slots
			c.mu.Lock()
			c.running--
			c.mu.Unlock()
		}()
		var image []byte
		if imageID != "" {
			image = c.image(imageID)
			if len(image) == 0 {
				history = append(history, "[系统提示] 图片下载失败，本次回答看不到图片内容。")
			}
		}
		parts, err := c.b.ai.Ask(question, history, image)
		if err != nil {
			parts = []string{"⚠️ " + err.Error()}
		}
		reply := M{}
		if id != 0 {
			reply = M{"reply_to_message_id": id, "allow_sending_without_reply": true}
		}
		for _, part := range parts {
			if _, err := c.b.send(chat, part, reply); err != nil {
				log.Print("AI answer delivery failed")
			}
		}
		if reacted {
			_, _ = c.b.call("setMessageReaction", M{"chat_id": chat, "message_id": id, "reaction": []M{}})
		}
	}()
	return nil
}
