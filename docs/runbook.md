# 小皮个人部署与恢复

小皮按单服务部署。默认运行一个 Go 进程，负责 HTTP、Eino、任务队列、订阅和投递。交互、共享和控制队列独立领取任务，后台整理使用共享队列的后台工作类别。持久作业、租约和幂等记录由数据库协调。若要增加进程，先在隔离环境验证跨进程取消、作业恢复和维护任务并发。PostgreSQL 保存运行、消息、设备和任务状态。外部依赖包括 Apple 身份验证、个人 DeepSeek 和可选的 APNs。Main 流式回复使用模型返回的增量，并在末尾收到 usage 后结算；中断流按未知用量保留预留。 iOS 使用自有 HTTPS 域名访问服务。可由系统的 TLS 反向代理终止 HTTPS，Go 只监听本地端口。 [DeepSeek Chat Completions](https://api-docs.deepseek.com/api/create-chat-completion/)

## 安装与升级

升级至迁移 017 前先备份并停止旧版本写入。015 为定时计划增加所选星期，016 为目标窗口增加每周检查点，017 为动态分页与展示回执增加索引。旧记录无需回填。先升级服务端，再更新所有关联设备的客户端，旧客户端可能无法读取新频率和离开条件。更新完成后再创建新规则。启动时严格检查迁移清单。回退前暂停新规则，核查迁移后已产生的设备操作和消息，恢复配套数据库快照与旧程序。数据库恢复无法撤回手机已执行的日历变更。

1. 用 `scripts/go-public -C server build -o bin/personal-agent ./cmd/personal-agent` 构建。安装环境将 `server/bin/personal-agent` 作为同一个服务的入口。
2. 用迁移角色执行 `personal-agent migrate`。运行角色需要读取 `schema_migrations`，以及对业务表的 DML、对业务序列的 USAGE。测试夹具额外使用的 TRUNCATE 权限只授予测试角色。
3. 由进程管理器注入 `APPLE_TEAM_ID`、`APPLE_CLIENT_ID`、`APPLE_KEY_ID`、`APPLE_PRIVATE_KEY_FILE`、`DATABASE_URL`、`APP_DATA_KEY`、`DEEPSEEK_API_KEY`、`MODEL_NAME`、`MODEL_INPUT_MICRO_USD_PER_MTOK`、`MODEL_OUTPUT_MICRO_USD_PER_MTOK` 和 `MODEL_RUN_BUDGET_MICRO_USD`，再启动 `personal-agent serve`。价格以每百万 token 的微美元计，运行预算以微美元计。Go 继续监听受保护的地址。iOS 的 HTTPS 入口使用设备信任的证书。
4. 在 Apple Developer 为小皮 App ID 开启 Sign in with Apple，将专用私钥保存在服务器受限目录。iOS 用户通过原生 Apple 授权自动注册。签名安装使用对应团队和 Bundle ID。部署当前版本后，在 Apple Developer 为该 App ID 配置服务器通知 URL `https://你的服务地址/v1/auth/apple/notifications`，验证签名通知能抵达 Go 服务。
5. 检查 `/healthz` 和 `/readyz`，验证进程、数据库迁移名称和摘要。登录后发送一条合成对话并检查最终回复，因为就绪检查范围只涵盖数据库和迁移。启用通知时，再核对投递和展示回执。

## 备份和恢复

- 用 `mkdir -m 700 -p .artifacts/backups` 准备本地备份目录，再执行 `pg_dump --format=custom --file .artifacts/backups/personal-agent.dump "$BACKUP_DB_URL"`。另行保管对应的 `APP_DATA_KEY` 与构建版本。备份和密钥各自放在受保护的位置。
- 恢复到隔离 PostgreSQL 数据库，执行 `pg_restore --exit-on-error --dbname "$RESTORE_DB_URL" .artifacts/backups/personal-agent.dump`。首次启动恢复副本前隔离出站请求，避免历史作业触达实际设备或模型。
- 比较 `schema_migrations`、任务及消息数量，并以对应密钥核对一条可见历史和一个在途 checkpoint。检查尚未开始的作业能够恢复，且完成的日历操作没有重新取得执行许可。实际切换前检查当前设备安装实例，以及故障窗口中的设备执行账本。
- 升级前停止入口接收新任务，等待在途执行结束或保存等待点，关闭 Go 进程后备份。在隔离副本执行迁移和 checkpoint 复读。迁移校验依赖文件摘要，已部署迁移保留原文件。
- 回退前检查目标版本支持当前模式和所有在途 checkpoint。若目标版本无法读取，恢复对应版本的数据库备份，并先核对备份之后已经写入设备的操作。一律保留原 `operation_id` 作对账，避免因还原旧数据库再次发放许可。

## 观察与排查

| 现象 | 核对 |
| --- | --- |
| 服务未就绪 | 检查 PostgreSQL 可连、迁移成功、模式版本匹配 |
| 任务未启动 | 检查用户任务状态、设备授权、配置回执、工作项期限及租约 |
| 日历写入结果不明 | 查原操作的状态、设备账本、来源和争议标记。核对系统日历后登记用户结论 |
| 已写入日历但无法改期或撤销 | 在原 iPhone 和原账号核对。新建时需有完整访问权限并保存可核对的日程标识，且创建结果已回传。事后补授权无法找回缺失的绑定。外部变更或结果不明时，先查系统日历，避免重复写入 |
| 本机已改期或撤销，服务端仍显示写入成功 | 服务端保留创建时的回执。后续变更在原机单独确认，以本机记录和系统日历为准 |
| 离开地点未触发 | 在设备诊断中查看定位授权、家或公司的本机配置和监听回执。仅监听生效后的离开回调会触发，同一规则十分钟内的重复回调会被忽略 |
| Run 已结束但没看到结果 | 先核对 prepared 状态与最终消息记录。发布重试只复用原准备结果 |
| App 没收到通知 | 分别查 APNs 请求结果和客户端补读。用同一会话及消息 ID 对齐，也可通过前台读取确认 |
| 数据删除 | 确认账号停止鉴权、清理作业完成。有保留周期的备份按对应策略销毁 |

调试输出仅分享稳定请求 ID、状态码、版本、时间、耗时及状态迁移。iOS 的能力记录可从验收页面手动导出，内容是系统回调与错误码。保存模型 API 密钥、APNs 签名密钥、真实健康数值和位置在各自权限范围内。

## 本地集中验证

`python3 scripts/check-identity-runtime.py --mvp` 使用临时 PostgreSQL 和确定性模型，覆盖队列、中断恢复与 MVP 业务。 `python3 scripts/check-m0-ios.py` 验证 iOS 身份模块与 Go 服务的本地集成，并构建 App。真机后台行为和 APNs 收件另有验收记录。

## Apple 身份运维

Apple 生产端点固定为 appleid.apple.com。授权码单次兑换，失败后客户端重新发起授权。刷新令牌按用户及用途认证加密。更换 APP_DATA_KEY 前需要按现有数据备份与密钥保管流程处理全部密文。

在 Apple Developer 配置服务端通知地址 `https://你的域名/v1/auth/apple/notifications`。通知地址需要可公网访问的域名、可信 HTTPS 证书及 TLS 1.2 或以上支持，Apple 后台会拒绝公网 IP 通知地址。境内服务器的域名入口先满足适用备案要求，再配置解析和 HTTPS。保存 App ID 后刷新并重新打开通知配置，核对已保存地址，然后验证实际签名通知抵达 Go 服务。

服务端校验签名、受众及事件时间，处理授权撤销和 Apple 账号删除。普通小皮退出撤销当前小皮会话及设备，账号删除则立即阻断执行，并通过现有控制任务撤销 Apple 令牌及擦除数据。Apple 外部调用失败时保留必要密文，检查控制任务状态及配置后恢复处理。

初次部署时对空数据库运行当前程序的全部嵌入迁移。验证备份恢复时使用同一版本及原加密密钥。
