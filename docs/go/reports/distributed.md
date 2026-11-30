# 父子任务与分布式调度交付

依据 `docs/go-unified-implementation-plan.md` 的 distributed 归属，参考 `docs/go-rearchitecture-plan.md` 的执行和迁移不变量。工作树基线是 ATO 集成的 `85a480a`，其中已有 contract、storage、platform 和 transport。行为对照使用本仓库的 v2.4.0 Python 源码。

## 当前结论

R3 已在保全基线 `31a42cfba8d4cca50b72b5f419d1d735346ded61` 上交付三处存储缺口及实际调用修复。PG 历史父索引包含终态，集群列表按公共任务 ID 汇总分页。节点在同一 PG 事务核对命令、lease、实例和输入前缀。本地父在 SQLite 写事务保持 STOP 与短启动互斥，集群镜像继续使用 PG 租约。宿主需固定并导入本次源码，与 R2 最终产物一起完成后续装配。新旧节点协议的兼容接线、未运行用例和导入路径见 R3 报告。 [R3 报告](interface-r3.md)

## 根因与实现

- 基线已有父任务 SQLite/PG 行、协作 outbox、父子容量槽、节点 journal、Git 工作树与产品操作。缺少调用这些权威接口的 DAG 驱动、节点和控制器。入口 `cmd/ato/main.go` 创建空 gateway，旧节点 HTTP v1 handler 只接 health 和 validate。
- `internal/parent/{state,engine,control}.go` 按冻结拓扑和当前依赖产品推进。父、子、final 都保留 task 标识。先落容量与派发状态，再调用执行端。未知执行占用容量，只有原绑定的结算或持久未派发证据才改变占用。重建归档旧 run、产物、manifest 与人工接受，先撤销受影响子树的当前授权，再清理旧代次。final 和本地 recheck 使用同一 final task，验证从原始 base 到集成树的变化，final launch 标记只运行验收链。
- `internal/parent/{local,git,local_driver,service}.go` 连接 SQLite、Git、宿主执行、回执和 ACK。依赖产物要求原 run 结算、当前产品、独立检查收据及适用审阅。受保护路径用完整 diff 核对。人工接受绑定产品、run、generation、manifest 和证据摘要。Integration 使用代次隔离的 Git 工作树和现有祖先合并，冲突记录原 HEAD、来源提交和路径。通知通过现有本机 outbox 去重。跨节点父任务维持 pull 回执。
- `internal/cluster/{scheduler,parent_scheduler,node_task,node_parent,local_runtime,wiring}.go` 使用 PG 任务级 lease 和 epoch，节点使用宿主任务锁和 SQLite journal。RPC 派发意图先持久化，失联读取原节点。核对 control epoch、代次、run、manifest、节点实例和冻结 repo 后才承认回执。节点的运行准备与进程启动之间重新检查围栏。节点调用现有宿主 STOP、输入同步、审阅、运行恢复和 Git 发布链。两个数据库各自提交，经原意图、回执和镜像对账。
- `internal/cluster/{remote,bundle,bundle_git,node_bundle}.go` 仅传输 DAG 授权的依赖产品或 final 集成树，支持受界分块和续传。接收先核对偏移与摘要，隔离库再验证 prerequisite、Git 对象大小、commit/tree 和闭包。目标 ref 用 CAS 发布。新导出保留 Python bundle manifest 的绑定字段，仍通过完整字节验证读取历史 cache。
- `internal/cluster/{service,queries,grants,capability,rpc}.go` 交付共享 task 服务接口、角色和 repo/node grants、只读能力见证投影以及成对的 HTTP 收发端。新节点协议显式使用 `/node/v2/rpc`，因为类型化请求包含实例和完整围栏，与 Python v1 语义不同。传输使用配置的普通 HTTP(S) 端点。能力声明、静态诊断、带原 run/event 的见证分别由已有 DTO 表达。常规读取使用已记录数据。

## 接口需求与剩余项

| 隔离范围外的位置 | 接线需求及当前影响 |
| --- | --- |
| `runtime/application` 与入口装配 | 将 R2 的最终固定运行时接入 `cluster.ExecutionHost`、`ports.RunLauncher` 和 `parent.ChildRuntime`。需要保持 PID/birth、审阅 tripwire、独立 checks、observer_only、原恢复收据及 final 只验证的语义。输入同步及撤销在围栏内只写本机 grant，实际原生调用由宿主运行时处理。 |
| `surface/integration` | 用 `BindNode`、`NewController` 和 `NewLocalEngine` 连接已初始化存储，启动各自驱动，在角色隔离的路由挂载 `RPCHandler`。将 cluster 服务挂载到 CLI、REST、MCP 的 task 入口。当前 `cmd/ato/main.go` 仍为空 gateway。旧 `/node/v1/rpc` 的 Python 兼容路径与 Go `/node/v2/rpc` 分别装配，互通要求见 R3 报告。 |
| `runtime/presentation` | 补齐公开 DTO 的兼容投影和合成对账验证，尤其包括父级 inbox 的节点不可用指示、历史单审阅与 panel gate、节点 witness 的配置/沙箱见证，以及失联后原生恢复与迟到结果。 |

UP-07A 的预览不得替代宿主 checks，UP-08A 见证不得授权在未绑定节点重新启动。条件增强按总方案保留在后续清单。

## 历史阻塞

原 `task-8e7190232c865ad8b3bcd737bab4760a` 在 WIP 保全时有以下存储缺口。R3 补齐源码与接线，原任务仍需主控基于新产物恢复并重新验收。

| 位置 | WIP 时的阻塞 |
| --- | --- |
| `storage/postgres` | 提供 `cluster.ParentIndex.ParentIDs` 的历史 keyset 读取，涵盖终态并允许按子 task ID 聚合分页。现有 `ActiveParents` 仅为驱动索引，当前全局集群 list 缺少完整父子历史流。 |
| `storage/postgres` | 实现 `cluster.NodeInputAuthority.WithTaskCommandInputs` 和 `WithStandaloneInputs`，在原 PG 任务围栏内取得同事务输入前缀。当前可复制已读前缀并凭结算检查拦住未覆盖的新材料。原生 live grant 只在有同事务围栏时调用。 |
| `storage/sqlite` | 实现 `parent.LocalLaunchAuthority.WithLocalLaunchFence`，把父 STOP/epoch 和成员绑定与短进程启动放在同一个序列化边界。当前本地路径在启动前重新读父 STOP 和原绑定，仍有重读至启动之间的竞态。 |

## 未运行用例

- [父任务 Go 用例](../../../internal/parent/state_test.go) 覆盖重建时原运行绑定及容量、final 原始验证 base、输入 revision/digest 负控。
- [集群 Go 用例](../../../internal/cluster/distributed_test.go) 覆盖失联 unknown 只对账、角色/版本/实例错误拒绝、解包前拒绝超限 delta。
- [R3 用例清单](interface-r3.md#未运行用例) 覆盖历史分页授权、同事务输入与 STOP 竞争、本地父启动顺序以及未知派发对账。
- [端到端用例矩阵](../../../testdata/compat/cluster/distributed-cases.json) 包含 C14、C15、C16、A16、A18、bundle 传输和 UP-08A。夹具要求临时 ATO/Codex 状态、隔离 PG/SQLite、临时 Git 仓库和合成执行端。

按本次授权只做源码、格式和范围核对。测试、编译、构建、vet、冒烟、真实 provider 验证与部署均未运行。Git 提交及产品集成由 ATO 宿主处理。
