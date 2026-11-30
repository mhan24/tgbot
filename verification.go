package main

import (
	"context"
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
	if err := checkVerificationSchema(b.db); err != nil {
		return nil, err
	}
	return &Verification{b}, nil
}

// A fresh configuration has no verification table until the bot first starts.
func checkVerificationSchema(db *sql.DB) error {
	rows, err := db.Query("SELECT name FROM pragma_table_info('verification')")
	if err != nil {
		return err
	}
	defer rows.Close()
	present := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil || len(present) == 0 {
		return err
	}
	want := strings.Split(verifyColumns, ",")
	for _, name := range want {
		if !present[name] {
			return fmt.Errorf("incompatible verification schema: missing %s", name)
		}
	}
	if len(present) != len(want) {
		return errors.New("incompatible verification schema: unexpected columns")
	}
	return nil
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

func (v *Verification) Admit(user M, kind string, chat int64, inviter M, bio string, requestDate int64) error {
	uid := num(user["id"])
	if uid <= 0 || uid == v.b.botID {
		return nil
	}
	if flag(user["is_bot"]) {
		inviterID := num(inviter["id"])
		if inviterID > 0 && !flag(inviter["is_bot"]) {
			admin, err := v.b.admin(inviterID)
			if err != nil {
				return err
			}
			if admin {
				if err := v.update("DELETE FROM verification WHERE uid=? AND state='reject_bot'", uid); err != nil {
					return err
				}
				return v.b.audit(inviterID, uid, "allow_invited_bot", "")
			}
		}
		row, err := v.row(uid)
		if err != nil {
			return err
		}
		return v.reject(uid, chat, kind, "reject_bot", "", row, requestDate)
	}
	if kind == "member" {
		member, err := v.b.member(v.b.group, uid)
		if err != nil || !active(member) {
			return err
		}
		if isAdmin(member) {
			return v.Exempt(uid)
		}
	}
	row, err := v.row(uid)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	if row != nil && row.state != "passed" && kind == "request" && row.updated > 0 && requestDate > row.updated {
		// Telegram dates distinguish a new application from a replay of the old one.
		v.editCard(row, concludedText["superseded"])
		row = nil
	}
	if row != nil && row.state == "reject_ad_profile" {
		white, err := v.b.ads.Whitelisted(uid)
		if err != nil {
			return err
		}
		if !white {
			return v.reject(uid, chat, kind, row.state, "", row, requestDate)
		}
		return v.create(uid, chat, kind, row, requestDate)
	}
	if row != nil && row.state == "challenge" && row.kind == kind && (row.expires == 0 || (row.sent && row.expires <= now)) {
		if row.retryAt > now {
			return nil
		}
		return v.fail(row, "timeout")
	}
	passed := row != nil && row.state == "passed" && row.expires > now
	settled := passed && kind == "member" && row.kind != "departed"
	if passed && kind == "request" && row.approved {
		// A new application can arrive after downtime without a matching departure update.
		member, err := v.b.member(v.b.group, uid)
		if err != nil && !telegramMemberMissing(err) {
			return err
		}
		settled = active(member)
	}
	pending := row != nil && row.state == "challenge" && row.kind == kind
	rejected, err := v.rejectProfile(user, uid, chat, kind, bio, settled || pending, row, requestDate)
	if err != nil || rejected {
		return err
	}
	if settled {
		// A join update also confirms an approval whose API receipt was lost.
		if kind == "member" && row.kind == "request" && !row.approved {
			return v.update("UPDATE verification SET approved=1,retry_at=0 WHERE uid=?", uid)
		}
		return nil
	}
	if pending {
		if !row.sent && row.retryAt <= now {
			return v.deliver(row)
		}
		return nil
	}
	if passed {
		if row.kind == "request" && !row.approved {
			if row.retryAt > now || row.approveAttempts >= permissionAttempts {
				return nil
			}
			return v.retryPermission(row)
		}
		following, err := v.b.subscribed(uid)
		if err != nil {
			return err
		}
		if !following {
			return v.create(uid, chat, kind, row, requestDate)
		}
		if kind == "member" {
			return v.update("UPDATE verification SET kind='member',chat=?,restored=1 WHERE uid=?", chat, uid)
		}
		if err := v.update("UPDATE verification SET kind='request',chat=?,updated=?,card=0,nonce='',restored=0,restore_attempts=0,approved=0,approve_attempts=0,retry_at=0 WHERE uid=?", chat, requestDate, uid); err != nil {
			return err
		}
		row.kind, row.chat, row.card, row.approveAttempts = "request", chat, 0, 0
		_, err = v.approve(row)
		return err
	}
	return v.create(uid, chat, kind, row, requestDate)
}

func (v *Verification) rejectProfile(user M, uid, chat int64, kind, bio string, cached bool, row *verificationRow, requestDate int64) (bool, error) {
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
		} else if !verificationPermanent(err) {
			return false, err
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
	return true, v.reject(uid, chat, kind, "reject_ad_profile", detail, row, requestDate)
}

func (v *Verification) Exempt(uid int64) error {
	r, err := v.row(uid)
	if err != nil || r == nil {
		return err
	}
	if err := v.update("DELETE FROM verification WHERE uid=?", uid); err != nil {
		return err
	}
	if !r.approved && !r.restored {
		v.editCard(r, "你已是群管理员，无需入群验证。")
	}
	return nil
}

func (v *Verification) Forget(uid int64) error { return v.forget(context.Background(), uid) }

func (v *Verification) forget(ctx context.Context, uid int64) error {
	row, err := v.row(uid)
	if err != nil || row == nil {
		return err
	}
	if row.state == "passed" {
		// Keep the recent proof, but retire permission work belonging to the old membership.
		return v.update("UPDATE verification SET kind='departed',nonce='',card=0,approved=0,restored=0,retry_at=0 WHERE uid=?", uid)
	}
	v.editCardContext(ctx, row, concludedText["cancelled"])
	return v.update("DELETE FROM verification WHERE uid=?", uid)
}

func (v *Verification) Pending(uid int64) (bool, error) {
	var pending bool
	err := v.b.db.QueryRow("SELECT EXISTS(SELECT 1 FROM verification WHERE uid=? AND state<>'passed')", uid).Scan(&pending)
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
	if r == nil || nonce == "" || r.nonce != nonce || r.expires <= time.Now().Unix() {
		return 410, expiredChallenge, nil
	}
	if r.state == "passed" {
		if r.approved || r.restored {
			return 200, "你已通过验证。", nil
		}
		if r.approveAttempts >= permissionAttempts || r.restoreAttempts >= permissionAttempts {
			return 200, "验证已通过，机器人多次处理入群权限失败，请联系群管理员。", nil
		}
		return 200, "你已通过验证，正在处理入群权限。", nil
	}
	if r.state != "challenge" {
		return 410, expiredChallenge, nil
	}
	if r.kind == "member" {
		member, err := v.b.member(v.b.group, uid)
		switch {
		case telegramMemberMissing(err) || (err == nil && !active(member)):
			return 410, expiredChallenge, v.Forget(uid)
		case err != nil:
			return 503, "暂时无法确认群成员身份，请稍后重试。", nil
		case isAdmin(member):
			return 200, "你已是群管理员，无需入群验证。", v.Exempt(uid)
		}
	}
	member, err := v.b.subscribed(uid)
	if err != nil {
		return 503, "暂时无法确认频道关注状态，请稍后重试。", nil
	}
	if !member {
		return 403, "尚未检测到关注频道。请先关注频道，再重新验证。", nil
	}
	now := time.Now().Unix()
	res, err := v.b.db.Exec("UPDATE verification SET state='passed', expires=? WHERE uid=? AND nonce=? AND state='challenge' AND expires>?", now+passedTTL, uid, nonce, now)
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
	 ((state='challenge' AND (expires<=? OR sent=0)) OR
	 state IN ('reject_bot','reject_ad_profile') OR
	 (state='passed' AND ((kind='request' AND approved=0 AND approve_attempts<?) OR
	 (kind='member' AND restored=0 AND restore_attempts<?)))) ORDER BY retry_at, uid LIMIT 16`, now, now, permissionAttempts, permissionAttempts)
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
		case r.state == "passed":
			err = v.retryPermission(r)
		case r.state == "reject_bot" || r.state == "reject_ad_profile":
			err = v.finishRejection(r, "")
		case r.expires == 0 || (r.sent && r.expires <= now):
			err = v.fail(r, "timeout")
		case r.sendAttempts >= deliveryAttempts:
			err = v.fail(r, "delivery_failed")
		default:
			if r.kind == "member" {
				needed, err := v.needsMemberChallenge(r)
				if err != nil {
					return err
				}
				if !needed {
					continue
				}
			}
			err = v.deliver(r)
		}
		if err != nil {
			return err
		}
	}
	return v.update(`DELETE FROM verification WHERE state='passed' AND expires<=?
		AND (kind='departed' OR approved=1 OR restored=1 OR approve_attempts>=? OR restore_attempts>=?)`, now, permissionAttempts, permissionAttempts)
}

func (v *Verification) needsMemberChallenge(r *verificationRow) (bool, error) {
	member, err := v.b.member(v.b.group, r.uid)
	switch {
	case telegramMemberMissing(err):
		return false, v.Forget(r.uid)
	case err != nil:
		return false, v.deferRetry(r.uid, err)
	case isAdmin(member):
		return false, v.Exempt(r.uid)
	case !active(member):
		return false, v.Forget(r.uid)
	}
	return true, nil
}

func (v *Verification) retryPermission(r *verificationRow) error {
	member, err := v.b.member(v.b.group, r.uid)
	if err != nil && !telegramMemberMissing(err) {
		return v.deferRetry(r.uid, err)
	}
	switch {
	case isAdmin(member):
		return v.Exempt(r.uid)
	case r.kind == "request" && active(member):
		v.editCard(r, "✅ 已通过验证，入群申请已批准。")
		return v.update("UPDATE verification SET approved=1,retry_at=0 WHERE uid=?", r.uid)
	case r.kind == "member" && !active(member):
		return v.Forget(r.uid)
	case r.kind == "member" && member["status"] == "member":
		v.editCard(r, "✅ 已通过验证，已恢复发言。")
		return v.update("UPDATE verification SET restored=1,retry_at=0 WHERE uid=?", r.uid)
	}
	following, err := v.b.subscribed(r.uid)
	if err != nil {
		return v.deferRetry(r.uid, err)
	}
	if !following || r.expires <= time.Now().Unix() {
		return v.create(r.uid, r.chat, r.kind, r, r.updated)
	}
	if r.kind == "request" {
		result, err := v.approve(r)
		if err == nil && result == approvalDone {
			v.editCard(r, "✅ 已通过验证，入群申请已批准。")
		}
		return err
	}
	restored, err := v.restore(r)
	if err == nil && restored {
		v.editCard(r, "✅ 已通过验证，已恢复发言。")
	}
	return err
}

func (v *Verification) create(uid, chat int64, kind string, old *verificationRow, requestDate int64) error {
	v.editCard(old, concludedText["superseded"])
	var secret [16]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return err
	}
	now := time.Now().Unix()
	r := &verificationRow{uid: uid, chat: chat, kind: kind, state: "challenge", nonce: hex.EncodeToString(secret[:]), expires: now + int64(v.b.verifySeconds)}
	if err := v.update("INSERT OR REPLACE INTO verification(uid,chat,kind,nonce,expires,updated) VALUES(?,?,?,?,?,?)", uid, chat, kind, r.nonce, r.expires, requestDate); err != nil {
		return err
	}
	return v.deliver(r)
}

func (v *Verification) deliver(r *verificationRow) error {
	if r.kind == "member" {
		if err := v.b.setVerificationPermissions(r.uid, false); err != nil {
			if verificationRateLimited(err) {
				return v.deferRetry(r.uid, err)
			}
			if !verificationPermanent(err) && r.sendAttempts+1 < deliveryAttempts {
				return v.update("UPDATE verification SET send_attempts=send_attempts+1,retry_at=? WHERE uid=?", verificationRetryAt(err), r.uid)
			}
			if err := v.b.audit(0, r.uid, "verification_restrict_failed", ""); err != nil {
				return err
			}
			return v.fail(r, "restrict_failed")
		}
	}
	text := fmt.Sprintf("<a href=\"tg://user?id=%d\">新成员</a>，请先关注频道，再完成人机验证。验证限时 %s。", r.uid, v.LimitText())
	card, err := v.b.send(r.chat, text, M{"reply_markup": v.keyboard(r, r.kind == "request")})
	if err != nil {
		if verificationRateLimited(err) {
			return v.deferRetry(r.uid, err)
		}
		n := r.sendAttempts + 1
		if verificationPermanent(err) || n >= deliveryAttempts {
			return v.fail(r, "delivery_failed")
		}
		return v.update("UPDATE verification SET send_attempts=?,retry_at=? WHERE uid=?", n, verificationRetryAt(err), r.uid)
	}
	expires := time.Now().Unix() + int64(v.b.verifySeconds)
	return v.update("UPDATE verification SET sent=1,send_attempts=send_attempts+1,retry_at=0,card=?,expires=? WHERE uid=?", num(card["message_id"]), expires, r.uid)
}

func verificationPermanent(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.Permanent()
}
func verificationRateLimited(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.Code == 429
}
func (v *Verification) deferRetry(uid int64, err error) error {
	return v.update("UPDATE verification SET retry_at=? WHERE uid=?", verificationRetryAt(err), uid)
}
func verificationRetryAt(err error) int64 {
	return time.Now().Add(telegramRetryDelay(err, verifyRetry*time.Second)).Unix()
}
func telegramPermanentError(err error, terms ...string) bool {
	var api *APIError
	if !errors.As(err, &api) || !api.Permanent() {
		return false
	}
	desc := strings.ToLower(api.Description)
	for _, term := range terms {
		if strings.Contains(desc, term) {
			return true
		}
	}
	return false
}

func telegramMemberMissing(err error) bool {
	return telegramPermanentError(err, "user not found", "user is deactivated", "user_id_invalid", "participant_id_invalid", "user_not_participant")
}

func verificationSettled(err error) bool {
	return telegramMemberMissing(err) || telegramPermanentError(err, "hide_requester_missing", "user_already_participant")
}

func (v *Verification) fail(r *verificationRow, reason string) error {
	if r.finishAttempts == 0 {
		if err := v.update("UPDATE verification SET expires=0 WHERE uid=?", r.uid); err != nil {
			return err
		}
		v.editCard(r, concludedText[reason])
	}
	if err := v.conclude(r.uid, r.kind); err != nil && !verificationSettled(err) {
		return v.deferConclusion(r, err, "verification_conclusion_deferred:"+reason, "")
	}
	if err := v.update("DELETE FROM verification WHERE uid=?", r.uid); err != nil {
		return err
	}
	return v.b.audit(0, r.uid, "verification_"+reason, "")
}

func (v *Verification) deferConclusion(r *verificationRow, cause error, action, detail string) error {
	n := r.finishAttempts + 1
	delay := verifyRetry * time.Second
	if n >= conclusionAttempts {
		delay = time.Hour
	}
	retryAt := time.Now().Add(telegramRetryDelay(cause, delay)).Unix()
	if err := v.update("UPDATE verification SET finish_attempts=?,retry_at=? WHERE uid=?", n, retryAt, r.uid); err != nil {
		return err
	}
	if n == conclusionAttempts || (n == 1 && r.state != "challenge") {
		return v.b.audit(0, r.uid, action, detail)
	}
	return nil
}

func (v *Verification) conclude(uid int64, kind string) error {
	params := M{"chat_id": v.b.group, "user_id": uid}
	if kind == "request" {
		_, err := v.b.call("declineChatJoinRequest", params)
		return err
	}
	member, err := v.b.member(v.b.group, uid)
	if err != nil || !active(member) || isAdmin(member) {
		return err
	}
	return v.removeMember(uid)
}

// Telegram's default unban operation removes a current member and permits rejoining.
func (v *Verification) removeMember(uid int64) error {
	_, err := v.b.call("unbanChatMember", M{"chat_id": v.b.group, "user_id": uid})
	return err
}

func (v *Verification) restore(r *verificationRow) (bool, error) {
	if err := v.b.setVerificationPermissions(r.uid, true); err != nil && !verificationSettled(err) {
		if verificationRateLimited(err) {
			return false, v.deferRetry(r.uid, err)
		}
		n := r.restoreAttempts + 1
		if err := v.update("UPDATE verification SET restore_attempts=?,retry_at=? WHERE uid=?", n, verificationRetryAt(err), r.uid); err != nil {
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

func (v *Verification) reject(uid, chat int64, kind, reason, detail string, old *verificationRow, requestDate int64) error {
	if old != nil && old.state == reason {
		if old.kind == "request" && kind == "member" {
			if err := v.update("UPDATE verification SET kind='member',chat=?,card=0 WHERE uid=?", chat, uid); err != nil {
				return err
			}
			old.kind, old.chat, old.card = kind, chat, 0
		}
		if old.retryAt > time.Now().Unix() {
			return nil
		}
		return v.finishRejection(old, detail)
	}
	if err := v.update("INSERT OR REPLACE INTO verification(uid,chat,kind,nonce,expires,state,updated) VALUES(?,?,?,'',0,?,?)", uid, chat, kind, reason, requestDate); err != nil {
		return err
	}
	v.editCard(old, concludedText["unverified"])
	return v.finishRejection(&verificationRow{uid: uid, chat: chat, kind: kind, state: reason}, detail)
}

func (v *Verification) finishRejection(r *verificationRow, detail string) error {
	var err error
	if r.finishAttempts > 0 {
		white := false
		if r.state == "reject_ad_profile" {
			white, err = v.b.ads.Whitelisted(r.uid)
			if err != nil {
				return err
			}
		}
		if r.kind == "member" && (white || r.state == "reject_bot") {
			if needed, err := v.needsMemberChallenge(r); err != nil || !needed {
				return err
			}
		}
		if white {
			return v.create(r.uid, r.chat, r.kind, nil, r.updated)
		}
	}
	if r.kind == "request" || r.state == "reject_ad_profile" {
		err = v.conclude(r.uid, r.kind)
	} else {
		_, err = v.b.call("banChatMember", M{"chat_id": v.b.group, "user_id": r.uid})
	}
	if err != nil && !verificationSettled(err) {
		return v.deferConclusion(r, err, "reject_failed:"+r.state, detail)
	}
	if err := v.update("DELETE FROM verification WHERE uid=?", r.uid); err != nil {
		return err
	}
	return v.b.audit(0, r.uid, r.state, detail)
}

type approvalResult int

const (
	approvalExpired approvalResult = iota
	approvalDeferred
	approvalDone
)

func (v *Verification) approve(r *verificationRow) (approvalResult, error) {
	_, err := v.b.call("approveChatJoinRequest", M{"chat_id": v.b.group, "user_id": r.uid})
	if telegramPermanentError(err, "hide_requester_missing") {
		// Telegram also reports a missing request if an earlier approval succeeded.
		member, lookupErr := v.b.member(v.b.group, r.uid)
		if lookupErr != nil {
			err = lookupErr
		} else if active(member) {
			err = nil
		}
	}
	if err != nil {
		switch {
		case verificationRateLimited(err):
			return approvalDeferred, v.deferRetry(r.uid, err)
		case telegramPermanentError(err, "user_already_participant"):
			// Telegram has already approved this request.
		case verificationSettled(err):
			v.editCard(r, "入群申请已失效，请重新申请入群。")
			if err := v.update("DELETE FROM verification WHERE uid=?", r.uid); err != nil {
				return approvalExpired, err
			}
			return approvalExpired, v.b.audit(0, r.uid, "verification_approve_expired", "")
		default:
			n := r.approveAttempts + 1
			if err := v.update("UPDATE verification SET approve_attempts=?,retry_at=? WHERE uid=?", n, verificationRetryAt(err), r.uid); err != nil {
				return approvalDeferred, err
			}
			if n == permissionAttempts {
				v.editCard(r, "✅ 已通过验证，但机器人多次批准入群申请失败，请联系群管理员。")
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
	v.editCardContext(context.Background(), r, text)
}
func (v *Verification) editCardContext(ctx context.Context, r *verificationRow, text string) {
	if r == nil || r.card == 0 {
		return
	}
	_, err := v.b.callContext(ctx, "editMessageText", M{"chat_id": r.chat, "message_id": r.card, "text": text, "reply_markup": M{"inline_keyboard": [][]M{}}})
	if err != nil {
		log.Printf("could not edit verification card uid=%d: %v", r.uid, err)
	}
}
