# Go 集成实现状态

源码对照为 ATO v2.4.0 的 `7e9e1f8`，计划基线为 `d7b71a2`。集成工作树以 generation 2 的 `e35a5bf` 为基线，继续保留 d60f5ef 对应的 WIP 与后续源码修改。

| 路径 | 本轮接线 |
| --- | --- |
| 本机 | `cmd/ato` 先分流独立维护和版本入口。普通任务通过 `host.Bootstrap` 装配 SQLite task/request、独立执行器、Git、provider、父引擎与共享 gateway。CLI、HTTP、MCP 复用 catalog 和 presentation。 |
| 父/子/final | `application.ParentCommands`、`parent.LocalBackend` 和 SQLite 接通父控制与运行。新任务和代次替换在同一任务事务中保存完整 manifest。同代复用核对已有见证。可证明的历史行根据冻结父权威与现存证据重新准入，收据和新 run 在同一事务提交。final 检查使用原冻结 base。 |
| 集群 | CLI 控制器装配 PostgreSQL、typed RPC、standalone scheduler 和 parent scheduler。节点 bootstrap 接通 PG fencing、SQLite journal 与本机 executor。路由 v2 显式核对节点实例。节点 grant 只同步授权前缀，原生调用由当前 executor 执行。标准入口只提供 Node v2。controller 与全部执行节点同批升级。原 Node journal、bundle 与人工回执继续通过数据读写路径处理。 |
| Evidence | 本机 status、trace 与 execution evidence 读取当前 run 的材料与 handoff。集群 Status 用 PG 快照确认 run，通过有实例绑定的 node RPC 读取证据，父成员还核对代次。公开 manifest/spec 从冻结权威构造，省略原始 bundle 和宿主绑定。只投影允许公开的 handoff 字段，保留已知的较新父输入 revision。历史事件继续保留，空页使用授权目标的任务标识。Inbox 投影在切页前计算可证明的总数。本地和集群父 runtime 汇总按成员聚合，缺失的 child 样本保留未知。 |
| Observer | 按角色装配跨进程 `observer.json` 和 PID/birth 核验、原子任务/run/revision 读取、Watchdog 写入 CAS、投递 Begin 当前告警扫描、历史通知状态与 ACP 身份读取。通知目标检查连接本机 Codex thread 索引和 rollout header。已导入公开 Watchdog 指标及历史兼容夹具。Watchdog 失败去重区分不可投递、可投递与 unknown，当前有本机 run 的父成员阻塞、人工问题及当前手工验收由父 origin 投递。入队及发送前核对 parent/child/generation/run/revision/STOP，unknown 保留。父级预启动异常缺本机 run 时由父权威持久化投递意图，交所属 Observer 或指定集群控制器。 |
| 迁移与发行 | `system initialize/migrate/rollback`、`system drain-legacy`、`system notification-schema` 与集群 init/migrate、PG schema 5 同版本回退预检源码。独立 `ato-go` 二进制继续使用自己的绝对路径启动子角色。发行脚本从固定 Git 树取源码，以 `host.Version` 注入版本，随包包含 Linux AppArmor assets。 |

[操作矩阵](../../go/operation-matrix.json)登记 126 个基线操作及 Go 新增待办、决定回执和任务投影。查看[操作矩阵复验](../../go/operation-validation.md)和[集成报告](../reports/integration.md)获取当前入口与夹具。[场景索引](../../../testdata/compat/integration/scenarios.json)把 C01–C18 映射到 Go 测试函数和仍需核验的端到端条件。历史静态审查以各报告标明的基线为准。[交付边界](../../go/delivery.md)

UP-01、UP-03、UP-07A、UP-08A 的 Go 路径分别在 presentation/task、runtime/storage、verification/check sources、cluster/capabilities。UP-02 的基本分页及 UP-04 的入口防线沿原合同迁入，历史数据与行为等价待授权验证。UP-07A 只展示适用性和证据来源，独立宿主检查继续执行。

## 后续升级

| 包 | 后续接口、依赖和验收 |
| --- | --- |
| UP-01 / UP-02 | 复杂筛选和订阅以仓储分页、scope 与 cursor 稳定性为前提，验证跨授权历史翻页及订阅关闭。 |
| UP-03 / UP-04 | 压缩 handoff 和扩大传输接入前，先验证冻结合同与输入证据不丢失，证明旧客户端降级语义与故障隔离。 |
| UP-05 / UP-06 | 更强上下文抽取和原生续办需要权限及来源证明，验证超限、错绑定和已知/未知分界。 |
| UP-07B | 检查证据复用需要闭合输入、产品与策略证明，验证输入变化必定触发独立检查。 |
| UP-08B / UP-09 | 新远控和跨任务待办依赖明示的写授权和聚合读权限，验证重放、撤销及跨任务隔离。 |
| UP-10 / UP-11 / UP-12 | 外部知识、资源、触发器各自保留所有权，后续需先定义权限、终止与重复触发语义，再做隔离验收。 |
| OGO-01–07 | 结构化阻塞、修复子任务、图版本和失效、复用与可见性、精细依赖并发、在线改并发、受控图修订。见 [固定后续清单](orchestration-repair-backlog.md)。 |


## 状态权威与角色

任务 SQLite 保存冻结规范、运行、输入、检查和审阅。本机请求库负责提交重放，本机父库持有成员代次、依赖、STOP 和产物授权。集群由 PostgreSQL 持有图、租约和节点绑定，节点 journal 负责原命令及效果对账。Git 确立对象与 ref，发布授权仍由当前运行及检查证据决定。跨节点状态汇合会检查授权、run、代次及来源，成员读取具有各自观测时间。

本机父调度由 `system parent-scheduler` 驱动，和 API、Observer 分别托管。迁移验收须观察实际父队列是否推进。每个本机父 tick 顺序处理已取得 lease 的父任务，慢 Git 或磁盘操作会推迟同一轮其他任务。核对积压时，分别观察父调度器、成员 IO 与执行节点状态。[升级与回滚](../../go/operator/go-release.md) · [本机调度循环](../../../internal/parent/local_driver.go)
