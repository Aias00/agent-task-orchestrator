# Go 运行可靠性与合同交接

在 ATO 固定基线 `b3617322221cdbd122179e5f055842698002c9e7` 上整合上一轮 Go runtime、provider、存储与父子任务接口。对照统一方案的 UP-03 和 Python v2.4.0 的 `ato/runtime_handoff.py`。以下为源码核对及未运行用例。

| 能力与根因 | 代码证据 |
| --- | --- |
| 完整冻结合同与宿主检查权。摘要或重排 argv 会改变独立验收 | `internal/runtime/material.go` 使用 `contract.WorkerContractView` 带入完整有序 criteria 和 argv。criteria、合同投影、prompt 各自摘要。 `worker.go` 在适配器运行前打开已持久化的派发。 `checks.go` 和 `verification.go` 保留宿主 worktree、逐项回执及产品核对。 |
| 初始、恢复、返工。仅查最新 200 条活动可能丢掉当前交接引用 | `material.go` 以 `worker_handoff` 的 producer、subtype、run、facts digest 与写入前游标定位实际事件。初始首轮标记不适用并保留 revision 0 快照。显式恢复重新冻结。同 run 返工复用快照并指向前一次 attempt。 `evidence.go` 核对交接的事件、attempt 和输入身份后才附上派发引用。 |
| DAG 依赖证据。最新事件可能属于旧代次，SQLite 任务行也不提供完整 DAG 启动身份 | `launch.go` 在原私有管道保留已授权的 DAG 绑定与 checkout ID，重读本地 task/run 并比对 checkout 路径与 ref。`executor.go` 按冻结 worktree、输入快照和当前 DAG 绑定加载证据，再进入 worker 或 verification-only 路径。`dependency.go` 只选择当前 generation 的任务级 `parent_admission` 版本 1 事件，核对 task、parent、child、spec、base、repo 和 worktree，重算规范化嵌套 manifest 的 SHA-256，并核对其中的 integrated base 和 input tree。缺失、旧格式、冲突或损坏保留 `dependency_manifest_unverified`，状态为 unknown，拒绝派发。final 保留冻结 base 和集成 base 的区别。 |
| 首轮派发与恢复使用同一依赖材料。首轮无需构造 handoff，仍须保留证据 | `material.go` 将规范化 manifest 作为冻结引用材料传入 prompt，派发 assembly 带任务级事件引用和摘要。后续 handoff 也引用该事件。旧 `task_generation` 摘要及旧代事件保持历史记录。 |
| 材料与来源。拆开 path/commit 会丢失组合语义，早返回会丢失超限诊断 | `material.go` 保留组合引用及输入来源，摘要绑定问答及交接。必选材料超限留下诊断并拒绝派发。可选反馈超限可省略，装配记录保留原因及摘要。 `worker.go` 把非零输入的 prepared offer 引用附在派发装配中。 |
| 原生输入。原 runtime 把记录摘要交给要求 wire prompt 摘要的适配器，也返回了不符的 begin 状态 | `native.go` 和 `worker.go` 在生产 worker 请求上复用 `provider.NativeDelivery`。本地独立任务追加 grant，节点继续使用外部 authority 的 grant。实际 steer 文本的摘要和 prepared 回执遵循 adapter 协议。持久 offer 先于 wire 写入。缺 ACK 时保留原 offer，安全重试分类不能盖过该未决效果。 `executor.go` 保存 owner 绑定的原生 turn 生命周期摘要。 |
| owner、STOP 与未知窗口。将失去 owner 当成 STOP 会把两种处置混在一起 | `executor.go` 在当前 run 检查和错误收尾区分 owner 丢失与持久 STOP，子进程清理仍使用身份见证。 `worker.go` 在确认未调用适配器的路径尝试 fenced not-issued settlement，保留落盘失败。 `stop.go` 根据实际 transport 使用原生清理宽限和 grant 撤销。 `application/control.go` 的原恢复入口仍按原 run 和 token 对账，下一次执行使用显式 resume。 |
| 独立 ACK、覆盖与发布。已收 ACK 的晚到输入可以超出产品所用前缀 | `evidence.go` 独立投影 prepared、native ACK 和由产品记录给出的覆盖。 `verification.go` 的复验沿用同产品的原覆盖；`executor.go` 复用共享完成结算；`publication.go` 保留输入、STOP、owner 和 Git CAS 围栏。冻结角色、provider 选择、历史时限的 observer_only 语义及只读审阅沿用原入口。 |

## 接口与剩余项

- 沿用 `TaskRows`、`TaskMaterialTx`、`LocalRunTx`、`LiveInputTx`、`VerificationTx` 和原发布事务。依赖供给需要 runtime 和 provider 使用同一任务权威与存储实例。
- 生产者由主控固定提交 `92e51579506fae1b7d85f17ffab0e1cd07a89ef2` 提供，见 `docs/go/reports/manifest-admission.md`。集成须实际导入 `parent.ChildStore.CreateChildTask/VerifyChildManifest`、SQLite 事务内事件写入及 generation 替换写入，并核对节点复用的本地后端装配。本 lane 只交付消费端，外部补丁尚未导入当前产物，也未完成集成验收。缺准入见证的旧任务不自动补造。
- surface / integration 需在已授权的 status/event 路径调用 `runtime.ReadExecutionEvidence`，再由 presentation 按 scope 投影。私有管道传递已准备的节点身份。节点 App Server 的 grant 仍由集成层接线，当前基线的节点路径没有 `LiveInputTx.GrantLiveInput` 调用。该调用须提供原节点 grant 的 run、owner epoch、版本与输入前缀，供 `provider.NativeDelivery.grant` 核对；运行时只给本机 standalone 自动授予本地 grant。旧事件保持原编码。前向新增字段写在现有事件详情中。
- 延后的上下文压缩、知识引擎和新外部操作保留给统一方案后续工作。APP/native 操作不改变已选模型、transport 或权限。

## 未运行用例

- [兼容用例](../../../testdata/compat/runtime/cases.json) 补齐跨页 handoff、错误绑定、必选和可选上下文预算、owner 丢失与 STOP 的区分、原生 wire 合同和崩溃恢复。既有场景覆盖启动门、PID 复用、复验、审阅与人工决定、输入发布竞态和 Git CAS。
- [Go 回归用例](../../../internal/runtime/material_test.go) 使用内存 ledger 固定 handoff 引用，验证跨页查找、错误 attempt 拒绝，以及 ACK 与产品覆盖独立。
- [依赖证据用例](../../../internal/runtime/dependency_test.go) 固定事件格式和当前代次选择，覆盖旧格式、重复、外层绑定错误、嵌套变更和 final 的双 base。兼容场景另包含首轮 assembly、恢复和返工、私有管道身份传递、替换 checkout，以及缺证据时无派发。
- 本轮完成 gofmt 与静态文件、差异核对。测试、编译、构建、真实 provider 调用和行为验收留待用户授权。
