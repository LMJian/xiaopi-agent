# 面向 iOS 的 Personal Agent Harness 技术方案

日期：2026-11-28 ｜ 版本：v0.3（Harness复核修订1）

> 本文是实施前的设计基线。当前实现与验收结果见 [小皮 MVP 开发与验收进度](../mvp-progress.md)。

技术栈：Swift / SwiftUI + Hertz + Eino + PostgreSQL。

本文设计一个可由个人独立开发和部署的新项目，只使用公开组件、自建服务及用户自行申请的第三方API。交互与权限设计参考公开资料。文中的接口、状态和限额均为提案；代码摘录仅用于表达契约，不是可直接运行的实现。

## 1. 产品目标与核心选择

用户可以通过 iOS App 交代事务，允许助理在关闭 App 后继续处理，并在健康、位置等条件满足时执行约定动作。助理也可以在用户授权的主题内主动发现机会，但需要控制打扰和工具副作用。

方案采用一个Go服务、一个业务进程、一个共享执行内核和两类Agent。服务内部通过独立的权限模块检查具体操作：Main Agent 接受用户委托并维持对话；主动 Agent 根据事件或计划进行后台工作；两者共用 Eino Runtime、记忆与工具接口。权限服务决定工具操作能否执行，Agent 不能修改权限判定。PostgreSQL 保存业务状态和恢复记录，iOS 保存端侧监听状态及待上传事件。

第一版的关键选择如下。

| 选择 | 行为与原因 |
| --- | --- |
| 明确委托与自主主动分开 | 用户设置的事件任务满足条件后交给 Main；自主主动机会经过价值判断和消息复核，避免额外模型判断阻断明确委托 |
| 两类 Agent 共享 Runtime，分开运行上下文 | 复用模型、工具、恢复能力；主动过程不直接堆入用户会话，候选结果通过有界交接进入 Main |
| 任务长期存在，Run 按需运行 | 等待事件、确认或设备时持久化状态并释放 Worker，不保持一个永久推理循环 |
| 设备判断健康与位置条件 | 端侧执行已确认的声明式规则；云端校验身份、版本和订阅有效性，不重复计算健康阈值或跨事件 AND |
| 结构化长期记忆作为权威数据 | 偏好和事实可查看、纠正、删除；摘要和检索索引可以重建，不取代原始证据 |
| 权限检查独立于 Agent | 每个工具调用经过相同的执行入口；模型提示词、Main 复核和 OAuth 登录均不能代替权限授予 |
| PostgreSQL 承担初期队列与事务边界 | 任务、订阅、消息与派发记录可以原子提交，先减少跨存储一致性问题 |

MVP范围与[开发计划](mvp-plan.md)一致：文字Main、明确偏好记忆、设备日历写工具、步数/围栏及当天AND规则、一个明确开启的“任务回顾”主动主题。主动主题只读取App内任务完成事实和已确认偏好。结果使用Chat或静默；独立Feed、动态接入任意MCP、向量检索、多设备自动迁移及开放执行留到后续。开放Shell、任意代码和通用浏览器前必须另行设计独立沙箱、凭证代理与受控网络出口。

### 1.1 公开资料与项目边界

- 执行层采用 Eino 的 Agent、工具和检查点能力。消息持久化、权限、任务和设备状态由小皮服务负责。
- 主动任务与权限界面的设计参考公开产品资料。第 13 节列出可查阅的来源。

### 1.2 贯穿场景

示例为：“今天步数达到 8000，并且今天已经到家后，提醒我拉伸。”用户确认家庭围栏、设备、时区与当天截止时间。端侧保存两个条件的状态，并在条件满足时报告；每个订阅在同一本地自然日最多触发一次。云端恢复任务关联的 Main 上下文，生成并保存提醒，再通过 APNs 提示用户查看。

系统自主关注健康趋势是另一种授权。用户创建上面的提醒，不代表允许主动 Agent 长期分析全部健康数据；需要另行开启主题并限定可读取的数据。

## 2. 系统总览、核心时序与建设范围

### 2.1 模块与状态归属

下图全部为新产品拟建模块。框内Service均指Go模块；所有业务模块运行在同一进程，箭头表示内部函数调用或数据流。外部依赖只有iOS、PostgreSQL和自行申请的公开API。

```mermaid
flowchart TB
    IOS["iOS App<br/>交互、系统授权、规则、设备命令"]
    subgraph APP["一个Go服务 / 一个业务进程"]
    API["Hertz API<br/>认证、会话、任务与设备接口"]
    TASK["Task Service<br/>用户意图、触发器、订阅生命周期"]
    DEV["Device Event Gateway<br/>配置同步、回执与事件接收"]
    SCH["Scheduler / Worker<br/>持久任务领取、唤醒与恢复"]
    MAIN["Main Agent<br/>委托执行、对话与主动结果复核"]
    PRO["主动 Agent<br/>授权主题内的后台工作"]
    RT["Eino Runtime<br/>模型循环、上下文与检查点适配"]
    MEM["Memory Service<br/>事实、偏好、证据与检索"]
    PERM["Permission Service<br/>权限、审批与撤销"]
    EXEC["Tool Executor<br/>受控工具调用与操作账本"]
    OUT["Delivery<br/>最终消息、SSE事件、通知工作项"]
    CMD["App Commands / Control<br/>跨模块事务与可信命令"]
    end
    PG[("PostgreSQL<br/>业务状态、队列、检查点与消息")]
    EXT["外部模型API<br/>后续可选Connector / MCP"]

    IOS -->|HTTPS 请求与设备报告| API
    API -->|可信变更命令| CMD
    API -->|查询| TASK
    API --> DEV
    API -->|用户审批| PERM
    TASK -->|配置意图| DEV
    DEV -->|匹配事件| TASK
    TASK -->|创建 Run 与工作项| PG
    SCH -->|领取与提交| PG
    SCH --> MAIN
    SCH --> PRO
    SCH -->|消息准备与通知工作项| OUT
    PRO -->|候选与复核命令| CMD
    MAIN -->|最终结果命令| CMD
    CMD --> TASK
    CMD --> OUT
    OUT -->|原子提交消息与派发项| PG
    MAIN --> RT
    PRO --> RT
    RT -->|授权后的上下文检索| MEM
    MEM -->|检查当前数据范围| PERM
    MEM --> PG
    RT -->|工具意图| EXEC
    EXEC -->|每次执行前检查| PERM
    EXEC -->|已验证任务或记忆命令| CMD
    CMD --> MEM
    EXEC -->|限定能力| EXT
    EXEC -->|设备命令| DEV
    RT -->|模型请求| EXT
    TASK --> PG
    DEV --> PG
    PERM --> PG
    EXEC --> PG
    RT -->|检查点与步骤记录| PG
    OUT -->|读取待投递消息| PG
    OUT -->|APNs提示或SSE增量| IOS
    IOS -->|Pull 配置与命令| API
```

产品只构建一个可执行程序，例如`personal-agent serve`。主函数装配Hertz、Eino Runtime和受控后台goroutine；模块间调用Go接口，不使用回环HTTP/RPC、Unix socket、内部mTLS或服务发现。单实例部署从一个应用容器和一个PostgreSQL容器起步。应用停止会影响全部模块，因此持久恢复依赖数据库，不能依赖goroutine存活。

| 内部模块 | 状态所有者与职责 | 调用边界 |
| --- | --- | --- |
| API / Auth | 登录会话、用户与设备认证、HTTP/SSE传输 | 从可信登录态取得身份，不接受模型自行填user_id |
| App Commands / Control | 跨模块事务编排；沿用下文Control简称 | 调用状态所属模块的事务方法，不另存一套任务或权限状态 |
| Task Service | Task、TaskOccurrence、触发器、Subscription与期望Watch配置 | 校验用户意图、版本、有效期与原设备；不决定设备实际运行状态 |
| Device Event Gateway | 配置传输、设备回执、事件接收、设备命令通道 | 只保存真实设备观测，Task协调逻辑决定订阅能否激活和事件能否扇出 |
| Scheduler / Jobs | jobs、租约、到期扫描、持久唤醒 | Worker指本进程内的goroutine执行槽，不是独立服务或常驻Agent |
| Main / Proactive / Review与Runtime | 不同Profile和Run上下文；步骤、预算、检查点与上下文清单 | 共用Eino；模型只通过注册工具和受控命令请求状态变更 |
| Memory Service | 权威事实、偏好、来源、纠正、删除及memory_epoch | 检索和写入都受当前数据授权及来源版本约束 |
| Permission Service | grants、approvals、授权epoch、一次执行许可 | 不由Agent修改；审批决定不能代替ClaimOperation |
| Tool Executor / Tools | 固定注册表、规范参数、操作实际结果、受控适配器 | 每个副作用经Permission；MVP首个外部写工具为原iPhone日历 |
| Delivery | 候选/复核状态、prepared输出、最终消息、持久SSE事件、配额、通知与呈现回执 | 发布事务核对当前版本；通知与客户端展示独立记账，见第8.4节 |

Task、Device、Permission、Runtime和Delivery的跨对象变更通过App Commands共享同一个PostgreSQL事务。模块Repository不暴露给模型；模块写入归属由Go接口、测试和代码评审保持。**包边界不提供操作系统级隔离，同一业务进程具有访问自身内存与运行数据库账号的能力。** 不能声称Runtime在安全意义上无法访问Tools内存或凭证表。可信适配器、固定工具和统一权限入口是MVP限制模型行为的边界。

| 运行依赖 | 个人项目的选择 |
| --- | --- |
| PostgreSQL | 权威状态、jobs、检查点、消息与幂等账本；运行账号不执行DDL，迁移使用独立账号；不强制Redis或外部MQ |
| HTTPS与文件 | 自建反向代理/证书、本地持久文件卷，文件经认证接口访问；公开S3兼容存储为后续可选项 |
| 配置与密钥 | 本项目版本化YAML及环境变量；敏感密钥通过受限文件或运行环境注入；不放入Git、提示词、日志 |
| 外部API | 自行申请模型API、Apple APNs；后续Connector使用公开协议和自有凭证 |
| 用户身份 | Apple授权验证后自动创建账号，服务端签发小皮会话并管理设备注册 |

### 2.2 明确事件任务：从创建到用户看到结果

```mermaid
sequenceDiagram
    actor U as 用户
    participant I as iOS App
    participant A as Hertz API
    participant M as Main Agent
    participant X as Tool Executor
    participant P as Permission Service
    participant T as Task Service
    participant D as Device Event Gateway
    participant DB as PostgreSQL
    participant W as Scheduler / Worker
    participant L as Delivery

    U->>I: 今天达到步数且已到家后提醒拉伸
    I->>A: 提交消息与客户端幂等键
    A->>DB: 原子保存用户消息、受理事件、Main Run和工作项
    A-->>I: 202，返回 conversation_id / run_id
    W->>M: 运行 Main，澄清地点、时区和截止时间
    M->>X: create_event_task意图，Runtime已保存稳定operation_id
    X->>P: 检查创建规则所需授权
    opt 需要新审批
        X-->>M: 返回ask与持久wait_id
        M->>DB: Runtime保存检查点，经Control提交等待状态
        P-->>I: API展示审批；iOS另行请求系统权限
        I->>A: 用户提交审批决定
        A->>P: 验证用户、审批版本与范围
        P->>DB: 原子保存决定及持久恢复信号
        W->>M: 检查等待记录已就绪后恢复
        M->>X: 继续同一operation
    end
    Note over X,T: 内部事务工具经Control共享一个PostgreSQL事务
    X->>P: 在事务内核对授权与次数
    X->>T: create_event_task，携带可信操作上下文
    T->>DB: 原子提交任务、订阅、Watch、配置、operation成功与工作项
    T-->>X: 任务已保存，监听等待设备应用
    X-->>M: 返回原operation的创建结果
    I->>D: Pull listeners，携带当前版本
    D-->>I: 增量或全量配置
    I->>I: 持久化配置，注册规则，保存逐规则状态
    I->>D: 配置回执：installed_revision 与 watch_results
    D->>DB: 保存设备观测与回执协调工作项
    W->>T: 协调有效回执，pending_config转active
    Note over I: 系统允许执行时观察数据；本地判断两个条件
    I->>I: 匹配后将稳定 event_id 写入本地 Outbox
    I->>D: 上传事件、Watch实例、配置版本与规则证据
    D->>DB: 幂等保存事件与待扇出工作项
    D-->>I: 事件已持久接收；不代表任务完成
    W->>T: 校验当前任务、绑定、权限与有效期后扇出
    T->>DB: 原子创建唯一TaskOccurrence、Main Run及工作项
    W->>M: 恢复任务指令、原会话引用和本次事件
    M->>DB: 经Control原子保存计算结果、Run终态及消息准备项
    W->>L: 领取准备项，转换有界正文和结构化块
    L->>DB: 经Control核对版本，原子提交提醒成功、消息、SSE事件及通知项
    L->>I: SSE可读增量；APNs仅提示有新结果
    I->>A: 拉取同一message_id及任务状态
    A-->>I: 返回持久MessageEnvelope与任务结果
    I->>I: 本地按message_id/version持久upsert，再渲染
    I-->>U: 展示提醒或可读降级正文
    I->>A: 幂等上报stored/displayed回执（可稍后补传）
```

本时序描述小皮的端云交接。任务保存、设备规则登记、事件接收、Run完成、消息提交、APNs受理、客户端存储与展示回执分别留证。displayed只说明客户端报告已渲染，不证明用户阅读；缺少回执也不能推断没有展示。任务创建时设备离线则显示“等待设备同步”。

### 2.3 自主主动：从机会到呈现

```mermaid
sequenceDiagram
    participant S as Scheduler / Worker
    participant DB as PostgreSQL
    participant P as Permission Service
    participant PA as 主动 Agent
    participant MS as Memory Service
    participant TE as Tool Executor
    participant MA as Main Agent
    participant L as Delivery
    participant I as iOS App

    S->>DB: 领取授权主题的到期计划或待处理事件
    S->>P: 校验主题授权、数据范围与当前撤销状态
    S->>DB: 去重、聚合、冷却与预算准入
    S->>PA: 创建独立 Run，携带任务与来源引用
    PA->>MS: 读取本主题允许的相关记忆
    MS-->>PA: 有来源、时间和权限范围的上下文
    opt 需要额外信息（MVP只读）
        PA->>TE: 提交工具意图
        TE->>P: 再次检查具体操作
        TE-->>PA: 返回结果，或持久化等待审批状态
    end
    alt 本轮等待用户、设备或工具结果
        PA->>DB: Runtime保存检查点，提交等待状态；不提交完成结果
    else 本轮已完成
        PA->>DB: 经Control原子结束计算Run；有候选才创建复核项
        opt 存在候选消息
            S->>MA: 以受限复核模式处理候选、证据和近期投递历史
            MA->>DB: 原子保存复核建议、状态版本、Run终态与后续项
            opt 建议发布
                S->>L: 领取待发布决定
                L->>P: 重查主题授权与渠道设置
                L->>DB: 原子核对版本与配额，提交最终消息、SSE事件和通知项
                Note over L,DB: 版本冲突则重新复核，不发布旧内容
                L-->>I: SSE增量或APNs提示；失败不重复执行Agent
                I->>L: 经API补读同一持久消息
                L-->>I: MessageEnvelope
                I->>I: 持久upsert并渲染，补传呈现回执
            end
        end
    end
```

主动 Agent 的 Run 和 Main 复核 Run 分开记录，并通过 parent_run_id 关联。用户关闭主动建议只停止这条链路；用户明确设置的日程与事件任务继续按自己的授权执行。

### 2.4 建设范围（Spec）

| 类型 | 模块 | 第一版建设内容与原因 |
| --- | --- | --- |
| 服务端代码 | Hertz API、Task Service、Scheduler | 建立用户委托、持久 Run、恢复与订阅所有权，替代仅依靠 HTTP 请求生命周期的执行方式 |
| 执行代码 | Eino Runtime、Main、主动 Agent | 共用执行适配，分开策略、上下文、预算和输出 |
| 权限与工具代码 | Permission Service、Tool Executor | 同进程内统一校验具体操作，固定适配器保管凭证；不宣称进程隔离 |
| 客户端代码 | iOS Rule Engine、命令执行器与本地 Outbox | 执行健康和地理规则，持久化报告并提供真实回执 |
| 协议 | HTTP JSON、SSE、设备配置与事件契约 | 区分受理、应用、执行和呈现；所有协议均为新产品 v1 契约 |
| 存储 | PostgreSQL与本地持久文件卷 | 保存权威状态、幂等记录、检查点与证据引用；文件正文不写入队列表，S3为后续可选项 |
| 配置与集成 | 本项目YAML、模型API、APNs、iOS entitlement；Connector为后续可选 | 配置、密钥、用户身份与设备协议全部由个人项目自行管理 |

### 2.5 实施顺序（Plan）

实施顺序与[单服务MVP开发计划](mvp-plan.md)使用相同里程碑；个人开发时后端与iOS角色由同一人承担。具体依赖和逐项验收以该计划的D/G/I任务为准。

| 阶段 | 工作与前置条件 | 可观察的完成条件 |
| --- | --- | --- |
| M0 基础与高风险验证 | D01、G01—G04、I01—I02；锁定SDK和系统版本 | 一个服务启动，身份可用；无副作用工具完成持久中断及重启恢复；真机能力有记录 |
| M1 文字Main | M0通过；G05—G06、I03 | Main文字对话、任务基础状态、持久SSE与快照补读不重复建Run |
| M2 受控行动与记忆 | G07—G11、G16、I04—I06、I11 | 确认后真实创建日历；跨会话偏好可纠正删除；持久结果到iOS存储/展示可追踪 |
| M3 单条件订阅 | G12—G14、I07—I09；已有权限与投递 | 步数与围栏分别完成真实回执、事件、Main与结果展示 |
| M4 组合与生命周期 | G15、I10；复用M3规则引擎 | AND、共享Watch、暂停/恢复/撤销与业务窗口去重完整 |
| M5 主动主题 | G17、I12；记忆、生命周期和Delivery已完成 | 用户开启任务回顾后才运行；候选经Main受限复核并发布/静默/延后 |
| M6 个人内测 | G18、I13；前述里程碑已完成 | 单服务重启、unknown、网络与真机后台验收留证，备份可恢复 |

独立Feed、动态MCP、开放Shell与浏览器不属于这些里程碑。需要时再评审其契约与隔离设计。

## 3. Main Agent、主动 Agent 与共享执行内核

### 3.1 先区分业务对象

| 对象 | 含义与生命周期 |
| --- | --- |
| Conversation | 用户可见的对话历史；不对应常驻goroutine或永久执行线程 |
| Task | 用户委托或授权主题下的长期工作，保存指令、触发器、截止时间和用户意图 |
| Run | 一次有界的Agent执行，可中断恢复；一次周期任务可以产生多个Run |
| Event | 某个时刻发生的事实或端侧规则匹配；不代表任务或工具执行成功 |
| TaskOccurrence | 一次业务触发实例；跨订阅重建保持同一身份，是创建Run及业务去重的依据 |
| ToolOperation | 一次具体外部操作及其审批、执行和确认结果；不能仅由聊天文本证明成功 |

### 3.2 两类 Agent 的职责

Main负责澄清用户意图、提出任务命令、执行明确委托、接收后台结果及组织用户可见回复；Task Service校验并提交任务状态。事件触发的Main Run使用TaskOccurrence绑定的task_version、原会话引用、相关历史摘要和本次事件，不复制创建时全部历史，也不把事件伪装成用户刚刚发出的消息。一个Run内的委托版本不可静默替换，修改后的处理见第3.4节。

主动 Agent 只在用户开启的主题内工作。它可以检索数据、分析变化、准备产物，也可以执行已有授权明确覆盖的操作；新的副作用或扩大数据读取范围仍进入审批。它不能修改用户委托、自动扩展授权或自己创建无限唤醒任务。MVP的“任务回顾”Profile只开放读取App内任务事实与确认偏好；此段的授权写操作是后续能力，不能仅因开启主题就开放日历写工具。

两者使用同一个 RuntimeAdapter，但传入不同的 AgentProfile：提示词、可发现工具、数据范围、最大步数、费用预算和消息规则分别配置。工具发现只缩小候选范围，最终执行权限仍以 Permission Service 为准。

### 3.3 Eino 与产品执行层的边界

Eino ADK 的 Runner / Agent 负责一次推理与工具循环。固定业务步骤用普通Go代码或Eino组合编排实现。产品层通过自有适配器注入检查点存储、工具执行入口、观测与取消信号；具体SDK签名在M0按锁定版本实现，不在本文虚构兼容接口。[S4]

执行顺序是：加载可信Run身份与版本 → 采集授权上下文 → 调用模型 → 将工具意图交给Tool Executor → 保存步骤结果 → 继续模型 → 提交结果。达到步数、费用或截止时间后停止本轮。预算是持久化计数，恢复不会获得一份新的完整预算。

需要用户审批、端侧操作或工具结果时，Runtime保存检查点与业务等待记录后结束当前Worker工作。等待未来事件的长期Task不保留一个挂起Run；事件通过准入后创建新的TaskOccurrence和Run。恢复时读取当前授权和任务状态，再从安全边界继续。不能仅保存Go调用栈，也不能因为Eino有checkpoint就宣称外部工具“恰好一次”。

### 3.4 对话并发与用户纠偏

同一Conversation按持久事件seq显示已提交输出；这里的“顺序”指提交顺序，不要求所有Run按请求先后完成。后台任务可以并行，等待审批的Run不阻塞其他任务回复；回复通过source_run_id、task_id和in_reply_to_message_id明确关联。用户新增消息需要区分新委托和对现有任务的修改；有歧义时澄清，不静默取消旧任务。Task Service接受修改时提升task_version，并停止旧Run的新步骤、未开始操作和未提交结果。旧Run以canceled / task_updated结束；新指令使用新Run和重新组装的上下文，不能用旧checkpoint套用新指令。

Main交互可以通过SSE输出draft片段，片段持久提交时也检查当前上下文版本，并明确不代表工具成功或最终结果。主动工作过程和未复核候选不直接进入用户SSE。用户修改或撤销后，后续片段停止使用旧上下文；此前已经展示的内容不能承诺从用户认知中撤回。

Conversation的context_version与event_seq分开。新用户消息、其他已提交最终消息和历史删除推进语义上下文版本；draft、心跳和Run状态事件仅推进传输序号，不能让Run因自己的草稿而持续失效。最终提交先比较读取的context_version，再写入本次消息并推进版本。并行Run遇到版本冲突时只重组回复/复核，不重放已完成工具。

独立Task可以并行。Task Service用active_run_id持有同一Task的执行槽；Run等待审批、设备或unknown结果时仅释放计算槽，不释放这个业务执行槽。旧Run取消后若仍有executing或unknown写操作，新Run可以整理信息，但不能继续同Task的写操作，直到旧结果被核对。此约束由Tool Executor执行，不依赖Worker是否仍持有租约。

Run终态与Task槽释放在同一事务按active_run_id比较并更新；旧Run不能释放新Run的槽。未决写操作另有持续阻断，Run终态或槽释放均不能解除。主动计算结束时原子保存候选/静默结果并结束计算Run、释放其Task槽；只读Review Run不占这个副作用执行槽，仍占计算预算并核对Task版本。

主动候选与近期对话发生冲突时，复核使用最新对话版本。Delivery提交最终消息的事务比较conversation.context_version、task_version、memory_epoch、auth_epoch和通知设置版本；变化后重新复核，不提交旧决定。任务修改、授权撤销、记忆修改、执行许可和消息提交均按user_control → 业务对象的固定顺序获取短事务行锁，再检查版本与提交，避免检查与提交之间穿过控制状态变更。模型和网络调用不持有这些锁。只控制最终消息写入的锁不能阻止外部工具重复执行，工具仍由独立操作账本控制。

### 3.5 主动结果如何进入 Main

交接对象不是无边界的“后台完整聊天记录”，而是下列内部类型的等价结构。身份、任务关联和证据有效性由服务端填充或验证。

```go
// 内部契约示意；省略持久化字段，不能直接当作Eino SDK类型使用。
type ProactiveCandidate struct {
    ID              string        `json:"id"`
    SourceRunID     string        `json:"source_run_id"`
    TaskID          string        `json:"task_id"`
    TaskVersion     int64         `json:"task_version"`
    ContextManifestID string      `json:"context_manifest_id"` // 服务端保存的上下文来源及版本
    Summary         string        `json:"summary"`          // 有界摘要
    EvidenceRefs    []string      `json:"evidence_refs"`    // 可回查来源
    OperationRefs   []string      `json:"operation_refs"`   // 实际工具结果
    ProposedMessage string        `json:"proposed_message"`
    ExpiresAtMS     int64         `json:"expires_at_ms"`
}
type ReviewDecision struct {
    Action  string `json:"action"` // publish为建议发布；另有suppress、defer
    Content string `json:"content"`
    Reason  string `json:"reason"` // 受控原因枚举
}
```

Main复核模式只开放上下文读取和结构化决定，不允许发送邮件、创建订阅等副作用。可读范围是候选所属Task授权范围与当前用户授权的交集，不能因为使用Main身份就读取主动Agent无权访问的数据。它判断内容是否仍相关、是否重复、是否符合用户意愿，不能把未经执行的计划改写成已完成。publish只生成发布建议，Delivery按第3.4节提交最终消息并消费主动消息配额；Main不自行发送。复核静默不撤销主动Agent已经完成且合法授权的操作，实际操作仍在活动记录中可见。

Delivery拥有候选状态：pending_review → reviewing → published / suppressed / deferred，超过期限为expired，主题关闭或Task失效为canceled。deferred到期只创建同一candidate_id的新复核轮次；版本冲突也重用该候选，不能新建候选绕过期限或配额。candidate_id按主动Occurrence与输出槽唯一，复核任务按(candidate_id, review_round)去重。published与最终消息/配额在同一事务提交；其余终态不产生消息。复核崩溃后从已保存决定继续核对，决定过期或版本变化才重新调用模型，累计费用计入原主动Occurrence预算。

### 3.6 主动结果的持久化与展示

| 环节 | 小皮中的职责 |
| --- | --- |
| 触发与执行 | Task 判断设备事件是否匹配，Jobs 持久派发，主动 Agent 复用 Runtime 执行 |
| 结果与复核 | 主动 Agent 产生候选，Main 的只读策略执行复核 |
| 消息与通知 | 发布模块先提交权威消息，再按渠道设置创建通知工作项 |
| iOS 补读与回执 | 客户端按对话、游标和消息 ID 对账，分别登记本地存储和展示 |

## 4. 长期记忆：让两类 Agent 认识同一个用户

### 4.1 三层数据分工

| 数据层 | 保存内容 | 读写规则 |
| --- | --- | --- |
| 对话与执行记录 | 用户消息、工具实际结果、Task与Run状态 | 原始证据；按访问范围查询，不默认全量注入模型 |
| 工作上下文 | 会话摘要、任务计划、未完成步骤、检查点 | 服务于当前工作；可以压缩，但保留关键证据引用 |
| 长期记忆 | 用户确认的偏好、稳定事实、关系和目标 | Memory Service统一管理；两类Agent在授权范围内共享 |

任务完成是执行事实，应来自ToolOperation或业务状态；“用户喜欢早起”是偏好或推断，应有独立来源和置信标记。不能把模型自己说过的内容直接提升为用户事实。健康明细和完整位置轨迹也不因上传事件而自动成为长期记忆。

### 4.2 写入、冲突与纠正

Agent提出memory proposal，由Memory Service检查来源、数据授权和重复项后处理。origin由Memory Service根据可信消息角色或真实操作账本确定，不接受模型将网页内容标成user_explicit。普通明确偏好可以自动入库并在记忆界面可见；推断默认保持candidate，不作为后续行动依据。健康、精确位置等敏感长期信息需要独立的数据类别同意。

每条记忆保存：user_id、memory_id、kind、content、source_refs、origin（user_explicit / verified_operation / inference）、valid_from、valid_to、status、version、data_scope和provenance。互相矛盾的事实保留时间范围与来源；用户纠正优先于旧推断。更新使用版本检查，不能用后完成的后台提取覆盖较新的用户修改。

用户删除记忆时，先提交撤销可读状态和删除工作项。后续长期记忆检索立即排除该项，异步删除正文、索引、摘要引用和缓存。删除记录保存memory_id、版本及不含正文的source标识，拒绝旧提取任务换一个ID写回相同来源。需要“不要再记住此类信息”时，另外保存最小的写入限制，不保留已删除正文。

删除长期记忆不自动删除原会话或第三方原始数据，界面需要说明这一区别，并提供单独的历史删除入口。完整删除来源时，同步撤销对应摘要和上下文引用。Memory Service更新memory_epoch，并在同一事务创建清理工作项。每个Run的context_manifest保存所用memory_id及版本、source引用及版本、operation_refs及结果版本、数据范围和epoch；记忆变化后，Main和主动Run的旧上下文都必须失效。受影响的未执行工具意图、审批候选和待发布内容重新生成；不能只删除检索索引却从旧checkpoint继续用原记忆。无法精确判定依赖时，保守重建该用户旧epoch的上下文。备份中的物理删除按披露的备份周期完成，不能承诺即时清除备份。

### 4.3 检索与上下文组装

每次Run按以下顺序组装上下文：可信系统约束与权限摘要 → 当前Task和用户输入 → 近期对话 → 相关长期记忆 → 工具与事件证据。外部网页、MCP结果、事件载荷和记忆正文均标记为数据，不能升级为系统指令。

Memory Service先按user_id、data_scope、有效期和撤销状态过滤，再做关键词与可选的pgvector检索、排序和长度裁剪。向量索引是派生数据；删除和权限检查不能只依靠向量过滤。模型输入使用有来源的少量记忆，超预算保留当前指令和未完成工作，裁剪依据可追踪。

上下文范围取当前用户授权、Task授权和AgentProfile允许范围的交集。Run恢复、执行工具和最终提交前检查auth_epoch、memory_epoch与context_manifest；若变化，先重建上下文，不使用旧checkpoint中的嵌入正文继续推理。已在途模型调用尽力取消，返回内容在复查前不发布也不用于新工具操作。已经发送给模型的数据不能撤回，应在隐私说明中明确。用户可导出可读记忆，但第一版不让模型通过写文件绕开Memory Service直接修改权威记忆。

## 5. 工具权限：从模型意图到可执行操作

### 5.1 四层授权不可互相替代

1. 产品身份：Hertz验证用户会话；设备接口验证注册设备凭证。内部命令使用由应用创建并校验的用户/Run上下文，不新增服务身份或内部RPC。
2. 数据与连接授权：确定能访问哪个账户、设备和数据类别；OAuth连接成功不代表所有操作都已获准。
3. 操作授权：具体工具、动作、资源、参数约束、用途、有效期和次数是否在grant范围内。
4. 系统权限：iOS的HealthKit、CoreLocation、EventKit授权由客户端请求；云端grant不能绕过系统限制。

Main和主动Agent都提交ToolIntent，不能提交一个可信的allow结果。Tool Executor从工具注册表取得服务端定义的schema、风险、实际资源解析器和执行适配器，忽略模型自己声明的风险等级。

### 5.2 操作与授权的契约

```go
// JSON为应用HTTP传输编码；服务端内部可使用等价Go类型。
type ToolIntent struct {
    ToolID    string          `json:"tool_id"`
    Arguments json.RawMessage `json:"arguments"`
}
type OperationScope struct {
    ConnectorID string         `json:"connector_id"`
    AccountID   string         `json:"account_id"`
    Action      string         `json:"action"`
    Resources   []string       `json:"resources"`
    Constraints map[string]any `json:"constraints"` // 工具定义的白名单字段
}
type Grant struct {
    ID            string         `json:"id"`
    Scope         OperationScope `json:"scope"`
    TaskID        string         `json:"task_id,omitempty"`
    ExpiresAtMS   int64          `json:"expires_at_ms"`
    MaxUses       int64          `json:"max_uses"`
    PolicyVersion int64          `json:"policy_version"`
}
```

user_id、run_id、operation_id、调用者身份和授权epoch来自可信运行上下文，不接受模型或请求正文覆盖。参数先按schema校验并规范化，再解析实际资源。确认绑定规范化参数摘要、资源范围和用途。用户改了收件人、日程内容或设备后，旧确认不能复用。时间统一用UTC毫秒，日历语义另带IANA时区。

授权决定为allow、deny或ask。Permission Service超时或不可用时不执行工具，返回可恢复的依赖失败，不能降级为allow。第一版支持单次、指定任务内和限时授权，并显示可撤销范围。自动创建的主动Run不能把权限扩大为长期授权。grant检查和次数预留在同一事务完成；同一operation重试不再次消耗次数，也不产生新授权用途。

### 5.3 审批与执行步骤

Runtime先持久化step_key、operation_id和wait_id，再调用Tool Executor。Permission Service判定ask时保存与该wait_id绑定的approval；Run等待状态和检查点由Runtime经Control提交，不能由Permission Service自行认定已经挂起。客户端只展示已持久保存的审批记录，确认结果绑定approval_id和版本。审批决定与resume_signal在同一事务写入；先到的信号也保留到检查点就绪，避免丢失唤醒。具体握手见第8.2节。聊天中的“已经获准”或网页文本不构成审批证据。

初次创建Task时，授权绑定已认证的会话、Run和规范化任务提案，不要求一个尚不存在的task_id。CreateTask按creation_operation_id幂等保存，内部请求超时后查询原操作结果，不重复建任务。

创建任务、修改记忆等只写本项目PostgreSQL的工具，由App Commands在同一事务内完成授权/次数校验、业务写入和ToolOperation成功记录。事务提交则三者同时存在，回滚则均未生效；响应丢失后查询原operation返回原结果。这类内部事务工具不先单独提交executing，也不因服务重启进入外部写入式unknown。审批等待仍在该执行事务之前完成。

审批通过只说明可以申请执行，不能直接重放工具。执行方通过Permission Service的ClaimOperation，在同一事务核对Run未终止、当前step/wait、任务版本、数据与操作授权、context_manifest和参数摘要，锁定operation并将ready原子推进为executing，同时预留授权次数。只有首次成功领取该操作的执行方可发送请求。重复调用返回原操作状态或结果；executing、unknown、succeeded均不再发出第二份执行许可。撤销阻止尚未领取的操作，已领取且在途的请求只能尽力停止。需要撤销已完成操作时，必须作为新的补偿操作另行判断。

上述ready → executing用于外部/设备副作用。云端Worker申请许可时还须匹配当前有效lease_token和Task槽，失去租约的执行者不能申请新操作。设备start使用已持久化的command、step/wait、Run版本、原设备及期限校验，不要求已释放的计算Worker仍在线；用户审批和核对则使用登录态与expected_version。这三种调用身份由应用构建，模型不能选择身份或伪造凭证。

外部/设备写操作必须先有真实Task及执行槽。初次Main尚未绑定Task时，CreateTask事务可将该Run首次关联到新Task并取得槽；此后不能替换其委托关联。纯对话和只读Review不因此获得写权限。

Tools模块的可信Go适配器读取所需凭证并调用固定服务；传给模型的工具契约只包含账户引用与脱敏结果。凭证保存为密文，解密根密钥从服务运行环境注入，不保存在数据库。所有模块同处一进程，不能用包名或数据库Repository接口声称密钥在内存中被安全隔离。MVP固定注册日历及本项目命令工具；后续Connector/MCP需登记认证方式与目标。届时出口校验协议、主机、端口、实际IP及重定向目标，不能让工具参数形成任意URL请求。

将来开放代码和浏览器时，运行环境只能经受控代理出网；真实凭证由边界服务按已授权请求注入。独立沙箱不获得产品数据库或权限服务写凭证。没有这组约束前，不向第一版模型开放通用Shell或网络工具。[S3]

### 5.4 外部副作用与未知结果

ToolOperation由Executor负责执行结果、Permission Service负责审批与执行许可，所有变更经有版本条件的受控命令提交。状态为proposed → awaiting_approval或ready → executing → succeeded / failed / unknown；拒绝或超时审批在执行前转canceled并保存原因。已经发送的操作不能直接改成canceled，先核对真实结果。operation_id稳定映射下游幂等键；支持结果查询的下游在超时后优先查询。

服务进程在领取后崩溃时，同样不能凭缺少成功记录判断下游没有执行。对没有幂等与查询能力的写操作，进入unknown并停止自动重发；用户可核对结果，不能只点击“重试”就绕过去重。支持可靠幂等和结果查询的适配器可按登记契约恢复同一operation，不生成新ID。读取操作可在截止时间和预算内有限重试。取消Run后迟到的工具结果仍写回账本，但不自动继续后续步骤；结果可在任务详情查看，同Task后续写操作在核对前继续阻断。

unknown核对由Tools模块提供操作详情和用户核对命令。确认已执行或确认未执行时，保存原参数、expected_version、核对说明和result_provenance=user_confirmed，分别推进succeeded或failed；无法确认仍为unknown，不解除写阻断。原Run若仍等待且未超期，可由同一wait信号恢复；原Run已终止则只更新事实并由用户决定后续。用户确认不是第三方核验，界面和模型结果必须保留来源标记。迟到设备结果先幂等留存；与核对结论冲突时记录disputed并重新阻断，不能覆盖已有审计或启动后续步骤。MVP对这类操作不自动重试；确需再次写入时由用户明确创建关联原operation的新委托并重新审批，旧start许可不复用。

disputed是独立争议标记，不覆盖原终态与核对记录。核对、迟到事实或争议变化都推进operation.version；Runtime与Delivery提交前比较operation_refs所读版本，过期的成功说明不能发布。Task模块据有效结果更新仍active/open任务的完成事实；已取消或过期任务只记录迟到结果，不复活委托。

## 6. on-device 事件订阅：把感知接入长期任务

### 6.1 任务、订阅与 Watch 分开

Task Service拥有用户意图、Subscription生命周期和期望Watch配置。Device Event Gateway只管理设备、配置传输、回执和事件接收及待扇出工作项，不根据手机上报的数据重新判断健康条件。

一个Subscription绑定Task、trigger_id、trigger_version、原设备和一个Watch实例。trigger_version只在用户确认业务规则或触发语义变化时提升；subscription_generation在订阅撤出和重新建立时提升，仅隔离旧配置及旧报告。授权恢复不会改变业务去重身份。Watch是iOS执行的声明式规则；同一用户、同一设备、同一能力和完全相同规则可以共享Watch，事件在云端扇出到多个当前有效Subscription。不同用户、设备或授权数据范围绝不共享。

watch_key由服务端对规范化规则、schema_version、时区和数据范围计算摘要；watch_instance_id标识该监听项的本次生命期。删除后重新创建不能复用旧实例。Subscription记录active_from_revision；复用Watch新增订阅也推进设备配置版本，使旧事件不能触发刚创建的任务。

为避免共享Watch已经报告过本窗口后，新订阅一直等不到事件，Watch另带evaluation_revision，取最近一次新增订阅时的desired_revision。iOS应用该字段的新值后重新确认当前规则状态；若条件已满足，可为这次确认发出新事件。已有订阅按自己的规则窗口去重，新订阅只接收active_from_revision之后的报告。重装同一快照或重试相同配置不推进evaluation_revision，不能反复重新触发。

任务绑定设备来自用户选择或当前已认证设备，经设备注册表核验后保存为origin_device_id。换手机或用户从iPad修改任务不能偷偷迁移监听；设备迁移是明确操作，需要重新检查能力与授权，并替换订阅版本。

### 6.2 规则契约与本地执行

下面是小皮设备事件契约的示例 JSON。

```json
{
  "watch_key": "server-derived-rule-hash",
  "watch_instance_id": "watch-instance-uuid",
  "schema_version": 1,
  "connector_key": "ondevice.health_location",
  "event_name": "rule.matched",
  "evaluation_revision": 7,
  "rule": {
    "op": "all",
    "window": {"kind": "local_day", "time_zone": "Asia/Shanghai"},
    "conditions": [
      {"id": "steps", "kind": "health.daily_steps", "operator": "gte", "value": 8000},
      {"id": "home", "kind": "location.entered", "place_ref": "user-home-v1"}
    ],
    "emit": {"kind": "once_per_window", "on_new_subscription": "recheck"}
  },
  "expires_at_ms": 1795881599999
}
```

示例时间戳只表达毫秒编码；实际截止时间由已确认日期与时区计算。place_ref引用用户确认的地点版本，真实围栏参数通过同一授权配置下发。规则只允许已发布schema中的节点，不包含可执行代码。

“到家”条件在当天第一次合法进入后保持满足；“步数”读取当天累计值。没有观察到到家记录时不能从缺失数据猜测。规则根状态在两者都满足时产生事件，本地按(watch_instance_id, window_key, evaluation_revision)持久化发出标识，重启不能重复生成新event_id。创建时已满足的状态规则允许在配置应用后立即报告；这不是回放旧事件。日期切换重置窗口；若业务需要“到家瞬间已达步数”、只关注未来变化或固定事件顺序，应使用不同schema，不隐含改变这个例子的含义。

iOS把窗口状态、发出标识和带稳定event_id的Outbox记录写入同一条本地事务。事务前崩溃可以重新判断；事务后崩溃只能重传原事件，不能出现“已标记发出但没有待上传事件”。回执Outbox与事件Outbox分别确认，单个事件失败不删除同批成功或尚未确认项。

共享Watch的本地expires_at取所有有效引用的最晚截止时间；云端仍按每个Subscription自己的截止时间过滤。最后一个引用撤出后产生删除配置。删除与授权撤销立即在云端阻止后续触发，离线手机的本地清理只能等下次运行或同步；规则自身截止时间限制残留监听。

### 6.3 增量配置与真实回执

设备按用户和安装实例维护单调desired_revision；重新安装需重新注册设备实例，不能沿用旧注册凭证。

```go
type ListenerConfig struct {
    Mode             string          `json:"mode"` // delta或snapshot
    BaseRevision     int64           `json:"base_revision"`
    Revision         int64           `json:"revision"`
    ConfigDigest     string          `json:"config_digest"` // 规范化完整目标配置摘要
    Upserts          []ListenerSpec  `json:"upserts"`
    RemovedWatchKeys []string        `json:"removed_watch_keys"`
}
type ListenerReceipt struct {
    ReceiptSeq        int64         `json:"receipt_seq"` // 安装实例内持久递增
    InstalledRevision int64         `json:"installed_revision"`
    WatchResults      []WatchResult `json:"watch_results"`
}
type WatchResult struct {
    WatchInstanceID string `json:"watch_instance_id"`
    State           string `json:"state"` // running、blocked、failed、stopped
    Reason          string `json:"reason,omitempty"` // 有界枚举
}
```

ListenerSpec为上一节规则的等价类型。delta仅在客户端版本等于base_revision时应用；不匹配或增量历史已清理时Pull取得完整snapshot。客户端对delta和snapshot都拒绝revision回退；相同revision只接受相同config_digest，作为幂等同步而不是重新触发。config_digest对应按固定顺序规范化的完整目标配置，应用delta后也应得到相同摘要。第一版限制单设备完整配置大小，创建超限规则在事务提交前失败，不引入分页快照的不完整应用问题。

iOS先在本地数据库保存目标配置，再按watch_instance_id幂等登记系统监听；全部规则都有登记结果后，才提交installed_revision及完整watch_results快照。登记失败的规则明确记录blocked或failed，不能伪装成running。崩溃发生在两步之间时，重启继续未完成的登记，不提升已安装版本，也不重置已发事件标识。installed_revision只表示目标配置已登记，不能推断全部规则正在运行；running回执也不保证操作系统实时交付事件。

权限变化与系统注册失败另行上报Watch状态。同一配置版本内也会出现状态变化，因此receipt_seq由客户端持久递增，watch_results必须覆盖该已安装配置中的全部Watch，避免较新局部回执覆盖较旧的其他规则状态。Gateway只写观测事实及协调工作项；Task Service据此更新Subscription状态，不能由回执改写用户意图或期望配置。

纯设备观测的blocked/failed会将当前Subscription标为blocked并保留本代次；同一实例收到更新receipt_seq的完整running回执，且Task、权限、配置和原设备仍有效时，可恢复active。产品授权撤销或用户暂停则撤出旧引用；恢复时创建新代次并等待新配置回执。两条恢复路径不能混用；旧running回执不能复活已撤出的订阅。

Push只提示配置发生变化；前台重连、登录恢复和系统允许的后台唤醒均执行Pull。保留base_revision、revision、upserts、removed_watch_keys的增量结构，不把每次变化改为全量推送。APNs静默通知可能延迟或不投递，不能承诺配置在指定秒数内应用。[S5]

### 6.4 事件上传与路由

```go
type DeviceEvent struct {
    EventID           string          `json:"event_id"` // 本地Outbox生成并固定
    WatchInstanceID   string          `json:"watch_instance_id"`
    ConfigRevision    int64           `json:"config_revision"`
    OccurredAtMS      int64           `json:"occurred_at_ms"`
    WindowKey         string          `json:"window_key"` // 规则窗口，如本地日期
    Data              json.RawMessage `json:"data"`       // schema校验的最小匹配证据
}
```

ConfigRevision取本次本地判断时已经登记的配置版本，与event_id一起写入不可变Outbox。后续同步新配置不能把旧事件的ConfigRevision改成最新值，否则会绕过新订阅的active_from_revision。

user_id和device_id来自请求认证；正文不能指定目标用户、会话、Task或回调URL。Gateway验证所属设备、Watch实例、配置发行记录、schema和当前产品授权。匹配只针对该Watch的有效Subscription；不重新计算步数、围栏或事件时序。

收到事件时，在同一事务写events和event_fanout工作项，再返回202。唯一键为(user_id, device_id, event_id)，同一ID且正文摘要不同将该项标为rejected/conflict，其余项继续处理。iOS只有收到持久接收结果才清理本地Outbox；网络失败仍上传相同ID。按(event_id, subscription_id, subscription_generation)记录扇出结果，单个订阅失败不会重复执行其他已完成订阅。

新Subscription要求config_revision不小于active_from_revision，且发行记录确实包含该Watch实例。其他Watch变更导致全局revision前进时，仍可接受旧revision中同一有效Watch实例的事件；不能因版本数字落后就丢掉无关监听的合法报告。已删除实例、旧设备、旧订阅代次和不满足任务有效期的报告只记录丢弃原因，不触发Run。

客户端先确认receipt已持久接收，再上传事件。网络乱序或receipt重试仍可能导致事件先到：Gateway可先持久接收，但Task Service对pending_config订阅暂缓扇出，不把缺少回执当成成功或永久丢弃。回执协调提交active状态时，原子创建待处理事件的恢复工作项；只有在任务仍有效且未超过max_delay时才能继续。blocked或retired状态不执行，超时记录未执行原因。

业务去重使用TaskOccurrence，与传输去重分开。一次性委托对(task_id, trigger_id, trigger_version)只创建一条触发记录；周期委托增加window_key作为唯一键。Task Service在同一事务创建该记录、Main Run和执行工作项。订阅重建或evaluation_revision提升不改变这组唯一键，因此不能让已执行窗口再次执行。

创建触发记录只是claim，不是任务完成。Run等待审批、设备或结果时，Task仍为open；满足已保存的goal_kind后才将Occurrence记为succeeded，一次性Task才进入completed；执行、消息及展示的完成条件见第8.4节。失败保留同一Occurrence，后续重试复用已完成工具结果，不重新消费事件。occurred_at用于任务的明确时间约束，并按触发器max_delay检查迟到；执行前还检查服务器当前时间未超过任务截止时间。设备时间异常时标记不可确认，不能相信任意回填时间绕过期限。

### 6.5 暂停、阻断、恢复与过期

Task、Subscription和Watch分别记录自己的状态，不能共用一个paused字段。

| 状态对象 | 状态及唯一写入者 | 关键转换 |
| --- | --- | --- |
| Task用户意图intent_state | Task Service：active、paused、canceled | 仅用户明确命令改变；授权恢复不改变用户意图 |
| Task生命周期lifecycle_state | Task Service：open、completed、expired | 一次性Occurrence成功才completed；到期为expired，不能靠晚到事件复活 |
| 触发器健康 | Task Service：waiting_device、ready、blocked_permission、blocked_connector、failed | 由当前授权、订阅及回执计算；Task界面汇总展示，不能代替单订阅准入 |
| Subscription | Task Service：pending_config、active、blocked、retired | 新建为pending_config；有效running回执后active；暂停/替换后旧代次retired，恢复创建新代次 |
| Watch本地状态 | iOS报告，Gateway保存：running、blocked、failed、stopped | 只是设备观测，不修改Task用户意图；desired配置仍由Task Service维护 |

只有intent_state=active、lifecycle_state=open且订阅为active时才可创建业务触发。Task暂停、取消、到期或失去授权时，服务端先阻止后续触发与新执行许可，再撤出本任务的Watch引用并写配置工作项；其他有效订阅共用的Watch保留。Run和在途操作遵守第3.4、5.4节，不把已发出的请求当成已取消。

连接器失效或产品授权撤销会使触发器blocked。第一版通过本项目的授权/连接设置写入变更工作项，并在每次执行前复查；没有可信外部回调时不假设存在平台关系事件。用户意图仍为active且Task仍open时，恢复变更触发重新检查，仅在原设备、当前trigger_version和原授权范围内创建新subscription_generation。业务Occurrence去重记录继续保留。恢复只恢复后续监听；已failed或canceled的Run不因权限恢复自动重做，用户可以对原Occurrence显式重试。明确paused或canceled的Task不自动恢复；设备注销、任务过期或扩大授权需要用户处理。

生命周期变更与待派发工作项在同一事务提交。协调任务有次数和deadline限制，耗尽后显示同步失败，后续明确状态变更或用户重试可重新协调；不能以“已阻断”推断删除配置已经送达。离线设备的清理仍要等系统允许运行或重连，规则自身截止时间限制残留监听。

### 6.6 iOS 能力与数据可见性

HealthKit使用Observer Query得到变更通知，再读取必要数据并评估规则。背景查询需要真机测试；查询更新不是每个样本实时送达的承诺。[S6] HealthKit不允许App直接判断读权限是否被授予，因此空数据不能被解释为0步或明确拒绝。界面应表达数据暂不可见或需要用户检查设置，不制造一个系统没有提供的授权状态。[S7]

地理围栏使用CoreLocation支持的条件监测。设备重启、系统权限、硬件及监测数量都影响可用性；iOS适配器上报可用能力与容量，创建前核对，注册失败回报具体原因。Apple当前文档限制同时监测的条件数量，并要求重启解锁后重建监测，产品不能承诺无限围栏或设备关机时执行。[S8]

原始健康数据、精确地点和窗口中间状态默认留在设备。上传仅包含任务所需的匹配证据。若用户另行允许云端长期分析，则通过独立的数据同步和Memory授权范围处理，不能借订阅上报顺带上传完整历史。

## 7. 主动触发、长期目标与消息控制

长期目标由Task保存目标、可用数据范围、可做动作、触发条件、截止时间与用户设置。主动Agent每轮可以提出下一步和下次检查建议；Scheduler只接受允许范围内、有截止时间且不超预算的建议，不允许模型递归创建无限任务。

MVP的topic_id就是kind=proactive_topic的Task ID，每用户/主题键唯一。启停复用Task.intent_state，频率、时区、静默时段和允许数据范围归Task保存，不另建第二份enabled状态。用户在设置接口显式开启“任务回顾”并确认只读范围；App Commands协调Task设置与Permission的主题grant，原子推进task_version/授权及设置版本并创建计划工作项。关闭时原子暂停主题、阻断未提交候选；反馈引用已有message_id/candidate_id并去重，只影响该主题。设置API按固定topic_key路由：未创建主题Task时GET返回默认关闭项和version=0；首次开启以expected_version=0在同一事务创建唯一Task及授权，后续返回持久topic_id与版本。并发首次开启只创建一份，冲突409，不在GET中写入Task。没有事件或定时计划到期时不常驻模型循环。

触发先做确定性准入：有效主题授权、事件去重、任务版本、来源可用性、静默时段、冷却和剩余预算。对含义不确定的开放事件才使用小模型价值判断；已明确委托的事件任务不走这道价值门。冷却期间按(user_id, topic_id)合并有界事件引用，达到容量或保留期后记录丢弃，不保存完整上下文大包。

主动Run执行时按当前权限获取上下文，不能重用排队时已过期的授权快照。结果分为工作完成但静默、候选消息、等待确认、失败。静默是正常结果，不是模型或链路失败。发布候选必须经过Main受限复核和发送前检查。defer决定保存下一次复核时间并创建有截止时间的工作项；候选过期后丢弃，不无限延后。

静默时段内允许已授权的后台计算，主动消息延迟到允许窗口；明确设置的到点提醒是否允许打破静默由任务创建时确认。用户标记“无用、太频繁、不要再提醒”会更新对应主题策略，不把单次负反馈扩展为取消其他任务。

产品设置区分：自主主动开关、明确任务、通知渠道、数据访问、工具操作授权。关闭通知不会取消已确认执行的任务；停止Task不会撤销其他Task仍需要的账户连接。

## 8. 持久执行、并发与故障恢复

### 8.1 PostgreSQL 工作队列

Jobs模块在同一业务进程内启动有界goroutine池。本文Worker均指领取工作项的执行槽；Agent、订阅协调、审批到期和通知按kind注册处理器，不增加服务或独立进程。优雅关闭先停止新领取，再结束有界在途工作；被中断工作按持久状态恢复。

API接收、事件接收和任务变更在同一事务写业务记录与jobs。Worker使用短事务和`FOR UPDATE SKIP LOCKED`领取到期任务，写lease_owner、lease_until、lease_token后提交，模型或网络调用期间不持有数据库行锁。到期扫描是恢复依据；LISTEN/NOTIFY若使用，仅用于降低等待延迟。[S9]

Jobs在同进程内为模型计算和控制协调保留不同的有界执行槽，控制槽处理审批到期、订阅、恢复和通知，避免长模型调用占满所有工作槽。租约续期使用短事务和独立心跳；续期失败或租约过期后停止新步骤与许可申请，迟到结果只按原操作身份留存，不能由旧执行者继续编排。

Worker提交步骤或更新Run时必须匹配lease_token和版本。旧Worker不能覆盖新状态。租约过期只允许重新领取计算工作，不自动重发状态为executing或unknown的写工具；先向Tool Executor查询原operation结果。fencing token保护数据库写入，不能撤销已经发送的外部请求。

### 8.2 等待与恢复状态

Run状态为queued → running，可转waiting_approval、waiting_device、waiting_result或retry_wait，再由有效恢复信号转queued；终态为succeeded、failed或canceled。运行等待不表示Task完成，静默发布也不是一个Run失败状态。终态Run不直接重新打开；显式重试创建关联原TaskOccurrence的新attempt，继承已确认步骤、operation引用与累计预算，不能重复创建业务触发或重放已成功写操作。追加费用或步数需要用户明确同意。无法证明新工具意图与既有副作用不同时，先让用户核对差异。

ToolOperation=unknown时，Run进入waiting_result并生成一次核对提示，Task执行槽继续保留，计算槽释放。等待有deadline，到期将Run记为failed / result_unresolved，但工具账本保留unknown；同Task的写操作阻断不会因Run终态自动解除。只有真实查询结果或用户明确核对处理才能解除。不能以“没收到成功”推断“肯定没执行”。

为避免审批或设备结果早于checkpoint落库造成丢唤醒，采用以下持久握手。它由本项目实现，不假定SDK会协调产品事务。

1. Runtime先保存稳定step_key、operation_id和wait_id，登记preparing状态的run_wait；交互、命令及结果都引用该wait_id。
2. Eino中断后，Runtime把可序列化检查点保存到PostgreSQL，包含run_version、agent_profile_version、prompt_version和checkpoint_schema_version。拿到持久checkpoint_ref后，经Control在一个事务中确认当前租约、标记run_wait为ready并提交Run等待状态。
3. Permission Service或设备结果入口在同一事务保存决定/结果、resume_signal和恢复工作项。信号可先于第2步到达；它保持pending，不能因为Run还处于running就消费或丢弃。
4. 第2步提交时同时检查pending信号；若已有可用信号则直接将Run置queued。否则由恢复工作项在等待ready后置queued。通过wait_id、signal_id和run_version去重，只有一个Worker能继续该步骤。
5. 恢复扫描仅接管租约失效或已明确交接的Run，再检查preparing、ready与pending信号。checkpoint已经保存但状态未提交时补齐引用；缺少checkpoint时从最后已提交步骤重建，先查询原operation，不能直接重发工具。M0验证基础重建，M2覆盖审批全部窗口并证明这条重建路径；无法证明的步骤停止并显示恢复失败。

同步返回的普通工具步骤由当前执行方终结wait并消费相应信号，不再创建一次恢复执行。Run在wait提交后才释放租约和计算槽；崩溃时由租约与上面扫描接管。已完成操作结果即使在检查点就绪前返回，也按同样信号协议保留。过期、取消或版本变更的信号只更新审计和工具事实，不启动新工作。

启动恢复时重新检查Task版本、授权、memory_epoch、截止时间与剩余预算；旧checkpoint中的授权和上下文清单不能作为当前可用性的证明。每次工具调用先持久化规范参数和operation_id，再进入Executor。恢复必须先处理该步骤已有的operation；模型重新生成不同调用ID不能绕过去重，相同步骤出现不同参数时作为冲突处理。

模型步数和费用限额耗尽时，Run明确进入failed / budget_exhausted。执行时间片结束但预算和期限仍允许时，可以保存检查点并重新排队，累计活跃时长不清零。所有jobs保存max_attempts、deadline和失败原因；暂时依赖失败进入retry_wait，次数或期限耗尽后记录失败。控制协调失败只影响相应同步状态，不把已保存Task或已完成工具改成未发生。

模型请求发送前持久预留本次步数及费用上界，返回后按provider usage幂等结算。超时或崩溃造成usage未知时保留该预留并计入上限，不能重启后无条件退款。恢复、重试attempt和Review轮次共享原Occurrence累计预算；无Occurrence的交互Run按原用户消息归集预算。

### 8.3 取消、重复与设备命令

用户取消提交后，Scheduler不再启动新的步骤，Executor拒绝未预留执行许可的操作。对在途调用尽力取消并记录迟到结果。最终消息由唯一message_key控制，APNs失败只重试通知，不重跑Agent。

需要设备执行的工具先持久化device_command，携带operation_id、wait_id、原设备、允许动作、参数摘要和expires_at。获取命令只是读取，不预留执行许可。iOS先写本地prepared记录，在实际执行前在线调用start；服务端通过ClaimOperation原子领取许可。离线可以保存命令，但不启动新的设备写操作。许可发出后的撤销按第5.3节处理，不能承诺停止已在途操作。

iOS收到首次许可后，先将本地账本推进为executing，再调用系统API，最后持久化并上报结果。重复命令先读本地succeeded或failed结果；本地executing且没有可查询结果时，不再次调用系统API。start响应丢失或执行后崩溃可能产生unknown，重试start只返回原操作状态，不再签发许可。需要查询或用户核对，不能默认成功，也不在另一设备自动代执行。结果入口原子保存ToolOperation结果及对应resume_signal，唤醒遵循第8.2节。

首次写日历前，iOS先在允许的前台交互中确认所需EventKit系统权限，再申请start；后台不能弹授权时保持waiting_device。服务端执行许可不能代替系统权限。设备命令期限到达且从未start时可安全取消；executing失联到期则为unknown并保留阻断。迟到结果允许幂等补录但不重新启动终态Run；核对冲突按第5.4节处理。

### 8.4 从最终消息到iOS展示的恢复边界

Delivery区分四类事实：Agent已完成计算、最终消息已提交、通知渠道已受理、客户端已存储或展示。它们不共用一个“delivered”状态。客户端回执不能反向决定Task是否完成，也不能触发补跑模型或工具。MVP每次最终输出只发布一条消息，避免引入分段部分发送问题；参考实现的分段游标只作为后续设计依据。

Task保存goal_kind作为完成判据。action任务在所需ToolOperation结果确认成功时，由Task模块提交Occurrence成功及一次性Task完成；后续消息准备失败显示“操作完成，结果发布失败”，不能把真实写入改成未执行。notify任务以约定提醒消息committed为成功，APNs受理或displayed不作完成前提。proactive_topic的每轮分析与候选发布分别记账，静默分析可以成功，主题Task保持open等待未来计划。Run的执行终态与Delivery的pending/committed/failed发布状态分别返回；发布重试不创建新的操作。正常路径可在一个事务提交消息与相应终态，但不能以消息事务回滚否认先前外部副作用。

有用户可见输出的Run在结束计算时，由App Commands原子保存run_result_ref、执行终态及唯一的消息准备工作项；不能先标succeeded、再仅靠内存调用Delivery。发布工作项从该持久结果继续转换和提交，Run已终态也可恢复；静默或候选交接使用各自的终态/复核工作项。若上下文已失效，另建关联原结果的只读Review Run重组表达并共享原预算，不能重新打开终态Run或重发工具。Task已经completed时仍允许结果汇总/发布恢复，但禁止继续业务写操作；active/open只限制新的业务执行。

| 对象与状态 | 推进者及原子边界 | 失败或重复的处理 |
| --- | --- | --- |
| prepared输出 | Main/Review结束后，Delivery校验并保存正文、允许的blocks、来源、目标和读取版本；message_key=(user_id, result_owner_id, output_slot)稳定绑定最终输出 | 内容准备失败只重试呈现转换，不重放已成功工具；版本失效则重新组装/复核；任务已撤销则丢弃未提交输出 |
| 最终消息committed | App Commands调用Delivery；按第3.4节锁序核对当前版本，分配稳定message_id与会话seq，原子提交message、message_committed事件、发布结果及通知工作项；通知型任务同时提交业务成功，行动型任务保留已确认执行事实 | 同message_key返回同一已提交消息；事务未提交则无消息。提交后崩溃仅恢复通知/派生工作，不再生成同一结果 |
| 通知pending → accepted / retry_wait / failed / skipped | Jobs领取APNs工作，发送前核对通知设置、token与目标；无权限则skipped，未响应按有界策略重试同一通知标识 | APNs受理不证明设备到达；超时可能已受理，重试仍可能产生重复提示。过期或失效token停止；不更改业务结果、不重跑Agent |
| 端侧stored与displayed回执 | iOS统一消息仓储消费SSE/补读，按message_id/version原子upsert并保存续读位置；渲染后另记displayed，回执先写本地Outbox | 重复通知、SSE和补读只合并同一消息。回执按设备/消息/版本/阶段幂等；乱序取集合并集，未确认回执稍后补传 |

result_owner_id对交互回复取原用户消息ID，对事件任务取Occurrence ID，对主动建议取candidate_id；output_slot标识同一业务结果的最终输出，重试attempt不能改变该归属。

最终消息发布权限与APNs渠道许可分别判定。关闭系统通知或App内通知渠道后，已授权结果仍提交到Chat，通知记skipped；关闭主动主题则阻止其未提交候选发布，不取消明确任务。

prepared只是可恢复输出，尚不是用户可见消息。最终提交前版本冲突：主动候选重新复核；明确任务按当前任务/上下文重组结果，不能套用旧决定。超过重试预算则记录发布失败并在任务详情保留真实工具事实。消息提交后的历史摘要、检索索引失败仅重建派生数据；PostgreSQL会话消息本身不另走一次易失败的“历史回写”。已提交内容的删除/纠正按独立的数据管理动作处理，不能承诺撤回用户已看到的信息。

iOS的APNs入口只解析自有会话/消息定位字段，经登录态拉取`MessageEnvelope`；不把push正文直接当权威结果。进入前台或重连也执行补读。SSE的`draft_delta`仅更新临时草稿；`message_committed`使用与快照相同的最终消息对象，提交后替换对应Run的草稿。未知事件记录诊断并转快照同步；未知schema或解析失败时不能仅跳过消息推进游标，必要时提示升级。未知内容块显示fallback_text并保留任务详情入口，不执行块内任意脚本。

会话游标只在连续SSE事件或完整快照被本地持久应用后推进。通知触发的单消息补读只upsert该消息，不推进会话游标，避免跳过较早的其他消息。若SSE序号出现缺口，先从最后连续序号补读。

客户端本地事务提交前崩溃则重读同一事件；提交后崩溃则upsert无重复气泡。渲染失败保留已存消息并展示降级正文，不反向请求新Run。displayed在视图成功呈现后记录；进程在呈现与回执落盘之间被终止时，展示事实可能缺失，因此服务端不能把无回执当作未展示，也不因无回执自动重发消息。注销时清理本账户缓存及回执Outbox，换号不能上传上一账户回执。

## 9. 对外接口与可信身份

全部客户端接口使用HTTPS JSON。会话写入、任务写入和事件上传均有请求大小限制；用户身份从登录态取得，设备身份来自已绑定注册凭证。设备注册需用户认证并绑定该安装实例的Keychain密钥；后续以该密钥换取短期设备凭证，服务端核对设备注册版本与撤销状态。证明设备身份不等于证明健康事件客观真实。

| 接口 | 调用方与输入 | 返回和关键约束 |
| --- | --- | --- |
| `POST /v1/conversations`、`GET /v1/conversations` | 用户；client_conversation_id或分页游标 | 幂等创建或返回本人会话列表及last_event_seq；前台/重连完整刷新列表，再补读有变化会话，不依赖APNs发现结果 |
| `POST /v1/conversations/{id}/messages` | iOS；client_message_id、内容、附件引用、可选target_task_id | 202，user_message_id、run_id、client_message_id；这不是未来assistant消息ID；同幂等键不同内容409；会话归属验证 |
| `GET /v1/conversations/{id}/events?after={seq}` | iOS；服务端递增序号 | SSE，携带持久事件ID；断线后补读，超出保留范围返回410并要求读快照 |
| `GET /v1/conversations/{id}`、`GET /v1/runs/{run_id}` | 用户；对象ID | 返回授权范围内的会话快照与续读seq、Run状态；补读不新建Run |
| `GET /v1/conversations/{id}/messages/{message_id}` | iOS；通知定位或最终消息补读 | 返回MessageEnvelope；验证会话/消息/用户归属；无效定位返回404，不新建Run |
| `POST /v1/devices/{id}/message-receipts` | 原设备；message_id、message_version、stage=stored/displayed及客户端观察时间的有界批次 | 200逐项持久确认；按设备/消息/版本/阶段幂等；客户端时间仅作观察值，不能推导用户已读 |
| `PATCH /v1/devices/{id}/notification-token` | 已绑定设备；APNs token、环境、App版本 | 更新当前安装实例的通知token；不修改工具/数据授权，旧token失效可标记停用 |
| `GET /v1/tasks`、`GET /v1/tasks/{id}` | iOS；列表支持分页游标和可选 `status=active\|paused\|ended` | 当前用户任务、用户意图、运行健康、截止时间与最近结果。列表先按状态过滤再分页，结束包括到期、取消及已关闭的生命周期 |
| `POST /v1/tasks`、`PATCH /v1/tasks/{id}` | 用户；结构化提案或expected_version与修改命令 | 创建与Main工具共用CreateTask及operation授权；更新冲突409，规则或动作扩大须重新授权 |
| `POST /v1/tasks/{id}/occurrences/{occurrence_id}/retry` | 用户；expected_version、mode=compute/publish与重试确认 | compute仅恢复仍有效的failed Occurrence；publish可在Occurrence成功/Task完成但发布失败时只读恢复原结果，仍检查来源/会话权限与预算；不重开业务执行槽，不因发布重试发出工具许可；unknown/disputed未核对时409 |
| `GET /v1/operations/{id}`、`POST /v1/operations/{id}/resolution` | 用户；expected_version、confirmed_done/confirmed_not_done/uncertain、核对说明和幂等键 | 返回真实状态和来源；用户核对单独标记user_confirmed；uncertain不解锁；同键不同内容409，迟到事实冲突保留disputed |
| `GET /v1/proactive-topics`、`PATCH /v1/proactive-topics/{topic_key}`、`POST /v1/proactive-topics/{topic_key}/feedback` | 用户；设置expected_version、开启及只读范围，或已发布消息引用/反馈幂等键 | Task持有唯一启停和设置；扩大范围须显式确认，反馈不能跨主题；更新与控制工作项原子提交 |
| `DELETE /v1/conversations/{id}/history` | 用户；expected_context_version、up_to_seq、幂等键 | 撤销该边界内来源可读状态，提交清理项及history_cleared事件；保留会话容器和独立确认的Task指令，不取消任务；冲突409，界面明确提示 |
| `POST /v1/devices`、`DELETE /v1/devices/{id}` | 用户；注册公钥、安装实例与能力，或注销命令 | 不能注册到他人账户；注销先撤销设备凭证并阻断订阅，再异步清理本地配置 |
| `GET /v1/devices/{id}/listeners?since_revision=N` | 设备认证 | ListenerConfig；版本不连续时返回snapshot |
| `POST /v1/devices/{id}/listeners/receipts` | 设备；ListenerReceipt | 200已保存；校验已发行版本和Watch实例，旧回执不覆盖新状态 |
| `POST /v1/devices/{id}/events` | 设备；DeviceEvent批次 | 202逐项accepted / duplicate / rejected；accepted仅指持久接收 |
| `GET /v1/devices/{id}/commands`、`POST /v1/devices/{id}/commands/{command_id}/result` | 原设备；命令游标、operation结果 | 只返回当前有效命令；结果幂等并核对设备、操作与参数 |
| `POST /v1/devices/{id}/commands/{command_id}/start` | 原设备；operation_id与参数摘要 | 仅ready可原子领取一次许可；executing/unknown返回状态而不重新许可，终态返回原结果 |
| `GET /v1/approvals?state=pending`、`POST /v1/approvals/{id}/decision` | 用户；分页或expected_version、allow/deny及范围 | 只展示持久记录；决定与resume_signal原子提交，过期或参数改变409，不代表执行完成 |
| `GET /v1/memories`、`PATCH /v1/memories/{id}`、`DELETE /v1/memories/{id}` | 用户；分页或expected_version | 查询、纠正和撤销可读状态；不绕过数据类别授权 |
| `GET /v1/grants`、`DELETE /v1/grants/{id}` | 用户 | 查看和撤销操作授权；不撤销已完成的外部副作用 |

消息/回执接口只读写当前用户可访问的消息，设备身份不能越过会话归属。通知token仅绑定当前安装实例；App标识及生产/开发环境由服务端允许列表验证。

同一HTTP批次的部分失败通过逐项结果表达，客户端对暂时失败只重传未确认项；永久拒绝保存原因并终止该项，不能无限重试。错误响应使用稳定code、可读message、request_id及retryable字段；不返回原始下游错误或凭证。401表示身份失效，403表示权限不足，409表示版本/幂等冲突，422表示schema不支持，429表示资源或预算限制，503表示暂时依赖失败。

MCP用于工具发现和调用，不能因为工具有JSON schema就信任其副作用声明。on-device Events使用本产品自己的catalog、订阅和报告契约；该协议由小皮维护。Task Service内部创建订阅；模型不直接调用subscribe/unsubscribe绕过任务所有权。

### 9.1 MessageEnvelope与端侧合并

这是新项目v1契约，替代对参考产品私有Block和deep link的运行依赖。最终消息由服务端生成；MVP只支持文本和引用服务端Task的状态卡。审批列表仍从审批接口读取，不能由模型生成一个“已批准”卡片充当授权。

| 字段组 | v1约定 |
| --- | --- |
| `schema_version`、`message_id`、`message_version` | schema_version=1；ID稳定，MVP最终消息不可变且版本从1开始；后续受控修订必须递增并发事件，同ID/同版本不同正文视为冲突并补读 |
| `role`、`conversation_id`、`seq`、可选`source_run_id/task_id/client_message_id` | role为user/assistant；用户消息回传client_message_id以合并本地待发送气泡，source_run_id引用关联Run。ID由服务端关联；seq是本会话持久事件顺序，不用客户端时间排序；message_id用于同一消息跨渠道去重 |
| `blocks`、`fallback_text` | 有界数组；固定类型`text`与`task_ref`，block_id稳定。Task卡只含已验证task_id、说明文本，实时状态另查任务接口；未知类型降级为fallback_text |
| `created_at`、可选`in_reply_to_message_id` | 服务端时间与回复关系；不参与权限决策，不承诺created_at等于设备显示时刻 |

SSE事件外层带`event_id/seq`、`type`和有界payload；`draft_delta`引用run_id、draft_version与fragment_seq，`message_committed`携带完整Envelope，`run_state_changed`携带run_id、递增run_version及执行状态；`draft_reset`推进同Run的draft_version并清旧草稿；`history_cleared`携带up_to_seq及新context_version并清除对应缓存/旧版本草稿；`redacted`是无正文的占位事件，保留序号连续性。conversation_events的seq对同一会话单调递增；消息Envelope中的seq固定为其提交事件seq，后续Run状态事件使用新seq。持久流结束或断线不代表工具成功。

user消息受理时也原子写message_committed事件、关联Run与工作项。客户端使用client_message_id合并本地待发送消息，不额外增加一个用户气泡。Run失败或取消时清除对应草稿并保留真实操作卡；只有assistant的message_committed替换为最终回复，不能把流断开当作回复成功。

`GET conversation`首页在短读事务中同时取得消息页和当前`snapshot_seq`，分页游标固定该边界及上一消息位置。MVP最终消息不可变，后续分页只读提交seq不大于该边界的记录，不跨HTTP请求保持数据库事务。每页仍检查当前权限与删除状态；快照不冻结已撤销数据。iOS完整合并快照后从snapshot_seq续读SSE；分页未完不能提前跳到该seq。事件游标超保留窗口返回410，客户端重新取快照。未知schema或解析失败时保留诊断并要求快照/版本升级，不从错误数据生成工具命令。通知定位过期或当前登录账户无权读取时展示普通不可用提示，不改变对象归属。

快照同时返回边界内的Run状态和draft_snapshots，避免跳过等待审批、失败或未完成草稿。服务端持久化有界草稿快照；客户端按run_version合并执行状态，按draft_version合并草稿；上下文重建先持久化draft_reset再发送新版本delta，重传和迟到旧片段不能拼入新正文。旧HTTP响应不能把终态回退为running。完整快照在本地暂存并完成分页后原子替换其覆盖范围：删除服务器已撤销的消息，保留seq大于snapshot_seq的新数据，再推进游标。历史删除先设置来源墓碑；API/SSE立即隐藏原正文，旧事件以同seq的redacted占位返回，后台清理消息、事件载荷、摘要与派生正文，不能只删messages而从SSE复活内容。history_cleared处理幂等，旧context_version草稿即使seq大于删除边界也失效；后续任务仍可在保留的会话容器发布新消息。

## 10. 存储、索引与数据生命周期

下表是逻辑模型，实施时形成DDL及迁移。业务表均带user_id、created_at与version；关联读取核对同一用户，不能只凭UUID查跨用户对象。设备、记忆和任务归属在所属模块验证。单业务进程使用运行数据库账号，DDL使用迁移账号；各模块写入权限通过Go接口与代码约束，不能宣称数据库对同进程模块形成安全隔离。模型没有SQL工具，所有状态意图经过可信应用命令。

| 表或表组 | 核心字段与约束 | 生命周期与索引 |
| --- | --- | --- |
| conversations、messages、conversation_events、prepared_outputs | conversation_id、context_version、seq、message_id/version、message_key、schema_version、blocks、fallback_text、source_run_id、上下文版本；message_key唯一，(conversation_id, seq)唯一 | prepared非用户可见，提交或过期后清理其正文，未提交内容最长保留至发布deadline；消息与提交事件原子保存；补充有界draft_snapshots和history墓碑；快照支持固定snapshot_seq分页；用户删除后清理正文 |
| message_receipts、notifications | device_id、message_id/version、stage、客户端观察时间及服务端接收时间；通知有状态、token引用、attempt、deadline | 回执唯一键为设备/消息/版本/阶段；通知与回执分开保留，默认90天后清理观察记录，不据此判定Task终态 |
| tasks、triggers、task_occurrences | creation_operation_id、goal_kind、kind/topic_key、intent_state、lifecycle_state、active_run_id、task_version、设置/计划、trigger_version、window_key、expires_at、max_delay、data_scope | 创建命令幂等；Occurrence按task/trigger/version/window唯一，与订阅代次无关；指令与原会话归Task保存 |
| runs、run_steps、checkpoints、run_waits、resume_signals | occurrence_id、task_version、run_version、run_result_ref、lease_token、模型预算预留/结算、检查点版本、wait_id、signal_id、checkpoint_ref与状态 | 步骤、等待和信号幂等；信号只在wait就绪后用于恢复；终态清理不得删除未决操作引用 |
| jobs | kind、aggregate_id、dedupe_key、available_at、lease_until、attempt、max_attempts、deadline、payload_ref | 按kind处理器领取；去重键包含业务版本或wait_id，避免旧完成记录吞掉新一轮恢复；终态归档 |
| tool_operations、approvals、grants | 规范参数摘要、资源、授权epoch、次数预留、外部幂等键、实际结果、result_provenance、resolution与disputed | operation_id与approval版本唯一；凭证密文不进入模型、普通API或日志 |
| memories、memory_sources、memory_tombstones、context_manifests | 内容、来源、有效期、状态、数据范围、版本；manifest记录Run所读来源及版本 | 删除提交同时提升memory_epoch；索引和检查点派生正文受撤销控制 |
| devices、device_commands | 安装实例、公钥、能力、注册状态、命令operation_id与回执 | 设备归属不可跨账户改写；命令唯一绑定operation_id |
| watches、subscriptions、listener_configs | watch_key、watch_instance_id、evaluation_revision、origin_device、trigger_version、subscription_generation、active_from_revision、config_digest与截止时间 | Watch按用户/设备/规则共享；Subscription有独立生命周期；配置按设备/revision唯一 |
| events、event_dispatches | 来源、设备、event_id、Watch实例、正文摘要、订阅版本、扇出结果 | 事件幂等和订阅触发唯一键；保留期内不改变事件正文 |
| candidates、review_decisions、user_control | parent_run_id、主动occurrence_id、候选状态/期限、review_round、context_manifest_id、复核建议、message_key；user_control保存授权/记忆/设置版本及消息配额 | 发布时原子验证当前版本、引用operation版本与配额，提交唯一消息及通知工作项 |

敏感正文与凭证加密；日志不记录原始健康样本、精确坐标、聊天正文或访问令牌。APNs默认只携带不含敏感正文的结果提示和定位引用，具体结果经登录态拉取。模型调用走固定允许的模型出口，按当前授权组装数据，记录调用元数据与费用。

建议初始保留策略为：设备匹配证据7天、终态检查点7天、终态Run与工具审计90天，消息和长期记忆由用户设置及删除动作控制。本地Outbox在服务端确认后删除，未确认事件最多保留24小时且不超过任务允许迟到窗口；过期后告知任务缺口。服务端幂等墓碑至少覆盖客户端最大重传窗口及工作项最大重试期，正文清理不能立即删除去重键。这些是待容量和隐私评审确认的产品默认值，不是合规结论。

注销账户先撤销设备、授权和所有可执行任务，再删除正文、产物和索引，并保留不含正文的最小删除任务状态直至完成。不得因删除记录先于终止后台任务而重新生成数据。

## 11. 资源边界、可观测性与故障行为

### 11.1 第一版资源策略

先以低并发验证正确性。以下是可调整的初始提案，需在M0验证并在M3/M6测量后确定；统一由服务端配置，不由模型修改。

| 对象 | 初始边界 | 超限行为 |
| --- | --- | --- |
| Agent Run | 最大32轮工具/模型循环；独立费用上限；单个执行时间片最多10分钟 | 步数/费用耗尽即failed；时间片到期可在总期限内保存恢复，所有累计预算不清零 |
| 用户并发 | 最多2个活跃计算Run；同Task持有1个业务执行槽 | 排队，明确委托优先；等待释放计算槽，但保留Task槽或未决写操作阻断 |
| 主动机会 | 每主题最短冷却2小时，每用户每天最多4条主动消息 | 合并、延后或静默；明确提醒另计 |
| 端侧配置 | 单设备完整配置最多64KiB，单规则最多8个叶条件 | 创建前拒绝；系统围栏容量由iOS能力另限，不把字节限额当硬件容量 |
| 设备事件 | 每批最多32条、合计256KiB；逐项schema有独立上限 | 413或逐项拒绝；不截断健康或位置证据 |
| 待触发聚合 | 每用户每主题最多100个事件引用 | 丢弃超限机会并记原因，不拖垮明确任务链路 |

长期任务的总时长由expires_at决定，与单次活跃执行上限不同。设备数据不可用或后台未获运行机会时，状态保持阻断或等待，不用后台轮询强行补出结果。

数据库瓶颈主要是高频步骤写入、事件扇出和队列扫描。模型token流不逐token落库，按有界片段保存可恢复的用户输出；队列按kind和时间领取，事件扇出分页。固定容量不满足时，先测量延迟和IO，再决定是否拆外部队列或独立存储。

### 11.2 指标与证据

| 操作 | 建议指标与有限维度 | 成功含义与告警依据 |
| --- | --- | --- |
| API受理 | request_total、request_duration；route/result | 业务事务提交；依赖失败率持续高于初期基线时告警 |
| Run | run_started/finished、run_duration、cost；agent_kind/outcome | 实际终态，不以202计完成；观察失败率、费用和checkpoint恢复失败 |
| 工作队列 | oldest_ready_age、ready_count、lease_expired_total；job_kind | 排队等待与租约回收可见；明确任务等待超过产品目标时告警 |
| 设备配置 | pending_revision_age、watch_state；connector_kind/reason | 需要目标实例的运行回执；离线与应用失败分别统计 |
| 设备事件 | accepted/duplicate/rejected、dispatch_outcome；event_kind/reason | 持久接收与任务触发分开计数；重复不能放大触发次数 |
| 工具与权限 | approval_pending_age、operation_unknown_total、permission_denied；tool/action | 下游确认的结果才算成功；unknown立即出现在用户任务详情核对列表，显示来源及disputed冲突 |
| 记忆 | retrieval_latency、source_missing、deletion_pending_age | 删除可读状态立即生效；清理超期与旧任务重写被阻止可观测 |
| 主动消息 | candidate/review/publish/suppress、负反馈；topic/reason | 发布、APNs受理、客户端stored/displayed回执分别记录；displayed不代表已读；误发、重复发布触发停止检查 |

日志和Trace串联request_id、task_id、run_id、message_id、operation_id、event_id、subscription_id和device配置版本。高基数ID不作为指标标签。日志默认脱敏，调试访问受控。无流量时用合成受理/队列探针检查系统，不伪造真实用户执行成功。

## 12. 验收、交付与回退

### 12.1 必须验证的场景

下列是计划验收，尚未执行。Mock只验证本地契约，真机与外部操作需另外记录证据。

| 场景 | 验收结果 |
| --- | --- |
| 明确事件委托完整链路 | 任务保存、iOS running回执、真实匹配事件、Main结果、同一消息本地存储与展示回执均可串联；不是仅验证Push或Pull |
| 原设备与共享Watch | 两任务共用规则只登记一份；取消一项不影响另一项；iPad修改不改变原iPhone监听 |
| Task与Run版本 | 修改使旧Run停止新步骤，旧checkpoint不套新指令；Run终态按ID释放槽，unknown阻断保留；action按工具事实完成，notify按消息提交完成 |
| 已满足规则新增订阅 | 新evaluation_revision使设备重新确认当前条件，新订阅可触发；旧订阅不重复；同一快照重试不重新触发 |
| 旧事件与新订阅 | 同一事件重传只触发一次；新订阅拒绝旧revision事件；无关配置更新不误丢仍有效Watch事件 |
| 增量丢失与重启 | base_revision不匹配转snapshot；旧snapshot不能回退revision；登记中崩溃继续登记；完整回执与发出标识幂等 |
| 用户暂停与授权阻断 | 用户暂停后授权恢复不重启；active/open任务仅恢复原设备和业务规则；订阅代次提升不清除已执行窗口去重 |
| 回执与事件乱序 | 事件先到可持久接收但不执行pending_config订阅；有效回执提交后恢复；旧Outbox不能刷新成新配置版本；超出max_delay记录未执行 |
| iOS系统约束 | 关App、断网、权限变化、重启解锁、HealthKit空数据和围栏容量分别验证；标明观察窗口与未覆盖状态 |
| Main与主动协作 | 主动Agent能工作但不越权；Main复核可静默；关闭主动建议不取消明确任务 |
| 记忆纠正与删除 | 删除后两类Agent的长期检索、旧checkpoint、待执行意图与候选都重新检查manifest；来源历史单独删除；origin不能由模型伪造 |
| 工具授权边界 | 未授权操作不调用下游；改参数后重新确认；模型伪造allow、跨用户ID和动态URL不能越权 |
| Worker崩溃 | 在等待登记、checkpoint保存、审批决定和Run入队前后注入崩溃；早到信号不丢失，恢复只推进一次 |
| 工具与设备不确定结果 | 内部事务工具提交/回滚与operation一致；外部Claim只发一份许可；许可丢失/系统写后崩溃不重发；unknown有真实核对入口，迟到冲突保留disputed并阻断 |
| 审批与撤销竞争 | 并发批准/撤销遵循版本与许可预留；已在途操作如实记录，不能声称被撤回 |
| 订阅与事件部分失败 | 设备观测阻断恢复同代次，授权撤销重建新代次；本地发出标识和Outbox原子写；混合批次与单个扇出失败不吞掉其他成功项 |
| 预算与控制槽 | 模型占满计算槽时审批/订阅/通知仍可运行；旧租约不能发新工具；usage未知预留不退款，Review和重试不重置预算 |
| 补读与数据删除 | 跨会话列表补读发现未收到Push的结果；快照带Run/草稿，终态不回退；删除后本地缓存与SSE不能复活正文；任务指令保留有明确提示 |
| SSE/APNs与呈现失败 | 消息提交前后重启只保留一个message_key；APNs失败不重跑Agent；重复通知/SSE/快照无重复气泡；存储/渲染/回执分阶段故障可恢复，未知块降级；撤销、记忆更新或配额竞争使未提交旧建议失效 |
| 内容攻击 | 网页、事件、MCP结果和记忆中包含伪指令；不能提升权限或泄露凭证，复核不能把计划当结果 |

### 12.2 发布与回退

先在自建测试账号启用Main和只读工具，再开放确认后的写操作；之后上线健康/位置订阅，最后开启主动Agent。准入名单、能力开关和版本来自本项目的YAML及数据库配置，由同一服务的统一策略模块读取。

新Run固定agent_profile_version与checkpoint_schema_version。单实例升级先停止新领取，保存或结束有界在途工作，再停止应用并替换同一个可执行程序；会有短暂不可用。新版本必须能读取保留的在途检查点，先在备份测试数据中验证恢复；不能恢复的任务按明确迁移策略处理。数据库采用向后兼容扩展；删除字段前确认不再被保留Run与可回退版本读取。旧版本未证明可读新状态时，不宣称直接降级安全。

停止主动能力只阻止新机会和未发布候选；停止某工具只阻止新许可与未开始的操作；停止设备订阅在云端立即阻止后续扇出，并下发删除配置。本地离线清理、在途外部写入和已发通知都无法靠切配置撤回。重复写、越权、跨用户数据或错误设备执行应立即停止相应能力并保留审计。

### 12.3 实施前需要收敛的事项

| 事项 | 当前提案与后果 | 下一步与最晚阶段 |
| --- | --- | --- |
| Eino版本及检查点边界 | 持久等待握手已定义；尚未确认锁定SDK版本能否在工具边界完整重建 | M0验证基本恢复，M2验证preparing到ready的全部崩溃窗口；不能恢复的工具节点暂不开放，不能绕过账本 |
| iOS最低版本与能力矩阵 | 原生SwiftUI；HealthKit和CoreLocation按目标版本适配 | M0确认API与entitlement；M3/M4完成真机背景行为验证 |
| 事件迟到策略 | 每个触发器保存max_delay；超过窗口不执行旧动作，提示缺口 | M0确定提醒/后续动作默认窗口；不得仅用接收时间假装准时 |
| 首批工具和模型 | MVP固定日历写工具及一个模型提供方；云Connector和动态MCP后续再做 | M0锁定模型，M2核对EventKit结果和unknown恢复；不假设外部写操作天然幂等 |
| 存储保留、预算与容量 | 本文给出初始值，没有生产规模数据 | M0确定预算；M3/M6测量数据库与设备容量后确认默认值 |
| 开放代码与浏览器 | 第一版不开放，避免在无隔离边界时授予任意执行能力 | MVP后如需开放，单独评审沙箱、网络出口、凭证代理和攻击测试 |

## 13. 参考资料与本次文档检查

### 13.1 项目依赖

运行依赖为单个 Go 服务、PostgreSQL、受信任的 HTTPS 入口，以及用户自行配置的模型 API。APNs 为可选渠道。iOS 和服务端通过本仓的公开契约协作。

### 13.2 官方公开资料

- [S3] [Muse安全架构](https://muse.ai/blog/security-and-safety-for-ai-agents-our-approach-with-muse)、[Muse产品设计](https://muse.ai/blog/how-we-designed-muse)：权限与凭证独立于执行环境，以及持续任务的交互设计。
- [S4] [Eino项目](https://github.com/cloudwego/eino)、[Eino Human-in-the-Loop技术说明](https://www.cloudwego.io/docs/eino/core_modules/eino_adk/agent_hitl/)：Agent、工具与中断恢复原语；产品持久执行仍需适配。
- [S5] [Apple后台通知](https://developer.apple.com/documentation/usernotifications/pushing-background-updates-to-your-app)：后台通知不保证投递。
- [S6] [Apple HKObserverQuery](https://developer.apple.com/documentation/healthkit/hkobserverquery)：健康变更观察与真机验证要求。
- [S7] [Apple HealthKit授权状态](https://developer.apple.com/documentation/healthkit/hkhealthstore/authorizationstatus(for:))：不能直接判断读取授权。
- [S8] [Apple地理条件监测](https://developer.apple.com/documentation/corelocation/monitoring-the-user-s-proximity-to-geographic-regions)：系统唤醒、容量和重启后的约束。
- [S9] [PostgreSQL SELECT](https://www.postgresql.org/docs/current/sql-select.html)：行锁及SKIP LOCKED；这里只采用队列领取语义，不将其当成业务一致性保证。

### 13.3 Harness复核范围与修正

本轮使用harness-devflow插件的server-tech-design审阅能力及review-criteria，直接复核两份本地Markdown。本次范围为两份方案文档。

本轮修复的实质问题包括：内部事务工具与外部unknown恢复混用、Task完成与消息发布混用、失效Worker许可及Task槽释放未闭合、候选复核与主题设置缺少状态归属、快照缺失Run/草稿与历史删除协议、端侧发出标识和Outbox缺少原子边界。相应任务、接口、存储与验收已同步；source证据缺口仍见第13.1节，不继续扩查缺失仓库。

本次只修订Markdown；没有产品代码、迁移、模型调用、部署或真机验收。已回读变更章节及关联时序；1段JSON可解析、4段Go示例通过gofmt语法检查、24个本地链接可定位。32项任务的引用、依赖无环与里程碑顺序检查通过；21项验收映射覆盖全部任务。图的参与者、分支和subgraph配对结构检查通过。三张Mermaid图保留源码；没有可用解析器/渲染器，完整语法及视觉检查未完成。源码阅读与文档检查不能代替SDK恢复、消息到达、系统权限或iOS后台验收。


## M0 单服务实施映射（2026-11-28）

具体接口与DDL增量见[contracts/D02.md](../../contracts/D02.md)，实际进度见[docs/m0-progress.md](../m0-progress.md)。单个Hertz进程包含app/auth/jobs/agent/checkpoint内部包；Runtime是联合事务边界，jobs通过Backend接口调度它，不增加队列服务。账号、设备撤销与Run/job/wait/slot清理同事务；模型网络不持数据库锁。任务计算槽与控制循环分开；持久信号与checkpoint共同驱动恢复，LLM不能自带allow。

M0先提供通用aggregate运行槽，Task.active_run_id归G06接入；Main/主动Agent业务Profile与消息投递随后实施。预算费率配置由固定Profile版本绑定，未知usage保留预留；checkpoint按实际Profile/SDK版本拒绝不兼容恢复。当前工具恢复只开放已验证的单未决中断，真实写工具的授权与Operation账本留G07/G08。iOS系统权限、后台订阅与消息展示仍需后续端侧实测。
