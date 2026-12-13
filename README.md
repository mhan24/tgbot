# tgbot

一个用 Go 编写的 Telegram 主群管理机器人，通过长轮询接收更新，配置和运行状态保存在 SQLite 中。

主要功能：

- 入群验证：私聊验证卡、关联频道关注检查、算术题和 Cloudflare Turnstile
- 广告治理：成员简介检查、推广链接封禁、可选的 TypeSafe 模型判定、警告和移出
- 群内工具：汇率换算、银行卡 BIN 查询
- 管理员命令：广告白名单、清除警告

## 运行方式

程序支持以下命令行模式：

| 模式 | 用途 |
| --- | --- |
| 无参数 | 启动机器人和验证页 HTTP 服务 |
| `--configure [KEY ...]` | 交互式写入或修改配置 |
| `--check` | 只读检查 SQLite、外键、验证表结构，并核对 Telegram 身份 |
| `--update-commands` | 同步 Telegram 命令菜单 |
| `--healthcheck` | 容器健康检查 |
| `--help` | 查看用法 |

同一个数据目录只允许一个机器人进程运行，启动时会用文件锁检查。

## 入群验证

申请入群时，机器人私聊申请人发送验证卡。直接进群的成员会先被禁言，再通过群里的卡片进入私聊。

验证流程：

1. 关注主群关联频道
2. 点击私聊卡片的「网页验证」，可在系统浏览器打开，无需登录或授权 Telegram
3. 答对加减法题并完成 Cloudflare Turnstile
4. 返回机器人私聊，点击原卡片上的「确认入群」
5. 机器人核对申请账号、网页验证结果和频道关注状态，批准入群申请或恢复原有发言权限

收到有效验证卡后开始倒计时，默认 240 秒，可用 `VERIFY_SECONDS` 调整为 30 至 300 秒。网页和私聊确认共用这一时限。答错可以重试，超时可以重新申请。提交后若连接中断，可点「重新查询」。人机验证未显示时可切换网络后点「重试」，已填写的答案会保留。用户设备需要能访问 `challenges.cloudflare.com`。

私聊专属链接包含随机挑战值和签名，请勿转发。参数放在 URL 的 `#` 后，浏览器只在向本站提交请求时发送。网页验证结果保存在 SQLite 中，重启后仍可确认。只有原申请账号能在私聊中完成确认。链接在确认、超时或申请被替换后失效。

验证页由容器内的 HTTP 服务提供，默认监听 `:8787`，通过反向代理接入 HTTPS。请将 `TURNSTILE_URL` 配置为完整的公开地址，并在 Turnstile 允许该主机名或其父域名。

## 广告治理

机器人会检查申请入群者和新成员的可见简介。精确命中 `t.me/sooo?start=a_数字` 推广链接时，会在主群永久封禁该账号，直到管理员手动解封。群主、管理员和广告白名单成员豁免，此规则不需要配置模型。

配置 `TYPESAFE_API_KEY` 后，还会用 TypeSafe 检查昵称、简介和群消息：

- 待审消息保存在 SQLite，重启后继续处理
- 消息被编辑后按最新内容重新审核
- 判定为广告的消息会被删除，发送者收到警告
- 累计 3 次警告后移出群
- 上游限流时，警告和移出通知会排队补发

`AD_THRESHOLD` 控制判定阈值，可填 0.5 至 0.99，默认 0.95。`TYPESAFE_MODEL` 选择模型。

已知的主群成员会在首次启动时加入简介检查队列；之后的发言、编辑消息和按钮互动也会排队检查。检查完成后，24 小时内的重复互动会跳过。

## 群内命令

| 命令 | 说明 |
| --- | --- |
| `/start` | 私聊开始使用机器人 |
| `/help` | 查看功能说明 |
| `/rate 100 USD CNY` | 汇率换算 |
| `/bin 45717360` | 查询银行卡 BIN（6–8 位数字） |
| `/whitelist add` / `remove` / `list` | 管理广告白名单，仅群主和管理员 |
| `/clearwarn` | 清除某人的广告警告，仅群主和管理员 |

`/whitelist` 和 `/clearwarn` 可以回复成员消息使用，也可以在命令后写用户 ID。`/clearwarn all` 会清空所有人的警告。

在群话题内发送命令时，机器人会把结果发回同一话题。

## 配置

配置保存在 SQLite 的 `settings(key, value)` 表中。首次部署先运行：

```sh
docker compose run --rm bot --configure
```

按提示输入必填项。之后可以指定要修改的配置项：

```sh
docker compose run --rm bot --configure AD_THRESHOLD
docker compose restart bot
```

直接回车保留原值，输入单个 `-` 清除选填项。

| 配置项 | 说明 |
| --- | --- |
| `TELEGRAM_BOT_TOKEN` | BotFather 提供的机器人 token，必填 |
| `GROUP_ID` | 主超级群的负数 ID，必填 |
| `CHANNEL_ID` | 关联频道的负数 ID，必填 |
| `TELEGRAM_CHANNEL` | 关注频道按钮使用的 `@用户名` 或邀请链接，选填 |
| `TELEGRAM_GROUP` | 群里显示的群名称，选填 |
| `TURNSTILE_URL` | 验证页的完整公网 HTTPS 地址，必填 |
| `TURNSTILE_SITE_KEY` | Cloudflare Turnstile Site Key，必填 |
| `TURNSTILE_SECRET_KEY` | Cloudflare Turnstile Secret Key，必填 |
| `VERIFY_SECONDS` | 验证时限，30 至 300 秒，默认 240 |
| `TYPESAFE_API_KEY` | 启用 TypeSafe 广告判定，选填 |
| `TYPESAFE_MODEL` | TypeSafe 模型名，选填 |
| `AD_THRESHOLD` | 广告判定阈值，0.5 至 0.99，默认 0.95 |

`GROUP_ID` 和 `CHANNEL_ID` 必须是两个不同的负数 ID。数据库会记录首次绑定时的机器人 ID 和主群 ID；更换机器人或主群时，请使用新的数据目录。

## 用 Docker 构建

测试阶段会先运行带竞态检测的测试，再编译静态二进制：

```sh
docker buildx build --platform linux/arm64 --load -t tgbot-bot:latest .
docker run --rm --network none tgbot-bot:latest --help
```

x86-64 服务器请把平台改为 `linux/amd64`。

## 用 Docker Compose 部署

在本机导出镜像：

```sh
docker image save -o tgbot-bot.tar tgbot-bot:latest
```

把 `tgbot-bot.tar` 和 `compose.yaml` 传到服务器的部署目录，保留服务器已有的 `compose.override.yaml`。在服务器上载入镜像：

```sh
docker image load -i tgbot-bot.tar
rm tgbot-bot.tar
```

准备数据目录并录入配置：

```sh
sudo install -d -m 0700 -o 10001 -g 10001 ./data
docker compose run --rm bot --configure
```

数据目录包含机器人 token 和 API 密钥，只应允许容器用户和主机管理员访问。

验证页默认发布到宿主机 `127.0.0.1:8787`。例如验证页地址是 `https://verify.9527.tr/`，可使用以下 Caddy 配置：

```caddyfile
verify.9527.tr {
    reverse_proxy 127.0.0.1:8787
}
```

如果反向代理也在容器里，可在 `compose.override.yaml` 中用 `ports: !override` 修改宿主机绑定地址。该语法需要 Compose 2.24.4 或更高版本。

启动前先检查：

```sh
docker compose run --rm bot --check
docker compose up -d --no-build --pull never --wait
docker compose ps
```

`--check` 会以只读方式检查数据库，并确认 Telegram 侧机器人、主群和频道配置正确。输出中的 `webhook=-` 表示没有设置 webhook。

同步命令菜单：

```sh
docker compose exec bot /tgbot --update-commands
```

查看日志：

```sh
docker compose logs -f bot
```

更新时重复本机构建、导出和服务器载入步骤，沿用现有 SQLite 数据卷，等待新容器通过健康检查。

服务器需要 Docker Engine 25 或更高版本、Docker Compose 2.20.2 或更高版本，以及验证页使用的公网 HTTPS 域名。

## 本地开发与测试

使用 Docker 单独运行测试阶段：

```sh
docker buildx build --target test --output=type=cacheonly .
```

安装 Go 1.27.4 或更高版本以及 C 编译器后，也可以直接运行：

```sh
go test -race ./...
```

验证页另有浏览器测试，用本机 Chromium 模拟外部脚本超时、重试和提交。安装 Node.js 后可在临时目录准备测试依赖，运行时无需机器人密钥。

```sh
deps=$(mktemp -d)
npm install --prefix "$deps" playwright-core@1.65.1
"$deps/node_modules/.bin/playwright-core" install chromium
NODE_PATH="$deps/node_modules" node --test tests/verify_page.test.cjs
```

前台调试时，为开发用机器人准备独立的数据目录，完成首次配置后运行 `docker compose up bot`。
