package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const toolCooldown = 3 * time.Second

// Telegram updates, membership decisions and moderation actions run on the event loop.
type Bot struct {
	db                                             *sql.DB
	cfg                                            map[string]string
	api                                            Telegram
	group, channel, botID                          int64
	username, groupLabel, channelURL, turnstileURL string
	aliases                                        []string
	verifySeconds                                  int
	verification                                   *Verification
	ai                                             *AI
	chatAI                                         *ChatAI
	ads                                            *AdGuard
	exchange                                       *Exchange
	bin                                            *BinLookup
	lotteries                                      *lotteryStore
	lastLotteryChecked                             int64
	awaitingCheckpoint                             int64
	toolLast                                       map[int64]time.Time
	failures                                       map[int64]int
	maintenanceAt                                  map[string]time.Time
	jobs                                           chan completionJob
}

var channelAddress = regexp.MustCompile(`^(?:https://(?:t|telegram)\.me/(?:([A-Za-z0-9_]{1,32})|(?:\+|joinchat/)([A-Za-z0-9_-]+))/?|@?([A-Za-z0-9_]{1,32}))$`)

func channelLink(value string) string {
	match := channelAddress.FindStringSubmatch(strings.TrimSpace(value))
	if match == nil {
		return ""
	}
	if match[2] != "" {
		return "https://t.me/+" + match[2]
	}
	return "https://t.me/" + match[1] + match[3]
}

func configuredBot(db *sql.DB, cfg map[string]string, api Telegram) (*Bot, error) {
	group, channel, err := configuredChats(cfg)
	if err != nil {
		return nil, err
	}
	if err = validateTurnstile(cfg); err != nil {
		return nil, err
	}
	if err = validateNumericSettings(cfg); err != nil {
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
		turnstileURL: cfg["TURNSTILE_URL"], verifySeconds: seconds,
		toolLast: make(map[int64]time.Time), failures: make(map[int64]int),
		maintenanceAt: make(map[string]time.Time), jobs: make(chan completionJob, 64),
	}
	if b.groupLabel == "" {
		b.groupLabel = cfg["GROUP_ID"]
	}
	b.ai = newAI(cfg)
	return b, nil
}

func (b *Bot) initStores() error {
	db := b.db
	_, err := db.Exec(metaSchema + `
CREATE TABLE IF NOT EXISTS processed(id INTEGER PRIMARY KEY);
CREATE TABLE IF NOT EXISTS audit(id INTEGER PRIMARY KEY,at INTEGER,actor INTEGER,target INTEGER,action TEXT,detail TEXT);
CREATE INDEX IF NOT EXISTS audit_at ON audit(at);`)
	if err != nil {
		return err
	}
	if b.verification, err = newVerification(b); err != nil {
		return err
	}
	if b.exchange, err = NewExchange(db); err != nil {
		return err
	}
	if b.bin, err = NewBinLookup(db); err != nil {
		return err
	}
	if b.lotteries, err = newLotteryStore(db); err != nil {
		return err
	}
	b.chatAI = newChatAI(b)
	if b.ads, err = newAdGuard(b); err != nil {
		return err
	}
	return nil
}

func (b *Bot) call(method string, p M) (any, error) {
	return b.callContext(context.Background(), method, p)
}

func (b *Bot) callContext(ctx context.Context, method string, p M) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if method == "banChatMember" {
		p["revoke_messages"] = true
	}
	if client, ok := b.api.(interface {
		CallContext(context.Context, string, M) (any, error)
	}); ok {
		return client.CallContext(ctx, method, p)
	}
	return b.api.Call(method, p)
}

func telegramRetryDelay(err error, minimum time.Duration) time.Duration {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return max(minimum, time.Duration(apiErr.RetryAfter)*time.Second)
	}
	return minimum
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

func topicParams(msg M) M {
	if thread := num(msg["message_thread_id"]); flag(msg["is_topic_message"]) && thread > 0 {
		return M{"message_thread_id": thread}
	}
	return M{}
}

func (b *Bot) commandReply(msg M, text string) error {
	_, err := b.send(num(obj(msg["chat"])["id"]), text, topicParams(msg))
	return err
}

func (b *Bot) audit(actor, target int64, action, detail string) error {
	_, err := b.db.Exec("INSERT INTO audit(at,actor,target,action,detail) VALUES(?,?,?,?,?)", time.Now().Unix(), actor, target, action, detail)
	return err
}

func commitWithAudit(tx *sql.Tx, actor, target int64, action, detail string) error {
	if _, err := tx.Exec("INSERT INTO audit(at,actor,target,action,detail) VALUES(unixepoch(),?,?,?,?)", actor, target, action, detail); err != nil {
		return err
	}
	return tx.Commit()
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
func (b *Bot) activeMember(chat, uid int64) (bool, error) {
	member, err := b.member(chat, uid)
	if telegramErrorIs(err, 400, "user_not_participant") {
		return false, nil
	}
	return active(member), err
}

var chatPermissions = strings.Fields("can_send_messages can_send_audios can_send_documents can_send_photos can_send_videos can_send_video_notes can_send_voice_notes can_send_polls can_send_other_messages can_add_web_page_previews can_react_to_messages can_edit_tag can_change_info can_invite_users can_pin_messages can_manage_topics")

// Telegram lifts the individual restriction when every permission is true.
func (b *Bot) setVerificationPermissions(uid int64, allowed bool) error {
	perms := M{}
	for _, key := range chatPermissions {
		perms[key] = allowed
	}
	_, err := b.call("restrictChatMember", M{"chat_id": b.group, "user_id": uid, "permissions": perms, "use_independent_chat_permissions": true})
	return err
}

func (b *Bot) identifyBot() error {
	me, err := b.call("getMe", M{})
	if err != nil {
		return err
	}
	b.username, b.botID = str(obj(me)["username"]), num(obj(me)["id"])
	if b.username == "" || b.botID <= 0 {
		return errors.New("Telegram returned an invalid bot identity")
	}
	b.aliases = nil
	for _, v := range list(obj(me)["active_usernames"]) {
		if name := str(v); name != "" {
			b.aliases = append(b.aliases, name)
		}
	}
	return checkDatabaseOwner(b.db, b.group, b.botID)
}

func (b *Bot) identify() error {
	if err := b.identifyBot(); err != nil {
		return err
	}
	info, err := b.call("getWebhookInfo", M{})
	if err != nil {
		return err
	}
	url, ok := obj(info)["url"].(string)
	if !ok {
		return errors.New("Telegram returned invalid webhook information")
	}
	if url != "" {
		return errors.New("Telegram 已设置 webhook，请先停用 webhook，再启动长轮询")
	}
	for _, target := range []struct {
		id   int64
		kind string
	}{{b.group, "supergroup"}, {b.channel, "channel"}} {
		chat, err := b.call("getChat", M{"chat_id": target.id})
		if err != nil {
			return err
		}
		if obj(chat)["type"] != target.kind || flag(obj(chat)["is_direct_messages"]) {
			return fmt.Errorf("Telegram chat %d must be a %s", target.id, target.kind)
		}
		if target.id == b.channel {
			name := strings.TrimPrefix(b.channelURL, "https://t.me/")
			if name != "" && !strings.HasPrefix(name, "+") && !telegramChatMatches("getChat", "@"+name, obj(chat)) {
				return errors.New("TELEGRAM_CHANNEL 的公开用户名与 CHANNEL_ID 对应的频道不一致")
			}
		}
	}
	channel, err := b.member(b.channel, b.botID)
	if err != nil {
		return err
	}
	if !isAdmin(channel) {
		return fmt.Errorf("bot must be administrator in channel %d", b.channel)
	}
	group, err := b.member(b.group, b.botID)
	if err != nil {
		return err
	}
	if !isAdmin(group) {
		return fmt.Errorf("bot must be administrator in group %d", b.group)
	}
	if group["status"] != "creator" {
		for _, right := range []string{"can_delete_messages", "can_restrict_members", "can_invite_users"} {
			if !flag(group[right]) {
				return fmt.Errorf("missing administrator right %s in group %d", right, b.group)
			}
		}
	}
	return nil
}
func (b *Bot) status() string {
	return fmt.Sprintf("@%s group=%d channel=%d verify=%ds ai=%t/%s search=%t adcheck=%t", b.username, b.group, b.channel, b.verifySeconds, b.ai.Enabled(), b.ai.Model, b.ai.SearchEnabled(), b.ai.AdEnabled())
}

func (b *Bot) helpText() string {
	text := fmt.Sprintf("🤖 <b>机器人说明</b>\n\n<b>入群验证</b>\n1. 关注本群关联频道 %s\n2. 在机器人私聊中打开验证页，答对计算题并完成 Cloudflare 人机验证。\n请在 %s内完成。超时后可重新申请入群。\n管理员与群主直接放行。\n\n<b>命令</b>\n/start — 私聊开始使用\n/help — 查看本说明\n/rate — 汇率换算：/rate 100 USD CNY\n/bin — 卡 BIN 查询：/bin 45717360\n\n", html.EscapeString(b.channelURL), b.verification.LimitText())
	text += "<b>群抽奖</b>\n/create — 管理员分步设置奖品、报名方式和开奖条件，再填写发布群、发布频道并选择是否置顶。\n/points — 查看发言积分和可用余额\n/winlist — 查看进度或中奖名单\n/cancel — 放弃当前草稿，或发送 /cancel 编号 取消抽奖\n\n"
	text += "<b>广告检查</b>\n机器人会检查成员简介中的指定推广链接。\n"
	if b.ads.Enabled() {
		text += "群消息会自动检查，判定为广告的消息会被删除并警告。累计 3 次警告将被移出本群。\n"
	}
	text += "/whitelist — 管理广告检查的豁免名单（群主和管理员可用）\n/clearwarn — 清空广告警告（群主和管理员可用）\n\n"
	if b.ai.Enabled() {
		text += "<b>AI 问答</b>\n群里 @" + html.EscapeString(b.username) + " 直接提问，可附图或引用图片。"
		if b.ai.SearchEnabled() {
			text += "需要时可联网搜索。"
		}
	}
	return strings.TrimSpace(text)
}
func (b *Bot) matchesUsername(name string) bool {
	if name == "" {
		return false
	}
	if strings.EqualFold(name, b.username) {
		return true
	}
	for _, alias := range b.aliases {
		if strings.EqualFold(name, alias) {
			return true
		}
	}
	return false
}

func forwardedMessage(msg M) bool {
	return msg["forward_origin"] != nil || msg["forward_date"] != nil || flag(msg["is_automatic_forward"])
}

func (b *Bot) commandName(message M) (name string, addressedElsewhere bool) {
	word := strings.TrimLeftFunc(str(message["text"]), unicode.IsSpace)
	if !strings.HasPrefix(word, "/") || message["via_bot"] != nil || forwardedMessage(message) {
		return "", false
	}
	if end := strings.IndexFunc(word, unicode.IsSpace); end >= 0 {
		word = word[:end]
	}
	name, to, hasBot := strings.Cut(word, "@")
	return strings.ToLower(name), hasBot && !b.matchesUsername(to)
}

func (b *Bot) handle(update M) error {
	if query := obj(update["callback_query"]); query != nil {
		if num(obj(obj(query["message"])["chat"])["id"]) == b.group {
			if err := b.ads.observeProfile(query); err != nil {
				return err
			}
		}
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
		return b.verification.Admit(user, "request", chat, nil, str(req["bio"]), num(req["date"]))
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
		if isAdmin(newMember) && !isAdmin(old) {
			return b.verification.Exempt(uid)
		}
		if !active(old) && active(newMember) {
			return b.verification.Admit(user, "member", b.group, obj(event["from"]), "", 0)
		}
		if active(old) && !active(newMember) {
			return b.verification.Forget(uid)
		}
		return nil
	}
	if msg := obj(update["edited_message"]); msg != nil {
		if num(obj(msg["chat"])["id"]) == b.group {
			if err := b.ads.observeProfile(msg); err != nil {
				return err
			}
			b.chatAI.remember(msg, true)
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
		keyword, err := b.matchLotteryKeyword(msg)
		if err != nil {
			return err
		}
		_, err = b.lotteryPlayMessage(msg, keyword)
		return err
	}
	return b.message(msg, false)
}

func (b *Bot) message(msg M, private bool) error {
	chat := num(obj(msg["chat"])["id"])
	sender := obj(msg["from"])
	uid := num(sender["id"])
	name, addressedElsewhere := b.commandName(msg)
	var keywordDraw lotteryRecord
	if !private {
		if err := b.ads.observeProfile(msg); err != nil {
			return err
		}
		var err error
		if name == "" {
			keywordDraw, err = b.matchLotteryKeyword(msg)
			if err != nil {
				return err
			}
		}
		// Plain entries repeat the admin's own words. Rich messages may include links.
		if keywordDraw.ID == 0 || msg["entities"] != nil || msg["link_preview_options"] != nil || msg["reply_markup"] != nil {
			if err = b.ads.Submit(msg); err != nil {
				return err
			}
		}
		if msg["sender_chat"] != nil {
			return nil
		}
		var admissionErr error
		for _, user := range list(msg["new_chat_members"]) {
			err := b.verification.Admit(obj(user), "member", b.group, sender, "", 0)
			if err != nil {
				// A retryable error must keep the whole update pending. A permanent
				// failure for one member must still let the others reach verification.
				if !verificationPermanent(err) {
					return err
				}
				if admissionErr == nil {
					admissionErr = err
				}
			}
		}
		if admissionErr != nil {
			return admissionErr
		}
		if uid == 0 || flag(sender["is_bot"]) || uid == b.botID {
			return nil
		}
	}
	if addressedElsewhere {
		return nil
	}
	switch name {
	case "/help":
		return b.commandReply(msg, b.helpText())
	case "/start":
		if !private {
			return b.commandReply(msg, "请私聊机器人发送 /start。")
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
		return b.commandReply(msg, "👋 你好，这是为群 "+html.EscapeString(b.groupLabel)+" 提供服务的机器人。\n提交入群申请后，请关注关联频道，再点私聊验证卡上的按钮完成人机验证。\n群管理员可发送 /create 分步创建抽奖。发送 /help 查看完整说明。")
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
		if now.Sub(b.toolLast[uid]) < toolCooldown {
			return nil
		}
		args := strings.Fields(str(msg["text"]))[1:]
		query := b.exchange.Convert
		if name == "/bin" {
			query = b.bin.Query
		}
		text, err := query(args)
		if err != nil {
			text = err.Error()
		}
		if err := b.commandReply(msg, text); err != nil {
			return err
		}
		b.toolLast[uid] = now
		return nil
	case "/whitelist", "/clearwarn":
		return b.ads.Command(msg, name)
	case "":
		if handled, err := b.draftInput(msg, private); handled || err != nil {
			return err
		}
		if !private {
			if handled, err := b.lotteryPlayMessage(msg, keywordDraw); handled || err != nil {
				return err
			}
			b.chatAI.remember(msg, false)
			if err := b.recordLotteryMessage(msg); err != nil {
				return err
			}
			if question, ok := b.chatAI.MentionQuestion(msg); ok {
				return b.chatAI.Reply(msg, question)
			}
		}
		return nil
	default:
		return b.commandReply(msg, "尚未提供这个命令，发送 /help 查看可用功能。")
	}
}

func (b *Bot) dispatch(update M) error {
	id := num(update["update_id"])
	err := b.handle(update)
	if err == nil {
		delete(b.failures, id)
		return nil
	}
	if temporaryDatabaseError(err) {
		return err
	}
	var apiErr *APIError
	action := "update_abandoned"
	detail := strconv.FormatInt(id, 10)
	if errors.As(err, &apiErr) {
		if apiErr.Code == 429 || apiErr.Code == 401 {
			return err
		}
		// An admission lookup can fail before there is any SQLite job to retry.
		if apiErr.Code >= 500 && (update["chat_join_request"] != nil || update["chat_member"] != nil ||
			len(list(obj(update["message"])["new_chat_members"])) > 0) {
			return err
		}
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
