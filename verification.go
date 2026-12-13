package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	passedTTL          = 86400
	deliveryAttempts   = 3
	conclusionAttempts = 10
	permissionAttempts = 5
	verifyRetry        = 30
)

// Chinese text or emoji often leads directly into an explicit URL in a bio.
var referralPattern = regexp.MustCompile(`^(?:[\p{Han}\p{So}\x{FE0F}\x{200D}\x{1F3FB}-\x{1F3FF}]*(?i:https?://))?(?i:t\.me/sooo)\?start=a_[0-9]+$`)

func hasReferralLink(bio string) bool {
	for _, token := range strings.FieldsFunc(bio, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("，。；：！？、（）【】《》「」『』“”‘’", r)
	}) {
		token = strings.TrimLeft(token, "([<\"'")
		token = strings.TrimRight(token, ")]>\"'.,!;")
		if referralPattern.MatchString(token) {
			return true
		}
	}
	return false
}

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

// Settled proofs remain available for a day. Keep them out of the per-second work queue.
const verificationWork = `(state IN ('challenge','reject_bot','reject_ad_profile') OR
	(state='passed' AND ((kind='request' AND approved=0) OR (kind='member' AND restored=0))))`

func newVerification(b *Bot) (*Verification, error) {
	_, err := b.db.Exec(`CREATE TABLE IF NOT EXISTS verification(
		uid INTEGER PRIMARY KEY, chat INTEGER NOT NULL, kind TEXT NOT NULL,
		nonce TEXT NOT NULL, expires INTEGER NOT NULL, state TEXT NOT NULL DEFAULT 'challenge',
		sent INTEGER NOT NULL DEFAULT 0, send_attempts INTEGER NOT NULL DEFAULT 0,
		card INTEGER NOT NULL DEFAULT 0, restored INTEGER NOT NULL DEFAULT 0,
		restore_attempts INTEGER NOT NULL DEFAULT 0, approved INTEGER NOT NULL DEFAULT 0,
		approve_attempts INTEGER NOT NULL DEFAULT 0, finish_attempts INTEGER NOT NULL DEFAULT 0,
		retry_at INTEGER NOT NULL DEFAULT 0, updated INTEGER NOT NULL DEFAULT 0);
	CREATE TABLE IF NOT EXISTS verification_web(
		uid INTEGER PRIMARY KEY REFERENCES verification(uid) ON DELETE CASCADE,
		nonce TEXT NOT NULL);
	CREATE TABLE IF NOT EXISTS verification_restrictions(
		uid INTEGER PRIMARY KEY REFERENCES verification(uid) ON DELETE CASCADE,
		permissions TEXT NOT NULL, until_date INTEGER NOT NULL);
	CREATE TABLE IF NOT EXISTS verification_referral_bans(
		uid INTEGER PRIMARY KEY, chat INTEGER NOT NULL, kind TEXT NOT NULL, updated INTEGER NOT NULL,
		finish_attempts INTEGER NOT NULL DEFAULT 0, retry_at INTEGER NOT NULL DEFAULT 0);
	CREATE INDEX IF NOT EXISTS verification_referral_bans_due ON verification_referral_bans(retry_at)`)
	if err != nil {
		return nil, err
	}
	if err := checkVerificationSchema(b.db); err != nil {
		return nil, err
	}
	if _, err := b.db.Exec(`CREATE INDEX IF NOT EXISTS verification_nonce ON verification(nonce) WHERE state='challenge';
		CREATE INDEX IF NOT EXISTS verification_due ON verification(retry_at) WHERE ` + verificationWork + `;
		CREATE INDEX IF NOT EXISTS verification_passed_expiry ON verification(expires) WHERE state='passed'`); err != nil {
		return nil, err
	}
	return &Verification{b}, nil
}

func checkVerificationSchema(db *sql.DB) error {
	if err := checkVerificationColumns(db, "verification", verifyColumns); err != nil {
		return err
	}
	if err := checkVerificationColumns(db, "verification_web", "uid,nonce"); err != nil {
		return err
	}
	if err := checkVerificationColumns(db, "verification_restrictions", "uid,permissions,until_date"); err != nil {
		return err
	}
	return checkVerificationColumns(db, "verification_referral_bans", "uid,chat,kind,updated,finish_attempts,retry_at")
}

// A read-only preflight accepts tables that the next startup will create.
func checkVerificationColumns(db *sql.DB, table, columns string) error {
	rows, err := db.Query("SELECT name FROM pragma_table_info(?)", table)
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
	want := strings.Split(columns, ",")
	for _, name := range want {
		if !present[name] {
			return fmt.Errorf("incompatible %s schema: missing %s", table, name)
		}
	}
	if len(present) != len(want) {
		return fmt.Errorf("incompatible %s schema: unexpected columns", table)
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
	// A pending permanent ban takes precedence without destroying a member's previous permissions.
	r := &verificationRow{uid: uid, state: "ban_referral"}
	err := v.b.db.QueryRow("SELECT chat,kind,updated,finish_attempts,retry_at FROM verification_referral_bans WHERE uid=?", uid).Scan(&r.chat, &r.kind, &r.updated, &r.finishAttempts, &r.retryAt)
	if err == nil {
		return r, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return v.admissionRow(uid)
}

func (v *Verification) admissionRow(uid int64) (*verificationRow, error) {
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
	row, err := v.row(uid)
	if err != nil {
		return err
	}
	if row != nil && row.state == "ban_referral" {
		return v.queueReferralBan(context.Background(), uid, chat, kind, requestDate, nil)
	}
	white, err := v.b.ads.Whitelisted(uid)
	if err != nil {
		return err
	}
	return v.admitHuman(user, kind, chat, bio, requestDate, row, white)
}

func (v *Verification) admitHuman(user M, kind string, chat int64, bio string, requestDate int64, row *verificationRow, white bool) error {
	uid := num(user["id"])
	var member M
	var err error
	if kind == "member" {
		member, err = v.b.member(v.b.group, uid)
		if telegramMemberMissing(err) {
			return nil
		}
		if err != nil || !active(member) {
			return err
		}
		if isAdmin(member) {
			return v.Exempt(uid)
		}
	}
	if !white && kind == "member" {
		bio, err = v.privateBio(context.Background(), uid)
		if err != nil {
			return err
		}
	}
	if !white && hasReferralLink(bio) {
		return v.queueReferralBan(context.Background(), uid, chat, kind, requestDate, nil)
	}
	newRequest := row != nil && kind == "request" && row.updated > 0 && requestDate > row.updated
	if newRequest && row.state != "passed" {
		// Telegram dates distinguish a new application from a replay of the old one.
		v.editCard(row, concludedText["superseded"])
		row = nil
	}
	if row != nil && row.state == "reject_ad_profile" {
		if !white {
			return v.reject(uid, chat, kind, row.state, "", row, requestDate)
		}
		return v.create(uid, chat, kind, row, requestDate)
	}
	now := time.Now().Unix()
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
	if !white && !settled && !pending && v.b.ads.Enabled() {
		name := strings.TrimSpace(str(user["first_name"]) + " " + str(user["last_name"]))
		if score, ok := v.b.ads.ProfileAdScore(name, bio); ok && score >= v.b.ads.threshold {
			return v.reject(uid, chat, kind, "reject_ad_profile", fmt.Sprintf("%.3f", score), row, requestDate)
		}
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
			return v.deliver(row, member)
		}
		return nil
	}
	if passed {
		if row.kind == "request" && !row.approved && !newRequest {
			if row.retryAt > now || row.approveAttempts >= permissionAttempts {
				return nil
			}
			return v.retryPermission(row)
		}
		following, err := v.b.activeMember(v.b.channel, uid)
		now = time.Now().Unix()
		if row.expires <= now || (err == nil && !following) {
			return v.create(uid, chat, kind, row, requestDate)
		}
		if err != nil {
			return err
		}
		if kind == "member" {
			return v.update("UPDATE verification SET kind='member',chat=?,restored=1 WHERE uid=?", chat, uid)
		}
		var retryAt int64
		if row.kind == "request" && !row.approved && row.approveAttempts < permissionAttempts {
			retryAt = row.retryAt
		}
		if err := v.update("UPDATE verification SET kind='request',chat=?,updated=?,card=0,nonce='',restored=0,restore_attempts=0,approved=0,approve_attempts=0,retry_at=? WHERE uid=?", chat, requestDate, retryAt, uid); err != nil {
			return err
		}
		if retryAt > now {
			return nil
		}
		row.kind, row.chat, row.card, row.approveAttempts = "request", chat, 0, 0
		_, err = v.approve(row)
		return err
	}
	return v.create(uid, chat, kind, row, requestDate)
}

func (v *Verification) privateBio(ctx context.Context, uid int64) (string, error) {
	raw, err := v.b.callContext(ctx, "getChat", M{"chat_id": uid})
	if verificationPermanent(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	profile := obj(raw)
	if num(profile["id"]) != uid || profile["type"] != "private" {
		return "", &APIError{Method: "getChat", Code: 503, Description: "Unexpected private profile"}
	}
	return str(profile["bio"]), nil
}

func (v *Verification) CheckMemberProfile(ctx context.Context, uid int64) error {
	if uid <= 0 || uid == v.b.botID {
		return nil
	}
	white, err := v.b.ads.Whitelisted(uid)
	if err != nil || white {
		return err
	}
	bio, err := v.privateBio(ctx, uid)
	if err != nil || !hasReferralLink(bio) {
		return err
	}
	raw, err := v.b.callContext(ctx, "getChatMember", M{"chat_id": v.b.group, "user_id": uid})
	if telegramMemberMissing(err) {
		return nil
	}
	member := obj(raw)
	if err != nil || !active(member) || isAdmin(member) || flag(obj(member["user"])["is_bot"]) {
		return err
	}
	return v.queueReferralBan(ctx, uid, v.b.group, "observed", 0, member)
}

func (v *Verification) queueReferralBan(ctx context.Context, uid, chat int64, kind string, date int64, member M) error {
	// A membership update can arrive while an applicant's ban is awaiting Telegram.
	err := v.update(`INSERT INTO verification_referral_bans(uid,chat,kind,updated) VALUES(?,?,?,?)
		ON CONFLICT(uid) DO UPDATE SET kind=excluded.kind,chat=excluded.chat,updated=excluded.updated
		WHERE (excluded.kind IN ('member','request') AND verification_referral_bans.kind='observed')
		OR (excluded.kind='member' AND verification_referral_bans.kind='request')
		OR (excluded.kind='request' AND excluded.updated>verification_referral_bans.updated)`, uid, chat, kind, date)
	if err != nil {
		return err
	}
	r, err := v.row(uid)
	if err != nil || r == nil || r.state != "ban_referral" || r.retryAt > time.Now().Unix() {
		return err
	}
	return v.finishReferralBan(ctx, r, member)
}

func (v *Verification) finishReferralBan(ctx context.Context, r *verificationRow, member M) error {
	white, err := v.b.ads.Whitelisted(r.uid)
	if err != nil {
		return err
	}
	old, err := v.admissionRow(r.uid)
	if err != nil {
		return err
	}
	if white {
		if old != nil && old.state == "challenge" && old.sent && old.expires > 0 {
			// The saved link was unavailable while the ban was pending.
			old.expires = time.Now().Unix() + int64(v.b.verifySeconds)
			if err := v.update("UPDATE verification SET expires=? WHERE uid=?", old.expires, r.uid); err != nil {
				return err
			}
		}
		if r.kind != "observed" {
			if err := v.admitHuman(M{"id": r.uid}, r.kind, r.chat, "", r.updated, old, true); err != nil {
				return err
			}
		}
		return v.update("DELETE FROM verification_referral_bans WHERE uid=?", r.uid)
	}
	var cooldown int64
	if err := v.b.db.QueryRow("SELECT coalesce((SELECT cast(value AS INTEGER) FROM meta WHERE key='referral_ban_retry'),0)").Scan(&cooldown); err != nil {
		return err
	}
	if cooldown > time.Now().Unix() {
		return v.update("UPDATE verification_referral_bans SET retry_at=? WHERE uid=?", cooldown, r.uid)
	}
	params := M{"chat_id": v.b.group, "user_id": r.uid}
	if member == nil {
		var raw any
		raw, err = v.b.callContext(ctx, "getChatMember", params)
		if err != nil && !telegramMemberMissing(err) {
			return v.deferConclusion(r, err, "referral_ban_deferred", "")
		}
		member = obj(raw)
	}
	if isAdmin(member) {
		return v.Exempt(r.uid)
	}
	if (r.kind == "observed" && !active(member) && member["status"] != "kicked") || flag(obj(member["user"])["is_bot"]) {
		return v.update("DELETE FROM verification_referral_bans WHERE uid=?", r.uid)
	}
	// A lost success receipt may leave only Telegram's permanent-ban status as confirmation.
	alreadyBanned := member["status"] == "kicked" && num(member["until_date"]) == 0
	if !alreadyBanned {
		if _, err = v.b.callContext(ctx, "banChatMember", params); err != nil {
			var api *APIError
			if errors.As(err, &api) && api.Code == 429 {
				if storeErr := deferUpstream(v.b.db, "referral_ban_retry", telegramRetryDelay(err, time.Second)); storeErr != nil {
					return storeErr
				}
			}
			return v.deferConclusion(r, err, "referral_ban_deferred", "")
		}
	}
	tx, err := v.b.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM verification WHERE uid=?", r.uid); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM verification_referral_bans WHERE uid=?", r.uid); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO audit(at,actor,target,action,detail) SELECT unixepoch(),0,?,'ban_referral','sooo_referral'
		WHERE ? OR NOT EXISTS(SELECT 1 FROM audit WHERE target=? AND action='ban_referral')`, r.uid, !alreadyBanned, r.uid); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	v.editCardContext(ctx, old, concludedText["unverified"])
	return nil
}

func (v *Verification) Exempt(uid int64) error {
	if err := v.update("DELETE FROM verification_referral_bans WHERE uid=?", uid); err != nil {
		return err
	}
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
	row, err := v.admissionRow(uid)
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
	err := v.b.db.QueryRow("SELECT EXISTS(SELECT 1 FROM verification WHERE uid=? AND state<>'passed' UNION ALL SELECT 1 FROM verification_referral_bans WHERE uid=?)", uid, uid).Scan(&pending)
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
	switch status, msg := r.challengeStatus(nonce); status {
	case 0:
		_, err = v.b.send(chat, privateWebInstructions, M{"reply_markup": v.keyboard(r, true)})
	case 200:
		_, err = v.b.send(chat, msg)
	default:
		_, err = v.b.send(chat, "这条验证链接已失效或属于其他成员，请打开你自己的入群验证卡片。")
	}
	return true, err
}

const webSolvedText = "请返回机器人私聊，在原验证卡片上点击「确认入群」。"
const privateWebInstructions = "请先关注频道，打开网页完成计算题和人机验证，再回到这里点「确认入群」。网页无需登录，请勿转发链接。"

// Recheck the live request in the write itself: Siteverify may take several seconds.
const activeWebChallenge = `state='challenge' AND sent=1 AND expires>?
	AND NOT EXISTS (SELECT 1 FROM verification_referral_bans WHERE uid=verification.uid)`

func (v *Verification) webStatus(nonce string) (int64, bool, error) {
	var uid int64
	var solved bool
	err := v.b.db.QueryRow(`SELECT uid, EXISTS(SELECT 1 FROM verification_web w
		WHERE w.uid=verification.uid AND w.nonce=verification.nonce)
		FROM verification WHERE nonce=? AND `+activeWebChallenge, nonce, time.Now().Unix()).Scan(&uid, &solved)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return uid, solved, err
}

func (v *Verification) saveWebProof(uid int64, nonce string) (bool, error) {
	res, err := v.b.db.Exec(`INSERT INTO verification_web(uid,nonce)
		SELECT uid,nonce FROM verification WHERE uid=? AND nonce=? AND `+activeWebChallenge+`
		ON CONFLICT(uid) DO UPDATE SET nonce=excluded.nonce`, uid, nonce, time.Now().Unix())
	if err != nil {
		return false, err
	}
	count, err := res.RowsAffected()
	return count == 1, err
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

func (r *verificationRow) challengeStatus(nonce string) (int, string) {
	if r == nil || nonce == "" || r.nonce != nonce || r.expires <= time.Now().Unix() {
		return 410, expiredChallenge
	}
	if r.state == "passed" {
		if r.approved || r.restored {
			return 200, "你已通过验证。"
		}
		if r.approveAttempts >= permissionAttempts || r.restoreAttempts >= permissionAttempts {
			return 200, "验证已通过，机器人多次处理入群权限失败，请联系群管理员。"
		}
		return 200, "你已通过验证，正在处理入群权限。"
	}
	if r.state != "challenge" {
		return 410, expiredChallenge
	}
	return 0, ""
}

func (v *Verification) complete(uid int64, nonce string) (int, string, error) {
	r, err := v.row(uid)
	if err != nil {
		return 0, "", err
	}
	if status, msg := r.challengeStatus(nonce); status != 0 {
		return status, msg, nil
	}
	owner, solved, err := v.webStatus(nonce)
	if err != nil {
		return 0, "", err
	}
	if owner != uid {
		return 410, expiredChallenge, nil
	}
	if !solved {
		return 403, "请先打开网页完成计算题和人机验证，再点「确认入群」。", nil
	}
	following, subErr := v.b.activeMember(v.b.channel, uid)
	releaseMute := false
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
		releaseMute = hasVerificationMute(member)
	}
	if subErr != nil {
		return 503, "暂时无法确认频道关注状态，请稍后重试。", nil
	}
	if !following {
		return 403, "尚未检测到关注频道。请先关注频道，再点「确认入群」。", nil
	}
	tx, err := v.b.db.Begin()
	if err != nil {
		return 0, "", err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	res, err := tx.Exec("UPDATE verification SET state='passed',expires=?,restored=? WHERE uid=? AND nonce=? AND state='challenge' AND expires>?", now+passedTTL, r.kind == "member" && !releaseMute, uid, nonce, now)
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
	if err := commitWithAudit(tx, 0, uid, "verified", ""); err != nil {
		return 0, "", err
	}
	if r.kind == "request" {
		result, err := v.approve(r)
		if err != nil {
			return 0, "", err
		}
		if result == permissionExpired {
			return 410, "入群申请已失效，请重新申请入群。", nil
		}
		if result == permissionDeferred {
			v.editCard(r, "✅ 已通过验证，正在提交入群申请。")
			return 200, "验证已通过，正在为你提交入群申请。", nil
		}
	} else if releaseMute {
		result, err := v.restore(r)
		if err != nil {
			return 0, "", err
		}
		if result == permissionExpired {
			return 410, expiredChallenge, nil
		}
		if result == permissionDeferred {
			v.editCard(r, "✅ 已通过验证，正在处理群内发言权限。")
			return 200, "验证已通过，机器人会继续处理群内发言权限。", nil
		}
	}
	v.editCard(r, "✅ 已通过频道关注与人机验证。")
	return 200, "验证成功，欢迎入群！", nil
}

// Snapshot due rows before running actions, so a single-connection SQLite pool can service writes.
func (v *Verification) Tick() error {
	now := time.Now().Unix()
	rows, err := v.b.db.Query(`SELECT uid,retry_at FROM verification WHERE `+verificationWork+`
	 AND retry_at<=? AND (state!='challenge' OR expires<=? OR sent=0)
	 AND (state!='passed' OR CASE kind WHEN 'request' THEN approve_attempts ELSE restore_attempts END<?)
	 AND NOT EXISTS(SELECT 1 FROM verification_referral_bans b WHERE b.uid=verification.uid)
	 UNION ALL SELECT uid,retry_at FROM verification_referral_bans WHERE retry_at<=?
	 ORDER BY retry_at,uid LIMIT 16`, now, now, permissionAttempts, now)
	if err != nil {
		return err
	}
	var due []int64
	for rows.Next() {
		var uid, retry int64
		if err := rows.Scan(&uid, &retry); err != nil {
			rows.Close()
			return err
		}
		due = append(due, uid)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	// The same event loop accepts web completions. Yield between members when Telegram is slow.
	batchEnd := time.Now().Add(3 * time.Second)
	for _, uid := range due {
		if !time.Now().Before(batchEnd) {
			break
		}
		r, err := v.row(uid)
		if err != nil {
			return err
		}
		if r == nil {
			continue
		}
		switch {
		case r.state == "ban_referral":
			err = v.finishReferralBan(context.Background(), r, nil)
		case r.state == "passed":
			err = v.retryPermission(r)
		case r.state == "reject_bot" || r.state == "reject_ad_profile":
			err = v.finishRejection(r, "")
		case r.expires == 0 || (r.sent && r.expires <= now):
			err = v.fail(r, "timeout")
		case r.sendAttempts >= deliveryAttempts:
			err = v.fail(r, "delivery_failed")
		default:
			var member M
			if r.kind == "member" {
				member, err = v.memberForChallenge(r)
				if err != nil {
					return err
				}
				if member == nil {
					continue
				}
			}
			err = v.deliver(r, member)
		}
		if err != nil {
			return err
		}
	}
	return v.update(`DELETE FROM verification WHERE state='passed' AND expires<=?
		AND (kind='departed' OR approved=1 OR restored=1 OR approve_attempts>=? OR restore_attempts>=?)`, now, permissionAttempts, permissionAttempts)
}

func (v *Verification) memberForChallenge(r *verificationRow) (M, error) {
	member, err := v.b.member(v.b.group, r.uid)
	switch {
	case telegramMemberMissing(err):
		return nil, v.Forget(r.uid)
	case err != nil:
		return nil, v.deferRetry(r.uid, err)
	case isAdmin(member):
		return nil, v.Exempt(r.uid)
	case !active(member):
		return nil, v.Forget(r.uid)
	}
	return member, nil
}

func (v *Verification) retryPermission(r *verificationRow) error {
	// Check mutable group restrictions last, immediately before restoring permissions.
	var following bool
	var subErr error
	if r.kind == "member" && r.expires > time.Now().Unix() {
		following, subErr = v.b.activeMember(v.b.channel, r.uid)
	}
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
	case r.kind == "member" && !hasVerificationMute(member):
		v.editCard(r, "✅ 已通过频道关注与人机验证。")
		return v.update("UPDATE verification SET restored=1,retry_at=0 WHERE uid=?", r.uid)
	}
	if r.kind == "request" && r.expires > time.Now().Unix() {
		following, subErr = v.b.activeMember(v.b.channel, r.uid)
	}
	if r.expires <= time.Now().Unix() || (subErr == nil && !following) {
		return v.create(r.uid, r.chat, r.kind, r, r.updated)
	}
	if subErr != nil {
		return v.deferRetry(r.uid, subErr)
	}
	if r.kind == "request" {
		result, err := v.approve(r)
		if err == nil && result == permissionDone {
			v.editCard(r, "✅ 已通过验证，入群申请已批准。")
		}
		return err
	}
	result, err := v.restore(r)
	if err == nil && result == permissionDone {
		v.editCard(r, "✅ 已通过频道关注与人机验证。")
	}
	return err
}

// Verification applies an indefinite mute with every individual permission disabled.
// A timed or partial restriction belongs to a different moderation decision.
func hasVerificationMute(member M) bool {
	if member["status"] != "restricted" || num(member["until_date"]) != 0 {
		return false
	}
	for _, key := range chatPermissions {
		if flag(member[key]) {
			return false
		}
	}
	return true
}

func (v *Verification) create(uid, chat int64, kind string, old *verificationRow, requestDate int64) error {
	v.editCard(old, concludedText["superseded"])
	var secret [16]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return err
	}
	now := time.Now().Unix()
	r := &verificationRow{uid: uid, chat: chat, kind: kind, state: "challenge", nonce: hex.EncodeToString(secret[:]), expires: now + int64(v.b.verifySeconds)}
	var member M
	if kind == "member" {
		// Profile checks can take time. Capture the live policy immediately before the mute.
		var err error
		member, err = v.b.member(v.b.group, uid)
		switch {
		case telegramMemberMissing(err) || err == nil && !active(member):
			return v.Forget(uid)
		case err != nil:
			return err
		case isAdmin(member):
			return v.Exempt(uid)
		}
	}
	tx, err := v.b.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var saved sql.NullString
	var until int64
	if hasVerificationMute(member) {
		if old != nil && old.kind == "member" && old.state == "passed" && !old.restored {
			// A renewed challenge inherits the restriction from before the first mute.
			err = tx.QueryRow("SELECT permissions,until_date FROM verification_restrictions WHERE uid=?", uid).Scan(&saved, &until)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		} else {
			// A full mute already present at the first admission belongs to a moderator.
			saved = sql.NullString{String: "{}", Valid: true}
		}
	}
	if _, err := tx.Exec("INSERT OR REPLACE INTO verification(uid,chat,kind,nonce,expires,updated) VALUES(?,?,?,?,?,?)", uid, chat, kind, r.nonce, r.expires, requestDate); err != nil {
		return err
	}
	if saved.Valid {
		if _, err := tx.Exec("INSERT INTO verification_restrictions(uid,permissions,until_date) VALUES(?,?,?)", uid, saved.String, until); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return v.deliver(r, member)
}

func (v *Verification) deliver(r *verificationRow, member M) error {
	if r.kind == "member" && !hasVerificationMute(member) {
		// Record the live policy before changing it, including on a delivery retry.
		if member["status"] == "restricted" {
			permissions := M{}
			for _, key := range chatPermissions {
				permissions[key] = flag(member[key])
			}
			raw, err := json.Marshal(permissions)
			if err != nil {
				return err
			}
			if err := v.update("INSERT OR REPLACE INTO verification_restrictions(uid,permissions,until_date) VALUES(?,?,?)", r.uid, string(raw), num(member["until_date"])); err != nil {
				return err
			}
		} else if err := v.update("DELETE FROM verification_restrictions WHERE uid=?", r.uid); err != nil {
			return err
		}
		if err := v.b.setVerificationPermissions(r.uid, false); err != nil {
			var api *APIError
			if errors.As(err, &api) && api.Code == 429 {
				return v.deferRetry(r.uid, err)
			}
			if !verificationPermanent(err) {
				if r.sendAttempts+1 < deliveryAttempts {
					return v.update("UPDATE verification SET send_attempts=send_attempts+1,retry_at=? WHERE uid=?", verificationRetryAt(err), r.uid)
				}
				// The final request may have applied the mute before its reply was lost.
				member, err = v.memberForChallenge(r)
				if err != nil || member == nil {
					return err
				}
			}
			if !hasVerificationMute(member) {
				return v.fail(r, "restrict_failed")
			}
		}
	}
	text := fmt.Sprintf("<a href=\"tg://user?id=%d\">新成员</a>，请先关注频道，再完成人机验证。验证限时 %s。", r.uid, v.LimitText())
	if r.kind == "request" {
		text = privateWebInstructions + "验证限时 " + v.LimitText() + "。"
	}
	card, err := v.b.send(r.chat, text, M{"reply_markup": v.keyboard(r, r.kind == "request")})
	if err != nil {
		if verificationUpstreamUnavailable(err) {
			return v.deferRetry(r.uid, err)
		}
		n := r.sendAttempts + 1
		if verificationPermanent(err) || n >= deliveryAttempts {
			return v.fail(r, "delivery_failed")
		}
		return v.update("UPDATE verification SET send_attempts=?,retry_at=? WHERE uid=?", n, verificationRetryAt(err), r.uid)
	}
	cardID := num(card["message_id"])
	if cardID <= 0 {
		return v.deferRetry(r.uid, nil)
	}
	expires := time.Now().Unix() + int64(v.b.verifySeconds)
	return v.update("UPDATE verification SET sent=1,send_attempts=send_attempts+1,retry_at=0,card=?,expires=? WHERE uid=?", cardID, expires, r.uid)
}

func verificationPermanent(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.Permanent()
}
func verificationUpstreamUnavailable(err error) bool {
	var api *APIError
	return errors.As(err, &api) && (api.Code == 429 || api.Code/100 == 5)
}
func (v *Verification) deferRetry(uid int64, err error) error {
	return v.update("UPDATE verification SET retry_at=? WHERE uid=?", verificationRetryAt(err), uid)
}
func verificationRetryAt(err error) int64 {
	return time.Now().Add(telegramRetryDelay(err, verifyRetry*time.Second)).Unix()
}
func telegramMemberMissing(err error) bool {
	return telegramUserUnavailable(err) || telegramErrorIs(err, 400, "participant_id_invalid", "user_not_participant")
}

func verificationSettled(kind string, err error) bool {
	return telegramMemberMissing(err) || kind == "request" && telegramErrorIs(err, 400, "hide_requester_missing", "user_already_participant")
}

func (v *Verification) fail(r *verificationRow, reason string) error {
	if r.finishAttempts == 0 {
		if err := v.update("UPDATE verification SET expires=0 WHERE uid=?", r.uid); err != nil {
			return err
		}
		v.editCard(r, concludedText[reason])
	}
	if err := v.conclude(r.uid, r.kind); err != nil && !verificationSettled(r.kind, err) {
		return v.deferConclusion(r, err, "verification_conclusion_deferred:"+reason, "")
	}
	return v.recordConclusion(r.uid, "verification_"+reason, "")
}

func (v *Verification) recordConclusion(uid int64, action, detail string) error {
	return v.updateWithAudit(uid, action, detail, "DELETE FROM verification WHERE uid=?", uid)
}

func (v *Verification) updateWithAudit(uid int64, action, detail, query string, args ...any) error {
	tx, err := v.b.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(query, args...); err != nil {
		return err
	}
	return commitWithAudit(tx, 0, uid, action, detail)
}

func (v *Verification) deferConclusion(r *verificationRow, cause error, action, detail string) error {
	n := r.finishAttempts + 1
	delay := verifyRetry * time.Second
	if n >= conclusionAttempts {
		delay = time.Hour
	}
	retryAt := time.Now().Add(telegramRetryDelay(cause, delay)).Unix()
	table := "verification"
	if r.state == "ban_referral" {
		table = "verification_referral_bans"
	}
	query := "UPDATE " + table + " SET finish_attempts=?,retry_at=? WHERE uid=?"
	if n != 1 && n != conclusionAttempts {
		return v.update(query, n, retryAt, r.uid)
	}
	return v.updateWithAudit(r.uid, action, detail, query, n, retryAt, r.uid)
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

func savedChatPermissions(raw string) M {
	var permissions M
	if err := json.Unmarshal([]byte(raw), &permissions); err != nil {
		return nil
	}
	for _, value := range permissions {
		if _, ok := value.(bool); !ok {
			return nil
		}
	}
	return permissions
}

func (v *Verification) restore(r *verificationRow) (permissionResult, error) {
	var raw string
	var until int64
	err := v.b.db.QueryRow("SELECT permissions,until_date FROM verification_restrictions WHERE uid=?", r.uid).Scan(&raw, &until)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return permissionDeferred, err
	}
	now := time.Now().Unix()
	switch {
	case errors.Is(err, sql.ErrNoRows) || until > 0 && until <= now:
		err = v.b.setVerificationPermissions(r.uid, true)
	case until > 0 && until <= now+75:
		// Telegram turns durations below 30 seconds into permanent mutes. Allow for a 45s API call.
		return permissionDeferred, v.update("UPDATE verification SET retry_at=? WHERE uid=?", until, r.uid)
	case raw == "{}" && until == 0:
		// The preexisting permanent mute already matches the live restriction.
		err = nil
	default:
		permissions := savedChatPermissions(raw)
		if permissions == nil || until < 0 {
			log.Printf("cannot restore uid=%d: check saved permissions and expiry", r.uid)
			return permissionDeferred, v.deferRetry(r.uid, nil)
		}
		_, err = v.b.call("restrictChatMember", M{"chat_id": v.b.group, "user_id": r.uid, "permissions": permissions, "until_date": until, "use_independent_chat_permissions": true})
	}
	if err != nil {
		if telegramMemberMissing(err) {
			return permissionExpired, v.Forget(r.uid)
		}
		if verificationUpstreamUnavailable(err) {
			return permissionDeferred, v.deferRetry(r.uid, err)
		}
		exhausted, storeErr := v.recordPermissionFailure(r, err)
		if storeErr != nil {
			return permissionDeferred, storeErr
		}
		if exhausted {
			_, err := v.b.send(v.b.group, fmt.Sprintf("⚠️ 成员 <a href=\"tg://user?id=%d\">UID %d</a> 已通过验证，但机器人多次恢复发言失败，请在群设置中手动解除限制。", r.uid, r.uid))
			if err != nil {
				log.Printf("admin notice failed uid=%d: %v", r.uid, err)
			}
		}
		return permissionDeferred, nil
	}
	return permissionDone, v.update("UPDATE verification SET restored=1,retry_at=0 WHERE uid=?", r.uid)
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
		var member M
		if r.kind == "member" && (white || r.state == "reject_bot") {
			member, err = v.memberForChallenge(r)
			if err != nil || member == nil {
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
	if err != nil && !verificationSettled(r.kind, err) {
		return v.deferConclusion(r, err, "reject_failed:"+r.state, detail)
	}
	return v.recordConclusion(r.uid, r.state, detail)
}

type permissionResult int

const (
	permissionExpired permissionResult = iota
	permissionDeferred
	permissionDone
)

func (v *Verification) recordPermissionFailure(r *verificationRow, cause error) (bool, error) {
	n, action := r.restoreAttempts+1, "verification_restore_gaveup"
	query := "UPDATE verification SET restore_attempts=?,retry_at=? WHERE uid=?"
	if r.kind == "request" {
		n, action = r.approveAttempts+1, "verification_approve_gaveup"
		query = "UPDATE verification SET approve_attempts=?,retry_at=? WHERE uid=?"
	}
	retryAt := verificationRetryAt(cause)
	if n < permissionAttempts {
		return false, v.update(query, n, retryAt, r.uid)
	}
	return true, v.updateWithAudit(r.uid, action, "", query, n, retryAt, r.uid)
}

func (v *Verification) approve(r *verificationRow) (permissionResult, error) {
	_, err := v.b.call("approveChatJoinRequest", M{"chat_id": v.b.group, "user_id": r.uid})
	if telegramErrorIs(err, 400, "hide_requester_missing") {
		// Telegram also reports a missing request if an earlier approval succeeded.
		member, lookupErr := v.b.member(v.b.group, r.uid)
		if lookupErr != nil && !telegramMemberMissing(lookupErr) {
			return permissionDeferred, v.deferRetry(r.uid, lookupErr)
		}
		if lookupErr == nil && active(member) {
			err = nil
		}
	}
	if err != nil {
		switch {
		case verificationUpstreamUnavailable(err):
			return permissionDeferred, v.deferRetry(r.uid, err)
		case telegramErrorIs(err, 400, "user_already_participant"):
			// Telegram has already approved this request.
		case verificationSettled(r.kind, err):
			v.editCard(r, "入群申请已失效，请重新申请入群。")
			return permissionExpired, v.recordConclusion(r.uid, "verification_approve_expired", "")
		default:
			exhausted, storeErr := v.recordPermissionFailure(r, err)
			if storeErr == nil && exhausted {
				v.editCard(r, "✅ 已通过验证，但机器人多次批准入群申请失败，请联系群管理员。")
			}
			return permissionDeferred, storeErr
		}
	}
	return permissionDone, v.update("UPDATE verification SET approved=1,retry_at=0 WHERE uid=?", r.uid)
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
	if private {
		// Fragments stay out of HTTP request URLs and reverse proxy access logs.
		link := v.b.turnstileURL + "#challenge=" + r.nonce + "&signature=" + webSignature(v.b.cfg["TELEGRAM_BOT_TOKEN"], r.nonce)
		rows = append(rows, []M{{"text": "② 网页验证", "url": link}},
			[]M{{"text": "③ 确认入群", "callback_data": "confirm_" + r.nonce}})
	} else {
		rows = append(rows, []M{{"text": "私聊完成人机验证", "url": "https://t.me/" + v.b.username + "?start=verify_" + r.nonce}})
	}
	return M{"inline_keyboard": rows}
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
