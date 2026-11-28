# M0 首批交付与证据边界

2026-11-28，任务m0-foundation。依据已审阅的v0.3技术方案与MVP计划，在个人独立聚合仓开始第一批工作。

| 项目 | 本轮范围 |
| --- | --- |
| D01 | 共享JSON Schema、正反例校验、OpenAPI计划路由清单、状态/身份/消息/设备/恢复契约；本轮模型由用户指定为DeepSeek |
| G01 | 单个Hertz业务可执行程序，serve/migrate，配置校验、健康/就绪、显式迁移、运行角色无DDL、有界关闭 |
| G03/G04实验 | PostgreSQL加密CheckPointStore、真实Eino工具中断、退出与新进程恢复、重复resume读原结果、租户/密钥/版本/损坏检查；另有真实DeepSeek单次往返 |
| 未完成 | G02身份实现、完整G03租约/持久等待/控制槽、完整G04预算/取消语义，以及I01/I02。实验表和合成工具不替代这些任务 |

`python3 scripts/check-m0.py`执行真实临时PG和原生进程：空库ready=503、重复迁移只有1条记录、迁移后ready=200；进程A中断后退出、B使用同一数据库恢复原参数到最终回复；重复resume不增加只读工具调用；错误密钥/用户/版本/损坏不允许恢复；PG关闭后ready=503但healthz仍200；服务正常接收终止信号。Go race测试包含在此路径中。

恢复路径只有外部模型是确定性替身。`python3 scripts/check-live.py`另经Eino Runner调用用户自己的DeepSeek，模型deepseek-flash，输出精确匹配预设M0_OK，无工具、一次请求、32输出token上限。检查结果保存在被忽略的`.artifacts/current/m0-results.json`与`.artifacts/current/live-model-result.json`，Harness保留真实命令回执。结果文件不含模型密钥或用户业务数据。

迁移只创建checkpoints；recovery_experiment只在独立临时测试集群中由测试脚本创建，异常恢复采取保守停止，不声称它是生产Operation/Jobs。这里证明SDK检查点可跨进程恢复，不证明任意崩溃窗口或真实外部写操作恰好一次。

本机安装说明：原Homebrew存在依赖链接/服务API兼容问题，安装中未启动brew services；已修复缺失的PG17 share/lib链接以运行CLI，并恢复原OpenSSL3默认链接。项目本身只依赖正常PostgreSQL17工具；测试不需要这些本机修复路径。预留的`.tools/`本地调试文件和临时数据库不进入版本库。

本轮没有发布、部署、APNs、iOS工程构建或真机验收；不修改原仓库和全局Go代理。个人DeepSeek配置仅保存在ignored的`.env.local`，权限0600。
