# 跨模块集成与迁移交付

本轮继续 generation 2 集成工作树，保留原先已落地的集成修改。发行辅助以固定 `7a03fdd` 导入脚本和文档，预审原文以固定 `b3d5ffd` 导入 Markdown 和 JSON。R2/R3 报告与夹具来自 `fb1de62`。manifest 准入的 6 文件改动来自 `92e5157`，含生产者、SQLite 创建与换代、既有代次验证、测试及报告。公开 DTO 与 Watchdog 固定产物来自 `59d49e2`，场景固定产物来自 `8d90aa9`。场景索引合并原集成条目及辅助登记。OGO-01–07 保留 `9f7b3f7` 的后续清单。冻结图、原 lane 记录及宿主 Git 事务由原权威保留。

## 根因与接线

- 存储端的运行证据原先在集群 Status 处理中没有传到呈现层。 `internal/cluster/queries.go` 将读取绑定到冻结节点实例和本机 task ID，核对 PG 的当前 run、成员 generation 后再投影输入和 handoff。对外 Run 使用显式允许字段，保持观察状态与输入覆盖分开。 `local_runtime.go` 依据 PG 围栏中的确切 run 绑定补足 SQLite 本机记录没有的 generation。
- 旧 schema 5 不能先打开 schema 6 Bootstrap。 `system drain-legacy` 用只处理现有 schema 5 的存储维护入口记录持久 drain，不通过写版本绕过版本检查。独立维护入口覆盖任务、请求、父库及节点初始化；同一策略重试保留原节点身份。版本值连接 CLI、runtime 声明与 release ldflags。
- 集群父 inbox 对每个成员汇报节点不可用原因，其他可读成员保留分页。 本机父子 diff/trace/reviews/evidence/inbox 通过父权威解析选择器。SQLite usage、incidents 与 runtime summary 从任务范围事件进行分页与聚合，投影固定字段，未见证的历史 usage 不强制填零。本机与集群父级运行时汇总按成员聚合，final 只贡献 incidents，缺失的 child usage 保持未知。
- Observer 已连接跨进程状态、Codex 目标核验、CAS 与历史告警等运行路径。公开 metrics 兼容、配置变体及真实发送均需要单独验证。任务和节点 owner 继续由原围栏决定，Observer 活动不作为重新派发的证据。

## 预审处置

| 编号 | 当前处置与证据 |
| --- | --- |
| PRE-001 | standalone Status 改为冻结节点 RPC 和 PG 当前 run 匹配。见 `cluster/queries.go` 的 Status/mergeNodeStatus。 |
| PRE-002 | 父成员对照 PG 的成员 run/generation，保留较新的 PG revision，输入和 handoff 仅作展示。见 `cluster/local_runtime.go` 与 status 合并测试。 |
| PRE-003 | 矩阵全部行已登记静态源码状态和 `not_run`。 |
| PRE-004 | `cmd/ato/main.go` 先走 RunStandalone。缺库的普通任务入口明确失败，修正 Bootstrap 注释。 |
| PRE-005 | PG 的能力、准入与派发要求显式 v2。旧协议和缺标记排除于 typed RPC 效果面。 |
| PRE-006 | 这四项是原本机 project/agent 命令，与 Python 集群通用操作表范围不同。维持本机路径和集群角色限制。 |
| PRE-007 | 本机父完成通知继续由父权威产生。本机父级异常接入同一 outbox。节点 execution authority 仅保留其观测职责。见 `host/observer.go`、`parent/engine.go`、`storage/sqlite/parent_notice.go`。 |
| PRE-008 | 本机 `LocalQueries.status` 调用 `runtime.ReadExecutionEvidence`，通过 presenter 输出当前 run 证据。新增任务、run、revision、父成员准入及运行 owner 核对。 |
| PRE-009 | SQLite `CreateChildTask` 和 `ReplaceChildGeneration` 原子附加 manifest，同代 `VerifyChildManifest` 校验现有记录，`runtime/dependency.go` 只消费匹配代次。旧记录仍可为 unknown。 |
| PRE-010 | 节点 `SyncInputs` 和 `SyncMemberLive` 接入 `RuntimeHost.syncGrant`，核对当前 run、epoch、版本及已有输入前缀。STOP 与 grant 并发待验证。 |
| PRE-011 | 历史 trace 页仍保留旧代事件引用，当前 run 投影单独生成。私有 handoff、manifest、native input 和恢复详情从 trace detail 中收敛。 |
| PRE-012 | `ServeObserver` 只在配置队列程序且具备发送身份时装配 sender。无 sender 的既有待发送行保留 pending。已配置的 Codex sender 核对 thread 与 rollout header。 |
| PRE-013 | `postgres.CheckNodeProtocol` 要求显式 v2。`cluster.RemoteBackend.node` 将拒绝传播到父任务的执行和 bundle 来源端。v1 兼容路由显式启用，具体范围见发行文档。 |
| PRE-014 | `system parent-scheduler` 是独立进程入口。发行文档明确本机 serve、scheduler、observer 的启动归属。 |
| PRE-015 | `host.Bootstrap` 为本机 `LocalBackend` 注入 live adapter。节点 `host.BindNode` 接入同一 runtime，PG 权威通过节点 grant 围栏限制执行。 |

## Node wire 与 PG 回退

- Python v1 controller → Go node 通过显式 `--node-v1` 使用原 envelope 和 `workflow_*` 名称。旧 `owner_id/fence/control_epoch` 由 PG 绑定到当前成员、generation、run 和规范化 manifest。节点核对冻结 placement、仓库、当前实例、配置 token 与业务 owner 授权。提交、恢复、集成及 bundle 接收/发布重新核对 slot、drain 和 STOP。启动使用原 SQLite journal，丢回执后的同一命令复用既有 run，较旧 fence 拒绝。STOP 在同一成员锁下核对本机 run。
- v1 bundle 从 PG 当前依赖及 product 推导，采用原 binding、摘要、chunk 及 receipt 字段。复用有界 bundle 校验、导入 CAS、final 输入树和冻结 initial base。v1 查询、授权 evidence、input prefix、answer、recover、resolve 分别进入原状态读取、run 权威与人工命令路径。人工操作要求持久命令与原 actor 的当前 scope；公开报告和 v1 回复避开宿主私有状态。历史已运行节点的 journal 接管、完整字段差分和真实混部故障仍待行为验收。
- Go controller → Go node 使用显式 v2、实例和冻结 placement。Go controller → Python node 因 Python v1 缺少 Go v2 的类型和实例能力声明，在 typed 派发前拒绝。v1 和 v2 路由共享同一 Go 节点互斥及 journal。混合控制器并发驱动同一 authority 与跨语言接管活跃 run 均排除在切换条件之外。
- Python v2.4.0 与 Go 均使用 PG schema 5。`cluster rollback-check --config … --target-schema 5 --confirm` 以迁移 advisory locks、同策略和持久 drain 核对 schema 5 同版二进制回退条件。未决命令、租约、slot、活动或 unknown 执行均拒绝。含父任务历史时也拒绝，因为预检未证明目标能写该 checkpoint、bundle 和回执格式。PG 1–4 可显式升级至 5。源码没有 5 → 1–4 的逆迁移合同。

## 公开证据与父级异常通知

- 本机和集群成员 manifest/spec 从授权父快照组合旧公开 envelope，按字段选择依赖、generation、公开 spec 和摘要。宿主路径、原始 bundle、内部输入和会话绑定留在权威记录。空 trace 页从授权目标获得 task ID，继续保留旧代事件。
- 本机 status 接入当前 run 的待办、已观察运行 owner、裁剪后的运行历史、产物、验收、review/panel 摘要、worktree 状态及脱敏通知历史。返回前重新比较任务 revision、当前 run 及 generation。父 status 只接收匹配的成员观察。父 runtime 汇总沿用授权成员路径，SQLite token 使用整数读取。授权后仍需核对多次读事务的一致性边缘，旧认证细节及未证明的历史效果。恢复令牌仅从匹配当前 run 的节点证据或本机事务读取，并要求恢复操作权限。
- 本地 Observer 为带 run 的当前成员阻塞、开放人工问题及当前手工验收入队。入队和 Begin 均从父 journal 验证 local origin 和 membership，并核对 STOP、epoch、generation、run、revision 及当前异常。发送者验证 Codex session 后才开始投递，Begin 先持久记录 unknown，只有匹配回执才写 sent。不可投递的旧失败撤销不抑制父通知，unknown 抑制重发。保留普通阶段完成静默，旧通知只保留历史状态。父级提交前的纯集成失败若没有本机 run，当前 child outbox 无法承载该事件。

## 场景源码和验证

[场景索引](../../../testdata/compat/integration/scenarios.json) 将 C01–C18 对应到实际函数和合成夹具，保留前置 Node/PG 用例条目。本轮增加 v1 查询 fixture 正负路径、PG 成员/实例/租约/slot、丢失 fence 后的 journal 重入、父通知七类故障矩阵及恢复/换代/普通通过、公开 manifest/spec 脱敏断言。PG 实例、Git、安全进程和 provider 的隔离行为验证仍需单独授权。原预审报告及 findings JSON 保留，按上表和当前源码处置，最终独立 Cursor 审阅仍待执行。

静态工作包括 gofmt、Git 差异空白、允许路径、操作矩阵源码路径及场景函数引用核对。测试、编译、构建、vet、发行脚本、真实 provider、队列发送和真实数据库均未执行。后续 OGO-01–07 计划仍为未实现项。
