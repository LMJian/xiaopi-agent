# Personal Agent

个人 iOS Personal Agent 聚合仓。后端只有一个 Hertz + Eino Go 业务服务，PostgreSQL保存状态；模块通过Go接口调用。`server/`与`ios/`共享`contracts/`，不依赖公司账号、SDK、代理或消息平台。

当前首批：D01契约、G01单服务骨架、G03/G04所需的检查点可行性实验。**完整M0尚未完成**：G02正式身份、完整G03队列/租约、完整G04预算/取消恢复、I01/I02仍需推进。不存在业务代理或真机验收已通过的承诺。

- [D01契约](contracts/D01.md)：状态、消息/设备协议、成功语义、默认值。
- [共享JSON Schema](contracts/mvp-v1.schema.json)与[OpenAPI清单](contracts/openapi.json)：仅healthz/readyz在M0实现，其他接口标planned。
- [设计基线](docs/design/harness-v0.3.md)与[MVP基线](docs/design/mvp-plan.md)：开工前快照，当前执行以Harness记录为准。
- [M0边界与验证](docs/m0-progress.md)。

## 本地验证

需要Go 1.26.2及PostgreSQL 17工具（不需要运行中的共享DB或Docker）。macOS正常安装可用`brew install postgresql@17`；其他环境设置`PG_BIN`指向包含initdb/postgres/psql/pg_isready的目录。验证脚本会创建随机端口的临时集群和临时数据库角色，退出后关闭并删除，不注册系统服务。

```sh
./scripts/go-public -C server test ./internal/contracts ./internal/config
python3 scripts/check-m0.py
python3 scripts/check-live.py
```

`go-public`固定公共Go代理并清除继承的HTTP代理和私有模块配置。live检查从环境或被忽略的`.env.local`读取`DEEPSEEK_API_KEY`和`MODEL_NAME=deepseek-flash`，只发送合成M0_OK，一次请求、最多32输出token，不自动重试。它和确定性模型的恢复实验分别报告，不混作完整业务验收。

## 运行唯一业务服务

复制`.env.example`自行填写本机数据库URL，并生成32字节base64 `APP_DATA_KEY`；配置只从进程环境读取，不自动加载任意文件。密钥文件不提交Git。迁移使用拥有DDL权限的数据库账号；serve使用仅有schema_migrations读取和checkpoints DML权限的运行账号。

```sh
./scripts/go-public -C server build -o bin/personal-agent ./cmd/personal-agent
DATABASE_URL="$MIGRATION_DATABASE_URL" server/bin/personal-agent migrate
DATABASE_URL="$RUNTIME_DATABASE_URL" server/bin/personal-agent serve
```

上述命令还需在环境中提供APP_DATA_KEY，默认监听127.0.0.1:8080。`GET /healthz`只反映进程活着；`GET /readyz`在数据库未迁移或不可用时返回503，正常返回schema_version=1。serve不自动迁移。SIGINT/SIGTERM触发有界优雅关闭。

`compose.yaml`只提供可选PostgreSQL开发容器，不是多个业务服务；本轮没有Docker运行验收。生产HTTPS、备份、身份和后续模块继续按MVP实施。

## Harness

项目配置在`.harness/project.json`，任务ID是`m0-foundation`；本次保留main当前checkout、本地交付，不建worktree，不推送。Harness运行证据位于本机`.harness/runs/`（不进Git），概要留在`docs/m0-progress.md`。调用已安装的harness-devflow `scripts/harness.py --repo <本仓路径> --task m0-foundation status`可查看当前状态；插件只用于开发，不是产品运行依赖。
