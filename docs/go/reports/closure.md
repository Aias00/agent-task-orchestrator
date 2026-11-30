# closure 静态交付报告

任务 `task-e37f651c58845856b09bd4af6b73e29c`，generation 2 / attempt 1。源码输入 `ea6c364`，Python 基线 `7e9e1f8`，计划基线 `d7b71a2`。Cursor 审查原文保留。逐条证据见 [审查处置](../audit-resolution.md)，总体范围和后置包见 [交付说明](../delivery.md)。

## 根因、文件与接口

- 无任务 ID 的本机 inbox 在网关形参验证处丢失。修订 CLI/validator/gateway，使可信本机 caller 可进入已有 `TaskQueries.Inbox`。SQLite 通过父记录排除镜像及旧 workflow 成员，应用先过滤计数再分页。网络和 cluster 仍使用任务绑定。
- 累计 token 样本的回退检查以 float64 读整数，2⁵³ 以上相邻计数可比较为相等。`sqlite/live.go` 改用 int64 比较 token，金额沿用既有小数比较。输入树已有整数 usage SUM。
- 本机公开状态没有读取历史认证事件。`sqlite/runtime_evidence.go` 按 task/run 读取最新终态见证，`host/local_queries.go` 使用白名单字段填充状态和统一解释。
- ACP 审阅状态缺少历史收据投影。`sqlite/acp.go::ACPReviewStatus` 优先读取未决审阅并公开白名单字段，`host/local_queries.go` 将其接入 status，原始 launch、进程和会话数据留在账本中。
- 集群 execution evidence 先授权、再次选目标时可能读到变化后的 checkpoint。`cluster/queries.go` 复用已经授权的 checkpoint，返回时比对代次和 run。共享 ports 和依赖锁定文件无需改动。

## 未运行用例

`TestLocalCLIInboxWithoutTaskKeepsNetworkTaskScope`、`TestRuntimeUsagePreservesLargeIntegerCounters`、`TestAuthenticationEvidenceRequiresLatestWitnessForRequestedRun`、`TestGlobalInboxFiltersMirroredParentMembers`、`TestACPReviewStatusUsesDurablePublicFields`。既有 C01–C18、R1–R3、Observer、Node v1/v2、迁移与发行用例继续全部 `not_run`。本轮只使用 gofmt、人工源码核对、固定文件比较和差异检查。矩阵保留 125 个唯一操作标识，各源码引用均存在。范围检查中只有 Go 和 `docs/go/` 文件出现差异。

## 剩余项

父预启动阻塞只有父 checkpoint，当前缺父级 durable notice route，公开 status 还缺部分旧 run 历史及执行不确定性字段。矩阵和操作手册已写明父状态轮询路径及集群仅本机维护命令的拒绝语义。完整基线源码关闭条件仍有缺口。旧通过回执保留为历史证据，本世代的产物固定与独立静态验收由 ATO 宿主处理。
