# coding: utf-8
"""入群验证：先关注关联频道，再通过 Cloudflare Turnstile；超时即拒绝。

状态保存在 verification 表：``state`` 为 ``challenge``（等待验证）或 ``passed``
（已通过，保留 PASSED_TTL 秒，避免批准入群时再次触发验证）。同一成员只保留一行，
重复的入群/申请更新沿用同一个挑战，不会重复发卡片。``card`` 是已发出卡片的
message_id：收尾时按它编辑文案并去掉按钮。
"""
import logging
import re
import secrets
import time

from botapi import APIError

LOG = logging.getLogger('groupbot.verification')

PASSED_TTL = 86400
DELIVERY_ATTEMPTS = 3
DELIVERY_RETRY_SECONDS = 30
FINISH_RETRY_SECONDS = 30
RESTORE_ATTEMPTS = 5
APPROVE_ATTEMPTS = 5
FINISH_ATTEMPTS = 10
SOOO_REFERRAL = re.compile(
    r'(?<![a-zA-Z0-9_./@%?=&:#-])(?i:(?:https?://)?t\.me/sooo)\?start=a_[0-9]+(?![a-zA-Z0-9_-])')

# 这些描述说明对象或申请已经不存在，重试没有意义。
SETTLED_ERRORS = ('user is deactivated', 'user_id_invalid', 'hide_requester_missing',
                  'user_already_participant', 'participant_id_invalid', 'user_not_participant',
                  'chat not found')
# 未通过时卡片改成对应文案，不再显示可点击的旧按钮。
CONCLUDED = {'timeout': '⌛ 验证超时，本次入群验证未通过。',
             'delivery_failed': '⚠️ 验证卡片发送失败，本次入群验证未通过。',
             'restrict_failed': '⚠️ 无法限制新成员，本次入群验证未通过。',
             'unverified': '❌ 本次入群验证未通过。',
             'cancelled': '❌ 已离开群聊，本次验证作废。',
             'superseded': '⌛ 已重新发起验证，请使用最新的卡片。'}


class Verification:
    def __init__(self, bot):
        self.bot = bot
        self.db = bot.db
        self.db.executescript('''
        CREATE TABLE IF NOT EXISTS verification(
          uid INTEGER PRIMARY KEY,
          chat INTEGER NOT NULL,
          kind TEXT NOT NULL,
          nonce TEXT NOT NULL,
          question TEXT NOT NULL,
          answer INTEGER NOT NULL,
          options TEXT NOT NULL,
          expires INTEGER NOT NULL,
          attempts INTEGER NOT NULL DEFAULT 0,
          state TEXT NOT NULL DEFAULT 'challenge',
          sent INTEGER NOT NULL DEFAULT 0,
          send_attempts INTEGER NOT NULL DEFAULT 0,
          card INTEGER NOT NULL DEFAULT 0,
          restored INTEGER NOT NULL DEFAULT 0,
          restore_attempts INTEGER NOT NULL DEFAULT 0,
          approved INTEGER NOT NULL DEFAULT 0,
          approve_attempts INTEGER NOT NULL DEFAULT 0,
          finish_attempts INTEGER NOT NULL DEFAULT 0,
          retry_at INTEGER NOT NULL DEFAULT 0,
          updated INTEGER NOT NULL DEFAULT 0);
        ''')
        self.require_schema()

    def upgrade_pending_cards(self):
        # 活跃的旧算术卡保留消息 ID，下次投递时就地换成 Turnstile，并给足验证时间。
        now = int(time.time())
        with self.db:
            old = self.db.execute(
                "SELECT uid FROM verification WHERE state='challenge' AND question<>'' "
                "AND expires>? AND finish_attempts=0", (now,)).fetchall()
            self.db.executemany(
                "UPDATE verification SET nonce=?, question='', answer=0, options='[]', attempts=0, "
                "expires=?, sent=0, send_attempts=0, retry_at=0 WHERE uid=?",
                ((secrets.token_hex(16), now + self.bot.verify_seconds, row['uid']) for row in old))

    REQUIRED_COLUMNS = frozenset({
        'uid', 'chat', 'kind', 'nonce', 'question', 'answer', 'options', 'expires',
        'attempts', 'state', 'sent', 'send_attempts', 'card', 'restored', 'restore_attempts',
        'approved', 'approve_attempts', 'finish_attempts', 'retry_at', 'updated'})

    def require_schema(self):
        """不接受其他版本的验证表：没有迁移分支，结构不符时直接拒绝启动。"""
        columns = {row['name'] for row in self.db.execute('PRAGMA table_info(verification)')}
        missing = self.REQUIRED_COLUMNS - columns
        if missing:
            raise RuntimeError(
                'verification table has an incompatible schema; missing columns: '
                + ', '.join(sorted(missing))
                + '. Restore or migrate the database before restarting.')

    # --- 入口 -------------------------------------------------------------

    def admit(self, user, kind, chat, inviter=None, *, bio=''):
        """处理一次入群或入群申请；kind 为 ``request`` 或 ``member``。"""
        user = user or {}
        uid = int(user.get('id') or 0)
        if not uid or uid == self.bot.bot_id:
            return
        if user.get('is_bot'):
            if inviter and not inviter.get('is_bot') and self._is_admin(int(inviter.get('id') or 0)):
                self.bot.audit(int(inviter['id']), uid, 'allow_invited_bot')
                return
            self._reject(uid, kind, 'reject_bot')
            return
        if self._is_admin(uid):
            return
        now = int(time.time())
        row = self.db.execute('SELECT * FROM verification WHERE uid=?', (uid,)).fetchone()
        passed = row and row['state'] == 'passed' and row['expires'] > now
        settled = passed and (kind == 'member' or row['approved'])
        pending = row and row['state'] == 'challenge' and row['expires'] > now and row['kind'] == kind
        if self._reject_ad_profile(user, uid, kind, bio, cached=settled or pending):
            return
        if settled:
            return
        if pending:
            if not row['sent'] and row['retry_at'] <= now:
                self._deliver(row)
            return
        if passed:
            self._approve(row)
            return
        self._create(user, kind, chat, int(time.time()))

    def _reject_ad_profile(self, user, uid, kind, bio, *, cached):
        if (cached and not bio) or self.bot.ads.whitelisted(uid):
            return False
        if kind == 'member':
            try:
                profile = self.bot.call('getChat', chat_id=uid)
                bio = profile.get('bio') or ''
            except APIError as exc:
                LOG.info('Profile bio unavailable uid=%s code=%s', uid, exc.code)
        if SOOO_REFERRAL.search(bio):
            detail = 'sooo_referral'
        else:
            if cached or not self.bot.ads.enabled:
                return False
            name = ' '.join(filter(None, (user.get('first_name'), user.get('last_name')))).strip()
            score = self.bot.ai.profile_ad_score(name, bio)
            if score is None or score < self.bot.ads.threshold:
                return False
            detail = f'{score:.3f}'
        # 旧卡片和待批准记录都必须失效，否则后台重试还可能批准已拒绝的申请。
        self._edit_card(uid, CONCLUDED['unverified'])
        with self.db:
            self.db.execute('DELETE FROM verification WHERE uid=?', (uid,))
        self._reject(uid, kind, 'reject_ad_profile', kick=True, detail=detail)
        return True

    def forget(self, uid):
        """成员离开群时取消尚未完成的验证；已通过的记录保留到过期。"""
        if self.db.execute("SELECT 1 FROM verification WHERE uid=? AND state='challenge'",
                           (uid,)).fetchone():
            # 人走了，卡片还挂在聊天里：先标失效，别人点了也不会看到旧按钮。
            self._edit_card(uid, CONCLUDED['cancelled'])
        with self.db:
            self.db.execute("DELETE FROM verification WHERE uid=? AND state='challenge'", (uid,))

    def pending(self, uid):
        row = self.db.execute("SELECT 1 FROM verification WHERE uid=? AND state='challenge'", (uid,)).fetchone()
        return bool(row)

    def callback(self, query):
        """旧版卡片可能仍在聊天中，只提示用户打开更新后的卡片。"""
        if not (query.get('data') or '').startswith('v:'):
            return False
        self._answer(query, '验证方式已更新，请打开最新卡片中的人机验证。')
        return True

    def open_private(self, uid, chat, payload):
        """从群内卡片跳转私聊后，只向当前挑战的本人展示 Mini App。"""
        if not payload.startswith('verify_'):
            return False
        nonce = payload[len('verify_'):]
        row = self.db.execute(
            "SELECT * FROM verification WHERE uid=? AND nonce=? AND state='challenge' AND expires>?",
            (uid, nonce, time.time())).fetchone()
        if row:
            self.bot.send(chat, '请先关注频道，再完成人机验证。', reply_markup=self._keyboard(row, private=True))
        else:
            self.bot.send(chat, '这条验证链接已失效或属于其他成员，请打开你自己的入群验证卡片。')
        return True

    def complete_turnstile(self, uid, nonce):
        """HTTP 层已校验 Telegram 身份和 Turnstile 凭证；在机器人主线程完成入群。"""
        row = self.db.execute('SELECT * FROM verification WHERE uid=? AND nonce=?', (uid, nonce)).fetchone()
        if not row or row['expires'] <= time.time():
            return 410, '这条验证已失效，请重新申请入群。'
        if row['state'] == 'passed':
            if row['approved'] or row['restored']:
                return 200, '你已通过验证。'
            return 200, '你已通过验证，正在处理入群权限。'
        if row['state'] != 'challenge':
            return 410, '这条验证已失效，请重新申请入群。'
        try:
            subscribed = self.bot.subscribed(uid)
        except APIError as exc:
            LOG.warning('Channel check failed uid=%s code=%s', uid, exc.code)
            return 503, '暂时无法确认频道关注状态，请稍后重试。'
        if not subscribed:
            return 403, '尚未检测到关注频道。请先关注频道，再重新验证。'

        now = int(time.time())
        with self.db:
            changed = self.db.execute(
                "UPDATE verification SET state='passed', expires=?, updated=? "
                "WHERE uid=? AND nonce=? AND state='challenge' AND expires>?",
                (now + PASSED_TTL, now, uid, nonce, now)).rowcount
        if not changed:
            return 410, '这条验证已失效，请重新申请入群。'
        if row['kind'] == 'request':
            outcome = self._approve(row)
            if outcome is None:
                return 410, '入群申请已失效，请重新申请入群。'
            self.bot.audit(0, uid, 'verified')
            if not outcome:
                self._edit_card(uid, '✅ 已通过验证，正在提交入群申请。')
                return 200, '验证已通过，正在为你提交入群申请。'
        else:
            self.bot.audit(0, uid, 'verified')
            if not self._restore(uid):
                self._edit_card(uid, '✅ 已通过验证，恢复发言失败，正在自动重试。')
                return 200, '验证已通过，但恢复发言失败。机器人会自动重试。'
        self._edit_card(uid, '✅ 已通过频道关注与人机验证。')
        return 200, '验证成功，欢迎入群！'

    # --- 后台维护 ---------------------------------------------------------

    def tick(self):
        now = int(time.time())
        for row in self.db.execute(
                "SELECT * FROM verification WHERE state='challenge' AND expires<? "
                "AND finish_attempts<? AND (retry_at=0 OR retry_at<=?)",
                (now, FINISH_ATTEMPTS, now)).fetchall():
            self._fail(row, 'timeout')
        for row in self.db.execute(
                "SELECT * FROM verification WHERE state='challenge' AND sent=0 AND expires>=? "
                "AND retry_at<=?", (now, now)).fetchall():
            if row['send_attempts'] >= DELIVERY_ATTEMPTS:
                self._fail(row, 'delivery_failed')
            else:
                self._deliver(row)
        for row in self.db.execute(
                "SELECT * FROM verification WHERE state='passed' AND kind='request' AND approved=0 "
                "AND approve_attempts<? AND retry_at<=?",
                (APPROVE_ATTEMPTS, now)).fetchall():
            self._approve(row)
        for row in self.db.execute(
                "SELECT uid,restore_attempts FROM verification WHERE state='passed' AND kind='member' "
                "AND restored=0 AND restore_attempts<? AND retry_at<=?",
                (RESTORE_ATTEMPTS, now)).fetchall():
            self._restore(row['uid'], row['restore_attempts'])
        with self.db:
            self.db.execute("DELETE FROM verification WHERE state='passed' AND expires<?", (now,))

    # --- 内部步骤 ---------------------------------------------------------

    def _create(self, user, kind, chat, now):
        uid = int(user['id'])
        old = self.db.execute('SELECT card FROM verification WHERE uid=?', (uid,)).fetchone()
        if old and old['card']:
            # 旧卡片还留在聊天里（超时后重新申请、或换了入群方式）：先标失效再发新卡片，
            # 避免两张卡片同时可点、状态互相覆盖。
            self._edit_card(uid, CONCLUDED['superseded'])
        # 兼容现有数据库中带 NOT NULL 约束的旧算术题字段。
        with self.db:
            self.db.execute(
                "INSERT OR REPLACE INTO verification(uid,chat,kind,nonce,question,answer,options,expires,updated) "
                "VALUES(?,?,?,?,'',0,'[]',?,?)",
                (uid, chat, kind, secrets.token_hex(16), now + self.bot.verify_seconds, now))
        row = self.db.execute('SELECT * FROM verification WHERE uid=?', (uid,)).fetchone()
        if kind == 'member':
            try:
                # 直接进群：先禁言，验证通过后再恢复发言。
                self.bot.restrict(uid)
            except APIError as exc:
                LOG.warning('Cannot restrict joining member uid=%s code=%s', uid, exc.code)
                self.bot.audit(0, uid, 'verification_restrict_failed')
                # 无法禁言就不能让未验证成员留在群里发言。
                self._fail(row, 'restrict_failed')
                return
        self._deliver(row)

    def _deliver(self, row):
        uid = row['uid']
        try:
            card = row['card']
            content = {'text': self._card_text(row),
                       'reply_markup': self._keyboard(row, private=row['kind'] == 'request')}
            if card:
                try:
                    self.bot.call('editMessageText', chat_id=row['chat'], message_id=card,
                                  parse_mode='HTML', **content)
                except APIError as exc:
                    if not exc.permanent:
                        raise
                    if 'message is not modified' not in exc.description.lower():
                        card = 0  # 无法编辑原消息时重新发送。
            if not card:
                sent = self.bot.send(row['chat'], **content)
                card = int(sent.get('message_id') or 0)
        except APIError as exc:
            attempts = row['send_attempts'] + 1
            LOG.warning('Verification delivery failed uid=%s code=%s attempt=%s', uid, exc.code, attempts)
            if exc.permanent or attempts >= DELIVERY_ATTEMPTS:
                self._fail(dict(row, send_attempts=attempts), 'delivery_failed')
                return
            with self.db:
                self.db.execute('UPDATE verification SET send_attempts=?, retry_at=? WHERE uid=?',
                                (attempts, int(time.time()) + DELIVERY_RETRY_SECONDS, uid))
            return
        with self.db:
            self.db.execute('UPDATE verification SET sent=1, send_attempts=send_attempts+1, retry_at=0, '
                            'card=? WHERE uid=?', (card, uid))

    def _fail(self, row, reason):
        """结束一个未通过的验证：拒绝申请或移出成员；失败时标记过期并重试。"""
        uid = row['uid']
        with self.db:
            # 先标记失效：即使随后的 Telegram 调用失败，后台也会按超时继续收尾。
            self.db.execute('UPDATE verification SET expires=0, updated=? WHERE uid=?',
                            (int(time.time()), uid))
        # 先把卡片改成失败文案并去掉按钮，再执行移出/撤销。
        self._edit_card(uid, CONCLUDED.get(reason, CONCLUDED['unverified']))
        try:
            self._conclude(uid, row['kind'])
        except APIError as exc:
            if not (exc.permanent and self._settled(exc)):
                attempts = row['finish_attempts'] + 1
                LOG.warning('Verification conclusion deferred uid=%s reason=%s code=%s attempts=%s',
                            uid, reason, exc.code, attempts)
                with self.db:
                    self.db.execute('UPDATE verification SET finish_attempts=?, retry_at=? WHERE uid=?',
                                    (attempts, int(time.time()) + FINISH_RETRY_SECONDS, uid))
                if attempts >= FINISH_ATTEMPTS:
                    # 持续失败不再重试，保留记录并写审计，等待人工处理。
                    self.bot.audit(0, uid, 'verification_conclusion_gaveup:' + reason)
                return
        with self.db:
            self.db.execute('DELETE FROM verification WHERE uid=?', (uid,))
        self.bot.audit(0, uid, f'verification_{reason}')

    def _conclude(self, uid, kind):
        """未通过的收尾：撤销入群申请，或把已进群的成员真正移出。

        ``restrictChatMember`` 只是禁言，单独调 ``unbanChatMember`` 不会把人移出群，
        因此先 ban 再解封：成员被移出，同时可以重新申请入群。
        """
        if kind == 'request':
            self.bot.call('declineChatJoinRequest', chat_id=self.bot.group, user_id=uid)
            return
        self.bot.call('banChatMember', chat_id=self.bot.group, user_id=uid)
        try:
            self.bot.call('unbanChatMember', chat_id=self.bot.group, user_id=uid, only_if_banned=True)
        except APIError as exc:
            # 解封失败只影响能否立刻重新申请，不影响“已移出”的结论。
            LOG.warning('Unban after kick failed uid=%s code=%s', uid, exc.code)

    def _restore(self, uid, attempts=0):
        try:
            self.bot.restore(uid)
        except APIError as exc:
            if exc.permanent and self._settled(exc):
                # 成员已不在群里（退群/已注销）：恢复无意义，按完成处理，不再重试。
                LOG.info('Restore skipped uid=%s code=%s', uid, exc.code)
                with self.db:
                    self.db.execute('UPDATE verification SET restored=1, retry_at=0 WHERE uid=?', (uid,))
                return True
            attempts += 1
            with self.db:
                self.db.execute('UPDATE verification SET restore_attempts=?, retry_at=? WHERE uid=?',
                                (attempts, int(time.time()) + FINISH_RETRY_SECONDS, uid))
            LOG.warning('Restore permissions failed uid=%s code=%s attempts=%s',
                        uid, exc.code, attempts)
            if attempts >= RESTORE_ATTEMPTS:
                # 达到上限后不再重试：成员仍被限制，写审计并在群里请管理员接手。
                self.bot.audit(0, uid, 'verification_restore_gaveup')
                self._notify_admin(uid)
            return False
        with self.db:
            self.db.execute('UPDATE verification SET restored=1, retry_at=0 WHERE uid=?', (uid,))
        return True

    def _notify_admin(self, uid):
        """恢复发言持续失败时提醒管理员，避免成员被静默禁言。"""
        try:
            self.bot.send(self.bot.group,
                          f'⚠️ 成员 <a href="tg://user?id={uid}">UID {uid}</a> 已通过验证，'
                          '但机器人多次恢复发言失败，请在群设置中手动解除限制。')
        except APIError as exc:
            LOG.warning('Admin notice failed uid=%s code=%s', uid, exc.code)

    def _reject(self, uid, kind, reason, *, kick=False, detail=''):
        try:
            if kind == 'request' or kick:
                self._conclude(uid, kind)
            else:
                self.bot.call('banChatMember', chat_id=self.bot.group, user_id=uid)
        except APIError as exc:
            if not (exc.permanent and self._settled(exc)):
                LOG.warning('Reject failed uid=%s reason=%s code=%s', uid, reason, exc.code)
                self.bot.audit(0, uid, 'reject_failed:' + reason, detail)
                return
        self.bot.audit(0, uid, reason, detail)

    def _approve(self, row):
        """批准入群：True=已批准，False=稍后重试，None=申请已失效。"""
        uid = row['uid']
        try:
            self.bot.call('approveChatJoinRequest', chat_id=self.bot.group, user_id=uid)
        except APIError as exc:
            description = exc.description.lower()
            if exc.permanent and 'user_already_participant' in description:
                pass
            elif exc.permanent and self._settled(exc):
                # 申请已撤销/过期/用户已注销：清掉记录，允许重新申请。
                self._edit_card(uid, '入群申请已失效，请重新申请入群。')
                with self.db:
                    self.db.execute('DELETE FROM verification WHERE uid=?', (uid,))
                self.bot.audit(0, uid, 'verification_approve_expired')
                return None
            else:
                attempts = row['approve_attempts'] + 1
                LOG.warning('Approve join request failed uid=%s code=%s attempts=%s',
                            uid, exc.code, attempts)
                with self.db:
                    self.db.execute('UPDATE verification SET approve_attempts=?, retry_at=? WHERE uid=?',
                                    (attempts, int(time.time()) + FINISH_RETRY_SECONDS, uid))
                if attempts >= APPROVE_ATTEMPTS:
                    # 申请仍在 Telegram 侧挂起，需要人工批准或撤销。
                    self.bot.audit(0, uid, 'verification_approve_gaveup')
                return False
        with self.db:
            self.db.execute('UPDATE verification SET approved=1, retry_at=0 WHERE uid=?', (uid,))
        return True

    def _is_admin(self, uid):
        if uid <= 0:
            return False
        try:
            return bool(self.bot.admin(uid))
        except APIError:
            return None

    @staticmethod
    def _settled(exc):
        description = exc.description.lower()
        return any(term in description for term in SETTLED_ERRORS)

    def _card_text(self, row):
        return (f'<a href="tg://user?id={row["uid"]}">新成员</a>，请先关注频道，'
                f'再完成人机验证。验证限时 {self.limit_text()}。')

    def limit_text(self):
        seconds = self.bot.verify_seconds
        if seconds < 60:
            return f'{seconds} 秒'
        minutes, rest = divmod(seconds, 60)
        return f'{minutes} 分钟' if not rest else f'{minutes} 分 {rest} 秒'

    def _keyboard(self, row, *, private):
        rows = []
        if self.bot.channel_url:
            rows.append([{'text': '① 关注频道', 'url': self.bot.channel_url}])
        nonce = row['nonce']
        if private:
            button = {'text': '打开人机验证', 'web_app': {'url': f'{self.bot.turnstile_url}?challenge={nonce}'}}
        else:
            button = {'text': '私聊完成人机验证', 'url': f'https://t.me/{self.bot.username}?start=verify_{nonce}'}
        rows.append([button])
        return {'inline_keyboard': rows}

    def _answer(self, query, text):
        callback_id = query.get('id')
        if not callback_id:
            return
        try:
            self.bot.call('answerCallbackQuery', callback_query_id=callback_id, text=text, show_alert=True)
        except APIError as exc:
            LOG.info('Callback acknowledgement failed code=%s', exc.code)

    def _edit_card(self, uid, text):
        """按库里记录的卡片 id 改文案并去掉按钮；卡片已被删除等失败只记日志。"""
        row = self.db.execute('SELECT chat,card FROM verification WHERE uid=?', (uid,)).fetchone()
        if not row or not row['card']:
            return
        try:
            self.bot.call('editMessageText', chat_id=row['chat'], message_id=row['card'], text=text,
                          reply_markup={'inline_keyboard': []})
        except APIError as exc:
            LOG.info('Could not edit verification card uid=%s code=%s', uid, exc.code)
