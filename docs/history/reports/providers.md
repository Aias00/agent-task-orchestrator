# Provider 与独立验收源码交付

## 当前交付（R2/R3）

本报告对应 `task-221824a513b556c898b28d677987d0d1`。从主控固定提交 `fb1de624152626d00358263c1da091bf1ab6bc94` 导入 Provider、独立验收与合成用例，按当前 worktree 的共享端口核对。兼容依据为 Python v2.4.0。行为验收状态为 `not_run`。

R1 检查漂移无法持久结算的根因是 dispatch 初始产品与单条回执适用产品共用一个判断，且批次只依据命令结果判定。R2 保留初始产品作为 dispatch 锚点，允许漂移回执的产品为空，同时保留实际退出码和原回执摘要。批次失败原因与回执适用性在同一事务核验，成功写入后结算 dispatch。宿主已有 dispatch 时由调用者统一结算，适配器自产 dispatch 时调用 `SaveChecks`。见 [R2 修复报告](interface-r2.md)。

## 源码与基线依据

| 文件 | 实现与基线 |
| --- | --- |
| `internal/provider/provider.go`、`batch.go`、`usage.go` | 接入 Codex exec、Claude stream-json、Cursor headless、Pi print stream。复用 `contract` 的原结构化结果 schema，保留 Codex 工作区权限默认行为、限定控制端模型参数继承、已有 MCP 服务的定向禁用、macOS socket opt-in、外层沙箱、审计日志脱敏及 usage。批处理完成依据来自对应协议的结构化终态和宿主退出证据。 |
| `internal/provider/appserver.go`、`stdio.go`、`live_input.go`、`ownership.go` | 复现 Codex 的 initialize、临时 thread、sandbox/approval 回显核对、同 thread/turn 的通知、取消和 steer。由本地事务对实际输入版本、grant、owner 和 STOP 写入派发意图。只记录关联成功响应的 ACK。超时、EOF 和不匹配响应保留未知，禁止重发。进程启动以宿主标识落盘后放行，后续调用在证明前一进程组退出后接续。 |
| `internal/provider/dsh.go` | 冻结 DSH CLI、base/headless 及 Node 的本地预检，检查配置指定的模型、凭据引用、HTTPS、沙箱模式和宿主接受指纹。每次执行使用隔离 HOME、只读私有 overlay、禁用 shell/子 agent 等工具及 headless 终态校验。保留默认诊断与显式 opt-in provider probe。探测结果不会替代宿主接受记录。 |
| `internal/provider/reviewer.go`、`acpx.go`、`assets/`、`doctor.go` | Codex/Claude/AGY 保留只读、session 策略和 phase schema。ACP 通过 fork 的原生 launchId 与独立采集的 PID、birth、PGID、父进程关联，在 `RecordACPLaunch`、`AuthorizeACPDispatch` 持久化后用 `WithACPAck` 写入短 ACK。receipt 与 cleanup 回查同一启动。ACP 缺终态或清理证据时阻止通过。Go 内嵌已有 Node bridge 与 Pi guard，ACP bridge 增加同启动 receipt 字段。Node、acpx fork、配置的只读 launcher、Provider CLI 与宿主沙箱为显式依赖。 |
| `internal/verification/checks.go` | 从持久任务读取完整的冻结 criteria，先记录独立 dispatch，再在宿主 worktree 按原序执行 argv，无 shell 重新解释和默认检查总时限。保留首个失败诊断、实际退出码、按原算法散列的 receipt ID、执行前后产物身份及证据来源。人工条件保留给人工验收端口。 |
| `internal/verification/package.go`、`reviews.go` | 制备冻结合同、输入、设计文档和累计差异，使用现有 Git mutation tripwire。单 reviewer 和 all-panel 采用同一只读 turn，交叉审阅从已持久化的两份初始回执构建响应上下文并核对一一对应的 finding ID。宿主重新读取任务 revision 和产物后随 `GroupFinish.Witness` 结算，存储交易负责已有聚合规则。无配置时不启动审阅。 |
| `internal/provider/*_test.go`、`internal/verification/*_test.go`、`testdata/compat/provider/` | 使用合成协议流、进程及事务替身覆盖下列分支。 |

## 接线与阻塞

- 后续 runtime/surface 应从宿主配置构造 `provider.Adapter`，注入 `platform.Executor`、`platform.Sandboxes`、`platform.Inspector`、已解析的 Provider 配置和 transport 凭据名称及同值副本。将 Codex 配置中实际存在的 MCP 服务名称传给 `CodexConfiguredMCP`。正常外层执行复用平台的 `Sandboxes.Run` 来配对 `Prepare` 与清理。
- 每个 executor 保持一个 `ChildOwnership`，用 `JournalHooks` 提供持久子进程、生命周期和 usage 接线。完成最后一次执行后调用 `ChildOwnership.Clear`，独立检查也共享同一 hooks。只有 Codex app-server 能注入 `NativeDelivery`。注入该 stage 的确切 `RunBinding` 和选定输入，grant 仍归当前本机/节点执行授权端口，ACK 不推进 consumed/covered。可从持久事件和绑定构建 UP-08A 见证。Doctor 返回有时间来源的宿主诊断，不合成运行见证。
- `verification.Checks` 依赖 `VerificationTx`、`TaskRows`、`Products` 和宿主 `Exec`。独立检查或 verification-only final 以绑定的初始产物、冻结 argv、输入快照及同一个执行 owner 调用。审阅由 `verification.Reviews` 调用 `Packages` 和 `ReviewAdapter`，继续使用 `VerificationTx`、`ProofReader`、`TaskMaterialTx` 与 `ACPJournal`。现有 `task.CriterionEvidence` 提供 UP-07A 适用性解释。保留既有人工决定及 Git CAS。
- DSH 的 Go 指纹绑定当前宿主实现和外层沙箱，旧 Python 指纹不能为 Go 运行提供证明。迁入后需根据用户授权重新核验对应模式并由宿主接受。ACP 启动后的 respawn/ACK 重试无安全依据。旧或不完整的持久 ACP 记录在没有独立清理证据时继续阻断，不进到新审阅。

## 已交付且未运行的用例

- 冻结 Codex 参数、MCP 排除、transport 凭据同值副本和编码形式、供应商协议结果与非结果区分、Pi/Claude usage、DSH session 错配与重复 final。
- Codex app-server 在 turn/start 回复前收到相关终态、丢弃外 thread 事件、错 turn 的 steer 返回保持未知。前一子进程 PID 已复用时保留 owner 证据，直到独立证明组退出。ACP 使用持久化 ACK 围栏，拒绝外 launch 的 receipt。
- 宿主保持完整 argv 原序，命令失败不跳过后续 criterion，人工 criterion 不产生通过回执，保留 attempt 及原摘要。产物漂移后恢复为同 ID 时同样不得生成成功回执。
- 单审阅在有效 verdict 下仍拒绝 worktree mutation，跨审阅只使用已保存的初始证据，并在最终事务提交新鲜产物与 revision。
- 后续隔离验收须覆盖 C05/C12 的进程退出与 crash / ACK 丢失、STOP、检查漂移批次事务、ACP 和交叉审阅事务、Linux/macOS 沙箱及真实已配置 Provider。之后才能执行更高阶段验证和等价性确认。

本轮使用源文件阅读、gofmt 格式核对和静态文件差异检查。未运行测试、构建、编译、vet、Go 执行、行为脚本或任何 Provider 子请求，未提交、合并或修改宿主状态。
