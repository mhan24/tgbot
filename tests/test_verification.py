# coding: utf-8
"""入群验证测试：频道校验、Turnstile、超时拒绝、失败恢复与卡片保留。"""
import json
import sqlite3
import unittest
from unittest.mock import patch

from bot import Bot
from botapi import APIError
from tests.support import BOT_ID, BOT_USERNAME, CHANNEL, GROUP, FakeAPI

CFG = {'GROUP_ID': str(GROUP), 'CHANNEL_ID': str(CHANNEL), 'VERIFY_SECONDS': '240',
       'TELEGRAM_CHANNEL': '@setup0de', 'TURNSTILE_URL': 'https://verify.example/telegram'}


class VerificationTests(unittest.TestCase):
    def setUp(self):
        self.api = FakeAPI()
        self.bot = Bot(dict(CFG), self.api, sqlite3.connect(':memory:'))
        self.bot.bot_id = BOT_ID
        self.bot.username = BOT_USERNAME
        self.addCleanup(self.bot.db.close)

    # --- 辅助 -------------------------------------------------------------

    def request(self, uid=2, **details):
        """申请人提交入群申请：验证卡片通过私聊发送。"""
        self.bot.handle({'update_id': 1, 'chat_join_request': {
            'chat': {'id': -1, 'type': 'supergroup'},
            'from': {'id': uid, 'first_name': 'A'}, 'user_chat_id': uid, **details}})
        return self.row(uid)

    def join(self, uid=2, inviter=500, is_bot=False):
        """成员被拉入群：触发 chat_member 更新。"""
        user = {'id': uid, 'first_name': 'A', 'is_bot': is_bot}
        self.bot.handle({'update_id': 5, 'chat_member': {
            'chat': {'id': -1}, 'from': {'id': inviter, 'first_name': 'Inv'},
            'old_chat_member': {'user': user, 'status': 'left'},
            'new_chat_member': {'user': user, 'status': 'member'}}})

    def leave(self, uid=2):
        self.bot.handle({'update_id': 70, 'chat_member': {
            'chat': {'id': -1}, 'from': {'id': uid},
            'old_chat_member': {'user': {'id': uid}, 'status': 'member'},
            'new_chat_member': {'user': {'id': uid}, 'status': 'left'}}})

    def row(self, uid=2):
        return self.bot.db.execute('SELECT * FROM verification WHERE uid=?', (uid,)).fetchone()

    def complete(self, row):
        return self.bot.verification.complete_turnstile(row['uid'], row['nonce'])

    def methods(self):
        return self.api.methods()

    def last_card(self):
        return [data for method, data in self.api.calls if method == 'sendMessage'][-1]

    def buttons(self):
        keyboard = self.last_card()['reply_markup']['inline_keyboard']
        return [button for row in keyboard for button in row]

    # --- 申请路径 ---------------------------------------------------------

    def test_sooo_referral_declines_request_and_invalidates_old_card(self):
        card = self.request()
        self.bot.ai.typesafe_key = 'test'
        with patch.object(self.bot.ai, 'profile_ad_score') as score:
            self.assertIsNone(self.request(bio='https://t.me/sooo?start=a_1234567890'))
        score.assert_not_called()
        self.complete(card)
        self.assertIn('declineChatJoinRequest', self.methods())
        self.assertNotIn('approveChatJoinRequest', self.methods())
        audit = self.bot.db.execute('SELECT action, detail FROM audit WHERE target=2').fetchone()
        self.assertEqual(tuple(audit), ('reject_ad_profile', 'sooo_referral'))

    def test_sooo_referral_removes_direct_join_without_model(self):
        self.api.chat = {'type': 'private', 'bio': '看这里：t.me/Sooo?start=a_123'}
        self.join()
        self.assertIsNone(self.row())
        self.assertIn('banChatMember', self.methods())
        self.assertNotIn('sendMessage', self.methods())

    def test_links_outside_sooo_referral_rule_continue_to_verification(self):
        links = ('https://t.me/sooo', 'https://t.me/example?start=a_123',
                 'https://example.com/t.me/sooo?start=a_123', 'https://t.me/sooo?start=a_123abc')
        for uid, link in enumerate(links, 2):
            with self.subTest(link=link):
                self.assertEqual(self.request(uid, bio=link)['state'], 'challenge')

    def test_whitelist_exempts_sooo_referral(self):
        with self.bot.db:
            self.bot.db.execute("INSERT INTO ad_whitelist VALUES (2, 'A', 1, 0)")
        self.assertEqual(self.request(bio='t.me/sooo?start=a_123')['state'], 'challenge')

    def test_ad_profile_declines_before_sending_a_card(self):
        self.bot.ai.typesafe_key = 'test'
        with patch('httpjson.post', return_value={'answers': {'is_ad_profile': {'noul': 0.98}}}) as post:
            row = self.request(bio='线上赌场招代理，私聊开户',
                               **{'from': {'id': 2, 'first_name': '返利', 'last_name': '招商'}})
        payload = post.call_args.args[1]
        self.assertEqual(json.loads(payload['state']), {'昵称': '返利 招商', '个人简介': '线上赌场招代理，私聊开户'})
        self.assertIsNone(row)
        self.assertEqual(self.api.find('declineChatJoinRequest'), [{'chat_id': GROUP, 'user_id': 2}])
        self.assertNotIn('sendMessage', self.methods())
        audit = self.bot.db.execute('SELECT target, action, detail FROM audit').fetchone()
        self.assertEqual(tuple(audit), (2, 'reject_ad_profile', '0.980'))

    def test_direct_join_checks_accessible_bio_and_removes_an_ad_account(self):
        self.bot.ai.typesafe_key = 'test'
        self.api.chat = {'type': 'private', 'bio': '付费进群领投资信号'}
        with patch.object(self.bot.ai, 'profile_ad_score', return_value=0.97) as score:
            self.join(2)
        score.assert_called_once_with('A', self.api.chat['bio'])
        self.assertEqual(self.api.find('getChat'), [{'chat_id': 2}])
        self.assertEqual(len(self.api.find('banChatMember')), 1)
        self.assertEqual(len(self.api.find('unbanChatMember')), 1)
        self.assertIsNone(self.row())
        self.assertNotIn('sendMessage', self.methods())

    def test_unconfirmed_profiles_continue_to_verification(self):
        self.bot.ai.typesafe_key = 'test'
        self.api.failure = 'getChat'
        for uid, probability in ((2, 0.94), (3, None)):
            with self.subTest(probability=probability), \
                    patch.object(self.bot.ai, 'profile_ad_score', return_value=probability) as score:
                self.join(uid)
                score.assert_called_once_with('A', '')
                self.assertEqual(self.row(uid)['state'], 'challenge')
        self.assertNotIn('banChatMember', self.methods())

    def test_rejected_profile_cancels_a_previous_pending_approval(self):
        self.request()
        with self.bot.db:
            self.bot.db.execute("UPDATE verification SET state='passed' WHERE uid=2")
        self.bot.ai.typesafe_key = 'test'
        with patch.object(self.bot.ai, 'profile_ad_score', return_value=0.97):
            self.request(bio='招揽代理')
        self.bot.verification.tick()
        self.assertIsNone(self.row())
        self.assertIn('declineChatJoinRequest', self.methods())
        self.assertNotIn('approveChatJoinRequest', self.methods())

    def test_join_request_sends_channel_link_and_private_mini_app(self):
        row = self.request()
        self.assertEqual((row['kind'], row['state']), ('request', 'challenge'))
        self.assertEqual(row['chat'], 2)
        card = self.last_card()
        self.assertEqual(card['chat_id'], 2)
        self.assertIn('关注频道', card['text'])
        self.assertIn('4 分钟', card['text'])
        buttons = self.buttons()
        self.assertEqual(buttons[0], {'text': '① 关注频道', 'url': 'https://t.me/setup0de'})
        self.assertRegex(row['nonce'], '^[a-f0-9]{32}$')
        self.assertEqual(buttons[1:], [{'text': '打开人机验证', 'web_app': {
            'url': CFG['TURNSTILE_URL'] + '?challenge=' + row['nonce']}}])

    def test_channel_subscription_is_checked_before_approval(self):
        row = self.request()
        self.api.channel_status = 'left'
        status, message = self.complete(row)
        self.assertEqual(status, 403)
        self.assertNotIn('approveChatJoinRequest', self.methods())
        self.assertEqual(self.row()['state'], 'challenge')
        self.assertIn('尚未检测到关注频道', message)
        self.api.channel_status = 'member'
        status, message = self.complete(row)
        self.assertEqual(status, 200)
        self.assertEqual(self.methods().count('approveChatJoinRequest'), 1)
        self.assertEqual(self.row()['state'], 'passed')
        self.assertIn('验证成功', message)

    def test_restricted_channel_member_counts_as_subscribed(self):
        row = self.request()
        original = self.api.call

        def restricted_member(method, **data):
            if method == 'getChatMember' and data['chat_id'] == -2:
                return {'status': 'restricted', 'is_member': True}
            return original(method, **data)

        with patch.object(self.api, 'call', side_effect=restricted_member):
            self.complete(row)
        self.assertEqual(self.methods().count('approveChatJoinRequest'), 1)

    def test_group_links_only_open_the_senders_private_challenge(self):
        self.join(2)
        row = self.row()
        payload = 'verify_' + row['nonce']
        self.assertEqual(self.buttons()[-1]['url'], f'https://t.me/{BOT_USERNAME}?start={payload}')
        self.join(3)
        def start(uid):
            self.bot.handle({'update_id': 91, 'message': {
                'chat': {'id': uid, 'type': 'private'}, 'from': {'id': uid},
                'text': '/start ' + payload}})

        start(3)
        self.assertNotIn('reply_markup', self.last_card())
        self.assertIn('其他成员', self.last_card()['text'])
        status, _ = self.bot.verification.complete_turnstile(3, row['nonce'])
        self.assertEqual(status, 410)
        start(2)
        self.assertEqual(self.last_card()['chat_id'], 2)
        self.assertEqual(self.buttons()[-1]['web_app']['url'], CFG['TURNSTILE_URL'] + '?challenge=' + row['nonce'])
        self.assertEqual(self.row()['state'], 'challenge')

    def test_stale_or_expired_challenge_cannot_approve(self):
        self.request()
        self.assertEqual(self.bot.verification.complete_turnstile(2, 'deadbeef')[0], 410)
        with self.bot.db:
            self.bot.db.execute('UPDATE verification SET expires=0 WHERE uid=2')
        self.assertEqual(self.complete(self.row())[0], 410)
        self.assertNotIn('approveChatJoinRequest', self.methods())

    def test_replayed_completion_only_approves_and_audits_once(self):
        row = self.request()
        self.assertEqual(self.complete(row)[0], 200)
        self.assertEqual(self.complete(row)[0], 200)
        self.assertEqual(len(self.api.find('approveChatJoinRequest')), 1)
        self.assertEqual(self.bot.db.execute("SELECT COUNT(*) FROM audit WHERE action='verified'").fetchone()[0], 1)

    def test_timeout_declines_and_clears_state(self):
        row = self.request()
        with patch('bot.time.time', return_value=row['expires'] + 1):
            self.bot.verification.tick()
        self.assertEqual(self.methods().count('declineChatJoinRequest'), 1)
        self.assertIsNone(self.row())
        self.assertTrue(self.bot.db.execute(
            "SELECT 1 FROM audit WHERE action='verification_timeout'").fetchone())

    def test_approval_failure_lets_the_member_apply_again(self):
        row = self.request()
        original = self.api.call

        def expired_approval(method, **data):
            if method == 'approveChatJoinRequest':
                raise APIError(method, {'error_code': 400,
                                        'description': 'Bad Request: HIDE_REQUESTER_MISSING'})
            return original(method, **data)

        with patch.object(self.api, 'call', side_effect=expired_approval):
            status, message = self.complete(row)
        self.assertEqual(status, 410)
        self.assertIsNone(self.row())
        self.assertIn('重新申请', message)
        self.assertTrue(self.bot.db.execute(
            "SELECT 1 FROM audit WHERE action='verification_approve_expired'").fetchone())

    def test_transient_approval_failure_is_retried_in_the_background(self):
        row = self.request()
        original = self.api.call

        def flaky(method, **data):
            if method == 'approveChatJoinRequest':
                raise APIError(method, {'error_code': 500, 'description': 'boom'})
            return original(method, **data)

        with patch.object(self.api, 'call', side_effect=flaky):
            status, message = self.complete(row)
        self.assertEqual(status, 200)
        stored = self.row()
        self.assertEqual((stored['state'], stored['approved'], stored['approve_attempts']),
                         ('passed', 0, 1))
        self.assertIn('正在为你提交入群申请', message)
        # 申请仍在 Telegram 侧挂起，后台继续重试而不是直接放弃。
        with patch('bot.time.time', return_value=stored['retry_at']):
            self.bot.verification.tick()
        self.assertEqual(self.row()['approved'], 1)
        self.assertEqual(self.row()['kind'], 'request')

    def test_giving_up_on_approval_is_audited_and_keeps_the_record(self):
        row = self.request()
        original = self.api.call

        def flaky(method, **data):
            if method == 'approveChatJoinRequest':
                raise APIError(method, {'error_code': 500, 'description': 'boom'})
            return original(method, **data)

        with patch.object(self.api, 'call', side_effect=flaky):
            self.complete(row)
            for _ in range(6):
                with patch('bot.time.time', return_value=self.row()['retry_at']):
                    self.bot.verification.tick()
        self.assertIsNotNone(self.row())
        self.assertEqual(self.row()['approve_attempts'], 5)
        self.assertTrue(self.bot.db.execute(
            "SELECT 1 FROM audit WHERE action='verification_approve_gaveup'").fetchone())

    def test_mute_failure_rejects_the_member_instead_of_leaving_them_open(self):
        original = self.api.call

        def cannot_restrict(method, **data):
            if method == 'restrictChatMember':
                raise APIError(method, {'error_code': 403, 'description': 'not enough rights'})
            return original(method, **data)

        with patch.object(self.api, 'call', side_effect=cannot_restrict):
            self.join(2)
        kicks = [data for method, data in self.api.calls if method == 'banChatMember']
        self.assertEqual([data['user_id'] for data in kicks], [2])
        self.assertEqual([data['user_id'] for method, data in self.api.calls
                          if method == 'unbanChatMember'], [2])
        self.assertIsNone(self.row())
        self.assertTrue(self.bot.db.execute(
            "SELECT 1 FROM audit WHERE action='verification_restrict_failed'").fetchone())

    # --- 直接入群路径 -----------------------------------------------------

    def test_direct_join_is_muted_until_verified(self):
        self.join(2)
        row = self.row()
        self.assertEqual((row['kind'], row['chat']), ('member', -1))
        self.assertEqual(self.last_card()['chat_id'], -1)
        restrictions = [data for method, data in self.api.calls if method == 'restrictChatMember']
        self.assertEqual(len(restrictions), 1)
        self.assertFalse(restrictions[0]['permissions']['can_send_messages'])
        self.complete(row)
        restore = [data for method, data in self.api.calls if method == 'restrictChatMember'][-1]
        self.assertTrue(restore['permissions']['can_send_messages'])
        self.assertEqual(self.row()['state'], 'passed')
        self.assertEqual(self.methods().count('unbanChatMember'), 0)

    def test_direct_join_timeout_removes_the_member(self):
        self.join(2)
        row = self.row()
        with patch('bot.time.time', return_value=row['expires'] + 1):
            self.bot.verification.tick()
        bans = [data for method, data in self.api.calls if method == 'banChatMember']
        self.assertEqual([data['user_id'] for data in bans], [2])
        kicks = [data for method, data in self.api.calls if method == 'unbanChatMember']
        self.assertEqual(len(kicks), 1)
        self.assertTrue(kicks[0]['only_if_banned'])
        self.assertIsNone(self.row())

    def test_duplicate_join_events_do_not_send_a_second_card(self):
        self.join(2)
        first = self.row()
        self.join(2)
        self.assertEqual(self.row()['nonce'], first['nonce'])
        self.assertEqual(self.methods().count('restrictChatMember'), 1)
        self.assertEqual(self.methods().count('sendMessage'), 1)

    def test_pending_member_messages_do_not_reach_business_logic(self):
        self.join(2)
        before = len(self.api.calls)
        self.bot.handle({'update_id': 60, 'message': {
            'chat': {'id': -1, 'type': 'supergroup'}, 'message_id': 60,
            'from': {'id': 2, 'first_name': 'A'}, 'text': '/checkin'}})
        self.assertEqual(len(self.api.calls), before)

    # --- 放行与重复入群 ---------------------------------------------------

    def test_administrators_are_admitted_without_a_challenge(self):
        self.api.members[2] = {'user': {'id': 2}, 'status': 'administrator'}
        self.join(2)
        self.assertIsNone(self.row())
        self.assertFalse([m for m in self.methods() if m in ('sendMessage', 'restrictChatMember')])

    def test_bots_are_only_admitted_when_an_administrator_invited_them(self):
        self.join(30, inviter=500, is_bot=True)
        self.assertEqual([data['user_id'] for method, data in self.api.calls
                          if method == 'banChatMember'], [30])
        self.assertIsNone(self.row(30))
        self.api.calls.clear()
        self.api.members[1] = {'user': {'id': 1}, 'status': 'creator'}
        self.join(31, inviter=1, is_bot=True)
        self.assertFalse([m for m in self.methods() if m in ('banChatMember', 'restrictChatMember')])
        self.assertIsNone(self.row(31))
        self.assertTrue(self.bot.db.execute(
            "SELECT 1 FROM audit WHERE action='allow_invited_bot'").fetchone())

    def test_verified_members_are_not_challenged_again_within_a_day(self):
        self.join(2)
        self.complete(self.row())
        self.assertEqual(self.row()['state'], 'passed')
        sent_before = len(self.api.texts())
        self.leave(2)
        self.assertEqual(self.row()['state'], 'passed')
        self.join(2)
        self.assertEqual(len(self.api.texts()), sent_before)
        self.assertEqual(self.row()['state'], 'passed')
        expires = self.row()['expires']
        with patch('bot.time.time', return_value=expires + 1):
            self.bot.verification.tick()
        self.assertIsNone(self.row())
        self.join(2)
        self.assertEqual(self.row()['state'], 'challenge')

    # --- 投递与失败恢复 ---------------------------------------------------

    def test_transient_delivery_failure_is_retried(self):
        self.api.failure = 'sendMessage'
        row = self.request()
        self.assertEqual((row['sent'], row['send_attempts']), (0, 1))
        self.api.failure = None
        with patch('bot.time.time', return_value=row['retry_at']):
            self.bot.verification.tick()
        self.assertEqual(self.row()['sent'], 1)

    def test_permanent_delivery_failure_ends_the_request(self):
        self.request()
        original = self.api.call
        error = APIError('sendMessage', {'error_code': 403,
                                         'description': "Forbidden: bot can't initiate conversation"})

        def blocked(method, **data):
            if method == 'sendMessage':
                raise error
            return original(method, **data)

        with self.bot.db:
            self.bot.db.execute('UPDATE verification SET sent=0,card=0 WHERE uid=2')
        with patch.object(self.api, 'call', side_effect=blocked):
            self.bot.verification.tick()
        self.assertIsNone(self.row())
        self.assertEqual([data['user_id'] for method, data in self.api.calls
                          if method == 'declineChatJoinRequest'], [2])

    def test_conclusion_permission_failure_keeps_state_for_retry(self):
        row = self.request()
        original = self.api.call

        def forbidden(method, **data):
            if method == 'declineChatJoinRequest':
                raise APIError(method, {'error_code': 403, 'description': 'not enough rights'})
            return original(method, **data)

        with patch.object(self.api, 'call', side_effect=forbidden):
            with patch('bot.time.time', return_value=row['expires'] + 1):
                self.bot.verification.tick()
        self.assertIsNotNone(self.row())
        with patch('bot.time.time', return_value=self.row()['retry_at']):
            self.bot.verification.tick()
        self.assertIsNone(self.row())

    def test_settled_failures_do_not_retry(self):
        row = self.request()
        original = self.api.call

        def deactivated(method, **data):
            if method == 'declineChatJoinRequest':
                raise APIError(method, {'error_code': 403,
                                        'description': 'Forbidden: user is deactivated'})
            return original(method, **data)

        with patch.object(self.api, 'call', side_effect=deactivated):
            with patch('bot.time.time', return_value=row['expires'] + 1):
                self.bot.verification.tick()
        self.assertIsNone(self.row())

    def test_restore_failure_is_retried_in_maintenance(self):
        self.join(2)
        row = self.row()
        original = self.api.call

        def fail_restore(method, **data):
            if method == 'restrictChatMember':
                raise APIError(method, {'error_code': 500, 'description': 'boom'})
            return original(method, **data)

        with patch.object(self.api, 'call', side_effect=fail_restore):
            self.complete(row)
        self.assertEqual((self.row()['restored'], self.row()['restore_attempts']), (0, 1))
        with patch('bot.time.time', return_value=self.row()['retry_at']):
            self.bot.verification.tick()
        self.assertEqual(self.row()['restored'], 1)

    def test_restore_failure_is_reported_honestly(self):
        self.join(2)
        row = self.row()
        original = self.api.call

        def fail_restore(method, **data):
            if method == 'restrictChatMember':
                raise APIError(method, {'error_code': 500, 'description': 'boom'})
            return original(method, **data)

        with patch.object(self.api, 'call', side_effect=fail_restore):
            status, alert = self.complete(row)
        self.assertEqual(status, 200)
        self.assertEqual(self.row()['state'], 'passed')
        self.assertIn('恢复发言失败', alert)
        self.assertNotIn('验证成功，欢迎入群', alert)
        edited = [data['text'] for method, data in self.api.calls if method == 'editMessageText'][-1]
        self.assertIn('正在自动重试', edited)

    def test_failed_conclusion_keeps_the_challenge_due(self):
        row = self.request()
        original = self.api.call

        def forbidden(method, **data):
            if method == 'declineChatJoinRequest':
                raise APIError(method, {'error_code': 403, 'description': 'not enough rights'})
            return original(method, **data)

        with patch.object(self.api, 'call', side_effect=forbidden):
            with patch('bot.time.time', return_value=row['expires'] + 1):
                self.bot.verification.tick()
        # 收尾失败后旧挑战也不能再通过。
        self.assertEqual(self.row()['expires'], 0)
        self.assertEqual(self.complete(self.row())[0], 410)

    def test_giving_up_on_permission_restore_is_audited(self):
        self.join(2)
        row = self.row()
        original = self.api.call

        def always_fails(method, **data):
            if method == 'restrictChatMember':
                raise APIError(method, {'error_code': 500, 'description': 'boom'})
            return original(method, **data)

        with patch.object(self.api, 'call', side_effect=always_fails):
            self.complete(row)
            for _ in range(6):
                with patch('bot.time.time', return_value=self.row()['retry_at']):
                    self.bot.verification.tick()
        self.assertEqual(self.row()['restored'], 0)
        self.assertEqual(self.row()['restore_attempts'], 5)
        self.assertTrue(self.bot.db.execute(
            "SELECT 1 FROM audit WHERE action='verification_restore_gaveup'").fetchone())

    # --- 卡片保留 ---------------------------------------------------------

    def test_answered_group_card_is_edited_and_kept(self):
        self.join(2)
        with patch('bot.time.time', return_value=2000):
            self.complete(self.row())
        self.assertNotIn('deleteMessage', self.methods())
        edited = [data['text'] for method, data in self.api.calls if method == 'editMessageText'][-1]
        self.assertIn('已通过频道关注与人机验证', edited)

    def test_expired_card_stays_in_chat_after_timeout(self):
        self.join(2)
        expires = self.row()['expires']
        restarted = Bot(dict(CFG), self.api, self.bot.db)
        with patch('bot.time.time', return_value=expires + 1):
            restarted.verification.tick()
        self.assertIn('banChatMember', self.methods())
        self.assertNotIn('deleteMessage', self.methods())
        edited = self.api.find('editMessageText')[-1]
        self.assertIn('验证超时', edited['text'])
        self.assertEqual(edited['reply_markup'], {'inline_keyboard': []})
        self.assertIsNone(self.row())

    def test_duration_text_never_rounds_down(self):
        self.bot.verify_seconds = 90
        self.assertEqual(self.bot.verification.limit_text(), '1 分 30 秒')
        self.bot.verify_seconds = 240
        self.assertEqual(self.bot.verification.limit_text(), '4 分钟')
        self.bot.verify_seconds = 45
        self.assertEqual(self.bot.verification.limit_text(), '45 秒')

    def test_restart_keeps_active_challenge_and_completed_approval(self):
        pending = self.request()
        passed = self.request(3)
        self.complete(passed)
        restarted = Bot(dict(CFG), self.api, self.bot.db)
        restarted.verification.tick()
        self.assertEqual(len(self.api.find('sendMessage')), 2)
        self.assertEqual(self.row()['card'], pending['card'])
        self.assertEqual(self.row(3)['approved'], 1)
        self.assertEqual([call['user_id'] for call in self.api.find('approveChatJoinRequest')], [3])
        self.assertEqual(restarted.verification.complete_turnstile(2, pending['nonce'])[0], 200)


class SchemaTests(unittest.TestCase):
    def test_startup_rejects_incompatible_table(self):
        db = sqlite3.connect(':memory:')
        self.addCleanup(db.close)
        Bot(dict(CFG), FakeAPI(), db)
        db.execute('ALTER TABLE verification ADD COLUMN obsolete TEXT NOT NULL')
        with self.assertRaisesRegex(RuntimeError, 'incompatible schema'):
            Bot(dict(CFG), FakeAPI(), db)


class CardLifecycleTests(unittest.TestCase):
    """卡片 id 落库、失效/取代时改写文案（本轮新增行为）。"""

    def setUp(self):
        self.api = FakeAPI()
        self.bot = Bot(dict(CFG), self.api, sqlite3.connect(':memory:'))
        self.bot.bot_id, self.bot.username = BOT_ID, BOT_USERNAME
        self.addCleanup(self.bot.db.close)

    def join(self, uid=2):
        user = {'id': uid, 'first_name': 'A'}
        self.bot.handle({'update_id': 5, 'chat_member': {
            'chat': {'id': GROUP}, 'from': {'id': 500, 'first_name': 'Inv'},
            'old_chat_member': {'user': user, 'status': 'left'},
            'new_chat_member': {'user': user, 'status': 'member'}}})

    def row(self, uid=2):
        return self.bot.db.execute('SELECT * FROM verification WHERE uid=?', (uid,)).fetchone()

    def test_card_message_id_is_stored_and_used_for_edits(self):
        self.join()
        row = self.row()
        self.assertEqual(row['card'], self.api.sent)
        self.bot.verification._edit_card(2, '改过的文案')
        edited = self.api.find('editMessageText')[-1]
        self.assertEqual(edited['message_id'], row['card'])
        self.assertEqual(edited['chat_id'], GROUP)
        self.assertEqual(edited['reply_markup'], {'inline_keyboard': []})

    def test_leaving_the_group_cancels_the_pending_card(self):
        self.join()
        self.bot.handle({'update_id': 70, 'chat_member': {
            'chat': {'id': GROUP}, 'from': {'id': 2},
            'old_chat_member': {'user': {'id': 2}, 'status': 'restricted', 'is_member': True},
            'new_chat_member': {'user': {'id': 2}, 'status': 'left'}}})
        self.assertIsNone(self.row())
        self.assertIn('本次验证作废', self.api.find('editMessageText')[-1]['text'])

    def test_renewed_challenge_retires_the_old_card_first(self):
        self.join()
        first = self.row()['card']
        with self.bot.db:
            self.bot.db.execute('UPDATE verification SET expires=1 WHERE uid=2')
        self.join()
        edits = self.api.find('editMessageText')
        self.assertEqual(edits[0]['message_id'], first)
        self.assertIn('重新发起验证', edits[0]['text'])
        self.assertEqual(len(self.api.find('sendMessage')), 2)
        self.assertNotEqual(self.row()['card'], first)

    def test_failed_card_delivery_has_no_card_to_edit(self):
        self.api.failure = 'sendMessage'
        self.join()
        row = self.row()
        # 卡片没发出去：留着待重试，没有任何可编辑的卡片。
        self.assertEqual((row['sent'], row['card'], row['send_attempts']), (0, 0, 1))
        self.assertEqual(self.api.find('editMessageText'), [])


class AdmitIdempotenceTests(unittest.TestCase):
    """重复事件与成员已不在群时的收尾（本轮新增行为）。"""

    def setUp(self):
        self.api = FakeAPI()
        self.bot = Bot(dict(CFG), self.api, sqlite3.connect(':memory:'))
        self.bot.bot_id, self.bot.username = BOT_ID, BOT_USERNAME
        self.addCleanup(self.bot.db.close)

    def row(self, uid=2):
        return self.bot.db.execute('SELECT * FROM verification WHERE uid=?', (uid,)).fetchone()

    def test_already_approved_application_is_not_approved_twice(self):
        self.bot.handle({'update_id': 1, 'chat_join_request': {
            'chat': {'id': GROUP, 'type': 'supergroup'},
            'from': {'id': 2, 'first_name': 'A'}, 'user_chat_id': 2}})
        row = self.row()
        self.bot.verification.complete_turnstile(2, row['nonce'])
        self.assertEqual(len(self.api.find('approveChatJoinRequest')), 1)
        # 成员随后真的进群，会再触发一次 admit：不再重复批准。
        self.bot.verification.admit({'id': 2, 'first_name': 'A'}, 'request', 2)
        self.assertEqual(len(self.api.find('approveChatJoinRequest')), 1)

    def test_restore_of_a_member_who_left_is_treated_as_done(self):
        self.bot.verification.admit({'id': 2, 'first_name': 'A'}, 'member', GROUP)
        row = self.row()
        with self.bot.db:
            self.bot.db.execute("UPDATE verification SET state='passed' WHERE uid=2")
        error = APIError('restrictChatMember',
                         {'error_code': 400, 'description': 'Bad Request: user_not_participant'})
        with patch.object(self.bot.api, 'call', side_effect=error):
            restored = self.bot.verification._restore(2)
        self.assertTrue(restored)
        self.assertEqual(self.row()['restored'], 1)
        self.assertIsNone(self.bot.db.execute(
            "SELECT 1 FROM audit WHERE action='verification_restore_gaveup'").fetchone())

    def test_request_records_are_never_touched_by_the_restore_task(self):
        self.bot.handle({'update_id': 1, 'chat_join_request': {
            'chat': {'id': GROUP, 'type': 'supergroup'},
            'from': {'id': 2, 'first_name': 'A'}, 'user_chat_id': 2}})
        row = self.row()
        self.bot.verification.complete_turnstile(2, row['nonce'])
        before = len(self.api.find('restrictChatMember'))
        self.bot.verification.tick()
        self.bot.verification.tick()
        self.assertEqual(len(self.api.find('restrictChatMember')), before)


if __name__ == '__main__':
    unittest.main()
