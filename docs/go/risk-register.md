# Go 集成风险

| 风险 | 源码状态 | 剩余处置 |
| --- | --- | --- |
| v1/v2 混合部署 | Go v2 按节点实例及显式 v2 广播调度。可选 v1 路由包含 standalone 和 workflow。workflow 旧 lease/epoch、slot、bundle、input 和人工命令接到 PG/Node 权威。Go controller 对 Python v1 节点拒绝派发。 | 授权后验证 Python → Go 和 Go → Go，核对历史 DB/journal、实际节点切换和丢响应。混合控制器并发和活跃 run 热切换留在支持边界外。 |
| 父任务与公开 Evidence | 本机父成员选择器和多种证据读取已接线。父级 runtime 已连接聚合。集群父 inbox 已投影不可用节点；历史公开状态形状仍有差距。 | 继续对照原状态字段并验证 usage 聚合，保持执行证据为只读。 |
| Observer 状态与通知 | 进程发现、投递意图和当前告警 gate 已接线。已导入公开 metrics 与历史 DTO，unsupported 失败不再抑制备用路径。带本机 run 的成员异常使用父 origin，入队及发送前由 parent/child/run/revision 核验。父级预启动异常缺子运行记录。 | 授权后验证历史 sent/unknown、跨进程启动/停止、丢 ACK、迟到 writer、告警换代和真实队列。 |
| SQLite、PG 与发布 | 本机显式迁移和回滚，PG 有显式升级。多个库各自事务；PG schema 5 有持久 drain 和未决状态预检，包含父任务历史时拒绝。PG 5 → 1–4 无降级契约。 | 在隔离快照验证 same-schema 二进制回退，分别核对节点日志、本机状态和旧 writer。 |
| 发行与进程身份 | 版本和 AppArmor 资源路径已静态复核；Darwin 依赖本机 cgo，Linux 使用宿主工具。 | 授权后在隔离平台验证 staging、依赖通知、实际 owner 版本与二进制替换。 |
| 完整 C01–C18 | 已登记对应的可执行测试源码，完整差分、故障和平台矩阵仍有用例缺口，所有执行状态为 `not_run`。 | 先补齐 [场景索引](../../testdata/compat/integration/scenarios.json) 的端到端覆盖，再按授权执行。 |
