# tgbot

为一个 Telegram 群管理入群验证。申请入群的人会收到机器人私聊发来的验证卡；直接进群的人会先被禁言，再从群里的卡片进入私聊。成员关注关联频道，在验证页答对一道加减法题并通过 Cloudflare Turnstile 后，机器人会批准申请或恢复发言。答错可在有效期内重试，超时后可以重新申请。

机器人使用 Python 标准库，通过长轮询接收 Telegram 更新。SQLite 保存验证进度、广告警告和操作记录。

## 用 Docker Compose 部署

准备 Docker Engine 25 或更高版本、Docker Compose 2.20.2 或更高版本、一个 Telegram 机器人和一个能提供公网 HTTPS 的域名。首次部署时，在项目根目录创建配置文件。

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

   容器内监听 `0.0.0.0:8787`。Compose 默认把它发布到宿主机的 `127.0.0.1:8787`，宿主地址和端口由 `TURNSTILE_BIND` 和 `TURNSTILE_PORT` 指定。如果 Caddy 也在容器里，将 `TURNSTILE_BIND` 设为 Caddy 可达的宿主私有网桥地址，并在 `reverse_proxy` 中使用该地址与宿主端口。若站点默认禁止 iframe 嵌入，让验证路径允许 Telegram 网页版打开页面。

4. **准备数据目录，构建并检查镜像。** Compose 默认把宿主机的 `./data` 挂载到容器内的 `/var/lib/tgbot`，SQLite 文件为 `bot.sqlite3`。在 Linux 上执行以下命令创建目录，并让容器用户有权写入。如果已有 systemd 部署，请跳到[迁移现有实例](#迁移现有实例)。

   ```sh
   sudo install -d -m 0700 -o 10001 -g 10001 ./data
   docker compose build
   docker compose run --rm --no-deps bot --check
   ```

   自定义数据目录时，在 `.env` 设置 `TGBOT_DATA_DIR`。要使用其他用户运行容器，同时设置 `TGBOT_UID`、`TGBOT_GID`，并在上面的目录命令中使用对应的路径和数字 ID。

5. **启动并验收。** 检查输出中的机器人、群和频道，确认显示 `webhook=-`。同一 token 只运行一个长轮询实例。

   ```sh
   docker compose up -d
   docker compose logs -f bot
   ```

   用普通成员账号提交入群申请，从**机器人私聊里的验证卡**打开页面并完成验证。更新代码后运行 `docker compose up -d --build`；只改了 `.env` 时运行 `docker compose up -d` 即可重新应用配置。重建容器后仍会使用挂载目录中的 SQLite 数据。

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

## 迁移现有实例

使用过 [tgbot.service](tgbot.service) 的主机可继续使用原来的 `/opt/tgbot/.env` 和数据库。在包含 Compose 文件和现有 `.env` 的项目目录操作。

1. **指向现有数据库。** 确认原服务使用的 `bot.sqlite3` 路径。在 `.env` 将 `TGBOT_DATA_DIR` 设为该文件所在目录（原服务默认 `/var/lib/tgbot`）。用 `id -u tgbot`、`id -g tgbot` 查到原服务账号的数字 ID，分别填入 `TGBOT_UID` 和 `TGBOT_GID`。整个目录会随数据库一起挂载，包括现有的 SQLite WAL 文件。
2. **预检。** 旧服务运行期间可以先构建镜像并用内存库检查 Telegram 配置。

   ```sh
   docker compose build
   docker compose run --rm --no-deps -e DB_PATH=:memory: bot --check
   ```

3. **切换。** 停止旧实例后，备份整个数据目录，再启动容器。以下备份命令使用旧服务的默认目录。

   ```sh
   sudo systemctl disable --now tgbot.service
   sudo cp -a /var/lib/tgbot "/var/backups/tgbot-$(date +%Y%m%d-%H%M%S)"
   docker compose up -d
   docker compose ps
   docker compose logs --tail=50 bot
   ```

   如需回退，先运行 `docker compose down`，再运行 `sudo systemctl enable --now tgbot.service`。两个部署方式共用同一份数据。

## 本地开发与测试

Python 3.9 或更高版本可以直接运行测试。测试使用模拟的 Telegram 和 Cloudflare 响应，可以在准备生产密钥前运行。

```sh
python3 -m unittest discover -q
```

如需前台调试，用开发用机器人的 token 配好 `.env`，先运行 `python3 bot.py --check`，再运行 `python3 bot.py`。
