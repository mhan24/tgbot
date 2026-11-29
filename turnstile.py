"""Telegram Mini App 入群验证页。TLS 由本机反向代理终止。"""
import hashlib
import hmac
import html
import json
import logging
import re
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qsl, urlsplit

import httpjson

LOG = logging.getLogger(__name__)
SITEVERIFY = 'https://challenges.cloudflare.com/turnstile/v0/siteverify'
ACTION = 'group_join'
NONCE = re.compile(r'[A-Za-z0-9_-]{1,128}')
MAX_BODY = 16384

PAGE = '''<!doctype html>
<html lang="zh-CN"><head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>入群验证</title>
<script src="https://telegram.org/js/telegram-web-app.js?65"></script>
<style>
:root { color-scheme: light dark; }
body { margin: 0; font: 1rem/1.6 system-ui, sans-serif;
  background: var(--tg-theme-bg-color, Canvas); color: var(--tg-theme-text-color, CanvasText); }
main { max-width: 26rem; margin: 3rem auto; padding: 0 1rem; }
h1 { font-size: 1.5rem; } p { margin: .75rem 0; }
button { padding: .65rem 1.25rem; font: inherit; border: 0; border-radius: .5rem;
  background: var(--tg-theme-button-color, #1765a8); color: var(--tg-theme-button-text-color, #fff); }
</style>
</head><body><main>
<h1>入群验证</h1>
<div id="widget" data-sitekey="__SITE_KEY__"></div>
<p id="message" role="status"></p>
<button id="again" type="button" hidden>重新验证</button>
<noscript>请启用 JavaScript，然后从机器人私聊重新打开验证页。</noscript>
</main><script>
const app = window.Telegram?.WebApp;
const challenge = new URLSearchParams(location.search).get('challenge');
const widget = document.getElementById('widget');
const message = document.getElementById('message');
const again = document.getElementById('again');
function show(text, retry = false) {
  message.textContent = text;
  again.hidden = !retry;
}
again.addEventListener('click', () => location.reload());
async function verify(token) {
  show('正在确认入群资格…');
  try {
    const response = await fetch(location.pathname, {
      method: 'POST', headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({challenge, token, initData: app.initData})
    });
    const result = await response.json();
    widget.hidden = true;
    show(result.message, !response.ok && response.status !== 410 && response.status !== 401);
  } catch {
    show('连接失败，请重新验证。', true);
  }
}
if (app) app.ready();
if (!app?.initData || !challenge) {
  show('请从机器人私聊中的验证按钮打开此页。');
} else {
  const script = document.createElement('script');
  script.src = 'https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit';
  script.onload = () => {
    window.turnstile.render(widget, {
      sitekey: widget.dataset.sitekey, action: 'group_join', cData: challenge,
      size: 'flexible', callback: verify,
      'error-callback': () => show('Cloudflare 验证暂时不可用，请重试。', true)
    });
  };
  script.onerror = () => show('Cloudflare 验证加载失败，请重试。', true);
  document.head.append(script);
}
</script></body></html>'''


def _telegram_user(init_data, bot_token):
    """只使用 Telegram 签名覆盖的原始字段和值。"""
    pairs = parse_qsl(init_data, keep_blank_values=True, strict_parsing=True, max_num_fields=64)
    fields = dict(pairs)
    signature = fields.pop('hash', '')
    if len(pairs) != len(fields) + 1 or not re.fullmatch('[a-f0-9]{64}', signature):
        raise ValueError
    signed = '\n'.join(f'{key}={fields[key]}' for key in sorted(fields))
    signing_key = hmac.digest(b'WebAppData', bot_token.encode(), hashlib.sha256)
    expected = hmac.new(signing_key, signed.encode(), hashlib.sha256).hexdigest()
    if not hmac.compare_digest(expected, signature):
        raise ValueError
    if not -30 <= time.time() - int(fields['auth_date']) <= 300:
        raise ValueError
    uid = json.loads(fields['user'])['id']
    if type(uid) is not int or uid <= 0:
        raise ValueError
    return uid


def _verify(payload, hostname, bot_token, secret_key, complete):
    if not isinstance(payload, dict):
        return 400, '验证请求格式有误，请重新打开验证页。'
    challenge, token, init_data = (payload.get(k) for k in ('challenge', 'token', 'initData'))
    if not isinstance(challenge, str) or not NONCE.fullmatch(challenge):
        return 400, '验证链接有误，请从机器人私聊重新打开。'
    if not isinstance(token, str) or not 1 <= len(token) <= 2048:
        return 400, '请重新完成 Cloudflare 验证。'
    try:
        if not isinstance(init_data, str):
            raise ValueError
        uid = _telegram_user(init_data, bot_token)
    except (ValueError, KeyError, TypeError, RecursionError):
        return 401, 'Telegram 身份验证已失效，请从机器人私聊重新打开。'
    try:
        result = httpjson.post(SITEVERIFY, {'secret': secret_key, 'response': token}, timeout=8)
    except (httpjson.HTTPStatus, OSError, ValueError):
        return 503, '暂时无法连接 Cloudflare，请稍后重试。'
    if (result.get('success') is not True or result.get('hostname') != hostname
            or result.get('action') != ACTION or result.get('cdata') != challenge):
        return 403, 'Cloudflare 验证未通过，请重新验证。'
    return complete(uid, challenge)


class _Server(ThreadingHTTPServer):
    """限制同时读取请求和等待上游结果的连接数。"""
    def __init__(self, address, handler):
        self.capacity = threading.BoundedSemaphore(24)
        super().__init__(address, handler)

    def process_request(self, request, client_address):
        if not self.capacity.acquire(blocking=False):
            self.shutdown_request(request)
            return
        request.settimeout(10)
        try:
            super().process_request(request, client_address)
        except BaseException:
            self.capacity.release()
            raise

    def process_request_thread(self, request, client_address):
        try:
            super().process_request_thread(request, client_address)
        finally:
            self.capacity.release()


def validate_settings(public_url, site_key, secret_key, bot_token, port, *, allow_ephemeral=False):
    target = urlsplit(public_url)
    if (target.scheme != 'https' or not target.hostname or target.username is not None
            or target.password is not None or target.query or target.fragment
            or any(c.isspace() or c == '\\' for c in public_url)
            or not all((site_key, secret_key, bot_token))):
        raise ValueError('Turnstile requires an HTTPS verification URL, site key, secret and bot token')
    if target.port == 0 or not (0 if allow_ephemeral else 1) <= port <= 65535:
        raise ValueError('Invalid Turnstile port')
    if any(re.fullmatch(r'[123]x0+(?:AA|BB|AB|FF)', key) for key in (site_key, secret_key)):
        raise ValueError('Use production Cloudflare Turnstile keys')
    return target


def start_server(public_url, site_key, secret_key, bot_token, port, complete, *, bind='127.0.0.1'):
    """在反向代理后启动 HTTP 服务。complete(uid, nonce) 返回 (HTTP 状态码, 提示)。"""
    target = validate_settings(public_url, site_key, secret_key, bot_token, port, allow_ephemeral=True)
    route = target.path or '/'
    page = PAGE.replace('__SITE_KEY__', html.escape(site_key, quote=True)).encode()

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass  # 请求 URL 带有单次验证标识。

        def reply(self, status, body, content_type):
            self.send_response(status)
            self.send_header('Content-Type', content_type + '; charset=utf-8')
            self.send_header('Content-Length', str(len(body)))
            self.send_header('Cache-Control', 'no-store')
            self.send_header('Referrer-Policy', 'strict-origin')
            self.send_header('X-Content-Type-Options', 'nosniff')
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self):
            if self.path.partition('?')[0] != route:
                self.send_error(404)
                return
            self.reply(200, page, 'text/html')

        def do_POST(self):
            if self.path != route:
                self.send_error(404)
                return
            if self.headers.get_content_type() != 'application/json':
                self.send_error(415)
                return
            try:
                size = int(self.headers.get('Content-Length', '0'))
                if not 0 < size <= MAX_BODY:
                    self.send_error(413)
                    return
                payload = json.loads(self.rfile.read(size))
            except (ValueError, RecursionError):
                self.send_error(400)
                return
            try:
                status, message = _verify(payload, target.hostname, bot_token, secret_key, complete)
            except Exception:
                LOG.exception('Turnstile admission failed')
                status, message = 503, '入群验证暂时无法完成，请稍后重试。'
            self.reply(status, json.dumps({'message': message}, ensure_ascii=False).encode(), 'application/json')

    server = _Server((bind, port), Handler)
    threading.Thread(target=server.serve_forever, name='turnstile-http', daemon=True).start()
    return server
