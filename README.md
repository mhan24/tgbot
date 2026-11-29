# tgbot

为一个 Telegram 群管理入群验证。申请入群的人会收到机器人私聊发来的验证卡；直接进群的人会先被禁言，再从群里的卡片进入私聊。成员关注关联频道，在验证页答对一道加减法题并通过 Cloudflare Turnstile 后，机器人会批准申请或恢复发言。答错可在有效期内重试，超时后可以重新申请。

机器人使用 Python 标准库，通过长轮询接收 Telegram 更新。SQLite 保存验证进度、广告警告和操作记录。

## 配置并启动

准备 Python 3.9 或更高版本、一个 Telegram 机器人和一个能提供公网 HTTPS 的域名。在项目根目录首次创建配置文件：

```sh
umask 077
cp -n .env.example .env
```

1. **配置 Telegram。** 从 BotFather 获取 `TELEGRAM_BOT_TOKEN`。将机器人设为关联频道和目标群的管理员，并在群内授予删除消息、限制成员、邀请用户的权限。在 `.env` 中把 `GROUP_ID`、`CHANNEL_ID` 换成自己的数字 ID，同时更新 `TELEGRAM_GROUP` 和 `TELEGRAM_CHANNEL`。私有频道可以用 `TELEGRAM_CHANNEL_URL` 指定验证卡上的关注链接。
2. **配置 Turnstile。** 在 Cloudflare 创建或选用 Managed 小组件，将验证页的域名加入允许列表。把 Site Key 和 Secret Key 分别填入 `TURNSTILE_SITE_KEY` 和 `TURNSTILE_SECRET_KEY`，再将 `TURNSTILE_URL` 设为完整的公网 HTTPS 地址，例如 `https://shop.example.com/tg-verify`。配置文件里只填页面地址，机器人发卡时会自动附上本次验证的标识。
3. **接入 HTTPS。** 让反向代理把验证路径的 GET 和 POST 请求原样转发给机器人，保留路径和查询参数。如果使用 Caddy，且 Caddy 与机器人运行在同一台主机上，可在对应站点中加入以下规则：

   ```caddyfile
   handle /tg-verify {
       reverse_proxy 127.0.0.1:8787
   }
   ```

   如果 Caddy 运行在容器中，将上游地址和 `TURNSTILE_BIND` 都设为容器可达的宿主机私有地址。若站点默认禁止 iframe 嵌入，让验证路径允许 Telegram 网页版打开页面。

4. **检查并运行。** 在项目根目录执行：

   ```sh
   python3 bot.py --check
   python3 bot.py
   ```

   检查输出会列出机器人、群、频道和 webhook。确认目标正确且显示 `webhook=-` 后再启动。同一 token 只运行一个长轮询实例。要验收入群流程，用普通成员账号提交申请，从**机器人私聊里的验证卡**打开页面并完成验证；这个入口会向服务端提供 Telegram 签名的用户身份。

验证限时由 `VERIFY_SECONDS` 控制，默认 240 秒。完整配置见 [.env.example](.env.example)。将密钥保存在已被 Git 忽略的 `.env` 中。

## 群内使用

| 操作 | 用法 |
| --- | --- |
| 获取说明 | 私聊发送 `/start`，或在群内发送 `/help` |
| 汇率换算 | `/rate 100 USD CNY` |
| 查询卡片 BIN | `/bin 45717360` |
| AI 问答 | 配置 `AI_API_KEY` 后在群里 @机器人 提问，可附图或回复一条消息 |
| 管理广告白名单 | 管理员回复成员的消息发送 `/whitelist add` 或 `/whitelist remove`，用 `/whitelist list` 查看名单 |
| 清除广告警告 | 管理员回复成员的消息发送 `/clearwarn`，也可使用 `/clearwarn 用户ID` |

入群时，机器人会检查可见简介中的已知推广链接。配置 `TYPESAFE_API_KEY` 后，还会检查昵称、简介和群消息中的广告。群消息被判为广告后会被删除，发送者累计三次警告后会被移出群。

## 作为 Linux 服务运行

仓库提供 [tgbot.service](tgbot.service)。将项目放在 `/opt/tgbot`，创建同名的 `tgbot` 系统用户和组，并让该用户可读 `/opt/tgbot/.env`。在该文件中设置 `DB_PATH=/var/lib/tgbot/bot.sqlite3`。systemd 会创建可写的状态目录，程序目录保持只读。

```sh
sudo install -m 644 tgbot.service /etc/systemd/system/tgbot.service
sudo systemctl daemon-reload
sudo systemctl enable --now tgbot
journalctl -u tgbot -f
```

修改 `.env` 后运行 `sudo systemctl restart tgbot` 使配置生效。

## 运行测试

在项目根目录执行。测试使用模拟的 Telegram 和 Cloudflare 响应，可以在准备生产密钥前运行。

```sh
python3 -m unittest discover -q
```
