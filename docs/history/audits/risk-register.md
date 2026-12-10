# Go 集成风险

| 风险 | 源码状态 | 剩余处置 |
| --- | --- | --- |
| Node v2 同批升级 | 标准入口只挂载 Node v2，派发要求显式 v2 心跳和固定实例。旧任务、journal 与产物继续接管。 | 待授权验证停接单、排空或对账、同批更新、逐节点心跳检查与恢复。混部、旧 RPC 和 v1/v2 差分已撤出。 |
| 父任务与公开 Evidence | 本机父成员选择器和多种证据读取已接线。父级 runtime 已连接聚合。集群父 inbox 已投影不可用节点；历史公开状态形状仍有差距。 | 继续对照原状态字段并验证 usage 聚合，保持执行证据为只读。 |
| Observer 状态与通知 | 进程发现、投递意图和当前告警 gate 已接线。已导入公开 metrics 与历史 DTO，unsupported 失败不再抑制备用路径。带本机 run 的成员异常使用父 origin，入队及发送前由 parent/child/run/revision 核验。无本机 run 的预启动异常由持有 owner 的父权威和 Observer 持久路由。 | 授权后验证历史 sent/unknown、跨进程启动/停止、丢 ACK、迟到 writer、告警换代和真实队列。 |
| SQLite、PG 与发布 | 本机显式迁移和回滚，PG 有显式升级。多个库各自事务；PG schema 5 有持久 drain 和未决状态预检，包含父任务历史时拒绝。PG 5 → 1–4 无降级契约。 | 在隔离快照验证 same-schema 二进制回退，分别核对节点日志、本机状态和旧 writer。 |
| 发行与进程身份 | 版本和 AppArmor 资源路径已静态复核；Darwin 依赖本机 cgo，Linux 使用宿主工具。 | 授权后在隔离平台验证 staging、依赖通知、实际 owner 版本与二进制替换。 |
| 完整 C01–C18 | 已登记对应的可执行测试源码，完整差分、故障和平台矩阵仍有用例缺口，所有执行状态为 `not_run`。 | 先补齐 [场景索引](../../../testdata/compat/integration/scenarios.json) 的端到端覆盖，再按授权执行。 |
