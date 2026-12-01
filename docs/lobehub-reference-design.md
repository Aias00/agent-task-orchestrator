# 参考 LobeHub 源码完善 ATO 的设计

**结论。** 优先让 ATO 能解释「某个验收项为什么仍有效」和「当前看到了什么执行证据」。P0 先交付逐项证据与只读判定、统一运行事件、可信能力查询和父子阻塞解释。P1 再启用严格受限的自动检查证据复用、材料装配、只读运行预览和经验提案。设备反向连接后置，须有入站不可用且直连无法解决的现场需求。

**范围。** ATO 继续负责冻结任务与权限、调度与隔离、独立检查、人工决策和产物发布。设计仅吸收 LobeHub 已可追踪的机制。以现有任务接口、运行记录、回执和 DAG 为落点。聊天群组 supervisor、LLM 执行循环、知识库和设备通用工具转发均无引入需求。

**已核对与未验证。** ATO worktree 与本地 `main` 均在 `d5f8b8f21072a46405f7778ddc0be8b6d7431cb7`，含 `b63f888` 和 `141d52d`。独立 `9ffb100` 不在该基线的祖先内。LobeHub 只读克隆 HEAD 为 canary `1a918627564baeb4a349228acc877e36059fbc4d`，工作区无变更。基线章节的事实来自固定源码与文档，所述调用链为静态追踪。真实服务、执行节点及 provider 的安装版本、原生协议行为、改造后性能和跨设备可用性均待独立验证。 [ATO 基线](https://github.com/Aias00/agent-task-orchestrator/commit/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7) · [LobeHub 基线](https://github.com/lobehub/lobehub/commit/1a918627564baeb4a349228acc877e36059fbc4d)

## 阅读导航

| 文档 | 审阅问题 |
| --- | --- |
| [固定源码与能力对照](lobehub-reference/baseline.md) | 两边目前做了什么，哪些证据只支持静态结论？ |
| [验收证据与返工](lobehub-reference/evidence.md) | 哪些自动检查可以跳过，谁可作出最终决策？ |
| [执行事件、能力与材料](lobehub-reference/runtime.md) | 哪些事件可以改变状态，材料何时算覆盖？ |
| [父子编排、设备连接与经验提案](lobehub-reference/control.md) | 依赖如何解释，失联如何恢复，提案如何授权？ |
| [实施包、兼容、验收与自审](lobehub-reference/delivery.md) | 如何派发、验收、上线及回滚？ |

## 贯穿各包的约束

- Task、Run、父子逻辑节点、产品、人工决定分别沿用现有身份。共享接口读同一权威投影。最近事件、提供商输出和本地镜像都只能提供绑定到其来源的证据。
- 冻结目标、授权、验收条件、既有 spec 与请求哈希可回读。执行权限、证据和人工决定分开核验。父节点通过依赖必须有当前代次的成功产物及匹配 manifest。最终检查与产品发布仍经现有宿主和 DAG 闸门。
- `observer_only` 与 `execution_deadline: null` 覆盖 worker、reviewer、宿主检查、最终验收。静默、心跳和连接超时只影响观测、连接或短控制操作，不能发出 STOP、释放未核实容量或重新派发。显式 STOP、旧版本已持有的时限、可信协议失败和已知安全重试各按原语义处理。 [Observer 执行策略](observer-execution-policy.md)
- 参考仓库根 LICENSE 为 LobeHub Community License，基于 Apache 2.0 并有商业派生开发分发附加条件。根 `package.json` 的 MIT 字段不足以作为移植依据。ATO 根据自己的接口与不变量独立设计。 [LobeHub 根 LICENSE](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/LICENSE#L1-L20) · [包元信息](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/package.json)
