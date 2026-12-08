# 小皮下一迭代技术方案

2026-12-01 · 当前实现契约 · 基线 `main@fb2f7d8` 及当前工作区 · 按本轮代码验证

本方案统一覆盖观测、前台容量压测、主动建议去重、Main 上下文裁剪、任务详情与续办、任务时间线、记忆来源、只读长期目标及 Markdown 导出。按用户体验优先级逐段交付，最终只有本技术方案和[开发计划](xiaopi-next-iteration-plan.md)两份迭代文档。

当前代码已提供四入口 UI、任务详情查询和原生详情页、条件提醒编辑、失败提醒重算、发布重试及相关对话跳转。本轮在这些入口上增量扩展，实施与验收均保留这些业务能力。既有 UI 改造与本轮新增能力分别记录验证结果。

继续使用 **一个 Go 服务、一个进程**：Hertz、Eino、Jobs、Permissions、Memory、Goal 和 Delivery 是内部 Go 模块；PostgreSQL 保存业务事实，iOS 使用公开系统能力。容量隔离只是现有队列的进程内调度，不增加服务、容器、公司 SDK、内部消息或配置平台。现有 MVP 的结果见[验收记录](../mvp-progress.md)，新增能力沿用已批准方案，本轮统一为当前实现。

本文只定义小皮自己的职责、契约和恢复机制，不记录其他组织的私有项目名称、内部路径、协议或调研材料。实现依据是本仓代码与公开组件接口，运行所需账号和第三方能力由项目自行申请。

例如，用户从任务页打开日历事项，看到「等待审批」，接着说「改到明晚」。服务端在原有效期内保留 Task ID，作废旧提案并澄清具体日期、起止时间和时区。用户补充完整后生成新审批。时间线展示真实的修改、审批、执行与发布事实，用户点开记忆来源时只读取当前仍可见的原消息。只读周回顾随后按四个周期推进。记忆导出最后交付，文件只含生成时已确认的记忆，用户主动选择分享。

## 改动范围、优先级与依赖

| 顺序 | 模块和变化 | 前置与完成信号 |
| --- | --- | --- |
| A | 入口、Jobs、模型和 Delivery 接入分阶段观测；增加前台容量压测 | 按第2节固定策略核验排队、首段、控制响应与后台进度 |
| B | Proactive 去重、Main 确定性上下文裁剪 | 观测及容量决策完成；相同证据不重复推送，长对话恢复路径通过 |
| C | Task、Permissions、Main 和 iOS 任务详情与续办 | B通过后补稳定的任务、尝试和操作关联；旧审批不能执行新提案 |
| D | Task 时间线与 Memory 来源查看 | 先完成C，再让用户检查下一步和记忆依据；时间线只显示实际持久事实 |
| E | Goal 的四周只读回顾 | 原生入口直接可用，只读处理器只读取获准事实 |
| F | Memory Markdown 导出 | 复用来源权限；功能只依赖Memory，排在E之后是交付优先级，不是模块耦合 |

容量使用第2节的固定调度策略，按既定负载与门槛复测。具体任务依赖与验收 ID 见开发计划。

| 内部模块 | 权威事实与依赖 |
| --- | --- |
| Task | Task、Occurrence及用户可做动作的投影；不从模型解释或时间线推导执行成功 |
| Permissions、Runtime | Permissions持有审批、设备许可和Operation结果；Runtime持有Run、等待、检查点与租约。各模块在用户控制行下修改自己的事实，Task只引用这些事实 |
| Jobs、Main、Proactive | 持久调度、模型工作、上下文。分类和容量由可信入口决定，客户端不能自报高优先级 |
| Timeline | 读取当前Task详情和各业务模块在本事务写入的有限事件；不能驱动操作执行 |
| Memory | 当前记忆与原始来源的权限读取、纠正、撤销及有界导出，仍以PostgreSQL为权威来源 |
| Goal | 长期只读授权、周期调度与终态；不调用模型或工具，不修改Task执行事实 |
| Delivery | 待发布结果、消息及通知工作项；原子复核来源、授权与业务版本。发布失败不重做外部操作，通知受理不代表已展示 |
| iOS | 任务详情、时间线、来源、目标及分享。账号切换清理缓存；存储回执和展示回执分别提交 |

```mermaid
flowchart TB
    I["iOS"] --> H["同一Go服务：Hertz入口"]
    subgraph S["单进程内模块调用"]
        H --> T["Task / Permissions"]
        H --> M["Memory来源与导出"]
        H --> L["Timeline查询"]
        J["Jobs：交互与后台调度"] --> A["Eino Main / Proactive"]
        T --> J
        J --> G["Goal只读处理器"]
        A --> D["Delivery"]
        G --> D
        T --> Q["业务事务与时间线写入"]
        D --> Q
        L --> Q
    end
    Q --> P[("PostgreSQL")]
    J --> P
    M --> P
    D -->|SSE、补读与APNs| I
```

图中均为同一服务内的逻辑模块，网络入口只有现有 Hertz；Timeline 写入函数接受现有事务，不向外发事件来拼接另一个写事务。

```mermaid
sequenceDiagram
    participant I as iOS
    participant H as Hertz
    participant T as Task与Permissions
    participant J as Jobs与Main
    participant D as Delivery
    participant P as PostgreSQL
    I->>H: 读取任务详情与时间线
    H->>T: 当前账号与任务归属校验
    T->>P: 查询当前尝试、操作、消息与时间线
    I->>H: revise及任务、尝试、操作版本
    H->>T: 原子续办命令
    T->>P: 作废旧审批、保留Task、创建新尝试与工作项
    J->>P: 领取新Run
    J->>T: 生成新日历提案与审批
    T->>P: 同事务保存操作与业务时间线事件
    I->>H: 审批决定
    H->>T: 校验当前提案、版本与审批
    I->>H: 设备Start请求执行许可
    H->>T: 原子校验并领取一次性许可
    I->>I: 按许可执行端侧操作
    I->>H: 回传原Operation结果
    H->>T: 校验许可与版本并记录实际结果
    T->>P: 保存操作结果与时间线事件
    J->>D: 准备发布原结果
    D->>P: 同事务提交消息、发布事实与时间线事件
    I->>H: 补读结果，分别回报存储与展示
    H->>P: 原子保存回执及对应时间线事件
```

前台消息即使能快速返回202，也可能排队等待模型槽；因此容量验收必须看到首段有效草稿，不能只测HTTP受理。

## 1. 分阶段观测

保留当前状态机，把阶段事件写入服务的结构化日志。事件由掌握对应事实的模块发出，数据库提交与 iOS 回执仍是业务事实来源。关联字段在相应阶段携带 `request_id`、`run_id`、`job_id`、`message_id`，缺少的字段省略。主动调度允许无 HTTP 请求 ID。事件记录 UTC 时间及同进程阶段耗时，跨重启按已提交事件关联。

| 事件 | 责任模块与写出时点 |
| --- | --- |
| `run_queued`、`job_claimed` | 入口或调度提交事务后记录 Run。Worker 在领取事务提交后记录阶段和尝试次数 |
| `model_started`、`model_finished` | 实际发起模型请求时记录阶段、轮次和结果。命中持久化模型结果时记录 `reused`，可区分实际请求次数 |
| `draft_first_committed` | 每个 `run_id + draft_version` 的首段非空草稿在事务提交后记录一次。工具参数和占位文本不计入 |
| `publication_committed`、`publication_suppressed` | Delivery 在发布事务提交后记录。Worker 单独记录执行失败、重试、过期或丢失租约 |
| `notification_finished`、`receipt_recorded` | 通知适配器记录渠道受理、失败或跳过。回执 API 仅在首次成功插入后记录 `stored` 或 `displayed` |

发布失败时保留模型执行的成功结果，由原发布任务重试。通道受理、App 已存储、App 已展示是三个独立信号。没有回执时只报告暂无回执，不能由此推断手机未读。服务崩溃可能让提交后的诊断日志缺失，可用原数据库状态还原结果。日志写入问题不参与发布、审批或重试决策。

复用现有 `slog` 输出，按阶段、结果和有限原因枚举筛查。日志只记录关联 ID、计数、大小和耗时。无正文、模型提示词、工具参数、健康或位置数据。仪表盘聚合时不拿实例 ID 做维度。观测路径新增业务写入为 0，首段草稿用现有 `fragment_seq=1` 判断，回执关联通过原归属查询一并取得 `source_run_id`。每轮模型最多两条起止事件，每个草稿版本最多一条首段事件。该限制指单次正常执行路径，不能当作跨崩溃的日志恰好一次保证；对比与统计按业务ID、版本和阶段去重。数据库事实仍用于补足诊断日志缺失。

代码入口为 [应用装配](../../server/internal/app/server.go)、[Jobs](../../server/internal/jobs/workers.go)、[模型适配器](../../server/internal/product/model.go)、[草稿提交](../../server/internal/product/drafts.go)、[发布](../../server/internal/product/delivery.go) 和 [回执](../../server/internal/product/notifications.go)。

## 2. 前台执行容量与固定调度策略

Jobs 固定启动一个交互保留循环、一个后台优先共享循环和一个 control 循环。Main 与明确的用户续办进入交互分类，其余计算任务进入后台分类。观测分别记录排队、实际模型耗时、首段有效草稿和最终发布。

压测使用同一台机器、数据库与固定模型替身，固定每次模型输出延迟2秒；模型本身不参与效果评估。预热后分别记录空载和后台积压持续争用共享槽时的30条交互样本，使用两个测试账号，避免把单用户业务执行槽限制误判为全局Worker容量。另验证同账号既有计算预算仍生效。保留排队、首段草稿、错误率、后台完成间隔和控制接口响应，客户端观测用同一测试进程的单调时钟，不直接相减设备与服务器时间。

| 判定项 | 初始提案门槛与动作 |
| --- | --- |
| 交互排队 | 负载下p95不超过`max(500ms, 空载p95×2)` |
| 首段有效草稿 | 负载下p95相对空载增加不超过1秒；排除占位文本和工具参数 |
| 控制与正确性 | 取消/审批接口p95不超过500ms；容量新增错误、越权与重复写操作均为0 |
| 后台进度 | 容量修正后后台完成间隔p95不超过同负载修正前的2倍，无等待超出Run deadline的饥饿 |

容量门槛由本轮固定负载测试核验，历史容量实验只作为先前选型依据。出现失败时定位数据库、模型和领取链路，保持既定 Worker 数量与验收预算。

两个 agent 执行循环分别领取交互工作和后台优先的共享工作，control 循环独立执行。interactive/background 分类由可信入口写入 jobs.payload，恢复工作继承原分类。分类过滤在 SQL LIMIT 前执行，并在领取事务内复核。Main 对话及用户续办属于 interactive，事件、主动主题和只读目标属于 background。

领取受数据库租约、单用户计算预算和 Task 业务槽约束，分类不能绕过上限。所有 agent Job 必须带有可信分类，重试保留 Job 身份、原截止时间与尝试预算。

## 3. 主动建议去重

只对主动「任务回顾」生效。仍用当前授权范围读取最多 5 条完成任务和 4 条已确认记忆。证据读取返回模型可用文本以及实际纳入的有类型引用。每项引用包含类型、对象 ID 与版本。完成任务用当前完成任务的 ID 和 `tasks.version`，记忆用 ID 和 `memories.version`。按类型及 ID 排序，采用固定字段顺序编码 JSON 数组 `["v1", [[type, id, version], ...]]`，对 UTF-8 字节计算 SHA-256，得到 32 字节 `evidence_digest`。同一内容的排列变化、调度时间变化或改写措辞都不会改变摘要。编辑记忆或完成新的任务可产生新证据。

选择器先固定入选集合，再编码摘要。任务与记忆各自在原授权和可见性条件下按 `created_at DESC, id DESC` 排序，分别在 SQL 中取前 5 条和前 4 条。沿用正文 UTF-8 字节预算 16000，先按查询次序纳入任务，再纳入记忆，单项上限分别为 4096 和 2048 字节。超过单项或剩余预算的对象跳过，引用仅包含实际纳入的对象。模型前、延迟复核及发布复核共用这一确定性选择器。相同创建时间的边界记录也按 ID 确定取舍。

1. **提案前。** 原调度分配 Run 和发生实例。Agent 校验用户、主题和证据版本后，先查同一主题的有效发布记录。命中时沿静默成功路径结束，不消耗模型预算。证据为空也静默，两者用不同诊断原因。
2. **保存与复核。** 未命中才调用模型。候选始终持久化证据摘要，延迟复核和恢复重新核对当前证据。证据变更时终止待发候选并释放槽位，按正常调度评估新证据。pending_review、reviewing 和 deferred 均受相同规则管理。
3. **发布。** 在现有发布事务中，先沿用授权、任务版本、会话版本、记忆版本、静默时段和期限检查。候选在相同的事务内用同一选择器重算必需的 32 字节证据摘要，读取复核所需的授权事实，省去记忆清单的重复写入。证据仍一致时才尝试同主题发布占位。证据变更或命中未过期的记录均走静默分支，抑制候选和待发布结果，用当前 Run ID 释放任务槽并结束本次发生实例。新增或续用过期记录后，才在同一事务提交最终消息、消息事件和通知工作项。事务回滚会一并撤回占位。提交后通知失败仍只重试通知。查重或证据读取失败按照所在阶段的现有错误路径处理。禁止将读错当作未命中。

### PostgreSQL 增量契约

| 对象 | 提案 |
| --- | --- |
| `candidates.evidence_digest` | 必需 bytea，恰好 32 字节，创建候选时固定，复核和发布前重新验证 |
| `proactive_evidence_publications` | `user_id uuid`、`task_id uuid`、`evidence_digest bytea`、`expires_at timestamptz` 均必填。主键为前三列，`(user_id,task_id)` 外键绑定任务归属，`expires_at` 有扫描索引 |
| 写入与过期 | 同一发布事务用主键插入，冲突时只允许替换过期行。新记录有效 30 天。读路径按 `expires_at > now()` 判定 |
| 清理和删除 | 复用 Maintenance，每次最多清理 100 条过期记录，使用过期索引。账号擦除移除新增记录并清空该账号候选摘要。清除对话继续按原策略保留独立任务；去重记录只保留证据摘要，按原期限过期 |

记录粒度是成功发布的一批证据。仍沿用主题冷却、静默时段和授权。当前最短冷却两小时，持续在最短间隔发布时，每个主题 30 天约 360 条有效记录。这是按机制计算的上界量级，运行中验证清理积压。每次候选前最多一次去重主键查询。发布事务最多增加两次已授权的证据查询和一次条件写入。只要有新证据，仍可进入正常复核。去重窗口结束后，相同证据可重新评估。

008_proactive_evidence.sql 定义候选摘要及去重记录。所有候选均经过证据验证与去重，发布事务原子写入去重记录、消息与通知。运行角色拥有对应表权限，Ready 与验证脚本统一检查当前 schema。

代码入口为 [主题与复核](../../server/internal/product/proactive.go)、[发布事务](../../server/internal/product/delivery.go)、[清理](../../server/internal/product/maintenance.go) 和 [迁移及就绪检查](../../server/internal/store/store.go)。

## 4. Main 上下文裁剪

当前 Main 取本条输入与最近 16 条可见消息，并按正文的约 24 KB 窗口截断。本阶段改为出发前构造有序模型输入。上下文是每轮对话临时组装的模型输入，长期记忆仍由现有候选、确认和撤销流程管理。

| 优先级 | 输入与选择方法 |
| --- | --- |
| 1. 必需 | 保留静态系统指令、现有工具清单、本条用户输入全文和服务器确认的输入时间。本条输入仍是最后一条用户指令 |
| 2. 高 | 当已选消息与既有 Run、操作或审批有明确关联时，只投影当前用户、当前会话下的权威状态。最多 4 条。跨会话状态与无关联任务不加载 |
| 3. 常规 | 原文最多扫描 32 条可见候选，且上界为本条输入的 `seq`。用 `in_reply_to_message_id` 找对配对的历史轮次，再按可靠顺序装入最多 6 轮。历史轮次按组取舍 |
| 4. 可选 | 复用关键词检索，最多纳入 4 条匹配的已确认且仍有效的记忆。沿用 `context_manifests`，只登记实际选中的版本。用明确格式将记忆和任务状态作为引用数据提供给模型 |

构造器通过同一序列化路径核对字节，目标请求大小 32 KiB，超出时从低优先级移除整组。首轮必要部分较大时保留全文并省去可选组，最终请求硬上限 64 KiB。硬上限以模型适配器实际编码的 JSON 为准，包括工具 schema 和工具调用字段，出站前逐轮校验。每轮保留现有计费预留和模型轮次上限。历史只组装已提交的产品消息。当前 Run 的工具调用及其结果由 Eino 作为一组继续传递。后续 Eino 轮次触及硬上限时，沿现有终态失败流程结束，由现有清理移除草稿。测量请求字节和供应方返回的 token，避免把字节上限写成供应方 token 保证。本阶段采用确定性选择，摘要模型放入后续需求评估。

聊天统一使用 main profile 和当前有界上下文装配。Main 按受理消息序号取上下文，允许同会话后续消息正常追加；记忆 epoch、来源可见性、租约和删除失效链路继续拦截已失效运行。等待恢复使用该 Run 的 Eino 检查点，并校验来源、授权与 lease。裁剪器构造初始上下文，当前 Run 的工具调用和结果由 Eino 保持成组。删除历史、撤销记忆与取消在途 Run 使用统一失效路径。

入口为 [Main 与 Eino Runner](../../server/internal/product/delivery.go)、[输入受理](../../server/internal/product/chat.go)、[预算](../../server/internal/agent/budget.go)、[检查点](../../server/internal/agent/checkpoint.go)、[记忆](../../server/internal/product/memory.go) 和 [删除历史](../../server/internal/product/history.go)。

## 5. 任务详情与续办

### Task、Occurrence、Run 和 Operation

Task 是用户持续看到的事项。Occurrence 表示一次执行尝试，Run 运行该尝试的 Agent 或队列逻辑。Operation 持有真正的写操作和审批事实。一次续办保留 Task ID，按需创建新的 Occurrence、Run、Operation 和审批。已经发生的写操作始终保留原身份。

日历提案在首次写入 Operation 和待审 Approval 的同一事务中创建 Task 及首个 Occurrence，并设置实际 operation_id。后续批准只更新已经关联的尝试。条件提醒通过当前订阅、触发与取消流程处理。

首版沿用现有日历有效期。首次提案的 Task.expires_at 固定为原 Main Run.deadline，即首次消息受理后 5 分钟。续办 Run.deadline 为 `min(本次受理时间 + 5分钟, Task.expires_at)`，对应 Occurrence、Operation 和 Approval 使用该尝试的截止时间。Task.expires_at 在续办、澄清、拒绝、暂停及恢复后保持首次确定值。拒绝审批或前置失败后，尚在原有效期内的 Task 可以再次续办。审批或运行到期时 Task 同时到期，详情开放历史查看，后续写入通过新的独立任务与审批受理。此项明确采用共同期限，较长的独立事项有效期留待后续产品需求定义。

### 任务详情

GET /v1/tasks 与 GET /v1/tasks/{id} 的 Task 响应必需包含 detail、timeline_seq、conversation_id 和 created_at_ms。iOS 按当前契约解码，列表和详情使用服务端 allowed_actions。暂时离线可显示同账号缓存与更新时间，写入口重新验证当前事实。

| 字段 | 契约 |
| --- | --- |
| `detail.conversation_id` | UUID，会话入口。服务端验证账号归属 |
| `detail.stage` | `awaiting_approval`、`waiting_device`、`working`、`needs_reconciliation`、`publication_failed`、`waiting_condition`、`needs_input`、`blocked`、`completed`、`paused`、`canceled`、`expired`、`failed` |
| `detail.allowed_actions` | `review`、`revise`、`open_approval`、`reconcile`、`edit_reminder`、`retry_compute`、`retry_publication`、`pause`、`resume`、`cancel` 的可用子集。未识别的动作按只读降级 |
| `detail.latest_occurrence` | 可空。提供 `occurrence_id`、`run_id`，有关联时返回 `operation_id`、`operation_version` 和仍有效的 `approval_id` |
| `detail.result_message_id` | 可空。只指向同会话且仍可读取的既有业务结果。只读解释是独立会话消息。通过现有单条消息接口补读 |
| `detail.device_trigger` | 可空。最近设备触发的 `event_id`、`dispatch_id`、`state` 与 `updated_at_ms`。显示态以同一运行的正式消息及设备展示回执为依据 |

阶段从当前 Intent、Occurrence、Operation、Approval 和发布数据推导。未知或有争议的写操作优先要求核对。已确认执行而发布失败时优先提供重试发布。其他情况按任务状态和实际审批、端侧能力、运行阶段裁决。状态字段服务于展示，操作是否允许以当前事务内的权威数据为准。审批后返回详情、重连和回前台会重新读取。iOS 丢弃过期请求的响应，并校验任务版本；同一尝试内继续用操作版本防止回退。

已有提醒动作同时进入服务端投影。`edit_reminder` 适用于 lifecycle=open、尚在有效期且 intent 为 active 或 paused 的 event 任务，复用 `PATCH /v1/tasks/{id}` 的 `command=update`、expected_version、idempotency_key 及 changes。内容、期限缩短和允许迟到范围沿用 TaskIntent/editEventTask 的校验。`retry_compute` 适用于 active 的 event/notify 任务，要求最新 Occurrence=failed、活动槽为空、原设备有效且 Task 与 Occurrence 均未到期，复用 occurrence retry 的 `mode=compute`。条件提醒的发布失败沿原 RetryTask 规则分别判定发布与计算重试。已执行日历的发布重试绑定原结果。iOS在现有 TaskDetail 上消费这些动作，请求沿当前接口使用原幂等身份。

### 续办入口与并发

在现有 `POST /v1/conversations/{id}/messages` 增加可选 `task_continuation`，和 `target_task_id` 一起提交。响应沿用 `202` 和原来的消息与 Run ID。新对象约定如下。

- `mode` 为 `review` 或 `revise`，两种模式都带 `expected_task_version`。原客户端省略此对象时沿用现有普通发送语义。
- `review` 允许回看已结束的任务。Main 只读取当前授权且仍可见的状态和结果，使用无工具会话生成解释，既有操作、审批和订阅不参与写入。无需占用任务写执行槽，但仍消耗现有计算预算。review不创建或替换Occurrence，不修改Task.active_run_id；target_task_id只用于受权读取与消息归属。
- `revise` 首版只改尚未执行的日历创建。要求 `expected_occurrence_id`。当前尝试有关联 Operation 时，还要求 `expected_operation_version`，且该Operation为`awaiting_approval`、`ready`，或已经取消、原尝试已终结且从未取得执行许可。已结束的续办尝试尚未产生 Operation 时，该版本字段为 null，用户可补充参数或重试前置失败。所有入口都要求 Task 开放、意图与期限有效，且旧尝试不存在执行中、未知、有争议或已经确认执行的写入。示例为「把待审批的日程改到明晚」。
- 先查当前账号及会话内的幂等记录，再对新请求校验版本。同一个 `client_message_id` 和相同正文与续办参数重放，即使Task版本已推进也返回原消息及Run标识。相同 ID 换参数，或未受理的新请求版本过期时返回 `409`。重放不能重建已删除正文或已失效审批。越权或错误会话返回 `404`，无副作用。iOS 离线时保存输入和原版本。重连遇到 `409`，刷新详情并让用户重新提交。

修改操作时，沿用账号控制行作为序列化边界。锁定并核对 Task、Occurrence、Run 和 Operation，在同一事务中完成以下动作。已结束且无 Operation 的尝试直接保留历史，进入创建新尝试的步骤。

1. 取消旧 Run 和等待，作废待审批或已批准但未启动的执行许可。已批准事实留在审计中，设备领命用已取消 Operation 的状态拒绝旧命令。旧租约和待发结果失效。
2. 保留 Task ID，将Task.version推进一次，增加新 Occurrence 和 Run，写入带目标的用户消息及持久工作项；新会话运行绑定推进后的版本。将活动槽从旧 Run 转给新 Run；旧槽已释放时原子占用空槽，槽被其他有效Run占用则409。旧尝试保留在历史中。旧 Run 终态更新只可释放它自己的槽。
3. 新 Run 只开放日历提案工具，从当前已绑定的用户指令和可见范围内的前次提案构造参数。工具执行层从持久绑定取得目标Task与Occurrence，在同一事务创建并唯一绑定新Operation和新审批，不能再次创建Task，也不能接受模型另选目标。缺少参数时只发布澄清问题，本次尝试结束并释放自己的槽，Task保持开放；最新revise尝试成功结束、无Operation且已提交澄清消息时，详情投影为`needs_input`，失败Run仍显示failed，不能仅凭无Operation判定需要补充。审批、设备绑定和参数摘要继续走现有链路。

如果设备先取得许可，旧操作进入 `executing`，续办返回冲突并刷新。若结果为 `unknown` 或有争议，只开放核对和只读查看。已执行且发布失败时调用既有重试发布接口，只提交原结果。任务已完成、取消、过期时可以查看仍获授权的记录。新的日历写入走新的独立任务与审批。拒绝审批会终结本次尝试，未执行且仍在首次有效期内的 Task 可以再次续办。审批或运行到期后沿前述共同期限将 Task 视为过期。Main每次初次运行及检查点恢复都从持久task_continuation_mode重建review/revise工具集合。新 Run 使用现有 Main 的预算，并受首次 Task 截止时间约束。

### 日历提案、续办与澄清

首次创建日程时，`calendar_create` 逐轮收集用户已经给出的标题、起止时间和时区。服务端验证当前输入，把仍待补全的字段及其来源保存在加密草稿中。每个会话保留一份草稿，24 小时到期。字段齐全后生成原生审批卡。审批卡允许编辑标题和日期时间，一次提交将用户看到的最终参数与摘要固定到原 Operation，再由原设备写入并回传结果。

revise 使用目标绑定的专用提案工具和确定性合成器。基准提案从同账号、同 Task、同会话下最近一个有关联 Operation 的尝试读取，按 `created_at DESC,id DESC` 确定，原始用户消息及参数须仍可见。最新无 Operation 的澄清尝试可回查该基准。模型提供的时间仅作为待校验输入，最终审批参数由合成器确定。

| 当前消息 | 合成与下一步 |
| --- | --- |
| 明确给出带引号的新标题，并且只要求改名 | 使用新标题和基准提案的原始起止毫秒时间，生成新审批 |
| 修改日期或时间，当前一条消息给出完整日期、两个时刻和时区 | 复用 calendarTimes 的确定性解析，以当前消息的服务器 created_at 解释相对日期。标题采用本条明确给出的带引号标题，或基准提案标题 |
| 「改到明晚」、仅给开始时间、仅改时区，或日期/结束时间/时区存在歧义 | 发布澄清问题，要求在下一条消息给出完整日期、起止时间及明确时区，需要改名时同时给出标题 |
| 基准提案或来源已不可读 | 要求本条或后续单条消息完整给出标题、日期、起止时间和时区，通过当前授权重新验证 |

时间修改的首版明确采用完整时间表达，标题修改可继承原始时间。需要澄清的尝试保留其用户消息与澄清回复，Operation 和 Approval 在参数完整后创建。后续输入按当条消息解析，正文中一并重述需要保留的修改。最终参数继续校验标题、正向且最多 24 小时的时长，以及夏令时不存在或重复的本地时间。审批摘要和 arguments_digest 使用最终确定的完整参数，重启恢复使用同一持久绑定及同一合成规则。

| 当前任务状态 | 下一步与状态变化 |
| --- | --- |
| 等待审批或等待设备，操作尚未开始 | 续办受理后旧尝试取消，Task 显示处理中。新提案生成后回到等待审批 |
| 新尝试需要补充参数 | 原 Task 保持开放，详情显示需补充。用户再次提交后启动新的尝试 |
| 设备正在执行，或结果未知、有争议 | 等待执行或进入核对。原尝试保留设备执行权及结果关联 |
| 执行成功、结果发布失败 | 原操作保留成功状态，重试提交原结果。结果已经提交时返回原消息或补读 |
| 完成、取消或过期 | 历史可查看，尚未开始的写入失效。新建日历事项走新的任务与审批 |

### 009 当前存储契约

| 持久字段 | 约束和用途 |
| --- | --- |
| `conversation_runs.target_task_id`、`task_continuation_mode` | 可空。模式只允许 `review`、`revise`；两字段同为空或同有值。任务关联绑定同用户和会话，沿用 `conversation_runs.task_version` 固定受理版本 |
| `task_occurrences.operation_id` | 可空，非空时关联单个 Operation 且全表唯一。未产生提案的尝试允许为空。操作查询只使用实际 operation_id |
| 尝试索引 | 按 `task_id, created_at DESC, id DESC` 读取最新尝试。`creation_operation_id` 标识任务创建来源，实际操作读取与校验使用 Occurrence.operation_id |

审批推进、设备领命和结果回传只从实际 Occurrence 找到操作。日历首次提议时原子创建 Task，续办保留 Task 与共同截止时间并创建新尝试。澄清尝试或通知任务可以没有 operation_id。每次操作结果只更新其所属执行记录。

代码基线为 [任务查询和重试](../../server/internal/product/tasks.go)、[提案、审批和领命](../../server/internal/product/operations.go)、[日历参数校验](../../server/internal/product/tools.go)、[时间解析](../../server/internal/product/calendar_time.go)、[会话受理](../../server/internal/product/chat.go)、[运行取消](../../server/internal/agent/runtime.go) 和 [现有 iOS 任务详情](../../ios/PersonalAgent/TaskViews.swift)。

### 对话失败恢复

会话快照按 `input_message_id` 关联原输入，iOS 在该消息旁展示最近尝试的状态。服务端依据 `recovery` 区分重新同步、重试计算、仅重试发布，以及查看原操作或待确认偏好。重试计算创建带 `retry_of_run_id` 的新尝试，复用原输入消息。重试发布复用原运行和已经生成的结果。用户重复提交同一尝试时，服务返回同一个目标运行。

### 012 设备触发和恢复存储

`calendar_drafts` 以账号与会话为键保留加密待补字段，形成操作时消费，清除会话、擦除账号或到期时删除。`conversation_runs.retry_of_run_id` 唯一引用被重试的运行。`event_dispatches` 保存同一事件的分发结果和关联运行，设备批量上报回执返回实际匹配数。iOS 以规则时区检查步数，分别呈现无可读样本、读取失败、未达到目标和命中。重试保留事件 ID，前台使用有界退避，离开前台后保留待上传事件。

监听配置返回服务端已接受的 `receipt_seq`。iOS 校验配置后应用序号下限，当回执冲突时全量同步一次，再发送更新的完整回执。待上传事件沿用原身份和命中时间。

## 6. 用户可查的任务时间线

任务详情回答「现在怎样、下一步做什么」，时间线回答「已经发生过什么」。当前Operation、Approval和Notification表没有保存所有状态变更的时间，因此不能用现态或诊断日志推导完整历史。新增业务事件只记录用户需要理解的边界，不收集每轮token、模型思考或内部工具入参。

### 原子写入与事实解释

| 时间线事实 | 写入责任与含义 |
| --- | --- |
| 任务建立、续办受理、尝试结束、暂停/恢复/取消/过期 | Task和Maintenance在对应业务事务内追加；新的尝试有独立关联，旧尝试保留 |
| 需要审批、审批决定、设备取得许可 | Permissions在对应决定或Claim事务内追加；批准不等于实际完成 |
| 执行结果、未知或争议待核对 | 操作结果事务内追加，仅引用真实operation；unknown不改写成失败或成功 |
| 最终消息提交 | Delivery提交消息的同一事务追加；事务回滚则两者都不存在 |
| 通知渠道受理或终态失败 | Notification更新状态时追加；渠道受理不叫「用户已读」 |
| 客户端存储、客户端展示 | 回执插入事务内分别追加；没有回执只能显示「暂无回执」 |

日志仍用于诊断；时间线是业务功能，新增的有界数据库写入单独计量，不改变第1节对纯观测额外写入为0的要求。每个确定业务事件最多插入一行，重试用稳定event_key去重。事件写入失败时原业务事务回滚，不能先提交业务再异步补一个声称准确的历史。设备可能已经完成真实操作；此时重试回传原Operation结果，不能因为时间线失败重新发执行许可。覆盖HTTP命令、Runtime终态回调、Maintenance及回执批处理，统一先锁user_control，再按Task ID排序锁定涉及的Task，避免不同入口锁顺序相反。纯计算Run不强行归入Task；review消息不覆盖业务结果引用。

### 010 存储与查询

010_task_timeline.sql 定义：`tasks.timeline_seq bigint NOT NULL DEFAULT 0`，以及`task_timeline_events`。事件主键为`(user_id,task_id,seq)`，`(user_id,task_id,event_key)`唯一，`(user_id,task_id)`外键绑定归属。字段包括`kind`、服务器`recorded_at`、可空的`occurrence_id/run_id/operation_id/message_id`及有界原因枚举，不保存正文、日历内容、记忆文本或模型输入。

追加时遵守用户控制行与Task的现有锁顺序，持有Task行锁后递增timeline_seq。event_key由事实身份和业务版本构造，不使用重试次数或Worker ID。相同消息版本的stored/displayed各自最多记录一个用户可见节点，多个设备回执仍保留在原回执表。displayed可能先于stored上报；按服务器记录顺序保留两类事实，不补造stored，也不承诺通知受理先于展示。运行、操作和消息引用在插入及读取时都核对同账号、同Task关联。

GET /v1/tasks/{id}/timeline?after_seq=N&limit=20 返回 last_seq、items 和可空 next_after_seq。item 包含 seq、kind、recorded_at_ms、reason、occurrence_id、operation_id、result_message_id，关联 ID 可空。单次只读快照同时读取本页与 last_seq，游标为本页最后一条序号，按 seq 升序，默认 20、最大 50。越权 404，非法游标 400，客户端按 Task 与 seq 去重。

Task 创建事务写入 task_created，随后每个事实在所属业务事务追加。时间线从创建事实开始，GET 只读取已提交事件。

iOS 任务详情固定提供时间线入口，当前动作使用 detail.allowed_actions。timeline_seq 只用于判断补读，Task 与 Operation 版本决定状态冲突。界面显示已校验的事件文本和仍可见结果，来源清除后重新读取可见性。未知事件显示通用文本，断网显示同账号缓存和更新时间，切换账号清理缓存。

账号擦除删除事件；清空会话按现有策略保留独立任务时，时间线可保留最小状态和不可用链接，不保留已删正文副本。源Run和消息的清理不得让时间线反向阻止既有删除；关联列不增加阻止清理的RESTRICT外键。后续若增加任务永久删除，必须同时清理时间线。

## 7. 记忆来源查看

复用`memories.source_message_id`、`source_conversation_id`、`origin`、`version`和现有单条消息读取能力，不新增来源存储或Git。来源表示最初如何形成这条记忆，当前正文以最新确认版本为准；用户修改记忆后，不能把旧来源原文说成当前内容的完整证明。

新增`GET /v1/memories/{id}/sources`，返回`memory_id`、`memory_version`、`origin`和`items`。每项为`{kind:"message",availability:"available"|"unavailable",conversation_id,message_id}`，不可访问时不返回对应定位字段。当前只返回一个来源；不拉取整段会话。

先验证当前记忆属于当前认证用户且未撤销，再按相同账号查来源及正文可见性。不存在或越权的记忆统一404。源消息被清除、不可见或关联异常时返回unavailable，不返回隐藏内容或其他账号的ID。点击available来源时仍走原单条消息接口复查权限，不能将已有source_refs字符串当任意URL打开。

iOS在记忆页增加「查看来源」，区分当前确认内容和原始消息；source不可用时明确提示。确认、纠正和撤销仍调用现有接口并推进memory_epoch。来源页不修改记忆，不请求模型，不创建Operation；读取失败不等于来源不存在。来源页不另建持久正文缓存。sources接口在一次读取快照内核对记忆版本与源消息可见性；点击后的原消息GET是另一次独立受权读取，需要联网复查权限。账号切换或已获知的历史删除、记忆撤销立即清页；其他设备的变更在下次联网或回前台复查后生效，不能承诺离线即时撤回。迟到响应按当前Session、请求代次与记忆版本丢弃。

## 8. 只读长期目标

先支持「连续四周做周回顾」。用户在 iOS 选择时区并明确授权读取最近一个周期内已完成、且已有可见结果的日历任务或条件提醒。四个周期按用户时区从下一次本地周一开始计算。每周结束后在本地周一 09:00 检查，以服务端数据库时间判定 48 小时补做期限。用户可在创建确认时查看第一期开始和首次检查时间。预生成四个 UTC 时间窗口，按本地日历计算夏令时边界。

Goal 负责长期授权和总体进度。GoalReviewWindow 是一次只读子任务，记录一期检查的状态与关联 Run。首版用固定 Go 处理器汇总已确认事实，按模板生成摘要，处理器只读任务投影。报告是新的对话消息，通过现有 Delivery 和 iOS 补读展示。单用户最多保留一个未终结的周回顾目标。

### 周期状态和发布

| 状态变更 | 触发条件与动作 |
| --- | --- |
| Goal 创建 → `active` | 用户确认授权，事务内创建目标、四个窗口和结果会话。每个周期初始 `scheduled` |
| `scheduled` → `running` | 到期且仍在补做窗内，锁定目标并校验授权及版本。为该窗口领取唯一 Run，至多一个活动周期 |
| `running` → `silent` | 无满足条件的事实。持久化已检查，结束 Run，iOS 周期页可看到本期无更新 |
| `running` → `prepared` → `reported` | 按证据生成摘要，在现有事务中保存待发布结果。Delivery 再校验目标及证据，提交消息、窗口完成与通知工作项 |
| `running` 或 `prepared` → `failed` | 专用处理器对暂时存储错误重排原计算作业，发布沿用原发布作业重试。尝试耗尽或永久计算错误会留下失败原因与周期记录，下一周期仍有自己的窗口 |
| `scheduled` → `skipped` | 错过补做期限、取消授权，或该周期在暂停期间到期；不会因本次暂停把尚未到期的未来周期全部跳过 |
| `running` 或 `prepared` → `skipped` | 暂停、取消、来源失效或错过周期截止时间；原Run失效，待发布结果清除，不重建同一周期 |
| Goal `active` ↔ `paused` | 暂停终止在途检查，并跳过已到期但尚未启动的周期；未来scheduled保留。恢复时，先把截至恢复事务时已到期的scheduled转skipped，再改为active，剩余未来周期继续 |
| Goal → `completed` 或 `canceled` | active或paused下四个周期均终结后完成；Maintenance补齐最后一期后也检查完成，释放单用户未终结唯一约束。取消时所有未结束周期转skipped并撤销授权，保留终态canceled，不再自动改completed |

周期进度从四条窗口记录计算，区分「已结束 N/4 期」和「已发布 N 份总结」。一直无新任务也可完成四周跟进，界面分别解释无更新、跳过和失败。恢复后从下一期符合时间条件的周期继续。iOS 的「取消并撤销授权」调用 `cancel`，该目标进入终态。通知失败继续由原通知路径处理，Goal 状态以消息提交为准，展示情况来自客户端回执。

### 读取边界与重启恢复

Goal是周期状态的唯一写入者，Jobs只提供租约和重试。Delivery提交报告时在同一事务调用Goal模块完成prepared→reported，不绕过Goal版本闸门直接改周期。每次Maintenance在有界批次内先对账原Run、发布作业和截止时间，再领取新周期：仍有有效queued/leased作业则保持原绑定；计算或发布重试耗尽则failed；超过周期截止则skipped，原因优先于一般失败。已reported、silent、failed、skipped的周期不可重新入队。Runtime过期或失败的回调与Maintenance共用同一个Goal对账函数，防止窗口永久卡在running/prepared。该函数在user_control→Goal→Window锁序下同时清理待发布内容、更新窗口及目标终态。

窗口到期事务原子写入run_id、run_goal_version和Jobs。Goal Run.deadline 固定为 `min(绑定时间 + 5分钟, window.deadline)`，prepared_outputs 和原发布作业沿用该截止时间。发布失败在期限内只复用原Run及prepared_outputs，重试耗尽后不再自动生成新摘要。同周期最多一个绑定Run，进程恢复沿用原期限。窗口本身到期转 skipped，较早的 Run 或发布截止时间耗尽转 failed。

当前 Workers 对普通 run 的错误直接 Finish 为 failed。Goal 在专用 handler 内负责计算重试。可重试范围限定为 PostgreSQL `40001`、`40P01`、连接类 `08xxx` 及可识别的临时连接中断，仍需校验原租约、目标授权与截止时间。使用 `Runtime.RetryWith` 原子重排同一 Job 和 Run，延迟 1 秒，沿用 jobs.max_attempts 的 3 次总领取上限，Goal 窗口保持 running，绑定与 run_goal_version 保留。重排成功返回 ErrSuspended，失去租约返回 ErrStale。最后一次计算仍失败时以 FinishWith 和 Goal 对账函数在同一事务转 failed。授权、来源和证据失效按既定规则转 skipped，解密、格式或其他永久计算错误直接转 failed，超出周期截止时间优先转 skipped。

计算提交结果不明时，先按窗口、原 Run、原 Job 和 prepared_outputs 对账。已有 prepared 则复用待发结果及原发布工作，已有终态则返回原结果。仍为 running 且原租约有效时才应用上述重试。存储暂时不可读或原租约已失效时交回租约恢复路径，由 Recover/Maintenance 读取持久事实。每次重试仍受单次 21 条证据读取及原 deadline 限制。作业领取前已耗尽尝试的情况，由 Maintenance 共用对账函数终结窗口。G2/G3 验证重试次数、提交结果不明、重启和截止时间边界。

任务首次确认完成并在其会话提交业务结果时，Delivery同事务写入review_ready_at与review_ready_message_id，之后只读回看或发布重试不能改写。首版只统计一次性日历任务和已终结的条件提醒；不统计仍开放的循环提醒、主动建议主题、Goal报告或review解释。窗口采用半开区间`[starts_at,ends_at)`，按首次结果提交时间归期。进入本周的事实必须来源于同账号、处于已完成状态且结果正文仍可见的任务。周报模板只使用时间、类型、数量和结果引用。日历正文、健康数值、位置和会话全文留在其原模块。每次证据选择按review_ready_at与Task ID稳定排序，最多取21项；初次成功生成加一次发布复核最多42条投影；每次失败重试仍各限21条并计入既有作业最大尝试次数，不能把42条写成整个周期含重试的总上限。已提交消息重放先返回原标识，不重新生成或查询证据。最多显示前20条，存在第21条时写「超过20项」，不另做全量计数。去重以 `(goal_id, week_no)` 和既有 `assistant_message_by_run` 约束，同一周期的发布重试只消费原 Run。普通主动建议仍使用前序阶段的证据去重。

日历完成事实还要求结果消息关联到同 Task 的实际执行尝试，使用 task_occurrences.operation_id。Operation 必须属于同账号、state=succeeded、disputed=false，且 result_provenance 为 provider_verified 或 user_confirmed。一次性条件提醒使用对应已完成 Occurrence 和原业务结果。review 解释与普通聊天回复通过持久 mode、尝试及结果关联排除。Delivery 写首次完成事实以及 Goal 初次选择、发布复核共用该资格判定，筛选在 LIMIT 21 前完成。迟到相反回传即使只更新 Operation.version，也会让该日历事实失去资格。

Goal 单次运行只持久化受控内容和版本，不请求工具。写出时使用用户控制行和目标版本。发布事务按创建 Run 时的目标版本核验授权，并复读周期证据。待发布摘要用固定字段顺序编码排序后的 Task ID、Task版本、首次提交时间、结果消息ID、消息版本、Operation ID及Operation版本，再计算SHA-256。条件提醒的两个Operation字段编码为null，最多包含上述21项，显示正文只使用前20项投影。若来源已清除、证据变化、出现操作争议或版本不符，则丢弃旧摘要并将周期标为跳过，记录结构化原因。生成与发布之间的资格判断和摘要比较均在用户控制行保护下与操作回传串行。重启后同一周期恢复原队列或原发布任务。暂停、取消和撤销权限可先在事务内使在途 Run 失效。历史已提交的摘要遵循原有会话删除与账号擦除策略。删除账号会清理目标、周期数据和待发布正文。

### 011 存储与接口

| 对象 | 契约 |
| --- | --- |
| `goals` | `id`、`user_id`、`conversation_id`、`version`、`state`、`time_zone`、`created_at`。同账号及会话外键。对 `active, paused` 做单用户唯一约束 |
| `goal_review_windows` | 主键 `(goal_id, week_no)`，序号 1–4。含用户归属、起止时间、最早执行及截止时间、状态、唯一且可空的 `run_id`、绑定时的 `run_goal_version`、可空 `evidence_digest` 和 `message_id`。一个目标最多一个 `running` 或 `prepared` 窗口。窗口与原 Run 的绑定持续到账号清理 |
| Task 事实索引 | review_ready_at、review_ready_message_id 在成功发布符合资格的结果时一起写入。其余任务为空，读取时重新验证实际 Operation/Occurrence 资格 |
| Hertz | `POST /v1/goals` 建立固定四周计划，输入 `kind=weekly_review`、`time_zone`、`idempotency_key`。返回 `201` 和目标对象，含 `goal_id`、`kind`、`state`、`version`、`time_zone`、`conversation_id`、`closed_weeks` 和 `reported_weeks`。`GET /v1/goals` 分页，`GET /v1/goals/{id}` 在目标对象下返回 `windows`，每项含 `week_no`、`starts_at_ms`、`ends_at_ms`、`due_at_ms`、`deadline_ms`、`state`、可空 `reason` 和可空 `result_message_id`。`PATCH /v1/goals/{id}` 以 `expected_version` 和幂等键提交 `pause`、`resume`、`cancel`，返回更新后的目标。并发版本过期 `409`，越权 `404` |
| iOS | 目标详情显示四个周期的状态及结果链接。确认页明示授权和计划范围。仅通过当前 Session 查询目标，报告使用现有消息渲染和回执 |

Goal接口复用现有持久命令幂等记录，先检查同账号同作用域的幂等键，再校验新请求版本；相同键相同输入重放原目标标识和当前可见投影，不重复创建窗口或推进状态，相同键不同输入409。每个成功的新pause/resume/cancel命令推进goals.version，周期进度变化不推进该授权版本；自动completed只在无未终结窗口时推进版本。暂停和恢复的有效状态前置分别为active和paused；终态不恢复。新请求操作不适用或第二个未终结目标返回409，非法IANA时区400。时间计算使用当前选定的时区规则库，创建后固定四个UTC窗口，不在每次重启重新计算。

Goal 使用 Maintenance 与 Jobs，按窗口索引每批最多领取 12 个到期目标。只读处理器独立于工具执行，Delivery 通过不可变窗口 Run 关联验证授权和证据。创建入口直接可用，用户的暂停、恢复和取消管理持久授权，迟到发布仍受目标闸门约束。

代码基线为 [主动调度](../../server/internal/product/proactive.go)、[Maintenance](../../server/internal/product/maintenance.go)、[消息发布](../../server/internal/product/delivery.go) 和 [回执](../../server/internal/product/notifications.go)。

## 9. 已确认记忆的 Markdown 导出

导出在长期目标交付后实施，复用第7节权限读取。第一版导出`status=active AND origin=user_explicit`的记忆，排除candidate、inference和revoked。文件包含导出时间、记忆正文、来源类别及「当前内容以最新确认版本为准」的说明，不额外拼接会话全文、健康/位置工具数据、访问令牌、内部路径或公共分享链接。已确认记忆正文可能本身包含个人信息，确认页说明按选择的当前记忆生成副本，不承诺自动识别并删去其中所有敏感文字。

新增`POST /v1/memories/export`，JSON输入`memory_ids`可选；省略或空数组时导出全部当前已确认记忆，提供非空数组时最多100个去重后的ID。指定的任一对象不可读时整个请求404，不能静默漏掉用户指定项。上限提案为100条和最终UTF-8 Markdown 256KiB；任一超限返回413且不发送部分文件。零条返回有效空清单，iOS提示暂无已确认内容。格式按created_at、ID稳定排序，正文置于纯文本代码块，围栏长度超过正文中最长的连续反引号；标题与元信息使用固定模板，不能让记忆内容创建脚本、远程图片或任意下载链接。

服务端在有界事务中锁定用户控制行并复查Session、当前记忆状态与用户控制版本，最多读取101条检测溢出，生成有上限的内存缓冲区；不跨HTTP传输持有行锁。导出以该事务内的授权快照为准：撤销先提交则不得包含；快照先完成后发生撤销，已经交付的副本无法追溯撤回，不能承诺持续同步删除。导出是只读行为，不新增记忆、候选、Run或导出任务表，也不改变memory_epoch。

响应为`200 text/markdown; charset=utf-8`，带固定安全文件名的Content-Disposition和`Cache-Control: no-store`。服务端不保存明文导出文件或在日志中记录正文。读取、解密或编码失败时在发送HTTP文件正文前整体失败。

iOS下载完成后核对当前Session，将文件写入账号隔离的临时目录，再由用户主动打开系统分享面板。不自动上传、提交Git或启动其他App。临时文件采用系统文件保护且排除备份。分享结束、退出登录、账号切换和App下次启动时清理残留；24小时后视为过期，回前台或启动时先删除再开放导出入口。iOS挂起期间无法保证定时物理删除，不把24小时写成系统后台删除保证。导出后记忆变化不改写已有副本；下载期间退出账号时丢弃迟到响应，不落盘、不显示分享入口。应用内预览不加载远端内容。

## 10. 当前结构与验证边界

| 顺序 | 增量提案 | 涉及能力 |
| --- | --- | --- |
| 008 | candidates.evidence_digest 与 proactive_evidence_publications | 必需证据摘要与主动建议去重 |
| 009 | conversation_runs 续办绑定、task_occurrences.operation_id 与尝试索引 | 当前 Task 与尝试关联 |
| 010 | tasks.timeline_seq 与 task_timeline_events | 从创建事务开始的业务时间线 |
| 011 | `goals`、`goal_review_windows`及Task完成事实索引 | 四周只读回顾；原独立草案的010统一顺延到011 |
| 012 | `calendar_drafts`、`conversation_runs.retry_of_run_id` 和 `event_dispatches` 的运行关联 | 加密日程草稿、同一回复的幂等重试与设备事件执行状态 |
| 无DDL | 容量分类、记忆来源和同步导出 | 复用jobs.payload和现有Memory来源，不另建服务或存储 |

启动迁移按依赖顺序初始化当前结构。`/readyz` 核对迁移账本中的名称和摘要是否与当前程序一致。验证覆盖重复迁移、同版本快照恢复及摘要不匹配时拒绝就绪。

全部当前功能直接开放。服务配置、数据权限、主动主题授权和任务暂停属于业务控制。服务端与 iOS 同步使用当前契约，发布分流、旧响应推导、旧候选绕过和旧二进制回滚路径已列入本轮删除范围。

当前版本清理由 current-only-20261130 工作流管理，沿用 next-iteration-20261129 的已接受业务能力。历史工作流保留其原始批准与测试证据，本轮按当前代码重新验证。

本稿对应 main@fb2f7d8 上的当前未提交实现及 2026-11-30 已批准清理方案。本轮测试使用隔离合成数据库与授权模拟器。确定性模型测试、真实模型调用与真机验收分别记录。实际试用环境的迁移、重置和服务替换需另行确定。
