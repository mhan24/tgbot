"""机器人配置和业务数据共用一个 SQLite 文件。"""
import os
import sqlite3
import sys
from getpass import getpass

from turnstile import validate_settings


DATABASE = '/var/lib/tgbot/bot.sqlite3'
SETUP = ('TELEGRAM_BOT_TOKEN', 'GROUP_ID', 'CHANNEL_ID', 'TELEGRAM_CHANNEL',
         'TURNSTILE_URL', 'TURNSTILE_SITE_KEY', 'TURNSTILE_SECRET_KEY')
REQUIRED = set(SETUP) - {'TELEGRAM_CHANNEL'}
KEYS = set(SETUP) | {
    'TELEGRAM_GROUP', 'VERIFY_SECONDS', 'AI_API_BASE', 'AI_API_KEY', 'AI_MODEL',
    'AI_TIMEOUT', 'AI_PROMPT', 'AI_THINKING_STICKER', 'EXA_API_KEY',
    'TYPESAFE_API_KEY', 'TYPESAFE_MODEL', 'AD_THRESHOLD',
}
SECRETS = {'TELEGRAM_BOT_TOKEN', 'TURNSTILE_SECRET_KEY', 'AI_API_KEY',
           'EXA_API_KEY', 'TYPESAFE_API_KEY'}


def open_database():
    os.umask(0o077)
    return sqlite3.connect(DATABASE)


def read_settings(db):
    db.execute('CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY, value TEXT NOT NULL)')
    return dict(db.execute('SELECT key, value FROM settings'))


def configure(db, keys):
    keys = keys or SETUP
    unknown = set(keys) - KEYS
    if unknown:
        raise SystemExit('未知配置项：' + ', '.join(sorted(unknown)))
    saved = read_settings(db)
    changes = {}
    print('回车保留原值，输入 - 清除选填项。')
    for key in keys:
        state = '已设置' if key in saved else ('必填' if key in REQUIRED else '选填')
        prompt = f'{key}（{state}）: '
        read = getpass if key in SECRETS and sys.stdin.isatty() else input
        try:
            value = read(prompt).strip()
        except (EOFError, KeyboardInterrupt):
            raise SystemExit('已取消，本次输入未保存。') from None
        if not value:
            if key in REQUIRED and not saved.get(key):
                raise SystemExit(f'{key} 必填，本次输入未保存。')
            continue
        if key in REQUIRED and value == '-':
            raise SystemExit(f'{key} 必填，本次输入未保存。')
        if key in ('GROUP_ID', 'CHANNEL_ID'):
            try:
                int(value)
            except ValueError:
                raise SystemExit(f'{key} 需要填写数字 ID。') from None
        changes[key] = value

    current = saved | changes
    if REQUIRED <= current.keys():
        try:
            validate_settings(current['TURNSTILE_URL'], current['TURNSTILE_SITE_KEY'],
                              current['TURNSTILE_SECRET_KEY'], current['TELEGRAM_BOT_TOKEN'], 8787)
        except ValueError as exc:
            raise SystemExit(str(exc)) from None
    with db:
        for key, value in changes.items():
            if value == '-':
                db.execute('DELETE FROM settings WHERE key=?', (key,))
            else:
                db.execute('INSERT OR REPLACE INTO settings(key, value) VALUES (?, ?)', (key, value))
    print('配置已保存到 SQLite。')
