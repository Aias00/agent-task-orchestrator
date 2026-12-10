# Go generation 2 审查处置

审查以 [原发现](audit.md) 和 [Cursor 完整报告](../reports/audit.md) 为准。closure 以 `ea6c364` 为输入，对照 `7e9e1f8` 与 `d7b71a2`。表中的修订和复核均为源码证据。行为验收全部待授权。

| 发现 | 处置与证据 | 剩余项 |
| --- | --- | --- |
| AUD-B1 | [操作矩阵](../../go/operation-matrix.json) 126 条记录全部 `validation: not_run`，包括补登的 v2 workflow control reconcile。 | 编译、行为及 G5 切换仍是后续门槛。 |
| AUD-B2 | 本机与 PG 的 `SaveTransition → saveParent → CaptureParentNotifications` 在父检查点事务内保留无 run 异常的 intent。Observer 委托 `record.ParentOutbox` 发送，Begin 检查 origin、owner、成员、generation、control epoch、STOP 和 PG 当前 grant，先持久化 unknown，再以相同绑定结算回执。既有本机有 run 路由复用同一事件去重判断。父 status 投影 `parent_exception_delivery`。 | 本机进程及集群指定 controller 的队列、重启、STOP 竞争和撤权用例全未执行。缺可信 Codex origin 的任务只能查看父 status/inbox。 |
| AUD-B3 | 与 `ato/cli.py::dispatch` 和 `ato/cluster/service.py::CLUSTER_OPERATIONS` 对照，四个维护命令是本机 CLI 入口。矩阵四行新增 cluster 的 `rejected`、typed `TASK_CONTROL_UNSUPPORTED`、网关 `NOT_FOUND` 及无 REST/MCP 入口。`cli/local_control.go` 连接受信本机命令。 | 本机和集群入口差分待执行。 |
| AUD-B4 | `packaging/go/release.sh` 的 `-X` 参数与 `go.mod` 模块路径及 `host.Version` 一致。维护 [发行说明](../../go/operator/go-release.md) 对照 Go 源码版本、schema 5 drain、多库顺序和唯一 Observer owner 切换。 | G5 发布、迁移和回滚演练未执行。 |
| AUD-M1 | 用户 2026-11-30 确认同批直升。移除 `node serve --node-v1` 和旧路由。标准入口挂载 `cluster.NodeRPCPath`，typed handler 拒绝非 v2，PG 容量与调度检查拒绝协议不符的实例。PG 在同一实例的当前 v2 心跳新鲜时允许历史父工作流取租约，并保留冻结的旧协议记录。旧 Node journal 仍按原 DDL 读取并由 `BindNode` 保留实例。 | 撤出混部、旧 RPC、v1 字段等价和跨协议差分。保留 v2 拒绝、同批升级与旧数据接管验证。 |
| AUD-M2 | `cluster/queries.go` 在已授权 PG checkpoint 上选择成员，`mergeNodeStatus` 限制读到的证据必须匹配 run 和代次。各节点读取分别发生。 | 没有跨节点同一时刻的快照承诺。需用迟到响应、节点替换及成员变更用例验证保守呈现。 |
| AUD-M3 | 输入树的 `sqlite/runtime_evidence.go::usageSummary` 已用 SQLite 整数 SUM 与 `sql.NullInt64`。closure 进一步修正 `sqlite/live.go::usageRegresses` 的 token 累计回退比较。 | 回归用例覆盖 2⁵³ 与 2⁵³+1。当前计数契约为 int64，溢出及损坏记录需要后续差分。 |
| AUD-M4 | 输入树已有 `host/observer.go` 原子发布和 PID/birth 读取、`sqlite.ReadWatchdog` 的历史 notification_state、`WatchdogACPProcesses` 绑定的 ACP 进程身份以及 `outbox.Begin` 前的告警 gate。`WatchdogTarget`、`SaveWatchdog` 核对 task/run/revision/代次与采样前驱。 | 历史写入、长间隔和重启待验证。公开任务 status 的 ACP 审阅收据是另一条投影，closure 通过 `ACPReviewStatus` 接通，测试未运行。 |
| AUD-M5 | [发行说明](../../go/operator/go-release.md) 明确 PG 5→1–4 预检拒绝。同 schema 5 的预检同时拒绝有父任务历史或未结算工作的库。 | G5 同版回退预检及旧 writer 接管未运行。 |
| AUD-M6 | 已刷新场景报告。历史 v1 envelope/DTO 夹具留档。旧 SQLite journal 的 receipts、reservation、previous_run_id、fence 及 Python bundle/artifact 继续由 v2 数据和对账路径读取。新增路由缺席、旧选项拒绝与非 v2 派发拒绝用例。 | v2 数据接管、丢响应和恢复未运行。 |
| AUD-M7 | `observer/sample.go::coversFailure` 保留可路由失败去重。不可路由的通知不会挡住 Watchdog。 | `TestFailureNoticeCoverage` 和 C09–C11 待执行。 |
| AUD-M8 | `sqlite.StatusHistory` 读取旧 run 时间、timeout 来源、worker_timed_out 和输入 snapshot，`ExecutionUncertainty` 保留 dispatch/native fence。公共投影脱敏旧 PG 文档，并仅在匹配的 run、代次合流。Node 操作矩阵以 v2 实际路由为准。 | 历史和多节点读证据待行为核对。多节点读分别发生。v1 workflow query、diff 诊断、DSH 与其余 DTO 等价随混部要求撤出。 |
| AUD-M9 | 已按 worker 交接只使用固定仓库材料。UP-10 继续由外部知识系统拥有。 | 新知识候选接口在后置包。 |
| AUD-m1 | 已补源码默认版本、发行注入以及并行的 Python owner 语义。 | 各目标产物 `version` 及 owner 版本对照未执行。 |
| AUD-m2 | Darwin 无 cgo 时只能得到保守的未知进程状态。包装脚本为目标 Darwin 路径明确需要原生 Apple Silicon 和 cgo。 | 实机 PID/birth、进程组与沙箱测试未运行。 |
| AUD-m3 | `transport/mcpbridge` 以 catalog 与 principal 权限注册工具。未注册工具走 SDK 路径，旧 Python 应用错误兼容仍待核对。 | 加入未注册、无 scope、撤销授权及重放的差分验收。 |
| AUD-m4 | Python 本机 inbox 默认 100。Go 本机、父和集群分页已为 100。修复可信本机 CLI 无 task ID 被网关拒绝，过滤镜像和旧 workflow 成员后计数。网络仍需 task ID。 | 新增 `TestLocalCLIInboxWithoutTaskKeepsNetworkTaskScope`，覆盖总数、游标和作用域负控，未运行。 |
| AUD-m5 | 保留 `verification/reviews.go` 对非见证审阅认证错误的处理。`AuthenticationEvidence` 只从同任务同 run 最新相关事件中的三类认证见证读取公开字段。 | `TestAuthenticationEvidenceRequiresLatestWitnessForRequestedRun` 未运行。 |
| AUD-m6 | `cluster.Service.Evidence` 复用已授权 checkpoint，避免第二次重新绑定目标。节点核对 placement、实例、控制 epoch、代次与 run，集群对执行证据响应再校验代次和 run。 | 待注入成员换代和 RPC 跨越 run 切换，核对旧证据保持隔离。 |
| AUD-m7 | `host/runtime_host.go::syncGrant` 接通节点 grant，原生输入只覆盖已见证的前缀。 | STOP 与 grant 并发、丢失 ACK 后对账待执行。 |
| AUD-m8 | `gitops`、`verification`、`platform` 在真实运行路径保留 Git CAS、只读审阅 tripwire 和 PID 出生身份防线。 | C12–C13 及平台用例待执行。 |
| AUD-m9 | 固定提交 `9f7b3f72b83ed0b4937b34e8459d9bd51f9535ed` 的 [OGO-01–07](../plans/orchestration-repair-backlog.md) 逐字核对。 | 全部作为后续优化，当前冻结图与 max_parallel 继续由原权威决定。 |
| AUD-m10 | R2/R3 固定报告和夹具与 `fb1de624152626d00358263c1da091bf1ab6bc94` 对账。旧世代验收仅作为历史证据。 | 本世代待独立验收。 |
| AUD-m11 | 差异集中于 Go 源码、Go 用例及 `docs/go/`。 | 宿主负责固定产物。 |

## PRE-001–015 回查

| 预审 | 当前证据及剩余 |
| --- | --- |
| PRE-001、002 | `Status → memberObservation → mergeNodeStatus` 接通 node status 和 PG checkpoint，对绑定正确的执行证据合流，待差分。 |
| PRE-003 | 矩阵列出静态状态、authority 边界和未运行状态。 |
| PRE-004、015 | `cmd/ato` 先处理独立维护，通用入口走 `host.Bootstrap` 和实际 gateway。 |
| PRE-005、013 | 见 AUD-M1。部署统一 v2。保留旧 journal 的可证明 run、回执及不确定围栏，按原操作对账。旧 wire 差分撤出。 |
| PRE-006 | 见 AUD-B3。 |
| PRE-007 | 见 AUD-B2、AUD-M7。 |
| PRE-008 | 本机 status 和 execution evidence 调用 `runtime.ReadExecutionEvidence`。 |
| PRE-009 | `LocalBackend.prepare → verifyReadmission → PrepareReadmittedChildRun` 核对独立父检查点、当前 owner/fence、冻结 spec、代次、checkout 与产物。集群从 PG 围栏进入相同准入并核对历史 journal、bundle。成功后事务内追加 `parent_readmission` 收据和新 run，`runtime.dependencyEvidence` 核对并消费。缺证、冲突、活跃或未知执行保持拒绝。正反用例未运行。 |
| PRE-010 | 见 AUD-m7。 |
| PRE-011 | 脱敏发生在公开投影中，持久 trace 仍分页读取历史事件。 |
| PRE-012 | `codex_queue_bin` 未配置时没有发送端。既有待发记录保留，需授权后验证队列和跨进程所有权。 |
| PRE-014 | `system parent-scheduler` 已接宿主父调度器，独立入口待验证。 |
