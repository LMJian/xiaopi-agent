# M0 开发进度与验收边界

2026-11-28，m0-identity-runtime；基线22b9a02，当前main，单Hertz业务进程 + PostgreSQL，未发布/部署。按用户已确认D02实施，未复制公司代码或接入公司基础设施。

| 任务 | 当前实现 | 验收入口 |
| --- | --- | --- |
| D01/G01（保留） | 共享Schema/OpenAPI，serve/migrate，配置与健康检查；迁移001保持原样，002增量 | contracts、m0-runtime |
| G02 | 本地create-user；Argon2id/账号锁定；用户会话、Ed25519单次挑战、设备短凭证轮换；会话注销、设备撤销、账号异步清理 | identity-runtime 的 HTTP/真实PG身份场景 |
| G03 | jobs/lease fencing、每用户2计算槽、独立control、稳定aggregate运行槽、deadline/attempt上限、等待preparing/ready与早到signal、恢复扫描 | identity-runtime 并发16次领取、旧lease拒绝、控制推进、等待恢复与撤销 |
| G04 | Eino v0.9.23真实Runner/FencedStore，Profile版本固定；共享预算预留/usage幂等结算/unknown保留；取消与迟到结果隔离 | identity-runtime 的跨OS进程SDK恢复、预算竞争及取消；live-budget 单独真实API |
| 后续业务 | Main、Task.active_run_id、工具/审批业务账本和消息展示尚未实现 | G05、G06 和 I03 为下一批交付 |

详细验收结果由Harness当前任务的命令回执与验收台账保存；本地测试入口和结果如下。只把实际通过的执行记录作为证据，测试文件存在或无DB时的skip不算验收。

- `python3 scripts/check-identity-runtime.py`：隔离真实PG17、DML测试角色，真实Hertz HTTP；身份/签名/轮换/注销、并发领取和租约回收、共享预算、等待/取消、进程退出窗口、损坏状态隔离；`go test -race`。外部LLM在故障场景中使用确定性替身，SDK与数据库真实。
- `python3 scripts/check-identity-runtime.py --live`：单独隔离PG，经BudgetedModel + Eino Runner调用个人DeepSeek；合成M0_OK、最多一次请求/32输出token，断言usage已结算、预留为0；测试费率不是供应商账单报价。读取ignored `.env.local`，不输出密钥/请求正文。
- `python3 scripts/check-m0.py`：保留首批实验回归、双迁移/校验和、空库与PG不可用的readiness、原始SDK恢复/幂等、scope/key/version/corruption、正常关闭。新集成用独立check负责，避免重复执行。
- `scripts/go-public -C server test ./internal/contracts`：全部共享schema编译、正反例与OpenAPI引用检查。

运行时模块：app校验HTTP与凭证；auth管理账号/设备及撤销；jobs只调度受控handler与心跳/取消；agent.Runtime在同一个PG事务协调Run、jobs、wait、slot、budget；checkpoint提供租户/Run/Profile/SDK绑定的加密存储。没有第二个业务服务。当前serve只注册account_erase控制handler；没有公开Run创建或原始signal后门。测试从内部Runtime驱动合成Profile；真正Main Profile将在G05注册。

异常恢复边界：checkpoint落库但ready未提交时，过期计算job不能抢先重跑，恢复器先补齐ready；相同signal只派发一个resume。无法确认模型是否已计费时保留预留、停止该逻辑步骤自动重发；迟到usage仅结算费用，不能恢复已取消/删除Run或回复正文。支持一个未决工具中断，不支持的并行中断明确失败。外部副作用恰好一次、真机后台必达、APNs及App展示均未在M0验证。

本地结果保存在`.artifacts/current/identity-runtime-results.json`、`identity-runtime-tests.log`、`live-budget-results.json`和`m0-results.json`；Harness保留不可变副本和实际命令回执。临时PG、测试密码、设备私钥均为合成临时数据。运行角色只需DML；测试的TRUNCATE仅用于临时集群重置，不授予生产角色。

历史首批证据见Harness m0-foundation与基线commit22b9a02：当时仅D01/G01及G04恢复可行性实验，不把旧状态描述作为本轮完成结果。

## iOS I01/I02

已接入 SwiftUI、G02 登录和设备注册、Keychain 与短凭证续发，并增加真机能力探针。I01 的 Swift/G02 联调使用真实服务与隔离数据库，凭证存储由测试替身提供。I02 需签名上机后验证 HealthKit 后台回调、地理围栏、EventKit 实际写入和 APNs 注册。最低版本 iOS 17 的实际行为仍需对应真机。 [验收记录](m0-ios-acceptance.md)


iPhone 17 Pro（iOS 27.2）的独立验收包已用个人 Team 签名，含 HealthKit 和后台投递 entitlement。APNs 描述文件申请受当前 Personal Team 能力限制，需支持 Push Notifications 的个人 Team。设备在用户确认开发者信任后已成功运行。iOS 27.2 真机完成真实 G02 登录与设备注册，已观察到 HealthKit 读取、后台投递登记与前台观察回调。App 冷启动从真实 Keychain 恢复相同设备身份。定位已取得始终允许并登记围栏，EventKit 写入已在系统日历核对。13:38 左右添加测试步数后，13:43:22 从后台读回日志未观察到新增 HealthKit 回调。实际出入围栏和权限拒绝路径继续待验。iOS 17 真机单独列为待验。 [签名与真机验收记录](m0-iphone17pro-acceptance.md)


## MVP 整体进度

截至 2026-11-28，按 [MVP 开发计划](design/mvp-plan.md) 的任务数等权计，开发已覆盖 7/32（约 22%）。完整阶段验收已覆盖 D01、G01—G04，共 5/32（约 16%）。任务数比例用于说明范围，工作量和剩余时间需要另外估算。

| 范围 | 已实现 | 验收与剩余范围 |
| --- | --- | --- |
| 共享契约 | D01，1/1 | 通过 |
| Go 服务端 | G01—G04，4/18（约 22%） | 基础和运行时通过本地验收，G05—G18 业务能力待开发 |
| iOS | I01 骨架与身份、I02 能力探针，2/13（约 15%） | 部分真机场景通过，I02 后台及设备条件尚待收口，I03—I13 待开发 |

M0 的实现已落地，完整真机验收仍在进行。M1—M6 尚未交付。下一批 M1 由 G05/G06 和 I03 组成，目标是 iPhone 能发文字、收到 Main Agent 的回复，并在断线后补读。
