# closure 静态交付报告

任务 `task-e37f651c58845856b09bd4af6b73e29c`，generation 2 / attempt 1。源码输入 `ea6c364`，Python 基线 `7e9e1f8`，计划基线 `d7b71a2`。输入 revision 4 先按固定 WIP `24c104a557c7320678ac0b428dd0231037789d90` 保全 23 个文件，再做增量修订。Cursor 审查原文保留。逐条证据见 [审查处置](../audit-resolution.md)，总体范围和后置包见 [交付说明](../delivery.md)。

## 根因、文件与接口

- 无任务 ID 的本机 inbox 在网关形参验证处丢失。修订 CLI/validator/gateway，使可信本机 caller 可进入已有 `TaskQueries.Inbox`。SQLite 通过父记录排除镜像及旧 workflow 成员，应用先过滤计数再分页。网络和 cluster 仍使用任务绑定。
- 累计 token 样本的回退检查以 float64 读整数，2⁵³ 以上相邻计数可比较为相等。`sqlite/live.go` 改用 int64 比较 token，金额沿用既有小数比较。输入树已有整数 usage SUM。
- 本机公开状态没有读取历史认证事件。`sqlite/runtime_evidence.go` 按 task/run 读取最新终态见证，`host/local_queries.go` 使用白名单字段填充状态和统一解释。
- ACP 审阅状态缺少历史收据投影。`sqlite/acp.go::ACPReviewStatus` 优先读取未决审阅并公开白名单字段，`host/local_queries.go` 将其接入 status，原始 launch、进程和会话数据留在账本中。
- 集群 execution evidence 先授权、再次选目标时可能读到变化后的 checkpoint。`cluster/queries.go` 复用已经授权的 checkpoint，返回时比对代次和 run。依赖锁定文件保持原版本。收尾阶段给 ReviewPage 补充只读的历史总数及回执字段，由同一事务提供给 Node v1，typed v2 wire 继续使用原字段。

- 本机与 PostgreSQL 的 `saveParent` 从真实父检查点变更生成无 run 异常。SQLite/PG 的 `parent_outbox.go` 在原父行上维持持久 CAS，`record/parent_notification.go` 负责去重、发送前核对和回执结算。 `host/observer.go` 接入本机 Observer，`cli/cluster.go` 将投递接到指定 scheduler controller，`postgres/parent_outbox.go` 保持唯一 controller Observer 锁。提交源只采信本机 CLI 的已校验 Codex session。父 status 在当前授权下读脱敏投递状态。
- `sqlite/status_history.go` 对照 `ato/executor.py::task_status_view`、`runtime_failure.pending`、`runtime_live.unknown`，读取原 schema 6 的 run 与 event 事实。旧 NULL 不产生假 timeout、假快照或假进程见证。 `host/local_queries.go`、`cluster/queries.go`、`presentation/status_history.go` 装配本机与绑定节点读路径，再白名单裁剪历史 PG 文档。
- `sqlite/node.go` 用原 v1 DDL 识别历史 `recorded/reserved/launching`、前序/已准备 run、实例与 fence。 `cluster/local_runtime.go` 在历史 run 仍存在时拒绝把本机 ledger 缺席当作无派发，保留不确定 reservation。旧人工操作可凭同 run 的问答、验收或已写入的恢复回执结算，匹配项只读验证后才继续原请求对账。 `transport/node/legacy*.go` 和 PG 适配在鉴权后的 v1 路由装配 preview、capabilities、状态、人工回执和分页等 DTO。artifact 按旧协议区分 logical/physical task，并在身份和摘要重验后读取旧节点 artifact。

## 未运行用例

`TestLocalCLIInboxWithoutTaskKeepsNetworkTaskScope`、`TestRuntimeUsagePreservesLargeIntegerCounters`、`TestAuthenticationEvidenceRequiresLatestWitnessForRequestedRun`、`TestGlobalInboxFiltersMirroredParentMembers`、`TestACPReviewStatusUsesDurablePublicFields`。既有 C01–C18、R1–R3、Observer、Node v1/v2、迁移与发行用例继续全部 `not_run`。本轮只使用 gofmt、人工源码核对、固定文件比较和差异检查。矩阵保留 125 个唯一操作标识，各源码引用均存在。范围检查中只有 Go 和 `docs/go/` 文件出现差异。

- 父通知用例 `TestParentOutboxNoRunPersistsAcrossReopenAndFencesSettlement`、`TestClusterParentTransitionCreatesNoRunNoticeAndRevokedOwnerCannotSend`、`TestAuthorityParentNoticeRoutesWithoutMemberAndUnknownIsNeverRetried`。
- 历史状态用例 `TestHistoricalStatusFieldsAndDispatchRedaction`、`TestHistoricalStatusRecognizesWorkerStartAndUnacknowledgedInput`、`TestStatusRedactsHistoricalCheckpointRunAndDispatch`。
- 节点兼容用例 `TestPythonV1JournalRecognizesReadOnlyReceiptsAndFences`、`TestV1CapabilityAndEvidenceDTOsUseFrozenNames`、`TestHistoricalNodeRunPreventsMissingLocalLedgerFromProvingIdle`、`TestWorkflowBundleSelectsRetainedPythonArchiveAndRejectsAlias`、`TestHistoricalAnsweredQuestionSettlesOnlyExactReservedCommand`。

## 剩余项

历史 workflow 的重新准入仍要求 `dependency_manifest`，旧 Python 无等价证明的行无法安全恢复启动。旧 `workflow-bundles` 与 artifact cache 的识别已接到真实入口。v1 附属 diff 诊断、部分 workflow query 及 DSH capability 细项仍有源码差异。完整基线源码关闭条件保持阻塞。当前代用例、编译和 G5 全为 `not_run`。旧通过回执保留为历史证据。本代产物固定与独立静态验收由 ATO 宿主处理。
