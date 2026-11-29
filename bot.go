package main

import (
	"database/sql"
	"errors"
	"fmt"
	"html"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Telegram updates, membership decisions and moderation actions run on the event loop.
type Bot struct {
	db                                             *sql.DB
	cfg                                            map[string]string
	api                                            Telegram
	group, channel, botID                          int64
	username, groupLabel, channelURL, turnstileURL string
	verifySeconds                                  int
	verification                                   *Verification
	ai                                             *AI
	chatAI                                         *ChatAI
	ads                                            *AdGuard
	exchange                                       *Exchange
	bin                                            *BinLookup
	lotteries                                      *lotteryStore
	lastLotteryChecked                             int64
	toolLast                                       map[int64]time.Time
	failures                                       map[int64]int
	permissions                                    M
	permissionsAt                                  time.Time
	maintenanceAt                                  map[string]time.Time
	jobs                                           chan completionJob
}

var publicChannelName = regexp.MustCompile("^[A-Za-z0-9_]{5,}$")

func channelLink(value string) string {
	value = strings.TrimSpace(value)
	switch {
	case strings.HasPrefix(value, "@"):
		return "https://t.me/" + value[1:]
	case publicChannelName.MatchString(value):
		return "https://t.me/" + value
	case strings.HasPrefix(value, "https://t.me/"), strings.HasPrefix(value, "https://telegram.me/"):
		return value
	}
	return ""
}

func newBot(db *sql.DB, cfg map[string]string, api Telegram) (*Bot, error) {
	group, err := strconv.ParseInt(cfg["GROUP_ID"], 10, 64)
	if err != nil || group == 0 {
		return nil, errors.New("GROUP_ID 需要有效的数字 ID")
	}
	channel, err := strconv.ParseInt(cfg["CHANNEL_ID"], 10, 64)
	if err != nil || channel == 0 {
		return nil, errors.New("CHANNEL_ID 需要有效的数字 ID")
	}
	if err = validateTurnstile(cfg); err != nil {
		return nil, err
	}
	if api == nil {
		api = NewTelegram(cfg["TELEGRAM_BOT_TOKEN"])
	}
	seconds, err := strconv.Atoi(cfg["VERIFY_SECONDS"])
	if err != nil {
		seconds = 240
	}
	b := &Bot{
		db: db, cfg: cfg, api: api, group: group, channel: channel,
		channelURL: channelLink(cfg["TELEGRAM_CHANNEL"]), groupLabel: cfg["TELEGRAM_GROUP"],
		turnstileURL: cfg["TURNSTILE_URL"], verifySeconds: max(30, min(300, seconds)),
		toolLast: make(map[int64]time.Time), failures: make(map[int64]int),
		maintenanceAt: make(map[string]time.Time), jobs: make(chan completionJob, 64),
	}
	if b.groupLabel == "" {
		b.groupLabel = cfg["GROUP_ID"]
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY,value TEXT);
CREATE TABLE IF NOT EXISTS processed(id INTEGER PRIMARY KEY);
CREATE TABLE IF NOT EXISTS audit(id INTEGER PRIMARY KEY,at INTEGER,actor INTEGER,target INTEGER,action TEXT,detail TEXT);
CREATE INDEX IF NOT EXISTS audit_at ON audit(at);`)
	if err != nil {
		return nil, err
	}
	if b.verification, err = newVerification(b); err != nil {
		return nil, err
	}
	if b.exchange, err = NewExchange(db); err != nil {
		return nil, err
	}
	if b.bin, err = NewBinLookup(db); err != nil {
		return nil, err
	}
	if b.lotteries, err = newLotteryStore(db); err != nil {
		return nil, err
	}
	b.ai = newAI(cfg)
	b.chatAI = newChatAI(b)
	if b.ads, err = newAdGuard(b); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *Bot) call(method string, p M) (any, error) {
	if method == "banChatMember" {
		p["revoke_messages"] = true
	}
	result, err := b.api.Call(method, p)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Code == 429 && method != "getUpdates" {
		time.Sleep(time.Duration(min(5, max(1, apiErr.RetryAfter))) * time.Second)
		return b.api.Call(method, p)
	}
	return result, err
}

func (b *Bot) send(chat int64, text string, extras ...M) (M, error) {
	p := M{"chat_id": chat, "text": text, "parse_mode": "HTML"}
	for _, extra := range extras {
		for k, v := range extra {
			p[k] = v
		}
	}
	r, err := b.call("sendMessage", p)
	return obj(r), err
}

func (b *Bot) audit(actor, target int64, action, detail string) error {
	_, err := b.db.Exec("INSERT INTO audit(at,actor,target,action,detail) VALUES(?,?,?,?,?)", time.Now().Unix(), actor, target, action, detail)
	return err
}
func (b *Bot) member(chat, uid int64) (M, error) {
	result, err := b.call("getChatMember", M{"chat_id": chat, "user_id": uid})
	return obj(result), err
}
func isAdmin(member M) bool {
	return member["status"] == "creator" || member["status"] == "administrator"
}
func active(member M) bool {
	return isAdmin(member) || member["status"] == "member" || (member["status"] == "restricted" && flag(member["is_member"]))
}
func (b *Bot) admin(uid int64) (bool, error) {
	member, err := b.member(b.group, uid)
	return isAdmin(member), err
}
func (b *Bot) subscribed(uid int64) (bool, error) {
	member, err := b.member(b.channel, uid)
	return active(member), err
}

var sendPermissions = strings.Fields("can_send_messages can_send_audios can_send_documents can_send_photos can_send_videos can_send_video_notes can_send_voice_notes can_send_polls can_send_other_messages can_add_web_page_previews can_react_to_messages")
var adminPermissions = strings.Fields("can_edit_tag can_change_info can_invite_users can_pin_messages can_manage_topics")

func (b *Bot) restrict(uid, until int64) error {
	perms := M{}
	for _, keys := range [][]string{sendPermissions, adminPermissions} {
		for _, key := range keys {
			perms[key] = false
		}
	}
	_, err := b.call("restrictChatMember", M{"chat_id": b.group, "user_id": uid, "until_date": until, "permissions": perms, "use_independent_chat_permissions": true})
	return err
}
func (b *Bot) restore(uid int64) error {
	if b.permissionsAt.IsZero() || time.Since(b.permissionsAt) >= 5*time.Minute {
		result, err := b.call("getChat", M{"chat_id": b.group})
		if err != nil {
			return err
		}
		b.permissions = obj(obj(result)["permissions"])
		b.permissionsAt = time.Now()
	}
	perms := M{}
	for _, key := range sendPermissions {
		v, ok := b.permissions[key]
		perms[key] = !ok || flag(v)
	}
	for _, key := range adminPermissions {
		perms[key] = flag(b.permissions[key])
	}
	_, err := b.call("restrictChatMember", M{"chat_id": b.group, "user_id": uid, "permissions": perms, "use_independent_chat_permissions": true})
	return err
}

func (b *Bot) identify() (bool, error) {
	me, err := b.call("getMe", M{})
	if err != nil {
		return false, err
	}
	b.username, b.botID = str(obj(me)["username"]), num(obj(me)["id"])
	if b.username == "" || b.botID == 0 {
		return false, errors.New("Telegram returned an invalid bot identity")
	}
	info, err := b.call("getWebhookInfo", M{})
	if err != nil {
		return false, err
	}
	channel, err := b.member(b.channel, b.botID)
	if err != nil {
		return false, err
	}
	if !isAdmin(channel) {
		return false, fmt.Errorf("bot must be administrator in channel %d", b.channel)
	}
	group, err := b.member(b.group, b.botID)
	if err != nil {
		return false, err
	}
	if !isAdmin(group) {
		return false, fmt.Errorf("bot must be administrator in group %d", b.group)
	}
	if group["status"] != "creator" {
		for _, right := range []string{"can_delete_messages", "can_restrict_members", "can_invite_users"} {
			if !flag(group[right]) {
				return false, fmt.Errorf("missing administrator right %s in group %d", right, b.group)
			}
		}
	}
	return str(obj(info)["url"]) != "", nil
}
func (b *Bot) status() string {
	return fmt.Sprintf("@%s group=%d channel=%d verify=%ds ai=%t/%s search=%t adcheck=%t", b.username, b.group, b.channel, b.verifySeconds, b.ai.Enabled(), b.ai.Model, b.ai.SearchEnabled(), b.ads.Enabled())
}

func (b *Bot) helpText() string {
	text := fmt.Sprintf("🤖 <b>机器人说明</b>\n\n<b>入群验证</b>\n1. 关注本群关联频道 %s\n2. 在机器人私聊中打开验证页，答对计算题并完成 Cloudflare 人机验证。\n请在 %s内完成。超时后可重新申请入群。\n管理员与群主直接放行。\n\n<b>命令</b>\n/start — 私聊开始使用\n/help — 查看本说明\n/rate — 汇率换算：/rate 100 USD CNY\n/bin — 卡 BIN 查询：/bin 45717360\n\n", html.EscapeString(b.channelURL), b.verification.LimitText())
	text += "<b>群抽奖</b>\n/create — 管理员分步设置奖品、报名方式和开奖条件，再填写发布群、发布频道并选择是否置顶。\n/points — 查看发言积分和可用余额\n/winlist — 查看进度或中奖名单\n/cancel — 放弃当前草稿，或发送 /cancel 编号 取消抽奖\n\n"
	if b.ads.Enabled() {
		text += "<b>广告检查</b>\n群消息会自动检查，判定为广告的消息会被删除并警告；累计 3 次警告将被移出本群。\n/whitelist — 广告白名单（群主和管理员可用）\n/clearwarn — 清空广告警告（群主和管理员可用）\n\n"
	}
	return text + "<b>AI 问答</b>\n群里 @" + html.EscapeString(b.username) + " 直接提问（可附图或引用图片），需要时可联网搜索。"
}
func (b *Bot) commandName(message M) string {
	parts := strings.Fields(str(message["text"]))
	if len(parts) == 0 || !strings.HasPrefix(parts[0], "/") {
		return ""
	}
	name, to, hasBot := strings.Cut(parts[0], "@")
	if hasBot && !strings.EqualFold(to, b.username) {
		return ""
	}
	return strings.ToLower(name)
}

func (b *Bot) handle(update M) error {
	if query := obj(update["callback_query"]); query != nil {
		data := str(query["data"])
		if strings.HasPrefix(data, "sign:") {
			return b.partnerCallback(query)
		}
		if strings.HasPrefix(data, "lottery:boost:") {
			return b.lotteryActivityCallback(query)
		}
		if action, ok := strings.CutPrefix(str(query["data"]), draftButtonPrefix); ok {
			return b.draftCallback(query, action)
		}
		return b.lotteryCallback(query)
	}
	if req := obj(update["chat_join_request"]); req != nil {
		if num(obj(req["chat"])["id"]) != b.group {
			return nil
		}
		if err := b.lotteryReferralRequest(req); err != nil {
			return err
		}
		user := obj(req["from"])
		chat := num(req["user_chat_id"])
		if chat == 0 {
			chat = num(user["id"])
		}
		return b.verification.Admit(user, "request", chat, nil, str(req["bio"]))
	}
	if event := obj(update["chat_member"]); event != nil {
		if num(obj(event["chat"])["id"]) != b.group {
			return nil
		}
		if err := b.lotteryMembershipEvent(event); err != nil {
			return err
		}
		old, newMember := obj(event["old_chat_member"]), obj(event["new_chat_member"])
		user := obj(newMember["user"])
		uid := num(user["id"])
		if uid == 0 {
			return nil
		}
		if !active(old) && active(newMember) {
			return b.verification.Admit(user, "member", b.group, obj(event["from"]), "")
		}
		if active(old) && !active(newMember) {
			return b.verification.Forget(uid)
		}
		return nil
	}
	if msg := obj(update["edited_message"]); msg != nil {
		if num(obj(msg["chat"])["id"]) == b.group {
			return b.ads.Submit(msg)
		}
		return nil
	}
	msg := obj(update["message"])
	chat := obj(msg["chat"])
	if chat["type"] == "private" {
		return b.message(msg, true)
	}
	if num(chat["id"]) != b.group {
		if msg == nil {
			return nil
		}
		if handled, err := b.partnerKeywordMessage(msg); handled || err != nil {
			return err
		}
		_, err := b.lotteryBoostMessage(msg)
		return err
	}
	return b.message(msg, false)
}

func (b *Bot) message(msg M, private bool) error {
	chat := num(obj(msg["chat"])["id"])
	sender := obj(msg["from"])
	uid := num(sender["id"])
	name := b.commandName(msg)
	var keywordDraw lotteryRecord
	if !private {
		var err error
		if name == "" {
			keywordDraw, err = b.matchLotteryKeyword(msg)
			if err != nil {
				return err
			}
		}
		// Plain entries repeat the admin's own words. Rich messages may include links.
		if keywordDraw.ID == 0 || msg["entities"] != nil || msg["link_preview_options"] != nil || msg["reply_markup"] != nil || msg["via_bot"] != nil {
			if err = b.ads.Submit(msg); err != nil {
				return err
			}
			b.chatAI.Remember(msg)
		}
		if msg["sender_chat"] != nil {
			return nil
		}
		for _, user := range list(msg["new_chat_members"]) {
			if err := b.verification.Admit(obj(user), "member", b.group, sender, ""); err != nil {
				return err
			}
		}
		if uid == 0 || flag(sender["is_bot"]) || uid == b.botID {
			return nil
		}
	}
	switch name {
	case "/help":
		_, err := b.send(chat, b.helpText())
		return err
	case "/start":
		if !private {
			_, err := b.send(chat, "请私聊机器人发送 /start。")
			return err
		}
		words := strings.Fields(str(msg["text"]))
		if len(words) == 2 && uid == chat {
			if strings.HasPrefix(words[1], "sign_") {
				return b.partnerStart(msg, words[1])
			}
			if handled, err := b.lotteryActivityStart(uid, words[1]); handled || err != nil {
				return err
			}
			handled, err := b.verification.OpenPrivate(uid, chat, words[1])
			if handled || err != nil {
				return err
			}
		}
		_, err := b.send(chat, "👋 你好，这是为群 "+html.EscapeString(b.groupLabel)+" 提供服务的机器人。\n提交入群申请后，请关注关联频道，再点私聊验证卡上的按钮完成人机验证。\n群管理员可发送 /create 分步创建抽奖。发送 /help 查看完整说明。")
		return err
	}
	if !private {
		pending, err := b.verification.Pending(uid)
		if err != nil || pending {
			return err
		}
	}
	switch name {
	case "/points":
		return b.lotteryPoints(msg)
	case "/create", "/winlist", "/cancel":
		return b.lotteryCommand(msg, name, strings.Fields(str(msg["text"]))[1:])
	case "/rate", "/bin":
		now := time.Now()
		if len(b.toolLast) > 500 {
			for k, t := range b.toolLast {
				if now.Sub(t) >= 3*time.Second {
					delete(b.toolLast, k)
				}
			}
		}
		if now.Sub(b.toolLast[uid]) < 3*time.Second {
			return nil
		}
		b.toolLast[uid] = now
		args := strings.Fields(str(msg["text"]))[1:]
		query := b.exchange.Convert
		if name == "/bin" {
			query = b.bin.Query
		}
		text, err := query(args)
		if err != nil {
			text = err.Error()
		}
		_, err = b.send(chat, text)
		return err
	case "/whitelist", "/clearwarn":
		return b.ads.Command(msg, name)
	case "":
		if handled, err := b.draftInput(msg, private); handled || err != nil {
			return err
		}
		if !private {
			if keywordDraw.ID != 0 {
				return b.lotteryKeywordEntry(keywordDraw, msg)
			}
			if handled, err := b.lotteryBoostMessage(msg); handled || err != nil {
				return err
			}
			if err := b.recordLotteryMessage(msg); err != nil {
				return err
			}
			if question, ok := b.chatAI.MentionQuestion(msg); ok {
				return b.chatAI.Reply(msg, question)
			}
		}
		return nil
	default:
		_, err := b.send(chat, "尚未提供这个命令，发送 /help 查看可用功能。")
		return err
	}
}

func (b *Bot) dispatch(update M) error {
	id := num(update["update_id"])
	err := b.handle(update)
	if err == nil {
		delete(b.failures, id)
		return nil
	}
	var apiErr *APIError
	action := "update_abandoned"
	detail := strconv.FormatInt(id, 10)
	if errors.As(err, &apiErr) {
		detail += fmt.Sprintf(": %d", apiErr.Code)
	}
	if apiErr != nil && apiErr.Permanent() {
		action = "update_failed"
	} else {
		b.failures[id]++
		if b.failures[id] < 5 {
			return err
		}
	}
	delete(b.failures, id)
	log.Printf("%s update=%d: %v", action, id, err)
	return b.audit(0, 0, action, detail)
}
