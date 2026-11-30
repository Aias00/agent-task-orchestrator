# Go 集成风险

| 风险 | 源码状态 | 剩余处置 |
| --- | --- | --- |
| v1/v2 混合部署 | Go v2 按节点实例及显式 v2 广播调度。可选 v1 standalone handler 有五个 operation 分支；v1 workflow 缺失。 | 完成 Python workflow payload 与 PG 节点 authority 的原语义映射，并分别验证旧控制器和旧节点组合。未知协议不得派发。 |
| 父任务与公开 Evidence | 本机父成员选择器和多种证据读取已接线。父级 runtime 已连接聚合。集群父 inbox 已投影不可用节点；历史公开状态形状仍有差距。 | 继续对照原状态字段并验证 usage 聚合，保持执行证据为只读。 |
| Observer 状态与通知 | 进程发现、投递意图和当前告警 gate 已接线。公开 metrics 和历史字段仍需逐字段对照。 | 验证历史 sent/unknown 与跨进程启动/停止、丢 ACK、迟到 writer、告警换代。 |
| SQLite、PG 与发布 | 本机显式迁移和回滚，PG 有显式升级。多个库各自事务；PG 原地降级没有 Go 入口。 | 针对现场版本逐库核对，补齐获支持的回滚路径及历史 schema 快照。 |
| 发行与进程身份 | 版本和 AppArmor 资源路径已静态复核；Darwin 依赖本机 cgo，Linux 使用宿主工具。 | 授权后在隔离平台验证 staging、依赖通知、实际 owner 版本与二进制替换。 |
| 完整 C01–C18 | 已登记对应的可执行测试源码，完整差分、故障和平台矩阵仍有用例缺口，所有执行状态为 `not_run`。 | 先补齐 [场景索引](../../testdata/compat/integration/scenarios.json) 的端到端覆盖，再按授权执行。 |
