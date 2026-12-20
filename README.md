# 小皮

小皮是一款可自托管的 iPhone 个人助理。你可以在对话里安排日程、设置定时或设备条件提醒，并在任务页查看执行结果。这个仓库包含 SwiftUI 客户端、一个使用 Hertz 和 Eino 的 Go 服务，以及客户端与服务端的共享契约。服务使用 PostgreSQL 保存账号、任务和消息等业务数据。

使用 Apple 登录后，小皮会注册当前 iPhone。日历操作经你确认后，可在原 iPhone 上写入系统日历，回传结果可以在小皮里查看。定时提醒由服务端调度。步数、到家、离开地点、训练与主睡眠结束由 iPhone 判断，上报命中后由服务端生成提醒。验收范围见 [MVP 进度](docs/mvp-progress.md)。

- [技术方案](docs/design/harness-v0.3.md)与 [MVP 开发计划](docs/design/mvp-plan.md)
- [D01](contracts/D01.md)、[D02](contracts/D02.md)、[JSON Schema](contracts/mvp-v1.schema.json)与 [OpenAPI](contracts/openapi.json)
- [部署与恢复](docs/runbook.md)和 [iOS 构建](ios/README.md)

## 功能入口

客户端提供四个业务入口。

- **对话**支持流式回复、取消、离线待发和重连补读。回复失败可从原消息重试或同步。日程信息不全时，可以在原对话补充，再编辑、确认并写入日历。从今日概览查看日程、步数、提醒和空档，或在对话菜单查明日空档。历史会话可搜索已加载的标题、预览及当前对话消息，点击消息回到原文。回复下方可以回查当时提供的偏好。
- **任务**按进行中、已暂停和已结束筛选。可以创建单次、每天、工作日及每周自选日期的提醒。设备提醒支持步数、到家、离开家或公司、训练和主睡眠结束。左上角的执行动态可按状态查看小皮正在做的事，回到原对话、任务或审批。任务详情提供编辑、暂停、恢复和结果核对。“需要你处理”合并待确认、待补充、待回传与待核对的操作。提醒详情可自查规则同步、触发和发布状态。四周目标可逐周调整检查点。达标只计手动记录，提醒发布与日历写入单独展示。
- **建议**展示基于授权任务和已确认偏好的任务回顾。点“接着问”可以引用建议并编辑问题，发送前可以移除引用。可以查看相关对话、反馈，并设置授权范围、频率与静默时段。在设置中试运行已保存的规则，可以查看筛选原因，不会发送建议。
- **我的**可以按主题查看个人画像，逐条核对来源、对照修改前后的偏好。支持按主题词查找已加载的记忆，确认、编辑和删除记忆，查看来源并导出已确认记忆为 Markdown。这里也可以管理账号、隐私授权及健康、定位、日历和通知相关能力。

### 在原 iPhone 改期或撤销日程

如果希望后续修改，请在写入前选择“允许后续改期与撤销”，授予完整日历访问。对于新建并回传成功、能唯一核对的单次日程，在原对话或审批与设备页点“改期或撤销”，预览后再次确认。外部已修改、权限不足或结果不明时，请到系统日历核对。日程关联和后续变更仅保留在这台手机。

### 整理多段对话

在“对话 → 历史会话 → 整理对话”中选一至三个普通对话，写下整理要求。小皮会读取每段对话当时最新的六条消息，每条最多取 400 字，后台生成独立的整理对话。可以离开页面继续聊天，也可以回到这份整理里补充要求。补问沿用原来的来源范围。清除任一来源的历史会同时清除关联的整理历史。

### 稍后确认

有效期足够时，可以点“1 分钟后提醒我”。这台 iPhone 会在通知权限和静默设置允许时安排一次本地提醒。再次设置会替换上一次。审批截止时间不变。若在其他设备上已经处理，收到提示时打开小皮会重新核对状态。

## 界面预览

截图来自提交 `0f72051` 的 App，在 iPhone 18 Pro（iOS 27.0）模拟器上使用合成账号和示例数据采集。模型回复由确定性测试替身提供。

| 日历写入与回传 | 步数提醒 |
| --- | --- |
| <a href="docs/screenshots/calendar-result.png"><img src="docs/screenshots/calendar-result.png" width="240" alt="审批与设备页面展示已写入并回传的日历操作"></a> | <a href="docs/screenshots/task-detail.png"><img src="docs/screenshots/task-detail.png" width="240" alt="任务详情展示步数提醒的触发和展示状态"></a> |

步数提醒的主状态展示执行和设备展示结果。「提醒条件」中的设备诊断提供本机读取与上报明细。

| 任务回顾 | 记忆管理 |
| --- | --- |
| <a href="docs/screenshots/suggestions.png"><img src="docs/screenshots/suggestions.png" width="240" alt="建议页展示已发布的任务回顾、设置与反馈入口"></a> | <a href="docs/screenshots/memory.png"><img src="docs/screenshots/memory.png" width="240" alt="记忆页展示已确认偏好、查看来源与导出入口"></a> |

## 在本地启动

需要 Go 1.26。本地示例使用 PostgreSQL 17，可以用 Docker Compose 启动，也可以复用现有 PostgreSQL。iOS 构建另需 macOS 和 Xcode。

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

启动前，在 Apple Developer 为小皮 App ID 开启 Sign in with Apple 并创建专用私钥，把 `APPLE_TEAM_ID`、`APPLE_CLIENT_ID`、`APPLE_KEY_ID` 和 `APPLE_PRIVATE_KEY_FILE` 填入 `.env.local`。私钥文件使用受限权限保存。

```sh
docker compose --env-file .env.local up -d postgres
docker compose --env-file .env.local exec -T postgres pg_isready -U personal_agent -d personal_agent
set -a; . ./.env.local; set +a
./scripts/go-public -C server build -o bin/personal-agent ./cmd/personal-agent
server/bin/personal-agent migrate
server/bin/personal-agent serve
```

等 `pg_isready` 显示数据库接受连接后再执行迁移。上述命令使用 Bash 或 Zsh。在另一个终端查看服务状态。

```sh
curl -fsS http://127.0.0.1:8080/healthz
curl -fsS http://127.0.0.1:8080/readyz
```

`/readyz` 检查数据库可用性，并核对迁移账本中的名称和摘要是否匹配当前程序。要使用对话和主动建议，另在 `.env.local` 配置 `DEEPSEEK_API_KEY`、模型名、输入价格、输出价格及单 Run 预算，并在重启前重新载入。参数单位和部署账号见 [运行手册](docs/runbook.md)。

iOS 模拟器的 Debug 包可以连接 `http://127.0.0.1:8080`。真机使用设备信任的 HTTPS 服务地址和 Apple 登录，首次登录会自动创建账号。签名与连接要求见 [iOS 构建](ios/README.md)。

## 本地验证

安装 Python 3 和 PostgreSQL 17 的命令行工具。macOS 可以安装 `postgresql@17`，也可以用 `PG_BIN` 指向包含 `initdb`、`postgres` 和 `psql` 的目录。以下脚本各自启动临时数据库，退出时清理。

```sh
python3 scripts/check-m0.py
python3 scripts/check-identity-runtime.py --mvp
python3 scripts/check-m0-ios.py
python3 scripts/check-ui.py
```

`check-ui.py` 启动隔离 PostgreSQL、Go 服务与真实 App，默认创建临时 iPhone 模拟器并在测试结束后清理。用例覆盖消息恢复、原对话补全和编辑日程、EventKit 写入回传、步数事件重试、新增的定时和健康完成提醒、目标进展、明日空档、记忆来源和导出、深色模式与 VoiceOver 等场景。模型、步数样本和指定网络故障由测试控制。结果和截图附件保存在 `.artifacts/current/ui/` 下的 `.xcresult` 中。

开发机上的 iPhone 17 Pro 真机验收已确认系统日历写入结果回传，以及步数达标后提醒在 App 内展示。HealthKit 后台唤醒、实地围栏和 APNs 网络投递仍待单独验证。 [真机验收记录](docs/mvp-iphone17pro-acceptance.md)

`scripts/go-public` 使用公共 Go 依赖源。Go MVP 检查以确定性模型覆盖业务与恢复。真实模型试验可运行 `python3 scripts/check-live.py`，使用本机配置发送一条合成测试消息。

## Harness

本地开发可使用 harness-devflow 插件。已公开的启动与测试命令可独立执行，验收摘要见 [MVP 进度](docs/mvp-progress.md)。

## 许可证

小皮采用 MIT 许可证，完整条款见 [LICENSE](LICENSE)。
