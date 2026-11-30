# ATO Go generation 2 静态交付

对照 Python v2.4.0 `7e9e1f8` 和统一计划 `d7b71a2`。本次交付包含 Go 实现、独立静态审查处置和未执行用例。完整基线仍有下列源码缺口。编译、测试、构建、迁移演练、发行和切换均待用户授权。

## 已接线

| 范围 | 入口及证据 |
| --- | --- |
| M1 本机与公开入口 | `cmd/ato → host.Bootstrap → gateway` 装配 SQLite task/request、独立 executor、CLI/REST/MCP、provider、宿主检查、审阅、Git 和人工处理。补齐本机无 task ID 的 inbox、当前 run 的历史认证见证和公开 ACP 审阅收据，以及带输入快照、旧 timeout 来源和未决执行围栏的 run 历史。 |
| M1 父、子和 final | `ParentCommands → parent.Engine → LocalBackend` 使用冻结 placement、统一成员端口、manifest 准入和独立宿主检查。保留 generation、输入 revision、STOP、历史回执、Git CAS。 |
| M1 集群与兼容节点 | 控制器、PG 权威、scheduler、typed v2 RPC、节点 SQLite journal 和本机 executor 已装配。Go 节点 opt-in v1 挂载 Python standalone 和 workflow 路由。Go controller 只派发至显式 v2 节点。v1 在 PG 验证当前实例、仓库与 token。原 v1 journal 的记录、此前 run 及保留回执参与接管，运行主机缺本机行时仍保留可证的历史 run；保留的未知 reservation 只可凭对应的 run 或已落盘的人类回执结算。 |
| M1 Observer 与恢复 | 原子 Observer 状态发布，PID/birth、Watchdog 采样和写入 CAS、授权目标队列路由、历史告警状态以及持久 unknown。相同投递 ID 的未知效果需要对账。 |
| R1/R2/R3 | ACP 从原生 launch 读取 ID，持久记录后用围栏发 ACK。审阅检查宿主 Product 和 revision。历史 returncode 与 RawDiagnostic 在 proof 读写路径保留。检查派发和父启动分别绑定冻结证据、owner/epoch 与 placement。固定 [R2](reports/interface-r2.md)、[R3](reports/interface-r3.md) 和 [R2 夹具](../../testdata/compat/interface-r2/cases.json) 已纳入。 |
| UP-01 | `task/rules.go` 和 `presentation/progress.go` 统一解释原因、动作、依赖及见证。 |
| UP-02 | task-scoped trace 基本分页、授权选择器与公开游标已迁入。 |
| UP-03 | 输入在 SQLite/PG 持久化，运行材料、完整 argv、revision、handoff 和只读执行证据相连。节点执行证据复核 checkpoint 代次和 run。 |
| UP-04 | completion、failure、question、watchdog、parent completion 走持久 intent、Begin gate 和合法回执 CAS。有本机 run 的父异常保留既有围栏。无 run 异常由本机或 PG 父权威在同一 checkpoint 事务中记录，Observer 独立消费，按父任务 ID、成员、代次和控制 epoch 绑定。集群 queue 从指定 controller 启用，状态可从父 status 查看。 |
| UP-07A | 展示宿主检查与人工验收的证据来源及适用性。宿主仍执行原冻结检查。 |
| UP-08A | 区分节点能力声明、诊断和绑定的运行见证。 |

## 待补源码与待行为验证

- **源码缺口。** v1 独立 Node journal 与合法回执可接管。历史 workflow 子任务缺 Go `dependency_manifest` 时，仍无法安全进入需要该证明的重新准入。Go 运行路径会按已存在的 bundle ID 选择旧 Python archive，并复核原内容和 ref。v1 diff 已复用 Git 全量 summary 与历史字段名，review 由原账本返回页前总数及选定收据元数据。附属 diff 诊断、部分 workflow query 和 DSH capability 细项仍有差异。完整 M1 因此保持阻塞。
- **明确拒绝。** 集群 Recheck、Cleanup、Ask、SetReviewer 是本机维护命令的 authority 边界。集群方法、CLI 网关和 REST/MCP 入口各自的拒绝语义见 [操作矩阵](operation-matrix.json)。
- **行为验收。** 125 条矩阵记录全部 `not_run`。待授权后按 [C01–C18 场景索引](../../testdata/compat/integration/scenarios.json) 在隔离数据上验证历史合同、授权、输入、恢复、投递、检查、审阅、Git、父子代次、混部 RPC、真实进程与沙箱。已导入的用例和索引仍列有端到端覆盖缺口。
- **发行和主机切换。** G5 需验证版本注入、schema 5 drain、多库升级、旧 owner 退场、PG schema 5 同版回退预检及唯一 Observer。PG 5→1–4 无逆迁移契约。[发行与回退](operator/go-release.md)

## 条件后置

| 包 | 后续接口、依赖与验收 |
| --- | --- |
| UP-01 | 若调整控制语义，需定义独立写入契约并核对全部状态转换。 |
| UP-02 | 签名快照游标、跨库时间线和点查需固定快照范围与授权，验证跨页一致性和撤权。 |
| UP-03 | 上下文压缩与知识协作需要来源、覆盖及隐私契约，验证历史输入可核对。 |
| UP-04 | 新外部渠道需定义渠道回执和明确对账边界，验证丢响应保持未知。 |
| UP-05 | 跨端业务发生实例与新回执协议需绑定父/子和人类授权，验证重复与迟到回执。 |
| UP-06 | 类型化工具观测 writer 需定义来源、统计口径和默认关闭行为，验证跨 run 隔离。 |
| UP-07B | 证据复用需要闭合输入、产物和策略证明，验证任一变化重新执行检查。 |
| UP-08B | 新远控或反向传输需要独立授权、能力绑定和撤销，验证重放隔离。 |
| UP-09 | 跨任务多端待办聚合依赖逐目标授权及稳定游标，验证撤权、空页和阻塞呈现。 |
| UP-10 | 外部知识与 skills 继续由外部系统持有。候选提取、审核和同步需独立契约与来源验收。 |
| UP-11 | 外部资源管理需所有权、终止和恢复契约，验证 PID 复用与并发清理。 |
| UP-12 | 如有需求通过外部触发入口接入，先约定幂等键及停止语义，再验证重复触发。 |
| OGO-01–07 | 后续清单涵盖结构化阻塞、修复、图版本和失效、复用与可见性、精细依赖、在线并发调整和受控图修订。现有调度器已经按冻结 `depends_on` 就绪调度。规划波次全连接仍限制并行机会，本轮没有改变活跃任务图或 `max_parallel`。[固定清单](orchestration-repair-backlog.md) |

[审查处置](audit-resolution.md) · [closure 记录](reports/closure.md)
