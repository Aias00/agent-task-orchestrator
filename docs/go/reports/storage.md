# Go 持久层交付

源码以 Python v2.4.0 和冻结 Go ports 为基线。原实现中的任务库、父任务库、本机请求日志、节点命令日志和 PostgreSQL 分别承担不同持久事实。迁移时最容易丢失的是未知副作用、原请求或投递绑定，以及同一任务上一代的执行证据。本次沿用原有库、DDL、键和事件位置。Go 打开现有库只检查版本，数据库创建和升级由显式维护入口执行。

## 实现文件

- `internal/storage/sqlite/schema.go`、`db.go` 和 SQL 文件提供各库独立版本、WAL、FULL、外键、短写事务和锁。通知升级与回退保留出站历史和旧投递的隔离证据。父任务 schema 2/3 分别处理。节点库沿用版本 1，请求库沿用无自定义版本的 DDL。
- `internal/storage/sqlite/request.go` 与 `node.go` 保存请求意图、原 envelope、节点实例、命令摘要、运行绑定和单调 fence。未知请求继续等待对账，旧 epoch 无法覆盖新节点状态。
- `internal/storage/sqlite/tasks.go`、`runs.go`、`control.go`、`inputs.go`、`live.go`、`recovery.go`、`proof.go`、`review_pages.go`、`acp.go` 和 `git.go` 提供任务读取、运行与 STOP、问答、输入前缀与原生回执、恢复 token、宿主检查及审阅行、ACP 意图和 Git 发布事务。
- `internal/storage/sqlite/outbox.go` 与 `observer.go` 复用现有 outbox 和 watchdog 表。问题、打开事件和入队一同提交。正常领取跳过 unknown，begin 持久化原 attempt，finish 比较原绑定和合法回执。父任务通知在父任务锁及其状态事务内核对最终产物与 STOP。
- `internal/storage/sqlite/parent.go` 和 `mirror.go` 处理父任务、子任务成员、世代替换、安全写入节点镜像以及累计协作游标。镜像在现有父任务库中保留身份，并从本地驱动与协作写入口排除。
- `internal/storage/postgres` 提供版本 5 初始化、显式升级、配置 CAS、请求和命令准入、任务租约、输入发布 seal、节点绑定和心跳、父任务租约、容量槽及父任务命令。任务与父任务容量准入先锁节点。节点命令以宿主 task lock 在前，随后是 PostgreSQL 任务及命令行。发布以 PostgreSQL 任务围栏在前，随后是节点 SQLite 写事务。
- `internal/storage/record` 负责存储形状及依赖冻结 canonical codec 的摘要。SQLite 保存原 JSON 文本。PG 沿用 jsonb 及原权威摘要字段。读路径保留原有事件和产品文档。

## 接口与接线

写端依赖冻结 Go ports，统一引入实现包时应提供同一个 canonical codec。执行侧的 Local 还要接平台 ProcessInspector，并为事件读取传入稳定的本机来源实例。客户端授权和作用域复验仍由应用、传输及节点调用方负责。

节点初次注册使用 BindNodeHeartbeat 传入真实仓库 root/key 和已认证的控制端 token 摘要，后续心跳在原实例上更新。分布式调用通过 WithTaskCommandFence、WithParentFence 和 WithInputPublication 持有现有 PG 事务。运行侧在已有候选意图后调用 PublishAndFinish，将本地 ref CAS 与 SQLite 结算放在同一 STOP 围栏内。ACP 的原生 launch ID 通过 RecordACPLaunchWitness 持久化，外部 ACK 通过 WithACPAck 使用原意图和短写围栏。交叉审阅结算使用 FinishReviewGroupWithProduct，将宿主观察的产物与同一任务行 revision 绑定。上述方法是实现包的具体入口。冻结 ports 未提供这些闭包的全部参数，后续接线需要使用这些方法或统一扩充 ports。

## 未运行用例

- `internal/storage/sqlite/storage_test.go` 含故障触发器导致的问题及 outbox 回滚、五类提醒的未知态和回执、旧 writer 在 schema 回退后被围栏、请求日志丢响应重放、节点重启后的命令与 epoch。
- `internal/storage/postgres/authority_test.go` 含请求写入故障回滚容量及命令、租约过期后 unknown 继续占容量，以及同事务内父任务状态写入故障回滚新槽位。用例自行创建仅监听临时 Unix socket 的 PostgreSQL 实例。
- `testdata/compat/storage/pending-verification.md` 记录差分及并发故障矩阵。Go 编译、行为用例、数据库迁移与回退演练均留待明确授权。

## 剩余源码接线与差分

PostgreSQL 父任务 SaveTransition 使用节点行、父租约行顺序锁，在同一事务提交槽位、状态和协作收据。PG 新准入回执从保存的 preview 生成 effective，原有回执直接重放。其历史格式和字段覆盖仍需与旧库差分核对。

1. 冻结 ACPJournal.RecordACPLaunch 的参数缺少原生 launch ID。现有 RecordACPLaunchWitness 接受原始见证。冻结接口在缺少 launch ID 时拒绝继续。调用方需要把桥回执中的 launch ID 交到该入口，并在原围栏内发 ACK。
2. 冻结 VerificationTx.FinishReviewGroup 的参数缺少宿主结算时的产物及任务 revision 见证。交叉审阅在缺见证时拒绝通过。运行层需要接入 FinishReviewGroupWithProduct，并把同一时点的 worktree 快照和 revision 交给持久层。
3. 冻结字段尚未覆盖全部历史列的类型化投影。本机任务读取仍缺显式 spec timeout 来源和 reviewer 来源，旧检查 diagnostic 的字段形状待收齐。原有列、行和 JSON 保留在库内。
