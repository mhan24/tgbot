"""按 command_descriptions.json 刷新已有 Telegram 菜单说明；不发送任何群消息。

在项目目录运行 docker compose exec bot python scripts/update_commands.py。
命令处理函数仍然自己负责权限校验；本脚本只维护菜单文案。
"""
import json
import sys
import time
from contextlib import closing
from pathlib import Path

BASE = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(BASE))
sys.dont_write_bytecode = True
from botapi import API
from settings import open_database, read_settings


def main():
    descriptions = json.loads(Path(__file__).with_name('command_descriptions.json').read_text())
    with closing(open_database()) as db:
        cfg = read_settings(db)
    api = API(cfg['TELEGRAM_BOT_TOKEN'])
    group = int(cfg['GROUP_ID'])

    def call(method, **kwargs):
        # 重试临时失败，不把凭据写进日志。
        for attempt in range(4):
            try:
                return api.call(method, **kwargs)
            except Exception:
                if attempt == 3:
                    raise
                time.sleep(attempt + 1)

    scopes = [{'type': name} for name in
              ('default', 'all_private_chats', 'all_group_chats', 'all_chat_administrators')]
    scopes.extend([{'type': 'chat', 'chat_id': group},
                   {'type': 'chat_administrators', 'chat_id': group}])
    for member in call('getChatAdministrators', chat_id=group):
        if not member['user'].get('is_bot'):
            scopes.append({'type': 'chat_member', 'chat_id': group,
                           'user_id': member['user']['id']})
    checked = updated = 0
    for scope in scopes:
        for language in ('', 'en', 'zh'):
            kwargs = {'scope': scope, 'language_code': language}
            old = call('getMyCommands', **kwargs)
            # 下线命令会从菜单移除；已有菜单补齐命令表中的新条目，空菜单保持继承。
            new = [{'command': item['command'], 'description': descriptions[item['command']]}
                   for item in old if item['command'] in descriptions]
            if old:
                existing = {item['command'] for item in new}
                new.extend({'command': name, 'description': description}
                           for name, description in descriptions.items() if name not in existing)
            checked += 1
            if new != old:
                call('setMyCommands', commands=new, **kwargs)
                if call('getMyCommands', **kwargs) != new:
                    raise RuntimeError(f'setMyCommands readback mismatch scope={scope} lang={language!r}')
                updated += 1
    print(f'Menu variants checked: {checked}; updated: {updated}')


if __name__ == '__main__':
    main()
