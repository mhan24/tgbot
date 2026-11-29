import hmac
import json
import time
import unittest
from unittest.mock import Mock, patch
from urllib.parse import urlencode
from urllib.request import Request, urlopen

import turnstile


def signed(uid=12, age=0):
    fields = {'user': json.dumps({'id': uid}), 'auth_date': str(int(time.time()) - age),
              'query_id': 'AAE-test', 'signature': 'telegram-signature'}
    text = '\n'.join(f'{k}={fields[k]}' for k in sorted(fields))
    key = hmac.digest(b'WebAppData', b'bot-token', 'sha256')
    fields['hash'] = hmac.digest(key, text.encode(), 'sha256').hex()
    return urlencode(fields)


class TurnstileTests(unittest.TestCase):
    def setUp(self):
        self.complete = Mock(return_value=(200, '验证成功'))
        self.challenge = 'a' * 32
        self.payload = {'initData': signed(), 'token': 'widget-response', 'challenge': self.challenge}
        self.payload['answer'] = str(turnstile._math_question('bot-token', 12, self.challenge)[1])
        self.result = {'success': True, 'hostname': 'verify.example.com', 'action': 'group_join',
                       'cdata': self.challenge}

    def verify(self):
        return turnstile._verify(self.payload, 'verify.example.com', 'bot-token', 'secret', self.complete)

    def test_signed_identity_is_required_before_siteverify(self):
        for invalid in (signed(age=305), signed(age=-60), signed() + '&user=%7B%7D',
                        signed().replace('uid=', 'u=') + '&hash=0', signed().replace('12', '13', 1)):
            with self.subTest(invalid=invalid), patch('httpjson.post') as post:
                self.payload['initData'] = invalid
                self.assertEqual(self.verify()[0], 401)
                post.assert_not_called()
        self.complete.assert_not_called()

    def test_siteverify_binds_hostname_action_and_challenge(self):
        for invalid in ({'success': False}, {'success': 1}, {'hostname': 'elsewhere.example.com'},
                        {'action': 'other'}, {'cdata': 'old'}, {}):
            result = (self.result | invalid) if invalid else {}
            with self.subTest(result=result), patch('httpjson.post', return_value=result):
                self.assertEqual(self.verify()[0], 403)
        self.complete.assert_not_called()

    def test_upstream_error_leaves_admission_pending(self):
        with patch('httpjson.post', side_effect=OSError()):
            self.assertEqual(self.verify()[0], 503)
        self.complete.assert_not_called()

    def test_fetch_question_requires_signed_user_and_never_admits(self):
        self.payload = {'initData': signed(), 'challenge': self.challenge, 'operation': 'question'}
        with patch('httpjson.post') as post:
            status, body = self.verify()
            self.assertEqual(status, 200)
            self.assertEqual(set(body), {'question'})
            self.assertEqual(self.verify(), (status, body))
            self.payload['initData'] = ''
            self.assertEqual(self.verify()[0], 401)
            post.assert_not_called()
        self.complete.assert_not_called()

    def test_valid_turnstile_requires_correct_server_side_answer(self):
        with patch('httpjson.post', return_value=self.result):
            for bad in (None, True, '3.5', '-1', '999', ' ', [4]):
                with self.subTest(answer=bad):
                    self.payload['answer'] = bad
                    self.assertEqual(self.verify()[0], 422)
            del self.payload['answer']
            self.assertEqual(self.verify()[0], 422)
        self.complete.assert_not_called()

    def test_http_page_and_successful_submission(self):
        server = turnstile.start_server('https://verify.example.com/join', 'site-key', 'secret',
                                        'bot-token', 0, self.complete)
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        url = f'http://127.0.0.1:{server.server_port}/join'
        with urlopen(url + '?challenge=' + self.challenge, timeout=3) as page:
            self.assertEqual(page.headers.get('Cache-Control'), 'no-store')
            self.assertIn('data-sitekey="site-key"', page.read().decode())
        question_request = Request(url, data=json.dumps({'operation': 'question', 'initData': signed(),
                                                        'challenge': self.challenge}).encode(),
                                   headers={'Content-Type': 'application/json'})
        with urlopen(question_request, timeout=3) as resp:
            left, operator, right = json.load(resp)['question'].split()
        self.assertIn(operator, ('+', '−'))
        answer = int(left) + int(right) if operator == '+' else int(left) - int(right)
        request = Request(url, data=json.dumps(dict(self.payload, answer=str(answer))).encode(),
                          headers={'Content-Type': 'application/json'})
        with patch('httpjson.post', return_value=self.result) as post, urlopen(request, timeout=3) as resp:
            self.assertEqual(json.load(resp), {'message': '验证成功'})
        post.assert_called_once_with(turnstile.SITEVERIFY, {'secret': 'secret', 'response': 'widget-response'},
                                     timeout=8)
        self.complete.assert_called_once_with(12, self.challenge)

    def test_production_config(self):
        for url, site, secret, port in (
                ('http://verify.example.com', 'site', 'secret', 8787),
                ('https://user@verify.example.com', 'site', 'secret', 8787),
                ('https://verify.example.com/?a=1', 'site', 'secret', 8787),
                ('https://verify.example.com', '1x00000000000000000000AA', 'secret', 8787),
                ('https://verify.example.com', 'site', '1x0000000000000000000000000000000AA', 8787),
                ('https://verify.example.com', 'site', 'secret', 0)):
            with self.subTest(url=url, port=port), self.assertRaises(ValueError):
                turnstile.validate_settings(url, site, secret, 'bot-token', port)
