# ATO Go generation 2 交付

对照 Python v2.4.0 `7e9e1f8` 和统一计划 `d7b71a2`。操作矩阵记录逐项验证状态。四项跨端功能使用隔离 SQLite、PostgreSQL、Git 与合成节点验收。发行与实机切换仍按单独的验收条件推进。

## 已接线

| 范围 | 入口及证据 |
| --- | --- |
| M1 本机与公开入口 | `cmd/ato → host.Bootstrap → gateway` 装配 SQLite task/request、独立 executor、CLI/REST/MCP、provider、宿主检查、审阅、Git 和人工处理。补齐本机无 task ID 的 inbox、当前 run 的历史认证见证和公开 ACP 审阅收据，以及带输入快照、旧 timeout 来源和未决执行围栏的 run 历史。 |
| M1 父、子和 final | `ParentCommands → parent.Engine → LocalBackend` 使用冻结 placement、统一成员端口、manifest 准入和独立宿主检查。旧 Python 子记录经独立父权威、代次、冻结 spec、仓库、分支、base、依赖产物与执行状态核对后可重新准入。新收据和新 run 同事务落盘，保留历史与原有 STOP、输入 revision 和 Git CAS。 |
| M1 集群与执行节点 | 控制器、PG 权威、scheduler、Node v2 RPC、节点 SQLite journal 和本机 executor 已装配。标准入口只挂载 `/node/v2/rpc`。调度要求绑定实例明确上报 v2。旧父工作流仍保留冻结 capability 记录，当前节点 v2 心跳满足条件后可取得租约。存量节点 journal 继续识别此前 run、保留回执和未决 reservation。本机账本缺行或效果不确定时保留原围栏，禁止重发。旧 bundle 及 artifact cache 仍按受权目标、绑定、内容摘要和 Git 证据读取。 |
| M1 Observer 与恢复 | 原子 Observer 状态发布，PID/birth、Watchdog 采样和写入 CAS、授权目标队列路由、历史告警状态以及持久 unknown。相同投递 ID 的未知效果需要对账。 |
| R1/R2/R3 | ACP 从原生 launch 读取 ID，持久记录后用围栏发 ACK。审阅检查宿主 Product 和 revision。历史 returncode 与 RawDiagnostic 在 proof 读写路径保留。检查派发和父启动分别绑定冻结证据、owner/epoch 与 placement。固定 [R2](https://github.com/Aias00/agent-task-orchestrator/blob/8d703524bbf2cb4491aca7dfeca7b351af710732/docs/history/reports/interface-r2.md)、[R3](https://github.com/Aias00/agent-task-orchestrator/blob/8d703524bbf2cb4491aca7dfeca7b351af710732/docs/history/reports/interface-r3.md) 和 [R2 夹具](../../../testdata/compat/interface-r2/cases.json) 已纳入。 |
| UP-01 | `task/rules.go` 和 `presentation/progress.go` 统一解释原因、动作、依赖及见证。 |
| UP-02 | 授权 run 时间线支持固定水位续读、精确事件查询、断连缺口与同一 run 的执行环境引用。[Run timeline](../../go/run-timeline.md) |
| UP-03 | 输入在 SQLite/PG 持久化，运行材料、完整 argv、revision、handoff 和只读执行证据相连。节点执行证据复核 checkpoint 代次和 run。 |
| UP-04 | completion、failure、question、watchdog、parent completion 走持久 intent、Begin gate 和合法回执 CAS。有本机 run 的父异常保留既有围栏。无 run 异常由本机或 PG 父权威在同一 checkpoint 事务中记录，Observer 独立消费，按父任务 ID、成员、代次和控制 epoch 绑定。集群 queue 从指定 controller 启用，状态可从父 status 查看。 |
| UP-05 | 问题和待验收产物公开稳定发生实例。原有 answer/accept 走授权与原权威，跨端可读已落账回执。[人工决定回执](decision-receipts.md) |
| UP-07A | 展示宿主检查与人工验收的证据来源及适用性。宿主仍执行原冻结检查。 |
| UP-08A | 区分节点能力声明、诊断和绑定的运行见证。 |
| UP-09 | 本机和集群聚合已授权的问题、验收与对账。断连展示最后观测，恢复后重读原权威检查点。[跨任务待办](action-items.md) |
| UP-11A | 执行证据按 run 展示冻结声明、启动配置、协议见证、进程组和清理。[Run environment](run-environment.md) |

## 交付边界与待验证

- **Node 协议决策。** Go controller 与所有执行节点同批直升 v2。按用户决定撤出 v1 混部、字段等价、旧 RPC 和 v1/v2 差分。历史适配器、夹具和审查保留。历史任务、数据库、journal、产物及可证明的旧工作流重新准入继续交付。无原权威证据、代次或产物不符、可能已派发的记录由既有拒绝与对账路径处理。
- **集群维护。** Recheck、Cleanup、Ask、SetReviewer 经 PG 命令队列派发到绑定的 Node v2 实例。权限、入口和回执见下节。
- **行为验收。** 宿主分别核对 `TestActionItems`、`TestDecisionReceipt`、`TestRunTimeline`、`TestRunEnvironment` 和 `TestReferenceCrossAgent`。跨端场景包括节点断连与恢复、Codex 答复、DSH 回读、授权拒绝和旧代次拒绝。[操作矩阵](../../go/operation-matrix.json) · [C01–C18 场景索引](../../../testdata/compat/integration/scenarios.json)
- **存储兼容。** 新字段随现有 SQLite 事件和父权威检查点、PG 节点检查点及命令结果写入。SQLite task schema 为 6，parent schema 为 3，PG schema 为 5。部署时按既有显式迁移路径处理存量版本。
- **发行和主机切换。** G5 需验证版本注入、schema 5 drain、多库升级、旧 owner 退场、PG schema 5 同版回退预检及唯一 Observer。PG 5→1–4 无逆迁移契约。[发行与回退](operator/go-release.md)

## 集群维护入口

CLI 使用 `ato cluster <command> --config FILE --task-id TASK --request-id KEY`。REST 使用 `POST /api/v1/tasks/{task_id}/<path>` 和 `Idempotency-Key` 头。MCP 参数包含 `task_id` 和 `request_id`。

| CLI 命令 | REST 路径末段 | MCP 工具 | 参数 |
| --- | --- | --- | --- |
| `recheck` | `recheck` | `ato_recheck` | 可选 `checks_only` 或 CLI `--checks-only` |
| `cleanup` | `cleanup` | `ato_cleanup` | 显式 `confirm: true` 或 CLI `--confirm` |
| `ask` | `ask` | `ato_ask` | 提供 `kind`、`question`，可选 `reason`、`continuation`、`purpose_ref` |
| `set-reviewer` | `reviewer` | `ato_set_reviewer` | 提供 `kind`，可选 `model`、`effort`，审阅组通过 `member_id` 选择现有成员 |

操作需要目标仓库和节点授权。四项命令支持独立任务。以父任务 ID 发起 `recheck` 时，DAG 调度器在冻结的最终验收节点和代次上重新排队。请求成功时先返回命令 ID。同一调用方可以用相同键和参数查询命令回执，也可以通过任务状态查看命令历史。Ask 在问题写入后可通过 `inbox` 查看，答复仍需要人工权限。

## 条件后置

| 包 | 后续接口、依赖与验收 |
| --- | --- |
| UP-01 | 若调整控制语义，需定义独立写入契约并核对全部状态转换。 |
| UP-03 | 上下文压缩与知识协作需要来源、覆盖及隐私契约，验证历史输入可核对。 |
| UP-04 | 新外部渠道需定义渠道回执和明确对账边界，验证丢响应保持未知。 |
| UP-06 | 类型化工具观测 writer 需定义来源、统计口径和默认关闭行为，验证跨 run 隔离。 |
| UP-07B | 证据复用需要闭合输入、产物和策略证明，验证任一变化重新执行检查。 |
| UP-08B | 新远控或反向传输需要独立授权、能力绑定和撤销，验证重放隔离。 |
| UP-10 | 外部知识与 skills 继续由外部系统持有。候选提取、审核和同步需独立契约与来源验收。 |
| UP-11B | 按需接入外部资源管理，定义所有权、终止和恢复契约。 |
| UP-12 | 如有需求通过外部触发入口接入，先约定幂等键及停止语义，再验证重复触发。 |
| OGO-01–07 | 后续清单涵盖结构化阻塞、修复、图版本和失效、复用与可见性、精细依赖、在线并发调整和受控图修订。现有调度器已经按冻结 `depends_on` 就绪调度。规划波次全连接仍限制并行机会，本轮没有改变活跃任务图或 `max_parallel`。[固定清单](https://github.com/Aias00/agent-task-orchestrator/blob/8d703524bbf2cb4491aca7dfeca7b351af710732/docs/history/plans/orchestration-repair-backlog.md) |

[审查处置](https://github.com/Aias00/agent-task-orchestrator/blob/8d703524bbf2cb4491aca7dfeca7b351af710732/docs/history/audits/audit-resolution.md) · [closure 记录](https://github.com/Aias00/agent-task-orchestrator/blob/8d703524bbf2cb4491aca7dfeca7b351af710732/docs/history/reports/closure.md)
