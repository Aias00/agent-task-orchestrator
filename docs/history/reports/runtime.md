# 本地运行与应用交付

## 本轮交付

从主控固定提交 `fb1de624152626d00358263c1da091bf1ab6bc94` 导入本 lane 的完整实现、用例及报告。对照 Python v2.4.0（`7e9e1f8`）。本工作树的依赖基线为 `19355a47a94bfe4e186bc4530ca993d80d8a1b4c`。静态比对确认 `internal/ports/` 与固定提交一致，`internal/storage/` 的差异仅在既有 `r2_test.go`，存储实现一致。

本轮修正发布冲突的 resume 回执。ref 冲突可以正常提交为 blocked 并让发布事务返回 nil。先前首次 resume 据此返回 applied，而重放只能读到 unknown。现在首次响应和重放都观察原 run 的持久结算。已完成返回 applied，已结算的 ref 冲突返回 rejected，未决结果保留原围栏。

## 源码和根因

| 原有边界 | 本轮代码 |
| --- | --- |
| 请求退出与持久运行所有权分离。只靠 HTTP handler 或 goroutine 无法独立保活 | `application/admission.go` 先走 `CreateTask` / `PrepareRun`，随后启动独立子进程。 `runtime/launch.go` 用私有目录、单次持久启动意图、独立 session 和继承 pipe。 `MarkRunStarted` 保存真实 PID/birth 后才释放执行入口，子进程重新读取 run/spec 并经 `ClaimRun` 认领。前台是可取消的读等待。 |
| 跨库请求回执可能在副作用完成后丢失 | `application/journal.go` 先授权再查旧请求，使用原 canonical 请求摘要。提交丢回执只观察原 task/run。问答、输入、recover 重读或者使用自然键事务。原生派发和控制意图未知时保留原围栏。历史输入通过已有兼容 codec 解码。 |
| STOP 需要区分请求、清理、证据及再次运行 | `runtime/stop.go` 先持久 STOP，给原生 owner 短暂收尾机会，核 PID/birth 与进程组，回读 child 后结算。没有身份锚时保留 blocker。 `application/control.go` 把 recovery token、证据摘要、actor 和原 run 交给共享权威，另走显式 resume。 |
| worker 结构化结果只是检查入口，且未知提交不能凭 stderr 或模型文本重试 | `runtime/worker.go` 先保存派发意图，按实际结构化回执和流程见证结算。机器证据同时表明未执行、无副作用及前置瞬时故障时才允许退避重试。 `executor.go` 控制各类尝试预算，持久写阶段、活动、结构化失败与终态 outbox。 |
| 完整合同、冻结输入与实际派发必须引用同一轮 | `runtime/material.go` 复用 core 角色合同，把完整验收 argv、输入 revision 含 0、问答及上下文交接编进 prompt。保存 spec、criteria、contract view、prompt SHA 及快照引用。初次派发交接是 `not_applicable`。恢复和返工的 `worker_handoff` 明确 producer/subtype、run/attempt、证据与摘要。 `runtime/evidence.go` 提供仅凭持久事实的读路径，和基线 `last-activity` 文件读法。 |
| 原生回执不能代替产品覆盖 | `runtime/native.go` 通过 `LiveInputTx` 保存单条 offer 再允许 adapter 写，按输入、run、owner、thread/turn 及精确 offer ref 结算。丢 ACK 原 offer 继续未知。 `verification.go` 将实际选定 prefix 绑定产品，最终交给 `SettleRun` / publication fence 比对更晚的输入。 |
| 需要独立宿主检查、只读审阅和人工决定 | `runtime/checks.go` 按冻结 argv 和宿主 worktree 执行，单 criterion 内失败短路并保留原 `returncode` 摘要域，检查之间核对产物。 `verification.go` 再核对 argv、绑定、收据及 guardrails。 `review.go` 处理单审阅与顺序 panel、从持久初审构造交叉响应、核对只读和 session。R1 成功结算传实际 `GroupFinish.Witness`，ACP 交给 adapter 使用原样 `ACPJournal`。人工接受只在已完成且同一产品 snapshot 上记录。 |
| 发布最终效果需要保留原候选及旧 OID 围栏 | `runtime/publication.go` 保留封存的产品/input 绑定，持久候选后用 `LocalPublicationTx.PublishAndFinish` 在同一 writer 内核对 owner、STOP、输入和原 ref，再完成发布结算。已有候选只观察原 ref。Go SQLite 与 Git 操作对分支字符串使用不同表示，适配层显式处理。 |

## 装配与接口需求

- surface / integration 在 `cmd/ato` 配置入口和平台进程 gate 之后为内部 executor role 调用 `runtime.ServeExecutor`，注入同一个本机状态根、冻结 spec 查询和进程/锁实现；命令入口注入 `application.Local`，读模型接 `Validate`、`InputList`、`Inbox` 和 `ReadExecutionEvidence`。当前 transport 基线 `cmd/ato/main.go` 的 Gateway backend 仍为空，且 CLI/REST/MCP 的结果需要各自 codec 的兼容映射。该入口适配属于后续集成文件范围。
- providers / verification 注入配置化的 `WorkerAdapter`、`ReviewAdapter`、`ReviewPackages`，以及从已授权来源生成的 worker controller 配置、环境及脱敏器。 `WorkerResult.Reported` 需要来自真实结构化终态；`Metadata.failure` 仅接机器可见的失败事实。原生 adapter 使用 `NativeInput` 先发持久 offer 再调用原生协议。ACP 从 bridge 取得真实 launch ID，并以 `WithACPAck` 绑定 ACK 和 STOP。 `ExecHooks.Started` 用在可实际产生副作用的进程组释放之前。HostChecks 可注入本目录实现，环境须剔除 transport 认证和 DSH provider 密钥。
- 独立业务授权走 `Authorizer`，配置方在 CLI 注入可信 origin，在网络侧核 repo/grants。复用 SQLite 的 worktree lease 路径。 `HostChecks`、`Worktrees`、`Products` 和 reviewer fingerprint 前后必须使用同一执行宿主的输入与状态。父任务及 cluster 由自己的 `TaskCommands`、节点围栏和 DAG 准入接手；本地独立运行不取得图调度权。
- 当前 Go 核心错误注册表未包含多个旧运行原因。本目录在内部运行结算保留这些原因字段，出入口的公开错误和历史 envelope 仍由 core / surface 核对。

## 已接入的共享事务

| 事务 | 本机实现 |
| --- | --- |
| `RunLaunchTx`、`RunRequestLookup` | SQLite 在准入时绑定 request→run，在 spawn 前登记单次 token 和 launcher 身份。确定未启动可结算为 `LAUNCH_FAILED`。丢回执回到原 run，未知副作用保留 PID/birth 及恢复围栏。 |
| `VerificationExitTx` | STOP 后只用原 owner、dispatch 和宿主退出见证核销检查或审阅。原生 ACP 未决效果仍由 `ACPJournal` 独立核对。 |
| `VerificationRecheckTx` | 已发布产品复验保留原发布和输入覆盖，核对分支及产品，读取同产品、配置和输入下的原审批。缺少适用性凭证时需要重新审阅。 |
| `WorktreeRemovalTx` | 同一工作树租约下检查资格、记录保留见证、移除并提交 revision CAS。 |
| `LocalPublicationTx` | 候选先持久化。首次发布可在围栏内 CAS，重放只观察已有候选。 |

历史缺少启动证据、审批适用性或原生退出见证时，依现有共享事务保留对应阻断。历史 timeout 来源用于展示，独立运行采用 `observer_only`。启动、状态查询和结算类短调用有界。

## 未运行用例及剩余装配

- [兼容用例](../../../testdata/compat/runtime/cases.json) 覆盖请求取消、单次启动、历史时限、冻结 argv、unknown、PID 复用、问答、输入覆盖、原生 ACK、人工验收、审阅、ACP、Git CAS、共享事务和 resume 回执。 [发布回归用例](../../../internal/runtime/publication_test.go) 覆盖已持久候选只观察原 ref。
- CLI、REST、MCP、集群和父子任务的组合装配沿用上文依赖。发布、recheck、STOP 和 cleanup 应使用同一份 SQLite 权威。原生 provider/handoff、产物投影及历史 DTO 由后续集成核对。
- 仅交付源码、静态检查和未运行用例。测试、编译、构建、真实 provider 及行为验收均未运行。行为验收待用户授权后用临时 `ATO_HOME`、`CODEX_HOME` 与合成仓库执行。
