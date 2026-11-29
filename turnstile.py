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
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<title>入群验证</title>
<style>
* { box-sizing: border-box; }
[hidden] { display: none !important; }
:root {
  color-scheme: light;
  --ground: #eff4f6; --paper: #fff; --ink: #17282e; --sub: #50636b;
  --line: #cedadd; --wash: #f1f6f7; --blue: #08677d; --white: #fff; --error: #a1332c;
}
:root[data-theme="dark"] {
  color-scheme: dark;
  --ground: #161c1e; --paper: #20282b; --ink: #edf3f4; --sub: #b0c1c5;
  --line: #465457; --wash: #293438; --blue: #94dae7; --white: #132d33; --error: #ffaba0;
}
body { margin: 0; min-height: 100vh; background: var(--tg-theme-secondary-bg-color,var(--ground));
  color: var(--tg-theme-text-color,var(--ink)); font: 16px/1.55 "Inter",system-ui,sans-serif; }
main { width: min(100%,31rem); margin: auto; padding: clamp(18px,8vh,76px) 16px
  max(24px,env(safe-area-inset-bottom)); }
article { background: var(--tg-theme-bg-color,var(--paper)); border: 1px solid var(--line);
  border-radius: 18px; overflow: hidden; }
header, .content { padding: clamp(18px,5vw,32px); }
header { display: flex; align-items: center; justify-content: space-between; gap: 14px;
  border-bottom: 1px solid var(--line); }
h1 { margin: 0; font-size: clamp(25px,5vw,31px); letter-spacing: -.05em; line-height: 1.2; }
header p { margin: 8px 0 0; color: var(--sub); font-size: 14px; }
.plane { position: relative; flex: 0 0 clamp(54px,13vw,76px); aspect-ratio: 1.22;
  background: #64b5c3; clip-path: polygon(0 48%, 100% 0, 77% 100%, 47% 76%, 32% 93%, 29% 66%); }
.plane::before,.plane::after { content: ""; position: absolute; inset: 0; }
.plane::before { background: #0c667d; clip-path: polygon(100% 0,29% 66%,32% 93%,47% 76%); }
.plane::after { background: #2592a6; clip-path: polygon(100% 0,38% 68%,77% 100%); }
fieldset { min-width: 0; padding: 0; margin: 0 0 24px; border: 0; }
legend,.section-title { margin: 0 0 10px; padding: 0; font-size: 15px; font-weight: 650; }
.equation { display: flex; align-items: center; justify-content: center; gap: .45em;
  min-height: 94px; padding: 14px 10px; background: var(--wash); border-radius: 10px;
  color: var(--ink); font: 600 clamp(24px,6vw,34px)/1.2 ui-monospace,monospace; }
#answer { font: inherit; color: inherit; text-align: center; width: 3.1em; min-width: 0;
  padding: .19em .12em; border: 0; border-bottom: 2px solid var(--blue); border-radius: 0;
  background: transparent; }
#answer::placeholder { color: var(--sub); opacity: .8; }
#answer[aria-invalid="true"] { border-color: var(--error); }
button { min-height: 46px; font: inherit; font-weight: 600; cursor: pointer; border-radius: 8px; }
.primary { width: 100%; padding: 9px 14px; border: 0; background: var(--blue); color: var(--white); }
.primary:disabled { color: var(--sub); background: var(--wash); cursor: default; }
.secondary { padding: 8px 18px; border: 1px solid var(--line); color: inherit; background: transparent; }
:focus-visible { outline: 3px solid var(--blue); outline-offset: 3px; }
#widget { min-height: 65px; margin-bottom: 18px; }
#message { margin: 0 0 14px; font-size: 15px; color: var(--sub); }
#message:empty { display: none; }
#message[data-error="true"] { color: var(--error); }
#again { margin-bottom: 14px; }
.sr { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); }
@media(max-width:360px) { main { padding-inline: 10px; } header,.content { padding-inline: 14px; } }
</style>
<script src="https://telegram.org/js/telegram-web-app.js?65" defer></script>
</head><body><main><article>
<header><div><h1 id="title">入群验证</h1><p id="intro">完成计算题与人机验证后提交。</p></div>
<span class="plane" aria-hidden="true"></span></header>
<div class="content">
<form id="form" hidden>
<fieldset><legend>计算题</legend><div class="equation">
<span id="question"></span><span aria-hidden="true">=</span>
<label class="sr" for="answer">计算结果</label>
<input id="answer" name="answer" type="text" inputmode="numeric" pattern="[0-9]+" maxlength="3"
  autocomplete="off" enterkeyhint="done" required aria-describedby="question" placeholder="？">
</div></fieldset>
<p class="section-title">人机验证</p>
<div id="widget" data-sitekey="__SITE_KEY__"></div>
</form>
<p id="message" role="status" aria-atomic="true"></p>
<button id="again" class="secondary" type="button" hidden>重试</button>
<button id="submit" class="primary" form="form" type="submit" hidden disabled>提交验证</button>
<button id="close" class="primary" type="button" hidden>返回聊天</button>
<noscript>请启用 JavaScript，然后从机器人私聊重新打开验证页。</noscript>
</div></article></main>
<script>
document.addEventListener('DOMContentLoaded', () => {
  const app = window.Telegram?.WebApp;
  const challenge = new URLSearchParams(location.search).get('challenge');
  const el = id => document.getElementById(id);
  const form = el('form'), answer = el('answer'), submit = el('submit'), widget = el('widget');
  const message = el('message'), again = el('again');
  let widgetId, token = '', busy = false;
  function theme() {
    document.documentElement.dataset.theme = app?.colorScheme ||
      (matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light');
  }
  theme();
  app?.onEvent?.('themeChanged', theme);
  app?.ready();
  function status(text, error = false) {
    message.textContent = text;
    message.dataset.error = String(error);
  }
  function update() { submit.disabled = busy || !token || !answer.validity.valid; }
  function finish(title, text) {
    form.hidden = submit.hidden = again.hidden = true;
    el('title').textContent = title;
    el('intro').hidden = true;
    status(text);
    el('close').hidden = !app?.initData;
  }
  again.addEventListener('click', () => location.reload());
  el('close').addEventListener('click', () => app.close());
  answer.addEventListener('input', () => {
    update();
    answer.removeAttribute('aria-invalid');
    answer.setAttribute('aria-describedby', 'question');
  });
  function post(fields) {
    return fetch(location.pathname, {method: 'POST', headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({challenge, initData: app.initData, ...fields})});
  }
  function loadWidget() {
    const script = document.createElement('script');
    script.src = 'https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit';
    function unavailable() {
      token = ''; update(); status('人机验证暂时不可用，请重试。', true); again.hidden = false;
    }
    script.onerror = unavailable;
    script.onload = () => {
      widgetId = window.turnstile.render(widget, {
        sitekey: widget.dataset.sitekey, action: 'group_join', cData: challenge,
        size: widget.clientWidth < 300 ? 'compact' : 'flexible',
        callback(value) { token = value; again.hidden = true; update(); },
        'expired-callback'() { token = ''; update(); },
        'error-callback': unavailable
      });
    };
    document.head.append(script);
  }
  form.addEventListener('submit', async event => {
    event.preventDefault();
    if (busy || !token || !answer.reportValidity()) return;
    busy = true; update(); answer.readOnly = true;
    status('正在核对验证结果…');
    try {
      const response = await post({answer: answer.value.trim(), token});
      const data = await response.json();
      if (response.ok) { finish('验证已完成', data.message); return; }
      if (response.status === 410 || response.status === 401) { finish('验证已失效', data.message); return; }
      status(data.message, true);
      if (response.status === 422) {
        answer.readOnly = false;
        answer.setAttribute('aria-invalid', 'true');
        answer.setAttribute('aria-describedby', 'question message');
        answer.focus(); answer.select();
      }
    } catch {
      status('连接失败，请重新提交。', true);
    } finally {
      busy = false; token = ''; answer.readOnly = false; update();
      if (!form.hidden) window.turnstile.reset(widgetId);
    }
  });
  async function start() {
    if (!app?.initData || !challenge) {
      finish('入群验证', '请回到 Telegram，从机器人私聊中的验证按钮打开此页。'); return;
    }
    status('正在获取计算题…');
    try {
      const response = await post({operation: 'question'});
      const data = await response.json();
      if (!response.ok) {
        if (response.status === 401 || response.status === 410) finish('验证已失效', data.message);
        else { status(data.message, true); again.hidden = false; }
        return;
      }
      el('question').textContent = data.question;
      form.hidden = submit.hidden = false;
      status('');
      loadWidget();
    } catch {
      status('计算题加载失败，请重试。', true); again.hidden = false;
    }
  }
  start();
});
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


def _math_question(bot_token, uid, challenge):
    """同一成员的入群卡在刷新或重启后仍显示同一题。"""
    seed = hmac.digest(bot_token.encode(), f'join-math-v1:{uid}:{challenge}'.encode(), 'sha256')
    left, right = 2 + seed[0] % 12, 1 + seed[1] % 9
    if seed[2] % 2:
        return f'{left} + {right}', left + right
    return f'{max(left, right)} − {min(left, right)}', abs(left - right)


def _verify(payload, hostname, bot_token, secret_key, complete):
    if not isinstance(payload, dict):
        return 400, '验证请求格式有误，请重新打开验证页。'
    challenge, token, init_data = (payload.get(k) for k in ('challenge', 'token', 'initData'))
    if not isinstance(challenge, str) or not NONCE.fullmatch(challenge):
        return 400, '验证链接有误，请从机器人私聊重新打开。'
    try:
        if not isinstance(init_data, str):
            raise ValueError
        uid = _telegram_user(init_data, bot_token)
    except (ValueError, KeyError, TypeError, RecursionError):
        return 401, 'Telegram 身份验证已失效，请从机器人私聊重新打开。'
    question, expected = _math_question(bot_token, uid, challenge)
    if payload.get('operation') == 'question':
        return 200, {'question': question}
    answer = payload.get('answer')
    if not isinstance(answer, str) or not re.fullmatch(r'[0-9]{1,3}', answer.strip()):
        return 422, '请输入计算结果。如果没有看到题目，请重新打开验证页。'
    if not isinstance(token, str) or not 1 <= len(token) <= 2048:
        return 400, '请重新完成 Cloudflare 验证。'
    try:
        result = httpjson.post(SITEVERIFY, {'secret': secret_key, 'response': token}, timeout=8)
    except (httpjson.HTTPStatus, OSError, ValueError):
        return 503, '暂时无法连接 Cloudflare，请稍后重试。'
    if (result.get('success') is not True or result.get('hostname') != hostname
            or result.get('action') != ACTION or result.get('cdata') != challenge):
        return 403, 'Cloudflare 验证未通过，请重新验证。'
    if int(answer) != expected:
        return 422, '答案不正确，请再算一次。'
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
                status, result = _verify(payload, target.hostname, bot_token, secret_key, complete)
            except Exception:
                LOG.exception('Turnstile admission failed')
                status, result = 503, '入群验证暂时无法完成，请稍后重试。'
            if isinstance(result, str):
                result = {'message': result}
            self.reply(status, json.dumps(result, ensure_ascii=False).encode(), 'application/json')

    server = _Server((bind, port), Handler)
    threading.Thread(target=server.serve_forever, name='turnstile-http', daemon=True).start()
    return server
