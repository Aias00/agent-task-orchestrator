# Go 运行可靠性与合同交接

在 ATO 固定基线 `b3617322221cdbd122179e5f055842698002c9e7` 上整合上一轮 Go runtime、provider、存储与父子任务接口。对照统一方案的 UP-03 和 Python v2.4.0 的 `ato/runtime_handoff.py`。以下为源码核对及未运行用例。

| 能力与根因 | 代码证据 |
| --- | --- |
| 完整冻结合同与宿主检查权。摘要或重排 argv 会改变独立验收 | `internal/runtime/material.go` 使用 `contract.WorkerContractView` 带入完整有序 criteria 和 argv。criteria、合同投影、prompt 各自摘要。 `worker.go` 在适配器运行前打开已持久化的派发。 `checks.go` 和 `verification.go` 保留宿主 worktree、逐项回执及产品核对。 |
| 初始、恢复、返工。仅查最新 200 条活动可能丢掉当前交接引用 | `material.go` 以 `worker_handoff` 的 producer、subtype、run、facts digest 与写入前游标定位实际事件。初始首轮标记不适用并保留 revision 0 快照。显式恢复重新冻结。同 run 返工复用快照并指向前一次 attempt。 `evidence.go` 核对交接的事件、attempt 和输入身份后才附上派发引用。 |
| 材料与来源。拆开 path/commit 会丢失组合语义，早返回会丢失超限诊断 | `material.go` 保留组合引用及输入来源，摘要绑定问答及交接。必选材料超限留下诊断并拒绝派发。可选反馈超限可省略，装配记录保留原因及摘要。 `worker.go` 把非零输入的 prepared offer 引用附在派发装配中。 |
| 原生输入。原 runtime 把记录摘要交给要求 wire prompt 摘要的适配器，也返回了不符的 begin 状态 | `native.go` 和 `worker.go` 在生产 worker 请求上复用 `provider.NativeDelivery`。本地独立任务追加 grant，节点继续使用外部 authority 的 grant。实际 steer 文本的摘要和 prepared 回执遵循 adapter 协议。持久 offer 先于 wire 写入。缺 ACK 时保留原 offer，安全重试分类不能盖过该未决效果。 `executor.go` 保存 owner 绑定的原生 turn 生命周期摘要。 |
| owner、STOP 与未知窗口。将失去 owner 当成 STOP 会把两种处置混在一起 | `executor.go` 在当前 run 检查和错误收尾区分 owner 丢失与持久 STOP，子进程清理仍使用身份见证。 `worker.go` 在确认未调用适配器的路径尝试 fenced not-issued settlement，保留落盘失败。 `stop.go` 根据实际 transport 使用原生清理宽限和 grant 撤销。 `application/control.go` 的原恢复入口仍按原 run 和 token 对账，下一次执行使用显式 resume。 |
| 独立 ACK、覆盖与发布。已收 ACK 的晚到输入可以超出产品所用前缀 | `evidence.go` 独立投影 prepared、native ACK 和由产品记录给出的覆盖。 `verification.go` 的复验沿用同产品的原覆盖；`executor.go` 复用共享完成结算；`publication.go` 保留输入、STOP、owner 和 Git CAS 围栏。冻结角色、provider 选择、历史时限的 observer_only 语义及只读审阅沿用原入口。 |

## 接口与剩余项

- 沿用 `TaskRows`、`TaskMaterialTx`、`LocalRunTx`、`LiveInputTx`、`VerificationTx` 和原发布事务。依赖供给需要 runtime 和 provider 使用同一任务权威与存储实例。
- 本机首代 child 的完整依赖 manifest 仍由 DAG authority 持有。`parent.LocalBackend.prepare` 首次创建子任务时没有把 manifest 的证据引用写入 runtime 可读 ledger。当前 runtime 会引用存在的 `dependency_manifest` 或带 input digest 的 `task_generation`，并传递已核对的冻结基线。首代本机 child 仍缺可追溯到完整 authority manifest 的引用。集成需由 parent/storage 在已核对 generation、base 与 digest 的准入流程保存引用，并沿用现有 task event 结构。
- surface / integration 需在已授权的 status/event 路径调用 `runtime.ReadExecutionEvidence`，再由 presentation 按 scope 投影。节点宿主仍由集成层注入有效的 grant、run、generation 与 control epoch。旧事件保持原编码。前向新增字段写在现有事件详情中。
- 延后的上下文压缩、知识引擎和新外部操作保留给统一方案后续工作。APP/native 操作不改变已选模型、transport 或权限。

## 未运行用例

- [兼容用例](../../../testdata/compat/runtime/cases.json) 补齐跨页 handoff、错误绑定、必选和可选上下文预算、owner 丢失与 STOP 的区分、原生 wire 合同和崩溃恢复。既有场景覆盖启动门、PID 复用、复验、审阅与人工决定、输入发布竞态和 Git CAS。
- [Go 回归用例](../../../internal/runtime/material_test.go) 使用内存 ledger 固定 handoff 引用，验证跨页查找、错误 attempt 拒绝，以及 ACK 与产品覆盖独立。
- 本轮完成 gofmt 与静态文件、差异核对。测试、编译、构建、真实 provider 调用和行为验收留待用户授权。
