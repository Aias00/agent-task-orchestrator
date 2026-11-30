# 本地运行与应用交付

## 当前结论（R2）

R2 共享接口及调用已在关联修复产物中接好。启动失败/未知与 request→run、STOP 退出核销、已发布产品复验、cleanup 和本地发布均有共享事务实现。行为验收状态为 `not_run`，入口装配及宿主验收由原任务后续阶段接续。导入路径见 [R2 修复报告](interface-r2.md)。

## R1 历史

源码对照为 Python v2.4.0 / `7e9e1f8`，本工作树读取 ATO 已集成的 R1 接口和前置代码 `b533cc1`。交付限定在 `internal/application/`、`internal/runtime/`、`testdata/compat/runtime/` 和本报告。用例均未运行。编译、构建、行为脚本、真实 provider、真实 ATO 库及服务均未执行。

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
| 发布最终效果需要保留原候选及旧 OID 围栏 | `runtime/publication.go` 保留封存的产品/input 绑定，持久候选后走 `WithPublicationFence` 的原 ref CAS；有旧候选时先观察原 ref。Go SQLite 与 Git 操作对分支字符串使用不同表示，适配层显式处理。 |

## 装配与接口需求

- surface / integration 在 `cmd/ato` 配置入口和平台进程 gate 之后为内部 executor role 调用 `runtime.ServeExecutor`，注入同一个本机状态根、冻结 spec 查询和进程/锁实现；命令入口注入 `application.Local`，读模型接 `Validate`、`InputList`、`Inbox` 和 `ReadExecutionEvidence`。当前 transport 基线 `cmd/ato/main.go` 的 Gateway backend 仍为空，且 CLI/REST/MCP 的结果需要各自 codec 的兼容映射。该入口适配属于后续集成文件范围。
- providers / verification 注入配置化的 `WorkerAdapter`、`ReviewAdapter`、`ReviewPackages`，以及从已授权来源生成的 worker controller 配置、环境及脱敏器。 `WorkerResult.Reported` 需要来自真实结构化终态；`Metadata.failure` 仅接机器可见的失败事实。原生 adapter 使用 `NativeInput` 先发持久 offer 再调用原生协议。ACP 从 bridge 取得真实 launch ID，并以 `WithACPAck` 绑定 ACK 和 STOP。 `ExecHooks.Started` 用在可实际产生副作用的进程组释放之前。HostChecks 可注入本目录实现，环境须剔除 transport 认证和 DSH provider 密钥。
- 独立业务授权走 `Authorizer`，配置方在 CLI 注入可信 origin，在网络侧核 repo/grants。复用 SQLite 的 worktree lease 路径。 `HostChecks`、`Worktrees`、`Products` 和 reviewer fingerprint 前后必须使用同一执行宿主的输入与状态。父任务及 cluster 由自己的 `TaskCommands`、节点围栏和 DAG 准入接手；本地独立运行不取得图调度权。
- 当前 Go 核心错误注册表未包含多个旧运行原因。本目录在内部运行结算保留这些原因字段，出入口的公开错误和历史 envelope 仍由 core / surface 核对。

## 尚缺的共享状态转换

- **启动失败及恢复。** R1 没有将已持久化 launching run 原子结算为已证实的 `LAUNCH_FAILED` 或 unknown 的接口。 `SettleRun` 要求已认领的当前执行器。宿主可以读派发意图和进程见证，启动失败只返回派发回执，丢结果保持可观察的 unresolved；已登记的任务可走 STOP 后新 run。创建工作树后、任务入库前发生中断时保留原工作树供对账。resume 的 request journal 和 run 准入之间也缺少持久 request→run 绑定，丢 journal 结果时保守返回 unresolved。
- **已知 STOP 后验证结算。** R1 `SaveProgress` 和 `SaveChecks` 拒绝 STOP 后写入。清理可独立确认，已经发出的 check/reviewer dispatch 缺少允许当前 owner 在 STOP 后以退出见证核销的专用事务。保留原意图，恢复前需要对账。ACP 未决副作用也保留原 R1 记录。控制接口不能用外层请求出错代替退出证明。
- **已发布产物的 recheck 与单审阅 checks-only。** SQLite `SettleRun` 明确拒绝 host-Git 合同用普通路径完成，`FinishPublication` 仅接收待发布的原 run。需要保留同一已有发布收据并由新检查结算的共享事务。单审阅已批准产品的 checks-only 结算还缺原审批适用性读取和守卫，缺审批的检查保留 `REVIEW_REQUIRED`，已完成的单审阅任务在准入前返回不可用，以免失去已有完成状态。panel 复用基线的同产品审批围栏，宿主检查仍从头执行。
- **工作树 cleanup。** R1 `LocalControlTx.RecordRemoval` 在调用内重新取锁，不能和 Git 保留、删除跨同一围栏组合。SQLite 有同一记录的回调式实现，但不在共享 ports。本目录对确认后的 cleanup 返回明确不可用。进程 STOP 清理已独立接线。
- **发布与输入间隙。** R1 的 ref CAS 和 `FinishPublication` 是两个调用。若它们之间追加新输入或有 STOP，旧候选可观察但终态不能落为已完成。需要 integration 核对原子 ref/结算能力；不访问 SQLite 私有扩展或覆盖旧 ref。
- **兼容细节。** 恢复前须核对历史 advisory completion、已删除 worktree 的读视图、旧请求参数在 CLI 字节层的来源和原生线程调用。reviewer 格式重试与原生能力凭证需与 providers / reliability 接口合并核对。输入消费的独立事实未从现有 offer/ACK 行推导；产品覆盖仍采用原权威。

## 未运行用例

`testdata/compat/runtime/cases.json` 提供 15 个合成场景，包括 launch 窗口、请求退出、历史时限、冻结 argv、活动及重试、unknown、PID 复用、问答、输入 race、native ACK、人工验收、R1 cross reviewer/ACP、Git CAS 和缺失共享转换。行为门槛待用户授权，并只在临时 `ATO_HOME` / `CODEX_HOME` 和合成仓库执行。当前工作树的交付供 ATO 检查文件范围和静态差异。

R1 保全时的子任务状态为 **blocked**。存在实际实现与未运行用例，尚不能满足完整纵向链的源码完成标准。主控需要保留交付并让共享接口 owner 处理上述原子边界，随后集成入口以及 providers、projection 和 Observer。
