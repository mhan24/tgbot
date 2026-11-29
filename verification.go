package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"
)

const (
	passedTTL          = 86400
	deliveryAttempts   = 3
	conclusionAttempts = 10
	permissionAttempts = 5
	verifyRetry        = 30
)

var referralPattern = regexp.MustCompile(`(?:^|[^a-zA-Z0-9_./@%?=&:#-])(?i:(?:https?://)?t\.me/sooo)\?start=a_[0-9]+(?:$|[^a-zA-Z0-9_-])`)
var concludedText = map[string]string{
	"timeout":         "⌛ 验证超时，本次入群验证未通过。",
	"delivery_failed": "⚠️ 验证卡片发送失败，本次入群验证未通过。",
	"restrict_failed": "⚠️ 无法限制新成员，本次入群验证未通过。",
	"unverified":      "❌ 本次入群验证未通过。",
	"cancelled":       "❌ 已离开群聊，本次验证作废。",
	"superseded":      "⌛ 已重新发起验证，请使用最新的卡片。",
}

type Verification struct{ b *Bot }

const verifyColumns = "uid,chat,kind,nonce,expires,state,sent,send_attempts,card,restored,restore_attempts,approved,approve_attempts,finish_attempts,retry_at,updated"

func newVerification(b *Bot) (*Verification, error) {
	_, err := b.db.Exec(`CREATE TABLE IF NOT EXISTS verification(
		uid INTEGER PRIMARY KEY, chat INTEGER NOT NULL, kind TEXT NOT NULL,
		nonce TEXT NOT NULL, expires INTEGER NOT NULL, state TEXT NOT NULL DEFAULT 'challenge',
		sent INTEGER NOT NULL DEFAULT 0, send_attempts INTEGER NOT NULL DEFAULT 0,
		card INTEGER NOT NULL DEFAULT 0, restored INTEGER NOT NULL DEFAULT 0,
		restore_attempts INTEGER NOT NULL DEFAULT 0, approved INTEGER NOT NULL DEFAULT 0,
		approve_attempts INTEGER NOT NULL DEFAULT 0, finish_attempts INTEGER NOT NULL DEFAULT 0,
		retry_at INTEGER NOT NULL DEFAULT 0, updated INTEGER NOT NULL DEFAULT 0)`)
	if err != nil {
		return nil, err
	}
	rows, err := b.db.Query("SELECT * FROM verification LIMIT 0")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	got, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	want := strings.Split(verifyColumns, ",")
	present := make(map[string]bool, len(got))
	for _, name := range got {
		present[name] = true
	}
	for _, name := range want {
		if !present[name] {
			return nil, fmt.Errorf("incompatible verification schema: missing %s", name)
		}
	}
	if len(got) != len(want) {
		return nil, errors.New("incompatible verification schema: unexpected columns")
	}
	return &Verification{b}, nil
}

type verificationRow struct {
	uid, chat                       int64
	kind, nonce                     string
	expires                         int64
	state                           string
	sent                            bool
	sendAttempts                    int
	card                            int64
	restored                        bool
	restoreAttempts                 int
	approved                        bool
	approveAttempts, finishAttempts int
	retryAt, updated                int64
}

func scanVerification(scanner interface{ Scan(...any) error }) (*verificationRow, error) {
	var r verificationRow
	err := scanner.Scan(&r.uid, &r.chat, &r.kind, &r.nonce, &r.expires, &r.state, &r.sent, &r.sendAttempts,
		&r.card, &r.restored, &r.restoreAttempts, &r.approved, &r.approveAttempts, &r.finishAttempts, &r.retryAt, &r.updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &r, err
}

func (v *Verification) row(uid int64) (*verificationRow, error) {
	return scanVerification(v.b.db.QueryRow("SELECT "+verifyColumns+" FROM verification WHERE uid=?", uid))
}
func (v *Verification) update(query string, args ...any) error {
	_, err := v.b.db.Exec(query, args...)
	return err
}

func (v *Verification) Admit(user M, kind string, chat int64, inviter M, bio string) error {
	uid := num(user["id"])
	if uid <= 0 || uid == v.b.botID {
		return nil
	}
	if flag(user["is_bot"]) {
		inviterID := num(inviter["id"])
		if inviterID > 0 && !flag(inviter["is_bot"]) {
			admin, _ := v.b.admin(inviterID)
			if admin {
				return v.b.audit(inviterID, uid, "allow_invited_bot", "")
			}
		}
		return v.reject(uid, kind, "reject_bot", "", false)
	}
	if admin, _ := v.b.admin(uid); admin {
		return nil
	}
	row, err := v.row(uid)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	passed := row != nil && row.state == "passed" && row.expires > now
	settled := passed && (kind == "member" || row.approved)
	pending := row != nil && row.state == "challenge" && row.kind == kind && row.expires > now
	rejected, err := v.rejectProfile(user, uid, kind, bio, settled || pending, row)
	if err != nil || rejected || settled {
		return err
	}
	if pending {
		if !row.sent && row.retryAt <= now {
			return v.deliver(row)
		}
		return nil
	}
	if passed {
		_, err := v.approve(row)
		return err
	}
	return v.create(uid, chat, kind, row)
}

func (v *Verification) rejectProfile(user M, uid int64, kind, bio string, cached bool, row *verificationRow) (bool, error) {
	if cached && bio == "" {
		return false, nil
	}
	white, err := v.b.ads.Whitelisted(uid)
	if err != nil || white {
		return false, err
	}
	if kind == "member" {
		profile, err := v.b.call("getChat", M{"chat_id": uid})
		if err == nil {
			bio = str(obj(profile)["bio"])
		}
	}
	detail := "sooo_referral"
	if !referralPattern.MatchString(bio) {
		if cached || !v.b.ads.Enabled() {
			return false, nil
		}
		name := strings.TrimSpace(str(user["first_name"]) + " " + str(user["last_name"]))
		score, ok := v.b.ai.ProfileAdScore(name, bio)
		if !ok || score < v.b.ads.threshold {
			return false, nil
		}
		detail = fmt.Sprintf("%.3f", score)
	}
	v.editCard(row, concludedText["unverified"])
	if err := v.update("DELETE FROM verification WHERE uid=?", uid); err != nil {
		return false, err
	}
	return true, v.reject(uid, kind, "reject_ad_profile", detail, true)
}

func (v *Verification) Forget(uid int64) error {
	row, err := v.row(uid)
	if err != nil || row == nil || row.state != "challenge" {
		return err
	}
	v.editCard(row, concludedText["cancelled"])
	return v.update("DELETE FROM verification WHERE uid=? AND state='challenge'", uid)
}

func (v *Verification) Pending(uid int64) (bool, error) {
	var pending bool
	err := v.b.db.QueryRow("SELECT EXISTS(SELECT 1 FROM verification WHERE uid=? AND state='challenge')", uid).Scan(&pending)
	return pending, err
}

func (v *Verification) OpenPrivate(uid, chat int64, payload string) (bool, error) {
	nonce, ok := strings.CutPrefix(payload, "verify_")
	if !ok {
		return false, nil
	}
	r, err := v.row(uid)
	if err != nil {
		return true, err
	}
	if r != nil && r.state == "challenge" && r.nonce == nonce && r.expires > time.Now().Unix() {
		_, err = v.b.send(chat, "请先关注频道，再完成人机验证。", M{"reply_markup": v.keyboard(r, true)})
	} else {
		_, err = v.b.send(chat, "这条验证链接已失效或属于其他成员，请打开你自己的入群验证卡片。")
	}
	return true, err
}

func (v *Verification) Complete(uid int64, nonce string) (int, string) {
	status, msg, err := v.complete(uid, nonce)
	if err != nil {
		log.Printf("verification completion uid=%d: %v", uid, err)
		return 503, "入群验证暂时无法完成，请稍后重试。"
	}
	return status, msg
}

const expiredChallenge = "这条验证已失效，请重新申请入群。"

func (v *Verification) complete(uid int64, nonce string) (int, string, error) {
	r, err := v.row(uid)
	if err != nil {
		return 0, "", err
	}
	if r == nil || r.nonce != nonce || r.expires <= time.Now().Unix() {
		return 410, expiredChallenge, nil
	}
	if r.state == "passed" {
		if r.approved || r.restored {
			return 200, "你已通过验证。", nil
		}
		return 200, "你已通过验证，正在处理入群权限。", nil
	}
	if r.state != "challenge" {
		return 410, expiredChallenge, nil
	}
	member, err := v.b.subscribed(uid)
	if err != nil {
		return 503, "暂时无法确认频道关注状态，请稍后重试。", nil
	}
	if !member {
		return 403, "尚未检测到关注频道。请先关注频道，再重新验证。", nil
	}
	now := time.Now().Unix()
	res, err := v.b.db.Exec("UPDATE verification SET state='passed', expires=?, updated=? WHERE uid=? AND nonce=? AND state='challenge' AND expires>?", now+passedTTL, now, uid, nonce, now)
	if err != nil {
		return 0, "", err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return 0, "", err
	}
	if changed == 0 {
		return 410, expiredChallenge, nil
	}
	if r.kind == "request" {
		result, err := v.approve(r)
		if err != nil {
			return 0, "", err
		}
		if result == approvalExpired {
			return 410, "入群申请已失效，请重新申请入群。", nil
		}
		if err = v.b.audit(0, uid, "verified", ""); err != nil {
			return 0, "", err
		}
		if result == approvalDeferred {
			v.editCard(r, "✅ 已通过验证，正在提交入群申请。")
			return 200, "验证已通过，正在为你提交入群申请。", nil
		}
	} else {
		if err := v.b.audit(0, uid, "verified", ""); err != nil {
			return 0, "", err
		}
		restored, err := v.restore(r)
		if err != nil {
			return 0, "", err
		}
		if !restored {
			v.editCard(r, "✅ 已通过验证，恢复发言失败，正在自动重试。")
			return 200, "验证已通过，但恢复发言失败。机器人会自动重试。", nil
		}
	}
	v.editCard(r, "✅ 已通过频道关注与人机验证。")
	return 200, "验证成功，欢迎入群！", nil
}

// Snapshot due rows before running actions, so a single-connection SQLite pool can service writes.
func (v *Verification) Tick() error {
	now := time.Now().Unix()
	rows, err := v.b.db.Query("SELECT "+verifyColumns+` FROM verification WHERE retry_at<=? AND
	 ((state='challenge' AND ((expires<? AND finish_attempts<?) OR (expires>=? AND sent=0))) OR
	 (state='passed' AND ((kind='request' AND approved=0 AND approve_attempts<?) OR
	 (kind='member' AND restored=0 AND restore_attempts<?))))`, now, now, conclusionAttempts, now, permissionAttempts, permissionAttempts)
	if err != nil {
		return err
	}
	var due []*verificationRow
	for rows.Next() {
		r, err := scanVerification(rows)
		if err != nil {
			rows.Close()
			return err
		}
		due = append(due, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, r := range due {
		switch {
		case r.state == "passed" && r.kind == "request":
			_, err = v.approve(r)
		case r.state == "passed":
			_, err = v.restore(r)
		case r.expires < now:
			err = v.fail(r, "timeout")
		case r.sendAttempts >= deliveryAttempts:
			err = v.fail(r, "delivery_failed")
		default:
			err = v.deliver(r)
		}
		if err != nil {
			return err
		}
	}
	return v.update("DELETE FROM verification WHERE state='passed' AND expires<?", now)
}

func (v *Verification) create(uid, chat int64, kind string, old *verificationRow) error {
	v.editCard(old, concludedText["superseded"])
	var secret [16]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return err
	}
	now := time.Now().Unix()
	r := &verificationRow{uid: uid, chat: chat, kind: kind, nonce: hex.EncodeToString(secret[:]), expires: now + int64(v.b.verifySeconds)}
	if err := v.update("INSERT OR REPLACE INTO verification(uid,chat,kind,nonce,expires,updated) VALUES(?,?,?,?,?,?)", uid, chat, kind, r.nonce, r.expires, now); err != nil {
		return err
	}
	return v.deliver(r)
}

func (v *Verification) deliver(r *verificationRow) error {
	if r.kind == "member" {
		if err := v.b.restrict(r.uid, 0); err != nil {
			if err := v.b.audit(0, r.uid, "verification_restrict_failed", ""); err != nil {
				return err
			}
			return v.fail(r, "restrict_failed")
		}
	}
	text := fmt.Sprintf("<a href=\"tg://user?id=%d\">新成员</a>，请先关注频道，再完成人机验证。验证限时 %s。", r.uid, v.LimitText())
	card, err := v.b.send(r.chat, text, M{"reply_markup": v.keyboard(r, r.kind == "request")})
	if err != nil {
		n := r.sendAttempts + 1
		if verificationPermanent(err) || n >= deliveryAttempts {
			return v.fail(r, "delivery_failed")
		}
		return v.update("UPDATE verification SET send_attempts=?,retry_at=? WHERE uid=?", n, time.Now().Unix()+verifyRetry, r.uid)
	}
	return v.update("UPDATE verification SET sent=1,send_attempts=send_attempts+1,retry_at=0,card=? WHERE uid=?", num(card["message_id"]), r.uid)
}

func verificationPermanent(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.Permanent()
}
func verificationSettled(err error) bool {
	var api *APIError
	if !errors.As(err, &api) || !api.Permanent() {
		return false
	}
	desc := strings.ToLower(api.Description)
	for _, term := range []string{"user is deactivated", "user_id_invalid", "hide_requester_missing", "user_already_participant", "participant_id_invalid", "user_not_participant", "chat not found"} {
		if strings.Contains(desc, term) {
			return true
		}
	}
	return false
}

func (v *Verification) fail(r *verificationRow, reason string) error {
	now := time.Now().Unix()
	if err := v.update("UPDATE verification SET expires=0,updated=? WHERE uid=?", now, r.uid); err != nil {
		return err
	}
	v.editCard(r, concludedText[reason])
	if err := v.conclude(r.uid, r.kind); err != nil && !verificationSettled(err) {
		n := r.finishAttempts + 1
		if err := v.update("UPDATE verification SET finish_attempts=?,retry_at=? WHERE uid=?", n, now+verifyRetry, r.uid); err != nil {
			return err
		}
		if n >= conclusionAttempts {
			return v.b.audit(0, r.uid, "verification_conclusion_gaveup:"+reason, "")
		}
		return nil
	}
	if err := v.update("DELETE FROM verification WHERE uid=?", r.uid); err != nil {
		return err
	}
	return v.b.audit(0, r.uid, "verification_"+reason, "")
}

func (v *Verification) conclude(uid int64, kind string) error {
	params := M{"chat_id": v.b.group, "user_id": uid}
	if kind == "request" {
		_, err := v.b.call("declineChatJoinRequest", params)
		return err
	}
	if _, err := v.b.call("banChatMember", params); err != nil {
		return err
	}
	if _, err := v.b.call("unbanChatMember", M{"chat_id": v.b.group, "user_id": uid, "only_if_banned": true}); err != nil {
		log.Printf("unban after kick failed for %d: %v", uid, err)
	}
	return nil
}

func (v *Verification) restore(r *verificationRow) (bool, error) {
	if err := v.b.restore(r.uid); err != nil && !verificationSettled(err) {
		n := r.restoreAttempts + 1
		if err := v.update("UPDATE verification SET restore_attempts=?,retry_at=? WHERE uid=?", n, time.Now().Unix()+verifyRetry, r.uid); err != nil {
			return false, err
		}
		if n >= permissionAttempts {
			if err := v.b.audit(0, r.uid, "verification_restore_gaveup", ""); err != nil {
				return false, err
			}
			_, err := v.b.send(v.b.group, fmt.Sprintf("⚠️ 成员 <a href=\"tg://user?id=%d\">UID %d</a> 已通过验证，但机器人多次恢复发言失败，请在群设置中手动解除限制。", r.uid, r.uid))
			if err != nil {
				log.Printf("admin notice failed uid=%d: %v", r.uid, err)
			}
		}
		return false, nil
	}
	return true, v.update("UPDATE verification SET restored=1,retry_at=0 WHERE uid=?", r.uid)
}

func (v *Verification) reject(uid int64, kind, reason, detail string, kick bool) error {
	var err error
	if kind == "request" || kick {
		err = v.conclude(uid, kind)
	} else {
		_, err = v.b.call("banChatMember", M{"chat_id": v.b.group, "user_id": uid})
	}
	if err != nil && !verificationSettled(err) {
		reason = "reject_failed:" + reason
	}
	return v.b.audit(0, uid, reason, detail)
}

type approvalResult int

const (
	approvalExpired approvalResult = iota
	approvalDeferred
	approvalDone
)

func (v *Verification) approve(r *verificationRow) (approvalResult, error) {
	_, err := v.b.call("approveChatJoinRequest", M{"chat_id": v.b.group, "user_id": r.uid})
	if err != nil {
		var api *APIError
		switch {
		case errors.As(err, &api) && api.Permanent() && strings.Contains(strings.ToLower(api.Description), "user_already_participant"):
			// Telegram has already approved this request.
		case verificationSettled(err):
			v.editCard(r, "入群申请已失效，请重新申请入群。")
			if err := v.update("DELETE FROM verification WHERE uid=?", r.uid); err != nil {
				return approvalExpired, err
			}
			return approvalExpired, v.b.audit(0, r.uid, "verification_approve_expired", "")
		default:
			n := r.approveAttempts + 1
			if err := v.update("UPDATE verification SET approve_attempts=?,retry_at=? WHERE uid=?", n, time.Now().Unix()+verifyRetry, r.uid); err != nil {
				return approvalDeferred, err
			}
			if n >= permissionAttempts {
				return approvalDeferred, v.b.audit(0, r.uid, "verification_approve_gaveup", "")
			}
			return approvalDeferred, nil
		}
	}
	return approvalDone, v.update("UPDATE verification SET approved=1,retry_at=0 WHERE uid=?", r.uid)
}

func (v *Verification) LimitText() string {
	s := v.b.verifySeconds
	switch {
	case s < 60:
		return fmt.Sprintf("%d 秒", s)
	case s%60 == 0:
		return fmt.Sprintf("%d 分钟", s/60)
	default:
		return fmt.Sprintf("%d 分 %d 秒", s/60, s%60)
	}
}
func (v *Verification) keyboard(r *verificationRow, private bool) M {
	rows := [][]M{}
	if v.b.channelURL != "" {
		rows = append(rows, []M{{"text": "① 关注频道", "url": v.b.channelURL}})
	}
	var button M
	if private {
		button = M{"text": "打开人机验证", "web_app": M{"url": v.b.turnstileURL + "?challenge=" + r.nonce}}
	} else {
		button = M{"text": "私聊完成人机验证", "url": "https://t.me/" + v.b.username + "?start=verify_" + r.nonce}
	}
	return M{"inline_keyboard": append(rows, []M{button})}
}
func (v *Verification) editCard(r *verificationRow, text string) {
	if r == nil || r.card == 0 {
		return
	}
	_, err := v.b.call("editMessageText", M{"chat_id": r.chat, "message_id": r.card, "text": text, "reply_markup": M{"inline_keyboard": [][]M{}}})
	if err != nil {
		log.Printf("could not edit verification card uid=%d: %v", r.uid, err)
	}
}
