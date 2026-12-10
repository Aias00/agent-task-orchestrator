# Core 交付报告

任务 `task-ec8857c5413e58f3acbecf38e32cc1a3`。基线为 Python v2.4.0 `7e9e1f8`，范围由统一方案 `d7b71a2` 确定。本代从组合固定产物 `fb1de624152626d00358263c1da091bf1ab6bc94` 恢复 core 文件。当前基线 `e5713354adf5b68f3f065df510dde8055a1f0491` 的 `internal/ports` 与该产物一致。

## 根因与实现

Python 的严格读入、冻结对象、历史默认值和各摘要的输入结构分散在不同模块。直接把 Go 默认 JSON 字节当作摘要输入会改变整数与浮点类别、Unicode 转义、负零以及 null 和缺省字段。用当前默认值重新规范化历史提交也会使旧 journal 和节点无法匹配原摘要。

| 文件 | 实现 |
| --- | --- |
| `internal/contract/json.go` | 对象入口检查 16 MiB、UTF-8、解码后重复键、代理对、尾部数据和有限 binary64。整数以十进制词法保留精度，限制为 CPython 默认的 4300 位。canonical 路径读取任意 JSON 根，按 Unicode 标量顺序排序，保留 U+2028/U+2029、HTML 字符和组合字符，区分整数、浮点、null、空容器与缺省。浮点使用最短往返数字、Python 指数阈值及有符号零。 |
| `internal/contract/{spec,worker,reviewer,parent}.go` | `Codec` 实现 `ports.ContractCodec`。经 `ports.Exec` 只读绑定 Git 主工作树、common dir、commit/tree 和固定 base 的设计文档 blob。冻结 agent、sandbox、permissions、有序 argv、reviewer panel、交叉审阅、共享链接和 guardrail。父/子沿用固定授权、权限收缩、按就绪批次排序、final 验证合同和各节点冻结文档拼装。历史预览标志由调用方传入，补 worker 600s、reviewer/member 300s 默认值，保留显式覆盖。旧值用于文档、摘要与预览，执行策略为 `observer_only`，deadline 为 null。 |
| `internal/contract/{id,errors,operations,schema,results,digests}.go` | 稳定 ID/别名/OID、源错误目录及 CLI/HTTP/envelope 映射、网络操作 scope/mutation 与 shallow 检查、提交和 worker/reviewer discovery schema、结构化 worker/review/response 校验。请求、独立检查收据、检查收据数组、普通 worktree 和 host Git 产品各自保留原摘要域。worker 结构化合同与 criteria 可分别计算摘要，合同包含完整 argv 和宿主执行责任。 |
| `internal/task/{input,rules,parent,status,evidence,pages}.go` | 共用 ports 类型上的输入载荷/持久记录/零版及有序前缀冻结，原 actor/key 重放和 material 限额，观察/ACK/consumed/covered 各自独立。提供运行值守、STOP、owner/epoch、unknown、父目标和依赖产品判定，统一 phase/reason/动作与授权裁剪前的事实。证据匹配保留当前 run、attempt、product、base、generation、输入和配置的适用性，宿主检查发布校验核对全体有序收据。trace 保留无参最近 200 和显式 task 事件游标。 |

`ReadFrozenTask`、`ReadFrozenParent` 和 `VerifyDocument` 对原摘要核算后保留存储字节。历史 PG/jsonb 只剩重建值时，摘要不一致即拒绝对应读写门槛和动作重放。Go 和 CPython 的递归预算边界由不同运行时决定，Go 固定最大嵌套深度为 1000。浮点最短表示的全区间差分、极深对象与 Unicode casefold 版本边界留待行为验收。

## 当前 Ports 适配

- `internal/contract/spec.go` 的 `PopulateTaskTimeoutSources` 将 worker 和 panel member 的来源填入共享 `ports.TaskRecord`。它与 `ValidationPreview` 共用来源判定。历史重放用原请求区分显式 `spec` 和补入的 `default`，按成员 ID 取源。已冻结的 DAG spec 按显式值记录。存量读取从 storage 保留 `LegacySpecTimeoutSource`、`LegacyReviewerSources` 和原 `LegacyReviewerSourcesRaw`。来源只用于展示，执行合同继续使用 `observer_only` 和 null deadline。
- `internal/contract/digests.go` 按 `argv`、`passed` 和 `returncode` 对新宿主检查的有序调用编码，与 R1 的 `CheckInvocation` 一致。`internal/task/evidence.go` 的证据判断与发布门槛使用原 `Proof.ReceiptID` 和绑定，兼容只有 `RawDiagnostic` 的旧行。旧调用明细缺失继续保留为缺失。独立诊断解码、原始诊断持久化和写入围栏由 storage 与 verification 接线。
- `GroupFinish.Witness` 的产品与 revision 校验属于 review settlement 事务，`ACPLaunchWitness`、`ACPDispatch.LaunchID` 和 `WithACPAck` 由 providers 和 storage 接线。core 通过共享结果和纯证据规则供上层读取。R2/R3 的运行准备、启动见证与事务围栏由 runtime、storage、distributed 消费。core 的状态事实和相关用例使用具名字段，接收的运行身份仍按原绑定比较，新增的启动与准备记录由调用方持有。

- `CheckSet.Failure` 可独立于逐项收据记录一批检查的失败。core 发布门槛读取此字段，即使 `Passed` 与各项收据均显示成功，仍拒绝该批次。

## 接口与后续接线

- transport/surface 通过 `Operations` 生成共享网络 discovery，并在 `StrictObject`/鉴权之后用 `ValidateArguments`。使用 `LocalRequestDigest` 或 `ClusterRequestDigest` 区分 journal 层的输入和命名空间，先在当前授权内查原回执，再规范化新提交。REST 路径来源、请求键来源、CLI 专有入口、MCP 协议错误与 202 由各入口接线。
- storage/runtime/distributed 使用 `ReadFrozenTask`、`ReadFrozenParent` 和 `ReplayTask`；权威层根据旧冻结 preview 是否含 execution_policy 选择 Historical。节点候选要同时匹配原 SHA 和整份原冻结文档。输入 snapshot 使用原记录 documents，node 同步比较历史前缀，并在事务内复核输入覆盖、owner 和 STOP。调用方提供已配置的受保护值完成 material 检查。
- 组合提交的本地 admission 已在创建任务前调用 `PopulateTaskTimeoutSources`。storage 按 R1 保留旧 `TaskRecord` 的来源字段及原 `CheckReceipt.RawDiagnostic`。建议 integration 核对 `ports.RunRecord` 是否需增加持久 `timeout_source` 投影，以便展示旧 `resume_override` 和原 run 来源，沿用 observer-only 执行规则。
- distributed 控制端用 `ClusterParentPlacement` 得到固定站点，授权后请求节点规范化。节点 RPC 用 `ReadNodeParent` 绑定该站点的 repo 与 placement，`AssembleClusterParent` 用各站点原 capabilities JSON 拼装并验证 observer_only 见证。现有 `ports.NodeParentValidation` 仅提供类型化 `DoctorReport`。建议 integration 为该边界传递原 capability 文档，以保留 v2.4.0 冻结键和历史摘要。类型化诊断和原 wire 事实需各保留来源。
- runtime/reliability 以 `CriteriaDocument`、`WorkerContractView` 和完整输入快照生成 dispatch，与 prompt 摘要分别持久化。handoff event 与上下文装配写入由对应 lane 负责。Git metadata 短调用经宿主 `ports.Exec`，真正发布、进程组清理、审阅 mutation tripwire 继续由对应宿主端口围栏。
- presentation/distributed 复用 `Explain`、`DependencyGate`、`CriterionEvidence`、`ReviewEvidenceReason` 和分页。命令授权和原子检查仍由应用与持久权威取当前事实重判。UP-07A 只读 explain 和 shadow 继续执行冻结检查；本次 core 没有复用或跳过宿主检查的路径。建议 integration 在共享 `EvidenceSection` 和矩阵补上 discovery 中的 `verification_plan`、`dependency_preview`。`StatusExplanation` 的责任、原因分类和旧动作名称由 presentation 映射到原响应。

## 已交付的未运行用例

- `internal/contract/compat_test.go` 消费 bootstrap canonical 向量及 `testdata/compat/core/` 手写黄金字节。覆盖 UTF-8/代理对、长整数、float、负零、控制字符及 Unicode、null/缺省、重复键与体积；独立 SHA 对照请求和检查回执。另覆盖显式历史重放、错误模式拒绝、JSONB 负零丢失、父子就绪批次和跨节点文档拼装。
- `internal/task/rules_test.go` 覆盖输入自然键重放、异内容拒绝、零版摘要、ACK 与覆盖分离、旧 epoch/STOP/unknown、宿主检查和快照绑定、依赖现态/输入不足、状态动作裁剪、事件 ID 间隙和跨任务行拒绝。
- R1 补充用例覆盖历史 worker 与 panel member 的默认及显式来源、当前缺省、冻结 spec 和摘要稳定、失败检查的有序调用与负 `returncode`，以及保留部分诊断和原 receipt ID 的旧行。
- 新增未运行用例覆盖有逐项成功收据但带整批失败标记的发布拒绝。
- 待用户通知后用隔离 Python/Go 与实际临时 SQLite/PG 执行 C01/C02/C03/C04、输入与验收差分。其余端到端条目由后继 lane 和最终验收按统一计划完成。文件和格式交付不代表已编译、运行或可上线。

本代交付范围、gofmt 与差异空白在工作树静态复查。历史收据仅对应旧代。测试、构建、编译、vet、行为脚本与真实 provider 均未运行。ATO 宿主负责本代独立静态验收及 Git 集成。
