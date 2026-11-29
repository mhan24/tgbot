# tgbot

管理单个 Telegram 群的机器人，支持入群验证、广告审核和 AI 问答。申请入群时，机器人会私聊发送验证卡。直接进群的成员会先被禁言，再通过群里的卡片进入私聊。成员关注关联频道后，从私聊卡片打开验证页，答对一道加减法题并通过 Cloudflare Turnstile，机器人就会批准申请或恢复发言。答错可以重试，验证超时后可以重新申请。

机器人使用 Python 标准库，通过长轮询接收 Telegram 更新。SQLite 保存验证进度、广告警告和操作记录。

## 用 Docker Compose 部署

准备 Docker Engine 25 或更高版本、Docker Compose 2.20.2 或更高版本、一个 Telegram 机器人和一个能提供公网 HTTPS 的域名。首次部署时，在项目根目录创建配置文件。

```sh
umask 077
cp -n .env.example .env
```

1. **配置 Telegram。** 从 BotFather 获取 `TELEGRAM_BOT_TOKEN`。将机器人设为关联频道和目标群的管理员，并在群内授予删除消息、限制成员、邀请用户的权限。在 `.env` 中把 `GROUP_ID`、`CHANNEL_ID` 换成自己的数字 ID，同时更新 `TELEGRAM_GROUP` 和 `TELEGRAM_CHANNEL`。私有频道可以用 `TELEGRAM_CHANNEL_URL` 指定验证卡上的关注链接。
2. **配置 Turnstile。** 在 Cloudflare 的 Managed 小组件中，将验证页的域名加入允许列表。把 Site Key 和 Secret Key 分别填入 `TURNSTILE_SITE_KEY` 和 `TURNSTILE_SECRET_KEY`，再将 `TURNSTILE_URL` 设为完整的公网 HTTPS 地址，例如 `https://shop.example.com/tg-verify`。机器人发卡时会自动附上本次验证的标识。
3. **接入 HTTPS。** 让反向代理把验证路径的 GET 和 POST 请求转发给机器人，保留路径和查询参数。下例适用于直接运行在宿主机上的 Caddy，路径需与 `TURNSTILE_URL` 一致。

   ```caddyfile
   handle /tg-verify {
       reverse_proxy 127.0.0.1:8787
   }
   ```

   容器内监听 `0.0.0.0:8787`。Compose 默认把它发布到宿主机的 `127.0.0.1:8787`，宿主地址和端口由 `TURNSTILE_BIND` 和 `TURNSTILE_PORT` 指定。如果 Caddy 也在容器里，将 `TURNSTILE_BIND` 设为 Caddy 可达的宿主私有网桥地址，并在 `reverse_proxy` 中使用该地址与宿主端口。若站点默认禁止 iframe 嵌入，让验证路径允许 Telegram 网页版打开页面。

4. **准备数据目录并检查配置。** Compose 默认把宿主机的 `./data` 挂载到容器内的 `/var/lib/tgbot`，SQLite 文件为 `bot.sqlite3`。在 Linux 上执行以下命令，让容器用户有权写入数据，然后构建镜像并检查 Telegram 配置。

   ```sh
   sudo install -d -m 0700 -o 10001 -g 10001 ./data
   docker compose build
   docker compose run --rm --no-deps bot --check
   ```

   自定义数据目录时，在 `.env` 设置 `TGBOT_DATA_DIR`。要使用其他用户运行容器，同时设置 `TGBOT_UID`、`TGBOT_GID`，并在上面的目录命令中使用对应的路径和数字 ID。

5. **启动机器人。** 在检查结果中核对机器人、群和频道，确认显示 `webhook=-`。同一 token 只运行一个长轮询实例。

   ```sh
   docker compose up -d
   docker compose ps
   docker compose logs -f bot
   ```

   用普通成员账号提交入群申请，关注频道，从机器人私聊里的验证卡打开页面并完成验证，确认申请获批。验证页会校验 Telegram 提供的身份签名，需要在 Telegram 中打开。

更新代码后运行 `docker compose up -d --build`。只改了 `.env` 时，运行 `docker compose up -d` 应用配置。重建容器后，机器人继续使用挂载目录中的 SQLite 数据。

**更新已有数据库时**，如果 `verification` 表仍有 `question`、`answer`、`options` 和 `attempts` 四列，先停止机器人，在 SQLite 中删除这四列，再启动新版。其余列保存当前验证进度和重试状态，须保留。验证表结构不匹配时，机器人会在启动时报告差异。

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

入群时，机器人的固定规则会检查可见简介中的 `t.me/sooo?start=a_数字` 推广链接。命中后会拒绝入群申请，或移出已进群的新成员。配置 `TYPESAFE_API_KEY` 后，还会检查昵称、简介和群消息中的广告。群消息被判为广告后会被删除，发送者累计三次警告后会被移出群。

## 本地开发与测试

Python 3.9 或更高版本可以直接运行测试。测试使用模拟的 Telegram 和 Cloudflare 响应，可以在准备生产密钥前运行。

```sh
python3 -m unittest discover -q
```

如需前台调试，用开发用机器人的 token 配好 `.env`，先运行 `python3 bot.py --check`，再运行 `python3 bot.py`。
