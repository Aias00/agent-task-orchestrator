# Go R3 分布式存储与父任务启动围栏

2026-11-29 · `task-d99b38a72c954455b7cd15a3a8c190ec`。源码基线 `31a42cfba8d4cca50b72b5f419d1d735346ded61` 保全了原 distributed lane `task-8e7190232c865ad8b3bcd737bab4760a` 的 26 个文件。前置 R1 已合入 `85a480aaa2a5a4ab56717d09d980faa01e9b5edc`。本轮交付这三处存储和调用修复，验收限于源码、gofmt、文件范围及差异。

## 根因与 Python v2.4.0 对照

| 缺口 | Python 依据与 Go 修复 |
| --- | --- |
| 全局 list 缺父任务历史索引，驱动用的 `ActiveParents` 会跳过部分终态。成员 ID 的排序独立于所属父 ID。 | Python `PgWorkflowStore.identities` 对 standalone、parent、member 统一按 `task_id > cursor` 取页，`workflow_service.list_tasks` 在计数前核 actor、repo/node 和父冻结站点权限。Go `Store.ParentIDs` 以稳定任务 ID 次序读取包含终态的父记录，校验游标和 `1..100` 页长。`Service.List` 分开推进存储游标，扩展获授权的父及其成员后按公共任务 ID 统一输出。 [Python 索引](../../../ato/cluster/workflow_store.py#L292) [Python list 与授权](../../../ato/cluster/workflow_service.py#L116) [PG 历史索引](../../../internal/storage/postgres/parent_index.go) [Go list](../../../internal/cluster/queries.go) |
| 节点曾允许先读输入快照、再锁命令。期间追加或 STOP 可使准备的输入或启动资格落后。 | Python `Node._effect.prepared` 在 `fence` 的事务中同步前缀，`Node.reconcile` 按同一围栏的 desired 状态 grant/revoke。Go 的新方法在同一 PG 事务中核对实例、任务和命令，读取并验证前缀，再执行本机短回调。 [Python 派发与对账](../../../ato/cluster/node.py#L261) [PG 同事务授权](../../../internal/storage/postgres/distributed_fences.go) [节点调用](../../../internal/cluster/node_task.go) |
| 本地父在启动前重读 STOP 有间隙。恢复启动后丢失新 run 的父检查点时，旧 run 还可能挡住 STOP 的精确比较。 | Python `WorkflowStore.tx` 用 `BEGIN IMMEDIATE`，`stop` 持久化 STOP 和 control epoch。Python `LocalBackend.launch` 在 `Popen` 前复查 STOP，`workflows.runner` 另查活跃 run 并创建同 run 的单次标记。Go 将父检查和短启动放入同一个父库写事务，准备意图及进程回执仍由原 run 路径管理。 [Python 父库](../../../ato/workflows/store.py#L88) [Python Popen](../../../ato/workflows/backend.py#L111) [Python 单次启动](../../../ato/workflows/runner.py#L15) [SQLite 围栏](../../../internal/storage/sqlite/parent_launch.go) [本地调用与 STOP](../../../internal/parent/local.go) |

## 静态接线

- `postgres.Store` 实现 `cluster.ParentIndex` 和包含 `cluster.NodeInputAuthority` 的 `cluster.NodeAuthority`。`NewController` 要求可用的历史索引，组装时把同一已初始化 PG store 作为查询权威、父调度权威和索引传入。`BindNode` 要求含两个输入围栏方法的权威。只有取得围栏的 callback 能复制启动前缀和发布本机派发。节点直接收到缺失权威的 apply/reconcile 会明确失败。 [构造器](../../../internal/cluster/wiring.go) [节点能力与派发](../../../internal/cluster/node_task.go)
- `sqlite.Parents` 实现 `parent.LocalAuthority`。`NewLocalEngine` 把同一父库的 lease、状态和 `LocalLaunchAuthority` 契约注入 `LocalBackend`。`WithLocalLaunchFence(ctx, fence, memberID, start)` 增加明确的 `memberID` 参数，用于将本次准备的 task ID 与父成员及 `workflow_tasks` 索引对照。`fence.RunID` 绑定父检查点中的 run，初次启动可为空，恢复时指向原 run。本机新 run 先经 `PrepareRun` 持久化，宿主 launcher 按该 run 的 durable intent 与进程身份放行。集群节点只用 `LocalBackend.PrepareRun` 与 launcher，由 `Node.launchChild` 走 `WithParentFence`，本地围栏拒绝租约、非本地父和镜像。 [本地构造器](../../../internal/parent/local_driver.go) [集群父派发](../../../internal/cluster/node_parent.go)
- `Service.List` 用现有 `Grants` 处理 actor、scope、父 owner/human 和全部冻结 repo/node grant。游标按子 task ID 等公共 ID 比较，在排序和裁剪之后返回最后一个结果的 ID。无授权的索引项不计入 `HasMore`。固定数据和授权下跨页严格前进。每次 list 独立读取，调用之间新增且排在游标之前的记录需从头读。当前聚合每次扫描父索引，因为父 ID 不能确定成员 ID 的下界。 [授权实现](../../../internal/cluster/grants.go) [分页实现](../../../internal/cluster/queries.go)

## 并发顺序与崩溃窗口

| 路径 | 锁序和结算 |
| --- | --- |
| Standalone PG 启动与同步 | 节点 task flock → PG policy 共享锁 → 节点行 `FOR SHARE` → 任务行 `FOR UPDATE` → 启动时命令行 `FOR UPDATE`。与 submit/resume 的节点先于任务一致。任务行持有期间核 owner、epoch、数据库时钟 lease、实例、冻结 repo/local ID、desired 和 reservation。launch 还核当前命令的种类、状态、版本和节点保存的命令摘要。输入扫描核 SQL revision、记录 revision、task ID、payload digest 与字节数。同一事务读取已提交的 append。append 与 STOP 取得同一任务行锁。STOP 先提交时 launch callback 无法进入，reconcile 只同步记录并撤销本机 grant。launch 先进入时，append/STOP 等到短回调退出。lease 接管也经过任务行锁。 |
| 本地父启动 | 父 driver flock 下先保存 `launching`/`resuming` 检查点并准备本机 run，再通过父库 `BEGIN IMMEDIATE` 核 STOP/control epoch、成员 ID、旧 run、generation、manifest 和许可状态。`RequestParentStop`、`SaveTransition` 同用该写边界。调用取消时用独立的事务上下文持锁至 spawn 回调返回，进入回调前仍检查调用取消。callback 只做本机短启动和独立 task 库上的 run 登记，不递归父库调用，也不等需要父库写锁的子进程 ACK。若 STOP 在 spawn 后、父状态落盘前提交，下一 tick 通过原代次的 `QueryChild` 解析新 run 并对该 run 做 STOP 比较更新。 |
| 跨库与回执丢失 | PG 命令先记为 `dispatch_unknown`，节点 journal 保存 intent 并在 spawn 前记录 run。SQLite 本地路径用已持久化父启动阶段及 task/run 决定下一步。回调失败、PG commit 或 RPC 回执丢失、父检查点更新失败都可能发生在 spawn 之后。DB rollback 不撤销进程，也不会回滚另一个库已提交的 intent。对账回到原 task/run/节点，未知效果保持容量。只有现有的正向无派发证据能使 DAG 重试，或由原 run 结算后显式续跑。PG STOP 对已成立 grant 的撤销通过节点本机事务收敛。已经发出的 native offer/ACK 仍按原 run/owner/thread/turn 对账。 |

## 未运行用例

- PG 用例覆盖空索引、终态、旧 `workflow-` 行、边界和多页。围栏用例覆盖 append 先到、启动先取任务锁后追加与 STOP、STOP 先于重放、epoch 及 command version 错配、错误实例、SQL revision 缺口、记录 digest 篡改、回调失败和未知容量保留。 [索引用例](../../../internal/storage/postgres/parent_index_test.go) [围栏用例](../../../internal/storage/postgres/distributed_fences_test.go)
- 集群合成替身覆盖跨索引隐藏页、排序更早的子 ID、不同 actor/repo/node 范围、父内分页、缺失权威及丢失回执后只对账原 run。 [聚合用例](../../../internal/cluster/list_history_test.go) [派发用例](../../../internal/cluster/node_input_test.go)
- 独立 SQLite writer 的用例覆盖错误成员、epoch、代次、run、manifest、PG lease 和镜像，及回调错误、取消期间 STOP 排序与 STOP 后重放。端到端矩阵包含恢复启动后旧父 run 的 STOP 对账及 Node v1/v2 角色隔离，后续只用临时 `ATO_HOME`、`CODEX_HOME`、合成进程与独立数据库。 [SQLite 用例](../../../internal/storage/sqlite/parent_launch_test.go) [兼容矩阵](../../../testdata/compat/cluster/distributed-cases.json)

## 恢复原 lane 的固定产物与装配

| 位置 | 主控导入与后续装配 |
| --- | --- |
| 原 distributed lane | 先确认原逻辑任务装配基线包含 `31a42cfba8d4cca50b72b5f419d1d735346ded61` 的 `internal/cluster/`、`internal/parent/`、`testdata/compat/cluster/`、`docs/go/reports/distributed.md` 及其 R1 祖先。再导入本次宿主固定的 R3 差异，包括上述目录和报告、`internal/storage/postgres/{parent_index,distributed_fences}{,_test}.go`、`internal/storage/sqlite/parent_launch{,_test}.go` 及本报告。主控按恢复后的新条件继续原逻辑任务。 |
| R2 固定输入 | 已知只读 WIP `e91979959df9731af03fa39d54eacc4d7cdefe21` 提供 `internal/{application,runtime}/`、`testdata/compat/runtime/`、`docs/go/reports/runtime.md`。`b335a068974088e319f1e6f1e3499b3b80de5a60` 提供 `internal/{provider,verification}/`、`testdata/compat/provider/`、`docs/go/reports/providers.md`。装配采用主控固定的 R2 最终产物，其中包括这些目录的修订和其 `internal/ports/`、`internal/storage/sqlite/` 的共享控制事务。两个 WIP 自身仍有已记录缺口。R3 源码依赖祖先中的 PG/SQLite 方法，本轮完成无需读取 R2 运行中的工作树。 |
| 宿主 runtime | 把修复后的本机 runtime/application 适配为 `cluster.ExecutionHost`、`ports.RunLauncher` 和 `parent.ChildRuntime`。`SyncLive` 依据绑定的物理 task 与当前 run 只写本机 grant，`SyncMemberLive` 按父成员围栏写 grant。节点 STOP 对账用当前本机 run 和 SQLite 已有的 `RevokeLiveInput`，因此 `BindNode` 的 `Tasks` 同时提供该事务。`RunLauncher.Launch` 只跨短进程放行边界，写入 PID/birth 和原 run 意图，退出/孤儿/STOP 由 runtime 对账。网络 provider 事件和 ACK 在围栏外处理。注入真实独立 checks、只读审阅、Git 发布权威和 final verification-only。 |
| Surface / integration | `cmd/ato` 装配 `NewLocalEngine`、`NewController`、`BindNode`、本机 executor 入口和独立驱动命令。分别向 CLI、REST、MCP 注入本地与集群 task 服务，保持共享操作、报错和 principal/repo 规则。由有对应角色的配置初始化或显式迁移父库、任务库、节点 journal、PG，以及 repo、bundle 和 Git 依赖。 |
| Node wire | `cluster.RPCClient` 和 `RPCHandler` 成对使用 `POST /node/v2/rpc`，携带 node instance 和类型化 fence。Python v2.4.0 `ato/cluster/transport.py` 使用 `/node/v1/rpc`，目前 Go v1 handler 仅接 health/validate。若同一发行版承担 Python v1 客户端/节点兼容，surface/integration 需保留经鉴权的 v1 路由或现有 Python v1 部署，并对独立任务和父任务操作实现具备 PG/本机绑定核对的协议适配。路由选择须来自明确配置或协商，过期 owner、未知派发、权限拒绝和 RPC 超时不得触发降级重发。v2 同端验证无法证明 v1 跨实现互通。 [Go v2](../../../internal/cluster/rpc.go) [Go v1](../../../internal/transport/node/node.go) [Python v1](../../../ato/cluster/transport.py) |
| Presentation / 验收 | 补齐 CLI/REST/MCP 委托到父、子、final 及 standalone 的 DTO 投影，核对 unavailable inbox、历史审阅、配置/沙箱见证和迟到结果。按既有 C14–C16、A16、A18、UP-08A 及 R3 负控做新验收。 |

未运行测试、编译、构建、vet、go run、行为脚本、真实 PG/SQLite 或 provider 验证。Git 产物固定、R2/R3 集成和原 lane 恢复由 ATO 宿主处理。
