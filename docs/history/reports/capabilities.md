# 验收来源与节点能力见证

基于 ATO 固定集成提交 `887008225e471fbd9db6b2b9a122ff009e29dff8`。本报告按统一方案 UP-07A、UP-08A 的职责范围记录源码和未运行用例。

## 根因与接线

- 原检查行有业务收据摘要，重复 run 可能产生同一摘要。参考字段也未从检查行回连 dispatch。SQLite 在现有 open 事件写入版本化 `check_binding`，记录来源实例、冻结 spec 和 criterion 摘要、cwd 摘要、已提供的 HEAD、节点、代次、控制 epoch 及 reviewer 配置摘要。原事件继续携带 owner、attempt、product、base 和输入引用。结算事务把实际行 ID 写入 `checks_finished`，并记录 resolved。查询用任务、run、attempt、事件及实际行 ID 对账；不会把旧记录补成已证实。相同批次重放保留原记录。
- `sqlite.Local.VerificationSnapshot` 使用单个只读事务，向既有 `task.CriterionEvidence` 提供产品、run、attempt、输入和人工决定。集群状态通过原执行节点并核对权威 checkpoint 的 run，来源失联返回待定。已适用的命令通过仍标候选复用所需的闭合输入缺口。宿主原检查执行、每项失败短路、独立审阅及 tripwire、人工验收和发布 CAS 仍使用原写入路径。
- SQLite 在相关原生输入 ACK 和已关联的 ACP 成功回执持久化时保存版本化证据，引用原 task/run/attempt、执行档案摘要及节点 incarnation。SQLite 事件来源实例与节点 journal 实例各自保存。node health 与心跳可读取同一持久见证，跨节点报告移除路径及原生线程、turn 标识。能力见证只描述该收据对应的操作和执行绑定，准入仍走原宿主能力检查。常规读取走已记录诊断、SQLite 或 PG。
- PG 通过当前 node 行事务核对 incarnation、配置仓库及容量，使用 PG 时钟窗和递增观测时间拒绝乱序刷新。离线读保留诊断和占用，撤下有效见证。新调度检查已知不兼容的协议，未知执行继续用原绑定对账。父 checkpoint 的只读解释标识未观测和换绑依赖。已预留或正在准备的成员再次核对上游绑定和 manifest pin，发现换绑时走原依赖失效路径。人工决定仍要求精确的 product、run、generation 和 manifest。

## v2.4 兼容矩阵

| 组合或状态 | 读取 | 写入及拒绝策略 |
| --- | --- | --- |
| 旧 SQLite receipt/event | 继续读原 check 行及历史摘要，新增来源字段未知 | 新事件只加可选 JSON 字段，现有表、check receipt 摘要和原 gate 保留 |
| 新 SQLite receipts | 从实际行定位 dispatch、代次及输入；同摘要可对应多行 | 原检查与事件同事务结算，未决 dispatch 沿原恢复路径 |
| Python v2.4 / 节点协议 1 | 现有 runtime 与安装提示可见，provider 见证未知 | Go 类型化写命令拒绝已知协议 1。Go 不接管 Python wire，Python 原心跳可覆盖可选字段 |
| 早期 Go 协议 2，心跳无顶层标识 | 用原扩展和 runtime 读记录 | 依赖原 v2 RPC 握手与围栏 |
| 当前 Go 协议 2 | 同一观测中报告声明、诊断及精确回执 | 已授权操作仍由冻结 placement、租约、repo、代次和原 journal 决定 |
| 未识别协议、过期观测、未知容量 | 未识别扩展不提供见证；过期显示旧观测；容量缺失无法证明新槽可用 | 已知协议不兼容拒绝新派发；容量不足拒绝新预留；原 owner、槽位、历史和未决命令仍由权威状态结算 |

本阶段未修改 SQLite 或 PG DDL、schema version、迁移脚本或表结构。原 PG 协议 1 和 Go 协议 2 属于节点 wire 版本轴。混合版本的实际读写行为保留为待验用例，运行时切换沿既有排空与显式迁移约束。

## 接口需求与剩余项

- 入口集成阶段需用现有共享接口挂接 SQLite 的 `VerificationSnapshot` 和授权过的状态投影，使用带持久见证读取的 `cluster.BindNode`，并用 `Node.RecordHeartbeat` 或配置了 `Witnesses` 的 `NodeObserver` 接入现有节点循环。当前工作树的 `cmd/ato/main.go` 位于本子任务范围之外，仍待集成阶段装配。
- 当前 witness DTO 以类型化 run/event 引用定位档案。可执行文件安装指纹、工具链、OS、闭合环境、沙箱实测和旧回执缺失字段保持未知。既有发布收据继续负责候选对象、ref 发布和 ATO 结算来源，跨接口的统一展示由 integration 核对。独立 reviewer 投影继续由当前宿主读取接口提供。
- UP-07B 的闭合输入复用和 UP-08 的新远控及反向传输属于后续授权范围。

## 未运行用例

- [SQLite 行绑定和重放](../../../internal/storage/sqlite/check_sources_test.go)
- [PG 协议和容量矩阵](../../../internal/storage/postgres/capability_test.go)
- [验收与回执兼容夹具](../../../testdata/compat/storage/capability-cases.json)
- [混合版本、未知容量、父依赖及离线夹具](../../../testdata/compat/cluster/capability-cases.json)

已做源码格式化和静态差异核对。未运行测试、编译、构建、vet、冒烟或真实 provider 验证。Git 提交和产物集成由 ATO 宿主完成。
