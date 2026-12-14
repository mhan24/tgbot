# Telegram 入群验证机器人

为一个 Telegram 超级群处理入群申请，检查关联频道的关注状态，并通过私聊发送专属网页验证链接。机器人用 Go 编写，使用长轮询接收 Telegram 更新，配置和业务数据保存在 SQLite 中。

## 如何入群

1. 提交入群申请，关注群组关联的频道。
2. 打开机器人私聊中的「网页验证」，填写计算题答案。网页无需登录 Telegram，也不会要求输入手机号或登录验证码。
3. 默认完成 Cloudflare Turnstile 验证。如果组件加载不出来或无法通过，**计算题出现 10 秒后**，点「无法通过？改用文字验证」，输入 **我不是机器人**（不含引号），再提交。切换时会保留计算题答案。
4. 看到「网页验证已完成」后，用申请入群的账号回到机器人私聊，点原卡片上的「确认入群」。

默认时限为 4 分钟，超时后可重新申请。直接访问验证域名不会出题，请使用私聊中的完整链接，也不要把链接转发给别人。如果连计算题都没出现，先点「重试」或重新打开原链接。

> 固定短语容易被自动填写，防自动化能力弱于 Turnstile。服务器会核对本次申请的签名和等待时间，无法判断浏览器是否真的遇到 Cloudflare 故障。两种方式都需要答对计算题、关注频道并回到私聊确认。

## 常用命令

| 命令 | 用途 |
| --- | --- |
| `/start`、`/help` | 开始私聊、查看验证说明 |
| `/rate 100 USD CNY` | 把 100 美元换算成人民币 |
| `/bin 45717360` | 查询银行卡 BIN，只需输入卡号前缀 |
| `/whitelist add 用户ID`、`/whitelist remove 用户ID`、`/whitelist list` | 群主或管理员管理广告检查白名单 |
| `/clearwarn 用户ID`、`/clearwarn all` | 群主或管理员清除指定成员或全群的广告警告 |

添加、移除白名单或清除单个成员警告时，也可以回复该成员的消息并省略用户 ID。

### BIN 查询

`/bin` 只接受 6–8 位卡号前缀，请勿发送完整卡号。无需申请 API 密钥。6 位查询在 [Binlist.io](https://www.binlist.io/api/) 和 [OnlineChecker](https://onlinechecker.io/docs/) 之间轮询，失败或未收录时再尝试其他来源，[Binlist.net](https://binlist.net/) 作为备用。7–8 位优先向 OnlineChecker 和 Binlist.net 查询完整前缀。Binlist.io 只接收前 6 位。若只能取得 6 位记录，回复会注明匹配范围。

各接口独立处理限流。一次查询最多等待上游 10 秒，成功结果缓存 24 小时，仅匹配前 6 位或全部来源均未收录的结果缓存 15 分钟。各来源的覆盖范围和字段不同，查询结果仅供参考。

## 首次部署

- 在超级群启用入群审批，授予机器人删除消息、限制成员和邀请用户的管理员权限。将机器人也设为关联频道的管理员。使用长轮询前先停用同一机器人的 webhook。
- 为验证域名配置 HTTPS 反向代理，将同一路径的 GET 和 POST 都转发到机器人，禁用缓存。默认 Compose 在宿主机监听 `127.0.0.1:8787`。在 Turnstile 控制台允许该域名。
- 在本机构建与服务器架构匹配的镜像。以下示例使用 Linux ARM64。

```sh
docker buildx build --platform linux/arm64 --load -t tgbot-bot:latest .
docker image save -o tgbot-bot.tar tgbot-bot:latest
```

将镜像包和首次部署所需的 `compose.yaml` 放到服务器同一目录。以下命令适用于全新安装，默认容器用户为 `10001:10001`。

```sh
docker image load -i tgbot-bot.tar
sudo install -d -m 700 -o 10001 -g 10001 ./data
docker compose run --rm bot --configure
docker compose run --rm bot --check
docker compose up -d --no-build --pull never --wait bot
docker compose ps
```

已有实例更新时，只需加载新镜像并再次执行上面的 `docker compose up` 和 `docker compose ps`。保留原来的 `compose.override.yaml` 和数据目录。默认将 `./data` 挂载到容器的 `/var/lib/tgbot`，其中的 `bot.sqlite3` 含密钥和业务数据。每个机器人和主群组合使用独立的数据目录。

## 配置与检查

通过 `--configure` 交互写入 SQLite。回车保留原值，输入 `-` 清除选填项。变更配置后重启机器人。

| 配置项 | 说明 |
| --- | --- |
| `TELEGRAM_BOT_TOKEN` | 必填，机器人令牌 |
| `GROUP_ID`、`CHANNEL_ID` | 必填，超级群和频道各自的负数 ID |
| `TURNSTILE_URL` | 必填，验证页的 HTTPS 地址，例如 `https://verify.9527.tr/` |
| `TURNSTILE_SITE_KEY`、`TURNSTILE_SECRET_KEY` | 必填，同一 Turnstile 组件的站点密钥和服务端密钥 |
| `TELEGRAM_CHANNEL`、`TELEGRAM_GROUP` | 频道用户名或邀请链接、主群显示名称 |
| `VERIFY_SECONDS` | 验证时限，30–300 秒，默认 240 秒 |
| `TYPESAFE_API_KEY`、`TYPESAFE_MODEL` | 可选的 TypeSafe 广告审核服务密钥和模型 |
| `AD_THRESHOLD` | 广告判定阈值，0.5–0.99，默认 0.95 |

```sh
# 示例：调整验证时限并检查配置、数据库和 Telegram 权限
docker compose run --rm bot --configure VERIFY_SECONDS
docker compose run --rm bot --check
docker compose restart bot

# 检查容器内的网页服务，按需同步 Telegram 命令菜单
docker compose exec bot /tgbot --healthcheck
docker compose run --rm bot --update-commands
```

## 本地测试

Go 测试需要 Go 1.27.4 和支持 CGO 的 C 编译器。浏览器测试需要 Node.js、`playwright-core` 和配套的 Chromium，测试中的网络请求均由本地模拟。

```sh
go vet ./...
go test -race ./...
node --test tests/verify_page.test.cjs
```
