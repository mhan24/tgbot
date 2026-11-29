# tgbot

管理单个 Telegram 群的机器人，支持入群验证、群抽奖、广告审核和 AI 问答。申请入群时，机器人会私聊发送验证卡。直接进群的成员会先被禁言，再通过群里的卡片进入私聊。成员关注关联频道后，从私聊卡片打开验证页，答对一道加减法题并通过 Cloudflare Turnstile，机器人就会批准申请或恢复发言。答错可以重试，验证超时后可以重新申请。

机器人使用 Go 编写，通过长轮询接收 Telegram 更新。Docker 镜像中包含编译好的程序和 HTTPS 根证书。机器人配置保存在 SQLite 的 `settings` 表中，与验证进度、广告警告和操作记录共用一个数据库。

## 用 Docker Compose 部署

准备 Docker Engine 25 或更高版本、Docker Compose 2.20.2 或更高版本，以及验证页使用的公网 HTTPS 域名。以下命令在项目根目录执行。

1. **准备 Telegram 和 Turnstile。** 从 BotFather 获取机器人 token，将机器人设为关联频道和目标群的管理员，在群内授予删除消息、限制成员和邀请用户的权限。记下群和频道的数字 ID。在 Cloudflare Turnstile 的 Managed 小组件中添加验证页域名，取得 Site Key 和 Secret Key。

2. **创建数据目录，录入配置。** 在 Linux 上运行以下命令。按提示输入 token、群和频道 ID、验证页完整 HTTPS 地址及 Turnstile 的 Site Key 和 Secret Key。要在验证卡上显示关注频道的按钮，可填频道的 `@用户名` 或私有频道邀请链接。在终端输入 token 和 Secret Key 时不会回显。

   ```sh
   sudo install -d -m 0700 -o 10001 -g 10001 ./data
   docker compose build
   docker compose run --rm bot --configure
   ```

   配置写入 `./data/bot.sqlite3` 的 `settings(key, value)` 表。库里含有机器人 token 和 API 密钥，请仅允许容器用户和主机管理员访问数据目录。重建容器后会继续使用这份数据库。

3. **接入 HTTPS。** 默认情况下，验证页发布在宿主机的 `127.0.0.1:8787`。例如，验证页地址填的是 `https://shop.example.com/tg-verify`，在该域名的宿主机 Caddy 配置中加入以下规则。代理需保留 GET、POST 请求的路径和查询参数。

   ```caddyfile
   handle /tg-verify {
       reverse_proxy 127.0.0.1:8787
   }
   ```

   如果反向代理也在容器里，可在 `compose.override.yaml` 中用 `ports: !override` 把宿主机的绑定地址改为代理可达的私有网桥地址，该语法需要 Compose 2.24.4 或更高版本。根据主机需要，也可在此文件里调整 `services.bot.user` 和数据卷的宿主路径，容器内挂载点保持 `/var/lib/tgbot`。若站点限制 iframe 嵌入，请允许 Telegram 网页版打开验证页。

4. **检查并启动。** 运行检查后，核对机器人、群和频道，确认显示 `webhook=-`，再启动服务。同一个 token 只运行一个长轮询实例。

   ```sh
   docker compose run --rm bot --check
   docker compose up -d
   docker compose ps
   ```

   用普通成员账号提交入群申请，关注频道，从 Telegram 私聊验证卡打开页面并完成验证，确认申请获批。运行 `docker compose logs -f bot` 可以查看日志。运行 `docker compose exec bot /tgbot --update-commands` 可以同步 Telegram 命令菜单。

## 修改配置

用 `--configure` 指定要修改的配置项。例如，要启用 AI 问答并设置模型，运行以下命令，按提示输入密钥和模型名，然后重启机器人加载新值。

```sh
docker compose run --rm bot --configure AI_API_KEY AI_MODEL
docker compose restart bot
```

直接按回车保留已存的值，输入单个 `-` 可以清除选填项。以下选项可按需设置。

| 功能 | 配置项 |
| --- | --- |
| 验证卡 | `VERIFY_SECONDS` 控制验证时限，默认 240 秒。`TELEGRAM_GROUP` 设置群显示名称，`TELEGRAM_CHANNEL` 设置关注频道链接。 |
| AI 问答 | `AI_API_KEY`、`AI_API_BASE`、`AI_MODEL` 设置密钥、接口地址和模型，`AI_TIMEOUT` 设置超时秒数，`AI_PROMPT`、`AI_THINKING_STICKER` 可自定义提示词和等待贴纸。 |
| 联网搜索 | `EXA_API_KEY` 启用 Exa 搜索。 |
| 广告审核 | `TYPESAFE_API_KEY` 启用 TypeSafe 判断，`TYPESAFE_MODEL` 选择模型，`AD_THRESHOLD` 控制广告判定阈值。 |

更新代码后，运行 `docker compose up -d --build`。如果已有数据库的 `verification` 表还含有 `question`、`answer`、`options`、`attempts` 四列，须先停机，在 SQLite 中删除这四列。其余列保存验证进度和重试状态。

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

## 群抽奖

群主或管理员可以私聊机器人发送 `/create`，跟着提示创建抽奖。也可以在目标群发送同一命令，在群里填写时请回复机器人最新的提示。

1. 发送奖品名称，例如「月卡」。机器人接着询问中奖名额，回复 `2` 表示抽两人。
2. 选择「按钮报名」或「口令报名」。选口令时，输入一句群成员要发送的话，例如 `好运来`。同一个群里同时进行的抽奖各用自己的口令。
3. 点「定时开奖」或「满员开奖」。选择定时后，回复 `30` 表示发布后 30 分钟开奖。选择满员后，回复 `20` 表示报满 20 人开奖。
4. 在预览里核对奖品、名额、报名方式、开奖条件和目标群。点「确认发布」，机器人就把报名卡片发到群里。要修改可以点「重新填写」，要退出可以发送 `/cancel`。

草稿保存在 SQLite 中，机器人重启后可继续填写，闲置 24 小时后失效。完整命令适合直接发布按钮抽奖。

| 命令 | 效果 |
| --- | --- |
| `/create 30m 2 月卡` | 30 分钟后，从报名成员中抽 2 人，每人一份月卡 |
| `/create 20人 2 月卡` | 报满 20 人时抽 2 人 |
| `/winlist` 或 `/winlist 7` | 查看最新活动或指定编号的进度和中奖名单 |
| `/cancel 7` | 管理员取消尚未达到开奖条件的 7 号抽奖 |

按钮抽奖点击卡片上的「报名抽奖」即可参加。口令抽奖需要成员在群里单独发一条与卡片口令相同的文字消息，首尾空白会被忽略，英文字母区分大小写。群允许表情回应时，机器人会给首次报名成功的口令点 👍。两种报名方式都检查成员身份和入群验证状态，每个账号每场只有一个名额。

开奖时系统等概率抽取不同的中奖者，并在原卡片上公布名单。定时活动报名人数少于名额时，全部报名者中奖。机器人重启后会接着处理到期活动。

时间支持整数分钟（`m`）、小时（`h`）和天（`d`），范围为 1 分钟至 30 天。满员人数可设为 2–10000，每场可抽 1–20 人。

### 与 @Lottery8Bot 的功能对照

| 项目 | 本项目当前支持 | 参考机器人还提供 |
| --- | --- | --- |
| 奖品 | 每场一种奖品，可有多位中奖者 | 一场设置多种奖品和各自数量。[官方玩法](https://t.me/TGLottery8/50) |
| 报名与资格 | 按钮、群内口令，检查群成员身份和入群验证状态 | 按活动期间个人发言数或历史积分设置资格。[条件抽奖说明](https://t.me/TGLottery8/44) |
| 开奖条件 | 定时、报名人数达标 | 群内留言总数达标。[官方玩法](https://t.me/TGLottery8/50) |
| 邀请与中奖概率 | 每人一票，等概率开奖 | 邀请拉新、消耗积分提高中奖几率。[邀请玩法](https://t.me/TGLottery8/55) · [积分玩法](https://t.me/TGLottery8/133) |
| 发布范围 | 发布到配置的目标群 | 多个群或频道的管理员共同确认后发布。[联合发布说明](https://t.me/TGLottery8/57) |

## 本地开发与测试

本地构建和测试需要 Go 1.26 或更高版本及 C 编译器（SQLite 驱动使用 CGO）。测试使用临时 SQLite 库和模拟的上游响应。

```sh
go test -race ./...
```

如需前台调试，为开发用机器人准备独立的数据目录，完成首次配置后运行 `docker compose up bot`。
