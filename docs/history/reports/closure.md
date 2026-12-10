# closure 静态交付报告

任务 `task-e37f651c58845856b09bd4af6b73e29c`，generation 2 / attempt 1。源码输入 `ea6c364`，Python 基线 `7e9e1f8`，计划基线 `d7b71a2`。输入 revision 4 先按固定 WIP `24c104a557c7320678ac0b428dd0231037789d90` 保全 23 个文件，再做增量修订。Cursor 审查原文保留。逐条证据见 [审查处置](../audits/audit-resolution.md)，总体范围和后置包见 [交付说明](../../go/delivery.md)。

## 根因、文件与接口

- 无任务 ID 的本机 inbox 在网关形参验证处丢失。修订 CLI/validator/gateway，使可信本机 caller 可进入已有 `TaskQueries.Inbox`。SQLite 通过父记录排除镜像及旧 workflow 成员，应用先过滤计数再分页。网络和 cluster 仍使用任务绑定。
- 累计 token 样本的回退检查以 float64 读整数，2⁵³ 以上相邻计数可比较为相等。`sqlite/live.go` 改用 int64 比较 token，金额沿用既有小数比较。输入树已有整数 usage SUM。
- 本机公开状态没有读取历史认证事件。`sqlite/runtime_evidence.go` 按 task/run 读取最新终态见证，`host/local_queries.go` 使用白名单字段填充状态和统一解释。
- ACP 审阅状态缺少历史收据投影。`sqlite/acp.go::ACPReviewStatus` 优先读取未决审阅并公开白名单字段，`host/local_queries.go` 将其接入 status，原始 launch、进程和会话数据留在账本中。
- 集群 execution evidence 先授权、再次选目标时可能读到变化后的 checkpoint。`cluster/queries.go` 复用已经授权的 checkpoint，返回时比对代次和 run。依赖锁定文件保持原版本。收尾阶段给 ReviewPage 补充只读的历史总数及回执字段，与原账本字段在同一事务读取。v2 维持原字段。

- 本机与 PostgreSQL 的 `saveParent` 从真实父检查点变更生成无 run 异常。SQLite/PG 的 `parent_outbox.go` 在原父行上维持持久 CAS，`record/parent_notification.go` 负责去重、发送前核对和回执结算。 `host/observer.go` 接入本机 Observer，`cli/cluster.go` 将投递接到指定 scheduler controller，`postgres/parent_outbox.go` 保持唯一 controller Observer 锁。提交源只采信本机 CLI 的已校验 Codex session。父 status 在当前授权下读脱敏投递状态。
- `sqlite/status_history.go` 对照 `ato/executor.py::task_status_view`、`runtime_failure.pending`、`runtime_live.unknown`，读取原 schema 6 的 run 与 event 事实。旧 NULL 不产生假 timeout、假快照或假进程见证。 `host/local_queries.go`、`cluster/queries.go`、`presentation/status_history.go` 装配本机与绑定节点读路径，再白名单裁剪历史 PG 文档。
- `sqlite/node.go` 用原 v1 DDL 识别历史 `recorded/reserved/launching`、前序/已准备 run、实例与 fence。 `cluster/local_runtime.go` 在历史 run 仍存在时拒绝把本机 ledger 缺席当作无派发，保留不确定 reservation。旧人工操作可凭同 run 的问答、验收或已写入的恢复回执结算，匹配项只读验证后才继续原请求对账。 `transport/node/legacy*.go` 和 PG 适配保留早期 v1 adapter 与 DTO。当前 v2 仍按 logical/physical task、身份和摘要核验读取旧节点 artifact。

## 本轮准入与协议收尾

- 对照 Python `LocalBackend.prepare`、`workflows/products.py` 和集群 `_input_sha256`，从本机父库或 PG 的持有 owner 冻结 checkpoint 重建执行上下文。`parent/readmission.go` 验证 member、generation、spec/reviewer 摘要、repo、worktree/branch/base、上游产物与运行空闲见证。集群节点在 `node_parent.go` 再核对本节点 pin、历史 journal、相关 bundle 和当前 PG launch fence。旧依赖 pin 使用原 artifact 的完整副本核验，重查上游时保留原格式的产物文档和留存 ref。
- `sqlite/child_manifest.go` 原子提交 `parent_readmission` 收据与新 run。`runtime/dependency.go` 复核收据与原 manifest 绑定。缺证、错代次、错误 checkout、已存在在途 run 和未决 reservation 仍由安全围栏拒绝。`sqlite/node.go` 在写事务中围住更换 command ID 的重新派发。`cluster/remote.go` 把集群初始输入同步留在有 PG 围栏的启动路径，已拥有 run 的成员继续使用 live input RPC。
- 按 2026-11-30 用户决定，`transport/cli/node.go` 仅挂载 Node v2，并在解析阶段拒绝旧选项。typed RPC 拒绝非 v2。PG 对早期父任务按当前节点 v2 心跳判定租约资格，保留其冻结的旧 capability 和摘要。旧 v1 混部、字段等价、历史 RPC 和 v1/v2 差分撤出本轮。原审查、适配器、夹具和通过回执保留为历史证据。历史数据、journal、产物和未知执行围栏继续支持，切换前需排空或对账并确认全部节点的新 v2 心跳。

## 未运行用例

- 无 run 父通知与 unknown 去重由 `TestParentOutboxNoRunPersistsAcrossReopenAndFencesSettlement`、`TestClusterParentTransitionCreatesNoRunNoticeAndRevokedOwnerCannotSend`、`TestAuthorityParentNoticeRoutesWithoutMemberAndUnknownIsNeverRetried` 覆盖。
- 公开历史状态与 R1 收据见 `TestHistoricalStatusFieldsAndDispatchRedaction`、`TestHistoricalStatusRecognizesWorkerStartAndUnacknowledgedInput`、`TestStatusRedactsHistoricalCheckpointRunAndDispatch`、`TestACPReviewStatusUsesDurablePublicFields`。
- 重新准入见 `TestHistoricalLocalWorkflowReadmissionUsesAuthoritativeCheckpoint`、`TestHistoricalDependencyPinMatchesFrozenArtifactAtCurrentGeneration` 及 `TestRemotePrelaunchInputSyncLeavesPrefixToFencedLaunch`。正例覆盖有原权威的准入、同事务收据和正确代次 pin。负例覆盖错误摘要、分支、代次和存在 launch 记录，检查没有新 run 或准入事件。
- Node v2 见 `TestExecutionNodeMuxMountsOnlyV2`、`TestNodeServeRejectsLegacyFlagBeforeBootstrap`、`TestSchedulerRejectsIncompatibleNodeBeforeRPC`。历史父租约门槛见 `TestHistoricalParentClaimWaitsForCurrentV2Heartbeat`。旧数据见 `TestPythonV1JournalRecognizesReadOnlyReceiptsAndFences`、`TestHistoricalNodeRunPreventsMissingLocalLedgerFromProvingIdle`、`TestWorkflowBundleSelectsRetainedPythonArchiveAndRejectsAlias`、`TestHistoricalAnsweredQuestionSettlesOnlyExactReservedCommand`。
- 本机 inbox、认证、累计 usage 的回归见 `TestLocalCLIInboxWithoutTaskKeepsNetworkTaskScope`、`TestAuthenticationEvidenceRequiresLatestWitnessForRequestedRun`、`TestGlobalInboxFiltersMirroredParentMembers`、`TestRuntimeUsagePreservesLargeIntegerCounters`。

## 验收边界

静态核对覆盖文件范围、差异格式、固定 R2/R3 及 OGO 文档、原审查、126 条矩阵记录及 Node v2 路由。用例、编译、构建、G5、真实升级与切换均为 `not_run`。既有历史通过回执留在原代次。本代产物固定及独立静态验收由 ATO 宿主负责。OGO-01–07 全为后续优化，精细依赖、在线并发和受控图修订没有进入此次实现或正在执行的冻结图。
