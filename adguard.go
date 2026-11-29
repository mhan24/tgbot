package main

import (
	"database/sql"
	"errors"
	"fmt"
	"html"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

const adUsage = "<b>广告检查管理</b>（群主和管理员可用）\n/whitelist add — 回复成员的消息，或 /whitelist add 用户ID\n/whitelist remove — 同上，移出白名单\n/whitelist list — 查看白名单\n/clearwarn — 回复成员的消息，或 /clearwarn 用户ID，清空其警告\n/clearwarn all — 清空所有人的警告"
const noAdTarget = "请回复要操作的成员的消息，或在命令后写用户 ID（私聊里只能用用户 ID）。"

type adJob struct {
	id, uid int64
	user    M
	text    string
}

type adResult struct {
	job   adJob
	score float64
	isAd  bool
}

type AdGuard struct {
	b         *Bot
	threshold float64
	jobs      chan adJob
	results   chan adResult
	done      chan struct{}
	start     sync.Once
	stop      sync.Once
	inflight  int // submit and drain are serialized by the update loop
	seen      map[int64]bool
	seenIDs   []int64
}

func newAdGuard(b *Bot) (*AdGuard, error) {
	_, err := b.db.Exec(`CREATE TABLE IF NOT EXISTS ad_warnings(uid INTEGER PRIMARY KEY, count INTEGER NOT NULL, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS ad_whitelist(uid INTEGER PRIMARY KEY, name TEXT NOT NULL, actor INTEGER NOT NULL, at INTEGER NOT NULL);`)
	if err != nil {
		return nil, err
	}
	p, err := strconv.ParseFloat(b.cfg["AD_THRESHOLD"], 64)
	if err != nil || math.IsNaN(p) {
		p = 0.95
	}
	return &AdGuard{b: b, threshold: min(0.99, max(0.5, p)), jobs: make(chan adJob, 50), results: make(chan adResult, 52), done: make(chan struct{}), seen: make(map[int64]bool)}, nil
}

func (g *AdGuard) Enabled() bool { return g.b.ai.AdEnabled() }
func (g *AdGuard) Busy() bool    { return g.inflight > 0 }
func (g *AdGuard) Close()        { g.stop.Do(func() { close(g.done) }) }
func (g *AdGuard) Whitelisted(uid int64) (bool, error) {
	var found bool
	err := g.b.db.QueryRow("SELECT EXISTS(SELECT 1 FROM ad_whitelist WHERE uid=?)", uid).Scan(&found)
	return found, err
}

func (g *AdGuard) Submit(message M) error {
	if !g.Enabled() || num(obj(message["chat"])["id"]) != g.b.group {
		return nil
	}
	text := str(message["text"])
	if text == "" {
		text = str(message["caption"])
	}
	text = strings.TrimSpace(text)
	user := obj(message["from"])
	uid := num(user["id"])
	if text == "" || uid == 0 || uid == g.b.botID || message["sender_chat"] != nil || flag(user["is_bot"]) {
		return nil
	}
	exempt, err := g.Whitelisted(uid)
	if err != nil || exempt {
		return err
	}
	g.start.Do(func() { go g.run(); go g.run() })
	select {
	case g.jobs <- adJob{num(message["message_id"]), uid, user, text}:
		g.inflight++
	default:
		log.Printf("Ad check backlog full, skipped uid=%d", uid)
	}
	return nil
}

func (g *AdGuard) run() {
	for {
		select {
		case <-g.done:
			return
		case job := <-g.jobs:
			score, ok := g.b.ai.AdScore(job.text)
			select {
			case g.results <- adResult{job, score, ok && score >= g.threshold}:
			case <-g.done:
				return
			}
		}
	}
}

func (g *AdGuard) Drain() error {
	var first error
	for {
		select {
		case r := <-g.results:
			g.inflight--
			if !r.isAd {
				continue
			}
			err := g.punish(r.job, r.score)
			var apiErr *APIError
			if errors.As(err, &apiErr) {
				log.Printf("Ad handling failed uid=%d code=%d", r.job.uid, apiErr.Code)
			} else if err != nil && first == nil {
				first = err
			}
		default:
			return first
		}
	}
}

func adMemberLink(uid int64, user M) string {
	name := strings.TrimSpace(str(user["first_name"]))
	if name == "" {
		name = strconv.FormatInt(uid, 10)
	}
	return fmt.Sprintf("<a href=\"tg://user?id=%d\">%s</a>", uid, html.EscapeString(name))
}

func (g *AdGuard) deleteMessage(id int64) {
	if _, err := g.b.call("deleteMessage", M{"chat_id": g.b.group, "message_id": id}); err != nil {
		log.Printf("Cannot delete ad message id=%d", id)
	}
}

func (g *AdGuard) punish(job adJob, score float64) error {
	uid := job.uid
	exempt, err := g.Whitelisted(uid)
	if err != nil || exempt {
		return err
	}
	if g.seen[job.id] {
		g.deleteMessage(job.id)
		return nil
	}
	admin, err := g.b.admin(uid)
	if err != nil || admin {
		return err
	}
	var count int
	err = g.b.db.QueryRow(`INSERT INTO ad_warnings(uid,count,at) VALUES(?,1,?)
ON CONFLICT(uid) DO UPDATE SET count=count+1,at=excluded.at RETURNING count`, uid, time.Now().Unix()).Scan(&count)
	if err != nil {
		return err
	}
	if len(g.seenIDs) >= 500 {
		for _, id := range g.seenIDs[:250] {
			delete(g.seen, id)
		}
		g.seenIDs = g.seenIDs[250:]
	}
	g.seen[job.id] = true
	g.seenIDs = append(g.seenIDs, job.id)
	g.deleteMessage(job.id)
	if err = g.b.audit(0, uid, "ad_warning", fmt.Sprintf("%d %.2f %s", count, score, clipRunes(job.text, 200))); err != nil {
		return err
	}
	who := adMemberLink(uid, job.user)
	reason := fmt.Sprintf("🧠 %s 判定值 %.2f（阈值 %.2f）", html.EscapeString(g.b.ai.TypesafeModel), score, g.threshold)
	if count < 3 {
		return g.send(g.b.group, fmt.Sprintf("⚠️ %s 的消息被判定为广告，已删除。\n警告 %d/3，累计 3 次将被移出本群。\n%s", who, count, reason))
	}
	if _, err = g.b.call("banChatMember", M{"chat_id": g.b.group, "user_id": uid}); err != nil {
		return err
	}
	forgetErr := g.b.verification.Forget(uid)
	if _, err = g.b.call("unbanChatMember", M{"chat_id": g.b.group, "user_id": uid, "only_if_banned": true}); err != nil {
		log.Printf("Unban after ad kick failed uid=%d", uid)
	}
	if forgetErr != nil {
		return forgetErr
	}
	if _, err = g.b.db.Exec("DELETE FROM ad_warnings WHERE uid=?", uid); err != nil {
		return err
	}
	if err = g.b.audit(0, uid, "ad_kick", strconv.Itoa(count)); err != nil {
		return err
	}
	return g.send(g.b.group, fmt.Sprintf("🚫 %s 已累计 %d 次发布广告，已被移出本群。\n%s", who, count, reason))
}

func (g *AdGuard) send(chat int64, text string) error { _, err := g.b.send(chat, text); return err }

func (g *AdGuard) Command(message M, name string) error {
	chat := num(obj(message["chat"])["id"])
	actor := num(obj(message["from"])["id"])
	if actor == 0 {
		return g.send(chat, "只有群主和群管理员可以管理广告检查。")
	}
	admin, err := g.b.admin(actor)
	if err != nil {
		return err
	}
	if !admin {
		return g.send(chat, "只有群主和群管理员可以管理广告检查。")
	}
	args := strings.Fields(str(message["text"]))
	if len(args) > 0 {
		args = args[1:]
	}
	if name == "/whitelist" {
		return g.whitelist(chat, actor, message, args)
	}
	return g.clear(chat, actor, message, args)
}

func (g *AdGuard) target(message M, args []string) (int64, M) {
	if len(args) > 0 {
		for _, r := range args[0] {
			if r < '0' || r > '9' {
				return 0, nil
			}
		}
		uid, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil || uid <= 0 {
			return 0, nil
		}
		member, _ := g.b.call("getChatMember", M{"chat_id": g.b.group, "user_id": uid})
		return uid, obj(obj(member)["user"])
	}
	reply := obj(message["reply_to_message"])
	user := obj(reply["from"])
	uid := num(user["id"])
	if reply["sender_chat"] != nil || reply["forum_topic_created"] != nil || flag(user["is_bot"]) || uid == g.b.botID {
		return 0, nil
	}
	return uid, user
}

func (g *AdGuard) whitelist(chat, actor int64, message M, args []string) error {
	if len(args) == 0 {
		return g.send(chat, adUsage)
	}
	action := strings.ToLower(args[0])
	if action == "list" && len(args) == 1 {
		return g.sendList(chat)
	}
	if action != "add" && action != "remove" {
		return g.send(chat, adUsage)
	}
	uid, user := g.target(message, args[1:])
	if uid == 0 {
		return g.send(chat, noAdTarget)
	}
	who := adMemberLink(uid, user)
	if action == "remove" {
		result, err := g.b.db.Exec("DELETE FROM ad_whitelist WHERE uid=?", uid)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return g.send(chat, who+" 不在广告白名单中。")
		}
		if err := g.b.audit(actor, uid, "ad_whitelist_remove", ""); err != nil {
			return err
		}
		return g.send(chat, "已将 "+who+" 移出广告白名单，之后的消息会照常检查。")
	}
	name := ""
	if len(user) > 0 {
		name = displayName(user)
	}
	tx, err := g.b.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec("INSERT OR IGNORE INTO ad_whitelist(uid,name,actor,at) VALUES (?,?,?,?)", uid, name, actor, time.Now().Unix())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		if err := tx.Rollback(); err != nil {
			return err
		}
		return g.send(chat, who+" 已在广告白名单中。")
	}
	res, err = tx.Exec("DELETE FROM ad_warnings WHERE uid=?", uid)
	if err != nil {
		return err
	}
	n, err = res.RowsAffected()
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if err = g.b.audit(actor, uid, "ad_whitelist_add", ""); err != nil {
		return err
	}
	text := "✅ 已将 " + who + " 加入广告白名单，不再检查其消息"
	if n > 0 {
		text += "，原有警告已清空"
	}
	return g.send(chat, text+"。")
}

func (g *AdGuard) sendList(chat int64) error {
	rows, err := g.b.db.Query("SELECT uid,name FROM ad_whitelist ORDER BY at,uid")
	if err != nil {
		return err
	}
	defer rows.Close()
	var pages []string
	page := "<b>广告白名单</b>"
	units := len(utf16.Encode([]rune(page)))
	count := 0
	for rows.Next() {
		var uid int64
		var name string
		if err := rows.Scan(&uid, &name); err != nil {
			return err
		}
		if name == "" {
			name = "成员"
		}
		line := fmt.Sprintf("%s <code>%d</code>", html.EscapeString(name), uid)
		length := len(utf16.Encode([]rune(line)))
		if units+length+1 > 4096 {
			pages = append(pages, page)
			page = ""
			units = 0
		}
		if page != "" {
			page += "\n"
			units++
		}
		page += line
		units += length
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count == 0 {
		return g.send(chat, "广告白名单是空的。回复成员的消息发送 /whitelist add 添加。")
	}
	for _, p := range append(pages, page) {
		if err := g.send(chat, p); err != nil {
			return err
		}
	}
	return nil
}

func (g *AdGuard) clear(chat, actor int64, message M, args []string) error {
	if len(args) == 1 && strings.EqualFold(args[0], "all") {
		res, err := g.b.db.Exec("DELETE FROM ad_warnings")
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if err = g.b.audit(actor, 0, "ad_clear", "all"); err != nil {
			return err
		}
		return g.send(chat, fmt.Sprintf("已清空所有人的广告警告（%d 人）。", n))
	}
	uid, user := g.target(message, args)
	if uid == 0 {
		if len(args) == 0 && message["reply_to_message"] == nil {
			return g.send(chat, adUsage)
		}
		return g.send(chat, noAdTarget)
	}
	who := adMemberLink(uid, user)
	var n int
	err := g.b.db.QueryRow("DELETE FROM ad_warnings WHERE uid=? RETURNING count", uid).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return g.send(chat, who+" 没有广告警告。")
	}
	if err != nil {
		return err
	}
	if err = g.b.audit(actor, uid, "ad_clear", strconv.Itoa(n)); err != nil {
		return err
	}
	return g.send(chat, fmt.Sprintf("已清空 %s 的 %d 次广告警告。", who, n))
}
