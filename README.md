# 小皮

小皮是一款可自托管的 iOS 个人助理。聚合仓包含 iOS SwiftUI 客户端、一个 Hertz + Eino Go 服务和共享契约。服务内的账号、Agent、队列、权限、规则和消息投递使用 PostgreSQL。

MVP 已接入账号和设备身份、流式聊天、长期记忆、日历审批、条件提醒、主动建议和消息补读。当前验收与剩余范围见 [MVP 进度](docs/mvp-progress.md)。

- [技术方案](docs/design/harness-v0.3.md)与 [MVP 开发计划](docs/design/mvp-plan.md)
- [D01](contracts/D01.md)、[D02](contracts/D02.md)、[JSON Schema](contracts/mvp-v1.schema.json)与 [OpenAPI](contracts/openapi.json)
- [部署与恢复](docs/runbook.md)和 [iOS 构建](ios/README.md)

## 功能入口

客户端提供四个业务入口。

- **对话**支持历史会话、流式回复、取消、离线待发与重连补读。
- **任务**展示条件、有效期、原设备和最近执行结果，提供创建、受限编辑、暂停、恢复、取消、审批与结果核对。
- **建议**展示已发布的任务回顾，支持反馈、相关对话和主动授权设置。
- **我的**集中管理记忆确认与来源、隐私授权、健康与定位、日历通知、账号及诊断。

## 界面预览

截图来自 iPhone 18 Pro / iOS 27.2 模拟器端到端验收，使用合成账号与数据。模型 HTTP 响应由确定性测试替身提供。

| 对话与回复 | 任务详情 | 主动建议 | 记忆管理 |
| --- | --- | --- | --- |
| <img src="docs/screenshots/conversation.png" width="200" alt="对话页展示散步计划回复与消息输入框"> | <img src="docs/screenshots/task-detail.png" width="200" alt="任务详情展示步数条件、有效期与管理操作"> | <img src="docs/screenshots/suggestions.png" width="200" alt="建议页展示已发布的任务回顾与反馈入口"> | <img src="docs/screenshots/memory.png" width="200" alt="我的记忆页展示已确认偏好、来源与编辑删除入口"> |

## 在本地启动

需要 Go 1.26.2 和 PostgreSQL 17。可以复用本机 PostgreSQL，也可以用 Docker Compose 启动数据库。iOS 构建另需 macOS 和 Xcode。

```sh
git clone https://github.com/LMJian/xiaopi-agent.git
cd xiaopi-agent
```

```sh
umask 077
cp -n .env.example .env.local
openssl rand -hex 24
openssl rand -base64 32
```

把第一个值填入 `.env.local` 的 `POSTGRES_PASSWORD`，并替换 `DATABASE_URL` 里的 `replace-me`。把第二个值填入 `APP_DATA_KEY`。两项都应保留供重启使用。使用已有 PostgreSQL 时，填写对应的 `DATABASE_URL`，跳过 Compose 两条命令。

```sh
docker compose --env-file .env.local up -d postgres
docker compose --env-file .env.local exec -T postgres pg_isready -U personal_agent -d personal_agent
set -a; . ./.env.local; set +a
./scripts/go-public -C server build -o bin/personal-agent ./cmd/personal-agent
server/bin/personal-agent migrate
printf 'Local account password (at least 12 bytes): '
IFS= read -r -s xiaopi_local_password
printf '\n'
printf '%s\n' "$xiaopi_local_password" | server/bin/personal-agent create-user you@example.invalid
unset xiaopi_local_password
server/bin/personal-agent serve
```

等 `pg_isready` 显示数据库接受连接后再执行迁移。上述命令使用 Bash 或 Zsh。在另一个终端查看服务状态。

```sh
curl -fsS http://127.0.0.1:8080/healthz
curl -fsS http://127.0.0.1:8080/readyz
```

`/readyz` 检查数据库和迁移版本。要使用对话和主动建议，另在 `.env.local` 配置 `DEEPSEEK_API_KEY`、模型名、输入价格、输出价格及单 Run 预算，并在重启前重新载入。具体单位和服务端部署账号见 [运行手册](docs/runbook.md)。在 iOS 模拟器的 Debug 包中填入 `http://127.0.0.1:8080`，使用刚创建的账号登录。Release 与真机的运行要求见 [iOS 构建](ios/README.md)。

## 本地验证

安装 Python 3 和 PostgreSQL 17 的命令行工具。macOS 可以安装 `postgresql@17`，也可以用 `PG_BIN` 指向包含 `initdb`、`postgres` 和 `psql` 的目录。以下脚本各自启动临时数据库，退出时清理。

```sh
python3 scripts/check-m0.py
python3 scripts/check-identity-runtime.py --mvp
python3 scripts/check-m0-ios.py
python3 scripts/check-ui.py
```

`check-ui.py` 使用隔离 PostgreSQL、真实 App、Hertz 和 Worker，默认新建并清理 iPhone 18 Pro / iOS 27.2 模拟器，需要先在 Xcode 安装对应运行时。三条 UI 用例覆盖完整业务流程、关联对话中新建会话后的发送与冷启动补读，以及模拟器 EventKit 写入回传和合成账号删除。结果和截图附件写入 `.artifacts/current/ui/` 下的 `.xcresult`。

端到端检查中的模型 HTTP 传输、事件匹配及网络故障采用显式测试替身或注入。实际健康传感器、地理围栏后台唤醒和 APNs 真机投递仍需在物理设备验证。

`scripts/go-public` 使用公共 Go 依赖源。Go MVP 检查以确定性模型覆盖业务与恢复。真实模型试验可运行 `python3 scripts/check-live.py`，使用本机配置发送一条合成测试消息。

## Harness

本地开发可使用 harness-devflow 插件。已公开的启动与测试命令可独立执行，验收摘要见 [MVP 进度](docs/mvp-progress.md)。

## 许可证

小皮采用 MIT 许可证，完整条款见 [LICENSE](LICENSE)。
