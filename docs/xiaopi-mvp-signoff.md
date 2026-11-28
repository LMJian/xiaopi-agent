# 小皮 MVP 签核清单

2026-11-28。本清单供确认现有 MVP 的接口、存储及使用边界。Go 以一个进程运行 Hertz、Eino、持久队列、权限、订阅和投递，PostgreSQL 保存业务状态。iOS 调用本仓的 HTTP 契约。

本轮用固定的 Go 接收者类型区分同名方法，并将单设备的 OpenAPI 路径统一为 `/v1/devices/{id}`。该路径上的 GET 保留原查询语义，DELETE 使用用户凭证，撤销提交后返回 `204`，响应体为空。此前已批准的 D02 及 `002_identity_runtime.sql` 与批准时的文件一致。本清单只请求确认其后的 MVP 范围，另记录已明确指定的 `204`。 [D02](../contracts/D02.md)

## 待确认的接口

下表使用 `/v1` 下的相对路径。用户接口使用用户会话和归属校验。设备接口仅接受目标设备的短期凭证。

| 编号 | 接口 | 请求、结果和恢复 |
| --- | --- | --- |
| A | `POST/GET /conversations`、`GET /conversations/{id}`、`POST /conversations/{id}/messages`、`GET /conversations/{id}/events`、`GET /conversations/{id}/messages/{message_id}`、`DELETE /conversations/{id}/history` | `client_message_id` 幂等发信，`202` 返回用户消息和 Run。快照与事件按会话游标补读，单条补读保持全量游标。SSE 使用有限回放批次，客户端收到后同步快照。清除历史使用 `expected_context_version`、`up_to_seq` 和幂等键，阻止旧快照和来源记忆恢复，保留独立任务。 |
| B | `GET/POST /tasks`、`GET/PATCH /tasks/{id}`、`POST /tasks/{id}/occurrences/{occurrence_id}/retry`、`POST /runs/{run_id}/cancel` | 直接创建范围为绑定原设备和规则的条件提醒。PATCH 支持暂停、恢复、取消与受限编辑，编辑可更新指令或缩短期限及迟到窗口。发布重试复用原执行，操作处于 `unknown` 或有争议时禁止重写。计算重试限仍有效的失败事件提醒。Run 取消继续使用 D02 的版本契约，并撤销对应的等待审批和未开始的日历命令。 |
| C | `GET /approvals`、`POST /approvals/{id}/decision`、`GET /operations/{id}`、`POST /operations/{id}/resolution`、`GET /devices/{id}/commands`、`POST /devices/{id}/commands/{command_id}/start`、`POST /devices/{id}/commands/{command_id}/result` | 审批响应可带动作、目标设备和已核对参数。原设备用 `operation_id` 与参数摘要领取一次许可，重试沿用原操作。丢失结果保留 `unknown`，用户可登记已执行、未执行或无法确认，冲突保留争议。命令收件箱当前只取至多 32 条有效命令，OpenAPI 已声明的 `cursor` 尚未参与分页。 |
| D | `GET /memories`、`PATCH/DELETE /memories/{id}`、`GET /grants`、`DELETE /grants/{id}` | 记忆确认、纠正、删除及主动授权撤回使用版本和幂等键。两个 DELETE 均用 `VersionedCommand`，只需 `expected_version` 和 `idempotency_key`。删除单条记忆保留来源聊天。撤回主动授权清理旧候选，保留用户另行确认的提醒。 |
| E | `GET /devices/{id}/listeners`、`POST /devices/{id}/listeners/receipts`、`POST /devices/{id}/events` | 按配置版本拉取增量或快照。端侧回执确认有效监听。事件保留发生时的配置版本，`202` 给出逐项结果。早到事件等有效回执，扇出按订阅代次去重。健康或定位数据仅在端侧计算匹配。 |
| F | `GET /proactive-topics`、`PATCH /proactive-topics/{topic_key}`、`POST /proactive-topics/{topic_key}/feedback` | 只启用 `task-review`。设置包含是否开启、只读数据范围、时区、冷却和静默时段。建议经只读复核后才可以发布。反馈关联已发布的候选和消息。 |
| G | `PATCH /devices/{id}/notification-token`、`POST /devices/{id}/message-receipts` | 设备登记通知 token 和环境。通知携带定位标识，iOS 通过鉴权接口读取持久结果。`stored` 和 `displayed` 分别幂等确认。消息提交与 APNs 投递分别记录。 |

共享 Schema 有四组增量，字段均为可选。严格校验器需要随契约更新。

- `MessageEnvelope` 新增 `candidate_id`，关联主动建议反馈。
- `Approval` 新增 `action`、`arguments`、`origin_device_id`，供审批前核对。
- `Task` 新增 `instruction`、`listener_state`、`latest_occurrence_id`、`publication_state`、`operation_state`、`disputed`，供列表分别呈现执行和发布。
- `Topic` 新增 `time_zone`、`quiet_start`、`quiet_end`、`cooldown_seconds`，供客户端回读设置。

确认项包括有限 SSE 回放、条件提醒限定范围、发布与计算重试限制、单一主动主题，以及设备命令收件箱暂不分页。涉及这些限制的客户端按现有能力接入，扩展前再修订对应契约。 [OpenAPI](../contracts/openapi.json) · [共享 Schema](../contracts/mvp-v1.schema.json)

## 待确认的 PostgreSQL 迁移

| 迁移 | 新增或变更的存储 | 约束与恢复 |
| --- | --- | --- |
| `003_product.sql` | `conversations`、`conversation_runs`、`messages`、`conversation_events`、`prepared_outputs`、`product_commands`、`tasks`、`task_occurrences` | 会话内客户端消息 ID 和事件顺序唯一。同一 Run 只提交一条助理回复。任务实例按触发版本和窗口去重。消息或发布失败可凭持久结果恢复。 |
| `004_permissions.sql` | `tool_operations`、`approvals`、`device_commands` | 同一操作只有一份审批和一条设备命令。操作保存参数摘要、授权及设备版本、结果来源、版本和争议状态。已开始未定的写入保留 `unknown`。 |
| `005_memory.sql` | 给 `user_control`、`conversation_runs` 加 `memory_epoch`，新增 `memories` 和 `context_manifests` | 一个来源消息最多产生一条记忆记录。Main 与主动 Agent 记录实际引用的记忆版本。删除或纠正提升代次，使旧恢复结果失效。 |
| `006_subscriptions.sql` | `conversation_runs` 增加 Occurrence 和任务版本。设备增加监听版本、回执序号及摘要。新增 `watches`、`subscriptions`、`listener_configs`、`events`、`event_dispatches` | Watch 可共享。订阅按代次恢复。事件按设备和事件 ID 去重，扇出按事件、订阅及代次去重。回执暂未生效时保留待处理记录。 |
| `007_delivery.sql` | `notification_token_version`、`notification_tokens`、`notifications`、`message_receipts`、`topic_settings`、`candidates`、`review_decisions`、`run_drafts`、`draft_fragments`，以及 `tool_operations.resolution_note` | 按 token 版本投递，回执按设备、消息、版本和阶段去重。草稿按 Run、草稿版本和片段顺序恢复。主题候选按 Run 唯一，复核按轮次记录。 |

先备份 PostgreSQL 和对应的加密密钥，再按顺序执行迁移，使用对应版本启动服务。旧程序的模式校验拒绝直接读取升级后的库。回退应恢复对应备份，并核对备份后可能完成的设备操作。隔离数据库已通过备份恢复和在途 checkpoint 复验，真实跨版本回退待演练。消息回执有 90 天清理，其他数据保留与清理细节继续以现有运行代码和已验记录为准。 [迁移目录](../server/internal/store/migrations) · [运行手册](runbook.md) · [验收台账](mvp-progress.md)

## 确认方式

请确认采用上表 A–G 的当前接口及 MVP 限制，以及迁移 003–007。真机、iOS 17 和 APNs 真实投递在本次确认和运行验证范围之外。Harness 在确认后还会校验同一份扫描，并继续最终审查。
