# Go 持久层交付

源码以 Python v2.4.0 和冻结 Go ports R1 为基线。通过只读 Git archive 从 `d34e04b5f0607b9dccd843cb392702b671da786f` 恢复 storage 所辖文件，并在当前上游接口上补齐持久化接线。任务库、父任务库、本机请求日志、节点命令日志和 PostgreSQL 各自沿用已有表、键、事件和持久权威。打开数据库时检查现有版本，数据库创建和迁移由显式维护入口执行。

## 实现文件

- `internal/storage/sqlite/schema.go`、`db.go` 和 SQL 文件提供各库独立版本、WAL、FULL、外键、短写事务和锁。通知升级与回退保留出站历史和旧投递的隔离证据。父任务 schema 2/3 分别处理。节点库沿用版本 1，请求库沿用无自定义版本的 DDL。
- `internal/storage/sqlite/request.go` 与 `node.go` 保存请求意图、原 envelope、节点实例、命令摘要、运行绑定和单调 fence。未知请求继续等待对账，旧 epoch 无法覆盖新节点状态。
- `internal/storage/sqlite/tasks.go`、`runs.go`、`control.go`、`inputs.go`、`live.go`、`recovery.go`、`proof.go`、`review_pages.go`、`acp.go` 和 `git.go` 提供任务读取、运行与 STOP、问答、输入前缀与原生回执、恢复 token、宿主检查及审阅行、ACP 意图和 Git 发布事务。
- `internal/storage/sqlite/outbox.go` 与 `observer.go` 复用现有 outbox 和 watchdog 表。问题、打开事件和入队一同提交。正常领取跳过 unknown，begin 持久化原 attempt，finish 比较原绑定和合法回执。父任务通知在父任务锁及其状态事务内核对最终产物与 STOP。
- `internal/storage/sqlite/parent.go` 和 `mirror.go` 处理父任务、子任务成员、世代替换、安全写入节点镜像以及累计协作游标。镜像在现有父任务库中保留身份，并从本地驱动与协作写入口排除。
- `internal/storage/postgres` 提供版本 5 初始化、版本 1–4 显式升级、配置 CAS、请求和命令准入、任务租约、输入发布 seal、节点绑定和心跳、父任务租约、容量槽及父任务命令。任务与父任务容量准入先锁节点。节点命令以宿主 task lock 在前，随后是 PostgreSQL 任务及命令行。发布以 PostgreSQL 任务围栏在前，随后是节点 SQLite 写事务。迁移检查沿用 Python 的 `workflow-` 历史 ID 条件，历史工作流仍活跃时拒绝升级，未提交 DDL 随事务回滚。已提交的 PG 升级回退依赖停写备份，待后续演练。
- `internal/storage/record` 负责存储形状及依赖冻结 canonical codec 的摘要。SQLite 保存原 JSON 文本。PG 沿用 jsonb 及原权威摘要字段。读路径保留原有事件和产品文档。

## R1 根因和接口

- ACP 旧实现试图从预启动 `Bridge` 读取原生 ID。`acp.go` 通过 `ACPJournal.RecordACPLaunch` 保存 `ACPLaunchWitness` 中的原生 ID 与 PID、birth、group 见证。派发核对 `ACPDispatch.LaunchID`、`Native` 及 `launch_json`。恢复从 `launch_json` 取 ID，并保留原派发与回执用于对账。`WithACPAck` 先提交 intent，随后在同一 SQLite 写围栏内复验 owner、STOP、启动与派发，再调用短 ACK 写入。写入后证据或事务结果不确定时保留 intent，重试拒绝再次写入。启动证据在 STOP 后仍可记录供清理。
- 旧共享 `FinishReviewGroup` 未携带交叉审阅所需的宿主见证。`proof.go` 直接消费 `GroupFinish.Witness`，在结算事务内复验宿主产品 ID、base、已存产品指纹及当前任务 revision，再从已存成员与响应汇总。中止路径可在 STOP 后使用 `AbortCode` 保留未完成结算。
- `tasks.go` 和 `runs.go` 通过 `TaskRecord` 读写原 spec timeout 来源及 reviewer 来源，原 reviewer JSON 存在时以原字节为准，筛出字符串作为类型化视图。run 行保留已有的 timeout 值，历史 NULL 在读取时可回退到冻结 spec 的历史值。这些值用于展示，执行政策仍为 `observer_only`。
- 历史 `diagnostic_json` 的退出码键是 `returncode`。`proof.go` 以该键读写诊断和调用明细，`RawDiagnostic` 保留原字节及缺省，区分 SQL NULL 和 JSON `null`。字段不完整时保留原证据，历史调用明细和 receipt ID 按持久行读取。

## 下游依赖和剩余接口

- 持久层组装需提供共享 canonical codec、平台 `ProcessInspector` 及稳定的事件来源实例。providers 通过共享 `ACPJournal` 提供真实启动见证及有界 ACK 回调，verification 通过共享 `VerificationTx` 提供宿主采集的产品与任务 revision。应用、传输和节点调用方负责各自的授权及作用域复验。
- PostgreSQL 节点初次注册使用 `BindNodeHeartbeat` 提供已认证的控制端 token 摘要和真实仓库 root/key。共享 `ClusterAuthorityTx.RecordNodeHeartbeat` 接收的是已绑定实例的观测，参数没有初次注册材料。节点执行和父子控制使用具体的 `WithTaskCommandFence`、`WithParentFence` 保持锁到本机意图落盘。集群发布走共享 `WithInputPublication`，本机联合 ref CAS 和 SQLite 结算由 `PublishAndFinish` 提供。集成若要求仅传共享接口，bootstrap 或 integration 需暴露这些现有具体入口所需的参数与闭包。
- `RunRecord` 仅提供 `LegacyTimeoutSeconds`，既有 run 行的 `timeout_source` 与 `worker_timed_out` 保存在原列。如需完整逐 run 历史投影，需在共享 `RunRecord` 增加对应的可空字段；如需回写逐 run 的来源，`RunPreparation` 也需要容纳原始来源。任务级来源通过本次 R1 接口可读写。

## 未运行用例

- `internal/storage/sqlite/storage_test.go` 含故障触发器导致的问题及 outbox 回滚、五类提醒的未知态和回执、旧 writer 在 schema 回退后被围栏、请求日志丢响应重放、节点重启后的命令与 epoch。
- `internal/storage/sqlite/r1_test.go` 含原生 ID 互证、仅有启动记录的恢复、owner 失效、intent 提交后 STOP、ACK 证据写入失败且回调仅一次、交叉审阅产品或 revision 漂移、无需见证的 STOP 中止，以及历史来源和诊断字节保留。
- `internal/storage/postgres/authority_test.go` 含请求写入故障回滚容量及命令、租约过期后 unknown 保留容量、同事务内父任务状态写入故障回滚新槽位，以及活跃历史工作流拒绝升级并回滚 DDL。用例使用仅监听临时 Unix socket 的 PostgreSQL 实例。
- `testdata/compat/storage/pending-verification.md` 记录差分及并发故障矩阵。Go 编译、行为用例、数据库迁移与回退演练均留待明确授权。

PG 新准入回执的 effective 字段来自持久 preview，原回执可重放。后续差分需核对历史回执字段覆盖、PG jsonb 摘要、旧 owner 切换及跨库发布对账。ATO 宿主负责独立静态验收。
