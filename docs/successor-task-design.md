# P1-B 授权继任任务设计

本稿供 v2.1 独立技术评审。依据是冻结合同第四节、[P1-A 交接包](go/stall-diagnosis.md)和任务清单所列基线的代码。接口、表和状态转换均为后续实现设计。独立审阅通过后才可开始实现，执行入口开放还须通过实现门禁。

继任的提交点是**权威库一次有条件的写入**。同一笔提交把已结算的前序绑定到唯一后继，封存旧执行权，把剩余预算交给新执行，并在父图上同时撤回受影响的旧结论。派发沿用现有提交、节点命令和父图驱动。P1-A 的诊断、交接包、推荐动作和复制操作始终只读。

| 评审时应能从持久记录证明的事实 | 判据 |
| --- | --- |
| 谁能继续执行 | 同一逻辑节点至多一个可执行链头。旧代次、旧控制版本、过期节点和已替代的独立任务都过不了派发检查。 |
| 接手人能做什么 | 逐字段差异只含显式授权的角色替换。所有可能审阅本产物的独立主体与作者集合互斥。 |
| 还能自动重试多少次 | 各维按真实事件继承。每次授权或结算在同一权威事务完成额度检查与状态变更。成功派发本身没有新增的总次数上限。 |
| 哪些产物可用于完成父任务 | 当前依赖清单、代次、运行、产物、输入和验收绑定全部可证。依赖更新后须取得新 final 结论。 |

**评审索引。** 按冻结合同，4.1 对应第 2 节和 T01–T04，4.2 对应第 3 节和 T05，4.3 对应第 5 节和 T06–T11、T14，4.4 对应第 4、7 节和 T12–T15，4.5 对应第 6 节和 T16–T18。

## 1. 权威、标识和拟议接口

### 1.1 先定位任务和逻辑节点

沿用 [TaskBinding、RunBinding 和 NodeBinding](../internal/core/ports/types.go)。对外任务 ID、节点上的本地 ID、进程运行和逻辑节点分别保留。下文用 `B` 表示一次执行的身份，用 `G` 表示它所属的预算组。

| 对象 | 执行身份 B 与继任目标 | 预算组唯一键 | 创建、互斥和预算的权威 |
| --- | --- | --- | --- |
| 独立任务 | 公开 `task_id`，代次为空。分配新任务 ID，保留仓库、节点放置和业务来源约束 | `(authority, standalone, chain_root_task_id)`，链首为首次被接手的独立任务 | 单机用任务 SQLite，集群用 PostgreSQL 任务与命令权威 |
| 父图子任务 | `(parent_task_id, child_key, child_task_id, generation)`。新执行使用原公共成员 ID 和新 generation | `(authority, member, parent_task_id, child_key)` | 单机用工作流 SQLite，集群用 PostgreSQL 工作流权威 |

`authority` 包含后端和持久实例或集群标识。成员的 `child_key` 取冻结定义的 `ChildName`。用 `ResolveMember`、`workflow_tasks` 和当前 checkpoint 双向核对父、键和成员 ID。代次 0 有效，独立任务用带类型的空代次，不能相互匹配。子任务的 `superseded_by` 指向**完整的新 B**，回执同时给出任务 ID 与代次。独立任务的后继可以再成为下一次的前序。

现有 [成员索引和图转换](../internal/infra/storage/record/graph.go)要求每个键保留稳定 ID。[本地准入](../internal/core/parent/local.go)用 `generationCheckout` 隔离工作树，[成员清单](../internal/infra/storage/sqlite/child_manifest.go)和 [ReplaceChildGeneration](../internal/infra/storage/sqlite/mirror.go)也校验此规则。后者会改写当前任务行。替换前须将旧代的完整合同、有效 reviewer、来源、输入、产物和证明索引按 B 不可变存档，历史查询按原 B 解析。旧回执绝不能借当前行补齐历史身份。父任务是图控制目标，`__final__` 是验收目标，均无实现 worker 可供换人。final 在第 6 节随依赖重验。

预算组键不含 run、代次、仓库路径、agent、节点实例或当前后继 ID。继任换 ID、重新派发、换节点进程都沿链头查 G。不同父图的同名子任务、同一父图的两个成员及同仓库两个独立任务分别建组。图修复创建的新键按自己的链取组。禁止用父 ID 单独分组，禁止客户端指定组或任意接入另一条链。

### 1.2 调用边界

沿用[应用分层](architecture-boundaries.md)。以下为需要增补的窄接口，方法名用于对照后续实现。请求型方法均带 `context`，调用者来自已认证的 `ports.Caller`。

| 位置 | 接口与输入输出 | 负责的检查和效果 |
| --- | --- | --- |
| `internal/core/ports`、`application` | `PreviewSuccessor(caller,target,change,refs) → SourceView`、`CreateSuccessor(caller,SuccessorRequest) → SuccessorReceipt`、`LookupSuccessor(caller,key) → SuccessorReceipt` | 只读预览返回来源、差异和影响摘要。显式创建绑定请求意图，查询和重放重新鉴权。独立任务走原提交服务，成员经父权威解析。 |
| `core/contract`、`task`、`parent` | `FreezeSuccessor(old,change,witnesses) → frozen,diff`、`BindSource(facts,refs) → source`、`PlanReplacement(snapshot,expected) → transition,impact` | 校验合同、身份、来源、预算与图转换。规则可在双库用同一组输入重放。 |
| `core/ports` 中的事务端口 | `PrepareTakeover(intent,expected) → fence`、`CommitTakeover(fence,proofs) → receipt`、`ReconcileTakeover(intentID) → state`、`ApplyBudgetEvent(binding,event) → decision` | 权威适配器在一笔本库事务内完成各方法的条件写、收据和待送达记录。运行时以获准的动作和额度版本推进。 |
| 执行节点与集群 | `SealSource(fence) → source_receipt`、`ApplySuccessor(decision) → node_receipt`、`InspectEffect(effect_id,binding) → witness` | 经原节点认证和放置检查。执行主机核实 SQLite、进程和不可变证据，按命令日志回放。跨库协议见第 4 节。 |
| 传输与投影 | 未来命令可统一映射为 `successor_create`，读取用授权证据和请求回执 | 传输负责严格解码、权限与请求封装。展示层负责脱敏。执行判断和记账留在 Core 与存储端口。 |

原有 `retry_from`、followup、图修复、`supersede` 历史意图和更换 reviewer 各自保留原用途。历史关系、P1-A 建议、P2 缓存、P3 预演均不能颁发执行权。

### 1.3 请求与回执

| 输入 | 含义与约束 |
| --- | --- |
| `request_id`、`target` | 沿用 `RequestKey` 校验。独立任务填 `task_id`，成员明确给父 ID 与 `child_task_id`，服务端解析 `child_key`。拒绝父图概览、歧义选择器和跨图拼接。 |
| `expected` | 当前 B、run、attempt、派发引用、任务修订、证据版本、输入修订与摘要、产物绑定、原合同及有效 reviewer 摘要、预览确认的逐字段差异摘要及主体绑定版本、`diagnosis_digest`、`takeover_brief_digest`、`source_digest`。成员另带图修订、epoch、generation、清单摘要与 `impact_digest`。 |
| `agent`、`reviewer` | 显式给出接手 agent。换审阅者时同一请求附完整配置，绑定本次接手的 B、单审槽或具体成员 ID。省略 reviewer 表示沿用已核实的有效配置。禁止空值删除。主体、授权结果和参与史由权威解析。 |
| `handoff_refs` | 从本次服务端可见、允许交付的材料中点选的类型化引用及摘要。服务端验证内容、目标读权、影响域与输入版本。禁止传入合同全文、补丁正文、命令、预算值、任意路径或 ACL。 |

回执保存 `request_id` 的受保护索引、`intent_id`、规范参数摘要、`state`、`source`、`successor`、`superseded_by`、`budget_group_id`、预算版本、合同差异摘要、`takeover_source_sha256`、图影响与新版本、命令或已绑定的 run、错误和可恢复步骤。创建回执只证明逻辑提交。执行、审阅、验收与发布各有自己的回执。旧任务状态保留原结算事实，独立字段展示继任关系，按读者对两端的权限过滤链接和材料。

规范参数摘要覆盖目标、expected、agent、显式 reviewer 差异和获准材料引用。复用 [本地与集群的请求规范化](../internal/core/contract/digests.go)。服务端分配的后继 ID、当前时间和可变进度不参与请求摘要。保存同一请求的终局 receipt 及其摘要，后续运行状态按所绑定的命令另查。查询者撤权或只能看到一端时，过滤另一端的身份和私有证据。

## 2. 冻结合同、权限与独立审阅（4.1）

### 2.1 授权矩阵

复用 [操作与 scope](../internal/core/contract/operations.go)、[本机授权](../internal/transport/host/local_auth.go)及[集群授权](../internal/controlplane/cluster/grants.go)。各行按动作叠加。任一必要权限缺失即拒绝，写入时按当前策略版本和真实绑定重验。权限不足时沿用既有隐藏资源响应。

| 操作及主体 | 必须验证 | 拒绝实例 |
| --- | --- | --- |
| 查看来源、交接、重放回执 | `OpEvidence` 的 read，根任务、目标成员、来源轮次及每份引用均可读。事项入口还要验证事项到任务的授权链接 | 项目分享只读、跨租户猜 ID、无权查看的兄弟，均不能通过摘要或回放扩大可见性 |
| 操作者发起接手 | 按 `OpResume` 的 control 核对任务控制权，按 `OpSubmit` 核对实际目标仓库、节点、准入策略、固定基线、沙箱和容量。显式交接输入走现有材料授权 | 持有诊断包、仅有 human 或仅能 submit、路由受限的调用者均不能单独接手 |
| 父图成员 | 再核对父任务控制、现有图变更的 owner 判定、成员控制与受影响范围，检查执行、集成、final 所需节点仓库授权及实际 placement | 利用子 ID 绕父图、跨仓库别名、借父权限读取受限材料、改变执行节点 |
| 新作者和执行端 | 解析实际执行主体，核对其在目标仓库和执行节点的提交权限、服务身份、repo key、基线、允许的 worker 能力及冻结执行策略。按原授权分别检查本地提交、推送和各宿主动作 | 操作者能提交而执行主体被撤权，节点实例漂移，能力探测过期或 provider 无法绑定实际主体 |
| 显式更换 reviewer | 在同一意图中独立校验 `OpSetReviewer` 的 maintain、通道限制和目标管理权限。对子任务按父权威核实相同变更权。检查新配置、实际主体和独立性 | 只有 control、仅传 worker 变更但存在回避冲突、配置缺员，任一失败则两项变更一起拒绝 |
| STOP、恢复未知、批准追加、人工验收 | 分别走既有 STOP 控制、`OpRecover`、问题答复和验收权限。绑定原问题、操作、产物与版本 | 接手请求不能代答、代批、解除 STOP 或覆盖验收。命令回执没有终止进程的证明力 |
| 节点应用、调度和再次派发 | 可信服务凭证、当前策略、节点绑定和栅栏，核对提交人与执行主体仍获授权。worker、逐个 reviewer 外呼及人工验收前重核相关身份与产物 | 缓存中的策略、过期授权、旧租约和回放请求均不能产生新的派发 |

控制、提交、维护是分别求值的权限。用 `ports.Authorizer` 解析真实目标和仓库，复查节点、仓库授权版本、操作允许范围及运行策略。服务端在权威提交和执行端发出动作前检查版本。撤权先发生则拒绝新效果。要求复用的权限在某通道或任务类型上无法核实时返回不支持或拒绝，不能凭配置中的角色名补权。

本机沿用可信 `@local` CLI 和获准的本地 REST 路由，远程传输与项目入口按各自操作清单检查。成员变更须在父命令内独立评估 reviewer 维护权限。现有 [SetReviewer](../internal/core/application/control.go) 核对任务类型、工作树和通道。创建前只复用其授权和配置校验，避免先改旧端而创建失败。

集群按实际 node、repo alias、仓库不变键和 placement 校验调用者及执行主体的提交 grant、当前授权版本和放置策略。独立任务保留原提交所有权与项目约束。服务调用不能借用源 owner 的身份。新角色只获得冻结授权允许的动作。

### 2.2 主体证据与回避

[AgentBinding](../internal/core/ports/application.go) 记录 origin、worker 选择和 reviewer 配置。[停滞参与者](../internal/core/task/stall_history.go)还要验证产物生产轮次与实际审阅回执。[SQLite 诊断装配](../internal/infra/storage/sqlite/stall.go)中作者可能只有派发引用。配置、显示名、模型、面板槽 ID、线程 ID、PID、节点 ID 以及“已登录”均不足以单独证明实际主体。

1. 新增受信的 `ParticipantResolver` 端口。由执行主机通过已核验的主体绑定和适配器启动见证返回 `{issuer, subject_id, role, config_sha256, node_instance, repo_key, grant_version, binding_ref, evidence_sha256}`。历史见证带 B、run、dispatch、review/member/phase、product 和 input；新选择以受控的启动配置和实际将使用的身份做预核验。将别名和共用账号还原到同一可比较主体。跨来源无法证明等价或独立、只有自报身份、历史缺失或配置无法固定到实际主体时，拒绝创建并提示人工核实。人工说明只用于补查权威证明。
2. 对源产物链的生产派发、变更、复检原生产者、单审、面板成员和交叉应答逐一追溯，保留已实际参与的部分小组成员。记录任务链作者集 `A` 与按产物绑定的审阅者集 `R`。对来自前序的差异或产物材料沿引用追溯其作者。与无关兄弟、未实际参与的候选人分别处理。
3. 新作者必须是已确认的接手主体。以新有效配置解析全部实际独立审阅者 `R'`，检查 `R' ∩ (A ∪ {新作者}) = ∅`，逐成员验证独立性。原审阅人接手时，强制同一请求显式移除其全部冲突审阅绑定并替换为独立审阅者。保留其余合规成员。无审阅配置时按原验收合同确定适用性。历史应有审阅却缺了配置或身份时暂停。既有审批不会自动转移到新产物。
4. 冻结身份见证和策略版本。在 worker 启动、审阅组建立、每个实际成员派发、审阅回执落库和使用批准证据前核对。会话续用、provider 回退、跨评、修复、自身再次继任及后续 reviewer 维护都要执行同一回避规则。旧 reviewer 接手实现使用新的实现上下文，之前的只读审阅会话没有实现权限。绑定失配即阻断，已发生的效果仍须结算。

例如作者 A 的产物由 R 和 S 审阅，R 接手后，在同一个授权请求把 R 的审阅位置替换为 T。审查 A、R 的作者与 R、S 的实际参与证明，确认 S、T 有独立的受信绑定，再冻结变更。若 T 是 R 的别名、R 仍在交叉审阅位置或 S 无法确证，整笔拒绝。回执只保留可审计的主体引用及其来源，禁止保存凭据、敏感环境或原始会话内容。

审阅见证通过 `ReviewerRequestBinding` 还原配置、round、group、member、phase、input 与 product，作者见证通过 `DispatchIntent.Ref` 和复检来源定位原派发。回避集合随继任链保存。配置变更摘要必须能具体定位新执行者，原实现者只换别名无法证明已经换人。

### 2.3 生成可审核的差异

从前序实际生效的 `FrozenSpec.Document` 和 `TaskRecord.Reviewer` 读取并复核摘要，单列曾经的有效覆盖。保留原始合同、旧代证据和原 reviewer 文档。用[合同编码](../internal/core/contract/json.go)规范化后按路径列出 `{path, before, after, before_sha256, after_sha256, authorization_ref}`，敏感值用授权引用。用 [worker](../internal/core/contract/worker.go) 和 [reviewer](../internal/core/contract/reviewer.go) 的冻结规则校验、重新计算摘要、回读后再比对一次。校验禁止未知键、别名、隐式默认值改变和空值绕过。

| 路径 | 接受的差异 | 必须保留的约束 |
| --- | --- | --- |
| `worker_contract.agent` | 显式指定的接手 agent，检查有效 model、effort、transport、能力与旧版 model 回退 | 用户授权、任务仓库、执行位置、运行策略和资源边界 |
| `reviewer.agent` 或 `reviewer.members[id].agent` | 单审或明确成员的经授权替换。按 ID 绑定，重算成员及聚合配置摘要 | 既有 `allowed_kinds`、成员及顺序、全员规则、交叉审阅、会话约束、设计文档路径与摘要、清单、轮次与自动返修限制 |
| 其余合同字段 | 规范化后逐字段相等 | objective、scope、authorization、acceptance 全部 ID/类型/命令和顺序、检查文件、保护及禁止删除路径、sandbox、permissions、验证策略、写入范围、提交/推送、各限制、依赖声明与父图放置 |

现有 [replaceReviewer](../internal/core/application/control.go) 有扩展 `allowed_kinds` 的路径，继任必须先验证冻结允许集合并拒绝该类扩展。审阅替换与作者替换一起冻结，任一步失败都不能留下单独改过的 reviewer。DAG 从冻结定义派生带修订的有效成员合同，运行时的依赖整合基线按既有重定位规则单列证明。审计同时保存源合同、派生合同与整合后的执行摘要。

## 3. 前序证据与受控交接（4.2）

### 3.1 版本化的 `takeover_source`

复用 [StallBinding 和 StallEvidenceRef](../internal/core/task/stall_facts.go)。P1-A 的 `stall_diagnosis`、`takeover_brief` 与 `takeover_text` 可供人阅读。新增只读预览生成比对用的摘要，现有复制文本没有写入能力。创建时由权威按相同调用者和目标重新取证，服务端冻结以下对象。标识符采用现有 ports 类型，别名、局部 ID 和实例都有独立字段。

| 字段 | 权威来源及校验 |
| --- | --- |
| `version, authority, binding` | 版本 1。独立任务记录公开与节点本地任务 ID。成员再记 parent、child_key、child_task_id、generation、图修订序号与摘要、控制 epoch、节点实例和清单摘要。 |
| `run_id, attempt, dispatch_id, producer` | 选当前已结算运行，关联真实 worker 派发和尾快照。若观察的是复检，另存生产者的 B、run、attempt、派发与产物。未派发须有明确的未发出证据，保留可空字段与原因。计划 run 不能充当实际 run。 |
| `spec_sha256, reviewer_sha256, base, product` | 有产物时固定 product_id、producing run/attempt、可用的 commit、tree、差异或工件清单摘要。确定无产物时填 `product=null, product_status=absent, absence_reason, proof_ref`，如已结算且在生成快照前失败。读取超时、快照缺页和未知尾树保持 unknown。 |
| `input_revision, input_sha256, material_sha256, dependency_manifest_sha256` | 分别核对前序当轮消费快照、当前权威输入前缀及成员依赖材料。修订为 0 需由空前缀证明。未交付输入或在途交付先按原流程处理。 |
| `evidence_version, refs, missing` | 任务行 revision、当前 run 和阶段摘要、事件水位、问题及答复版本、检查与审阅回执集合摘要、源实例、节点日志游标、预算结算游标。集群再绑定 control version 或父图 checkpoint 摘要。引用逐条带类型、来源实例、事件/回执 ID、生产绑定和内容摘要。 |
| `diagnosis_digest, takeover_brief_digest, handoff_digest` | 诊断、交接包和获准交付材料分别计算摘要。合同、身份见证、预算来源、授权快照和所选引用另存摘要。总 `source_digest` 覆盖完整来源。 |

规范化方式为版本化对象经 `contract.CanonicalJSON` 后取 `contract.SHA256`。分别加域标识 `stall_diagnosis/v1`、`takeover_brief/v1`、`takeover_source/v1`。先用 P1-A 同一授权、脱敏和来源绑定规则构造结构化投影。按来源及事件身份排序无序集合，保留失败命令、轮次及依赖的原有顺序。区分缺失、空和零值。排除摘要自身、排版、请求时刻、心跳等无关展示字段。当前交接包和诊断共享公开对象，交接摘要另绑定已选材料的有序引用。客户端仅提交期望值。权威身份和预算校验使用完整证据，即使两次公开脱敏结果相同也要比对内部版本。

约定 `source_digest` 取规范化 `takeover_source` 正文的域摘要，回执中的 `takeover_source_sha256` 与它相等。交接摘要覆盖本次选择的有序材料，服务端对同一组 `handoff_refs` 返回预览摘要。若有节点本地标识，先按权威 TaskBinding 做公开 ID 转换，再计算对外诊断与交接摘要。原 local ID 和未脱敏的见证只参与内部来源复核。

### 3.2 读、封存和复查

1. 用当前授权读 [ReadStallSnapshot 与 CheckStallVersion](../internal/infra/storage/sqlite/stall.go)，核对当前 run、generation、修订和事件水位。成员再关联 [StallGraphFacts](../internal/core/parent/stall.go) 和受权威保护的完整父图。沿用[集群证据复核](../internal/controlplane/cluster/query_evidence.go)的节点复读和控制端复查，绑定 `cluster/node/instance`、任务 placement 和输入前缀。P1-A 的 `graph_revision` 快照摘要与图修订序号分别传递。
2. 从完整事件、生产者、检查批次、审阅结论和产品清单验证必要证据。P1-A 导出成功仍可能缺身份或预算，界面最近 100 条的窗口仅供展示。需要的历史按游标从权威读全，复查首尾水位和连续性。截断、脱敏或缺失影响实际判断时拒绝。可证明没有产物与无法读取产物走不同结果。
3. 在执行库建立只允许核对和清理的源封条，锁住源版本与水位。创建事务重读绑定、摘要、派发状态、预算版本及授权，比较请求期望值。跨库以封条回执、版本和不可变清单证明源未继续执行。停止以外的并发输入、答复、替换配置、产物或图变更必须先提交并使快照过期，或被封条拒绝。恢复、换代、变更或摘要不一致返回 `STALE_REQUEST` 或 `BINDING_CHANGED`，重新读取后再授权。

**时序约束。** 只接受当前已结算的执行。历史观察、未启动的计划、只含父图的交接包、未知执行或派发、交付结果未知的输入、缺失必要参与者或消费证据均无法取得创建决定。`recommended_action` 不参与许可判断。预览后需另行 STOP 或回答问题时，原预览作废。

### 3.3 转交的初始输入

引用按 `{kind, source_B, instance, run, attempt, event_or_receipt_id, field, content_sha256, redaction_version}` 冻结。仅纳入获准的未决 blocker、失败验收项与命令序号、差异引用和明确选定的交接内容。权威保存完整来源供核算，另将点选字段的脱敏投影绑定到 `(intent_id, target_B, recipient, role, source_ref)`，记录批准人、用途、顺序和摘要。每次交付重读原件与授权，核验目标实际主体、角色、范围及版本。嵌套引用逐项复查。授权一个 blocker 只允许交付该字段。

保留有效任务输入的原有作用域和顺序。成员的 `task_inputs` 仍由 [ParentInputs](../internal/infra/storage/record/parent.go) 和 [SyncInputs](../internal/infra/storage/sqlite/inputs.go) 按稳定 ID 校验完整追加前缀。继任专属投影另存为按 B 和接收者绑定的不可变输入附件，用 `execution_contract.input_ref` 指向它。首轮快照绑定前缀修订与摘要、附件清单摘要和目标 B，保留原前缀的逐行校验、撤回、替换与输入限制。附件不追加到共享前缀。二次接手、普通换代、下游重建及新增修复子键都不复制该附件，转交原件须按原始来源对新目标重新选择并授权。批准的图修复输入沿原材料语义交付，引用不能展开到旧代的其他记录。用任务前缀、既有修复输入或历史提示再次引用它时，仍须核对其原始授权及当前目标。

### 3.4 所有自动装配共用同一份交付清单

[ReplaceChildGeneration](../internal/infra/storage/sqlite/mirror.go) 保留旧 run 和事件。[Runs 和 Events](../internal/infra/storage/sqlite/tasks.go) 按任务 ID 读取，代次须由运行准备证据、执行档案和事件绑定证明。为 [material 和 handoff](../internal/core/runtime/material.go) 增加一次派发共用的材料选择步骤，置于选前轮、计算基准、摘要和上下文大小之前。对同 ID 的旧代与独立任务的跨 ID 引用统一使用第 3.3 节的目标许可。跨层以原始来源识别，引用被转述、换本地 ID 或包进前轮摘要仍保留原作用域。`generation` 无法从运行证据判定时，禁止借当前行推断。非必需的未知旧记录不装配。缺少必需材料时拒绝派发。

| 读取位置 | 应用的选择规则 |
| --- | --- |
| 正代次（generation > 0）首轮的可选 `worker_handoff` | 先按 B 划分 runs 和 events，再选 `Previous`、原因、问题、候选产物与 evidence。旧代逐字段应用与 `takeover_source` 相同的批准清单，对当前 B 和接收者重验授权。上下文充足也不得带出未选旧检查、派发、旧 run 指针或其派生摘要。没有可用历史时只留当前绑定事实。 |
| [handoff_delta](../internal/core/runtime/handoff_delta.go) | 在 `observe` 建立派发基准、聚合 last、处理 intervening/recheck 和统计裁剪之前过滤。失败检查的 criterion、原因与回执，单审/面板的轮次、结论与 findings，产物 ID、快照、artifact 与 diff 引用均逐项验来源和字段许可。只输出获准投影，禁止借同产品、修复输入、嵌套引用或遗漏计数带出未选项。 |
| `RunResume` 的必需交接 | 选择当前 B 内可证的上轮执行，跨代历史只从本 B 明确获准的清单取得。无可交付前轮时仍生成带当前绑定、输入和必要当前事实的必需交接。必需材料无法核实或无法容纳时拒绝派发。 |
| 同 run 的 `attempt > 1` | 仅以当前 B、同 run、已结束的前次 attempt 和真实派发为重试基准。上一尝试在本代实际产生的检查或审阅反馈可按原规则使用。跨代引用独立核准，不能把前轮提示、会话或历史反馈整体标成当前反馈。按同一来源规则检查问答、host receipt、`prior_feedback`、previous findings 和实时交付。 |

首轮受控输入必达。按规范 `source_ref` 和目标作用域先合并重复选择，再按任务有效前缀、获准附件、自动交接的顺序确定唯一承载位置。对每次派发只渲染一次同一来源，自动 facts、delta 和反馈跳过已承载项。保存原始引用到输入位置的受保护映射，回放同一派发复用原快照。恢复与重试可按当前授权重读必需输入，每次装配仍去重。内容巧合相同的不同来源独立校验。

只有筛选去重后的内容可进入提示、`worker_handoff` 事件及 `facts_sha256`、`ContextAssembly`、`handoff_delta` 和 `DispatchIntent` 的引用、字节数、摘要与 `PromptSHA`。过滤发生在写事件之前，未获准项连可选项的 ref 和 digest 也不得留下。选定材料越权、不完整、摘要变化或必需材料装不下时在 `OpenDispatch` 前停止。新工作树从已验证的冻结基线及适用依赖生成。旧差异只作参考，禁止自动套用脏工作树、采纳旧批准或把材料当命令。新产物独立生成检查、审阅和人工验收证据。

## 4. 创建互斥、事务与恢复（4.4）

### 4.1 两道执行检查

**前序必须已结算且可证明空闲。** 按已有独立任务续办和父图重建规则核对源状态、最近运行、结算结果、结束时间、输入和问题、验收与发布状态。沿用现有人工决策门槛。诊断类别不增减资格条件。需要停止时，由调用者按当前权限发起已有的持久 STOP。成员遵守父图 STOP 路由。待 STOP 结算后按新版本重新取证。接手请求不能强停、强制恢复或清除父图 STOP。

空闲证明包括 [idle 与 blockers](../internal/infra/storage/sqlite/run_preparation.go)、[STOP 结算](../internal/infra/storage/sqlite/run_stop.go)、进程及后代清理、所有启动保留、worker/check/review 派发、原生输入交付、主机检查转交、发布与工作树维护效果。要求旧运行 `RunSettled`、执行器和子进程经身份见证已退出、无未决意图或预算占位。集群同时查命令、槽位、节点日志和当前执行观察。禁止仅凭 `active_run_id` 是否为空、`blocked`、`stopped`、心跳消失或租约过期推断空闲。旧 run 在首次外呼前即告结算时，须有未发出、无计划派发和无进程的证据。

**旧路径和新路径共用同一个执行许可判断。** 对已入链任务检查 `current_B == requested_B && superseded_by IS NULL && fence == current_fence`，同时要求没有冲突的接手意图、STOP、未结算动作或未决的其他 run。检查行版本、所属组、spec/input、当前运行所有权与适用的图绑定。第 6.1 节停止中的创建只写图和暂停决定。准备、占用启动权和实际执行须待显式解停后分别核准。

| 既有路径 | 必须增补的原子检查 |
| --- | --- |
| 独立任务 submit、resume、自动配额恢复、followup、recheck、宿主续接、重放旧请求 | 准入和命令写事务要求当前链头。已替代的 B 只可查历史和核对已发效果。旧命令、旧的 `force`、预先创建的准备记录不能恢复它。对输入、答复、验收、发布及替代 reviewer 也查 B，防止把控制写入旧端。 |
| [PrepareRun](../internal/infra/storage/sqlite/run_preparation.go)、[ReserveRunLaunch](../internal/infra/storage/sqlite/launch.go)、[ClaimRun](../internal/infra/storage/sqlite/runs.go) | 第一步检查资格并装载账本游标。后两步重验 owner、STOP、行版本、run、generation、intent 和启动令牌。已保留但未结算的启动排斥接手。 |
| [OpenDispatch 与 ResolveDispatch](../internal/infra/storage/sqlite/run_dispatch.go)、检查、单审和面板 | 在 owner 事务中核实本次 attempt、输入快照、实际主体与第 5 节的一次性许可。持久化意图后才能外呼。迟来的结果只能结算原有动作。 |
| 本地父图和集群独立、成员派发 | 保留 [WithLocalLaunchFence](../internal/infra/storage/sqlite/parent_launch.go)、[WithTaskCommandInputs](../internal/infra/storage/postgres/distributed_fences.go) 和 [WithParentFence](../internal/infra/storage/postgres/parent.go)。加入组版本、替代标记和新合同摘要。节点执行库再次核对当前 B 与封条。 |

对首次接手尚未建组的前序也查同一源互斥行。所有入口在同一个写事务内创建或锁定该行再检查。旧版本服务无法执行这些检查时，禁止它写入受保护的任务。新版本读取无继任关系的历史任务时沿用原流程。

### 4.2 权威数据与约束

下表为新增逻辑表。SQLite 在对应任务库或工作流库建表，PostgreSQL 在集群 schema 建同语义的表。将 B 存成类型明确的列，索引用规范编码的非空 `binding_key`。同时保存并比对原始列，避免空代次绕过唯一约束。所有键受 authority 命名空间约束。

| 表与关键字段 | 约束与用途 |
| --- | --- |
| `successor_request(principal, op, key_hash, args_hash, intent_id, state, receipt, version)` | 复用现有请求命名空间，`intent_id` 唯一。存规范请求、来源版本和持久结果。SQLite 业务表还保存与传输日志相同的意图摘要。 |
| `execution_head(logical_key, binding_key, group_id, version, fence, pending_intent)` | `logical_key` 主键。组与当前 B 唯一。首次建行须以源任务或工作流行锁为前提。只有当前头能转移。准备中的意图通过条件写占用该头。 |
| `successor_link(predecessor, superseded_by, intent_id, group_id, source_sha, spec_sha, reviewer_sha, decision_version)` | 前序主键，`superseded_by` 与 `intent_id` 各自唯一，前后 B 不同。前序须为当前头，目标为新 ID 或严格下一代，禁止分叉、并链和成环。旧端的 `superseded_by` 与该边同事务写入。 |
| `execution_contract(binding_key, prior_binding, spec_doc, effective_reviewer, diff, takeover_source, input_ref, actor_refs, auth_revision)` | B 主键。校验文档和摘要，冻结前序与后继各自的证据。可按旧 run 回读。审核记录含调用者、决策、来源与事件引用。 |
| `budget_group, budget_dimension, budget_event, budget_grant` | 与链头、绑定同一权威库。主键、条件更新及结算规则见第 5 节。 |
| `successor_effect(intent_id, step, binding_key, site, effect_id, fence, payload_sha, state, receipt_sha, receipt)` | 意图、步骤、目标 B、站点唯一，`effect_id` 主键。把站点内同键 `effect_id` 作为固定启动目标。其下按第 4.6 节区分命令和发出尝试。执行端另存同键 inbox、源封条和结果 outbox。 |

请求唯一性沿用 [SQLite 请求表](../internal/infra/storage/sqlite/request.go) 的主体和请求键摘要组合，以及 [PG 请求表](../internal/infra/storage/postgres/base.sql) 的集群、主体、操作和请求 ID 组合。业务表对相应组合加唯一约束，保存参数摘要和决议，并与现有 journal 或 PG request 行关联。主体、authority 和 operation 均由认证及路由上下文绑定。

在迁移中同时升级 [本地任务库](../internal/infra/storage/sqlite/db.go)、[工作流库](../internal/infra/storage/sqlite/parent.go)、[PG 元数据](../internal/infra/storage/postgres/db.go)和所需节点协议版本。新增表和索引初始为空。旧任务在首次实际接手时按第 5.1 节核算。协议握手须能证明两端都执行新检查。存在未决意图、活动链、保留或未送达结算记录时，拒绝会丢失这些约束的降级。

### 4.3 请求状态与竞争

下表为接手意图状态，任务和 run 沿用现有状态机。新请求先校验权限及规范参数，再在目标权威查已存意图。相同主体、操作和 `request_id`，相同规范参数返回同一决定、同一目标与回执，待处理时返回原操作的进度。异参返回 `IDEMPOTENCY_CONFLICT`。重放已决回执须重新验证可见性，先于对旧快照的过期检查。不同请求竞争同一 B 时只有一个能持有互斥行。

| 从 → 到 | 持久化条件和效果 | 允许的后续动作 |
| --- | --- | --- |
| 无 → `preparing` | 核对来源、授权、控制版本和初步空闲证据。CAS 留下意图、预分配目标、源冻结版本及待办，源进入临时互斥 | 只可按原意图核实和封存。此时目标未获得执行权 |
| `preparing → sealed` | 执行端在任务锁下复查 `idle`、证据版本、预算历史尾和节点身份，写持久封条与回执。多站点逐个核对 | 同一封条可重复读取。所有冲突操作，包括重派、并发 resume 和第二次接手，都被挡住 |
| `sealed → committed` | 在同一权威写事务重验授权、快照、代次、当前头、结算位置、所有必要额度和图影响。插入唯一边、新绑定、材料、出站意图与回执，CAS 推进组头并封存旧端。图内同时应用第 6 节转换 | 从此只能向前恢复。仅提交后的 outbox 或已提交的父图状态可启动既有派发路径 |
| `committed → applied` | 节点核对决定，安装旧端永久栅栏及新代材料、账本版本和运行准入。独立任务按原启动协议，成员由父图门控。回写节点幂等回执 | 复读同一命令的准备、启动和实际运行结果。调度受 STOP、依赖和额度约束 |
| 提交前 → `aborted` | 确认创建决定尚未提交。权威 CAS 写终止决定，向各已发封条的站点送达撤销，收齐封条注销或未签发证明后释放互斥 | 前序服从其当前 STOP、恢复和问题状态。仅由新授权请求再次申请 |
| 任一未完成步骤 → `reconciling` | 保存原阶段、effect ID、期望版本和最后可证事实。未知效果占住节点及相应预算 | 按命令、节点日志及实际效果恢复到已证明的阶段。租约过期只允许换对账人 |

`superseded_by` 是业务库的永久栅栏。对源的 resume 与创建竞争时，一个事务若先准备了有效运行，另一个事务的 idle 或版本检查必失败。若接手先占用源，恢复事务的头版本检查失败。旧消息即使持有可用 run token，也要重新过 `ClaimRun` 和实际派发栅栏。STOP 始终可用于清理在途效果。STOP 抢先则当前创建意图失效，提交在先则按 STOP 的原绑定和控制范围处理。父级 STOP 作用于当前父图，独立任务的旧 ID 只能清理旧端。禁止把陈旧的子任务 STOP 改投到新代。

首次接手尚无源行时，SQLite 在当前写事务内建立源互斥记录。PG 先锁任务或父图，再插入互斥行并重读。对链头做 `WHERE binding_key=:source AND version=:expected AND pending_intent=:intent` 条件更新，同时校验源合同与交接快照、当前 `superseded_by` 为空及运行空闲，成功转换仅影响一行。独立任务的目标 ID 只分配一次，成员由原稳定 ID 和下一代次唯一定位。两个不同主体或请求 ID 竞用同一前序时，后提交者读取已存关系并返回冲突。

### 4.4 SQLite 与 PostgreSQL 的事务落点

**单机独立任务。** 复用 SQLite 的 `_txlock=immediate`、maintenance、worktree 和任务行版本。先在锁外做只读重建与主体核实，提交时重新查权限版本和历史水位。在任务库的同一写事务中调用可接收现有 `tx` 的任务创建内核，插入冻结后继、初始输入、前序唯一边、源标记、组快照、请求结果和待派发意图。与 [CreateTask](../internal/infra/storage/sqlite/run_task_creation.go) 共用校验，抽出事务内原语，禁止在回调中再开写事务。事务回滚令两端都不可见。工作树准备使用预留的目标 ID 与已有准入锁，崩溃后按 ID、ref、基线和清单核实，未知效果挂起。

**单机父图。** 工作流库、任务库、[传输请求日志](../internal/infra/storage/sqlite/request.go)是不同 SQLite 文件。父租约和工作流即时写事务保护工作流根及接手意图。执行库先独立持久化封条和证据，返回带节点水位的回执。工作流库同事务更新 checkpoint、图历史、当前 B、组、`superseded_by`、请求回执和待办。执行库按提交决议在 [ReplaceChildGeneration](../internal/infra/storage/sqlite/mirror.go) 事务中核对封条、归档旧合同、绑定新代和 admission manifest。工作流提交前禁止物理替换。传输日志的 `BeginRequest` 和 `FinishRequest` 沿用 [journal](../internal/core/application/journal.go)，中间崩溃按权威意图补结果。不能用物理库的 `queued` 行、父图镜像或传输日志单独启动任务。

**PostgreSQL。** 复用 [请求锁与命令准入](../internal/infra/storage/postgres/authority.go)、[父图事务](../internal/infra/storage/postgres/parent.go)和策略锁。写事务按现有 request advisory lock、排序后的 ID 锁、节点及授权、任务或 workflow、组头、维度键顺序取锁。以 `FOR UPDATE` 核对源、lease owner、fence、控制版本或 epoch、节点 instance 与输入前缀。锁内重验策略、owner、仓库、容量及命令状态。沿用原版本 CAS、`SaveTransition` 的转换校验、槽位、生命周期与审计要求。独立任务同事务写新任务放置、既有 submit 派发命令、唯一边、分组和请求结果。成员在 workflow 行中切换绑定及影响集，复用原成员索引。事务失败全部回滚。禁止先写可认领命令再补继任关系。

SQLite 以权威写锁和 `UPDATE … WHERE version=?` 检查影响行数，PostgreSQL 在现有写事务隔离级别下按固定顺序锁行，唯一约束兜底。首个尚不存在的组在锁住源或 workflow 后插入，冲突后重读。锁冲突或可重试的并发回滚要重新读版本、同意图重试。数据库提交返回未知时先查原回执。锁内只做条件写和已准备的校验，跨库交接步骤使用持久意图及回执。

PG 的独立任务准入应抽取 `AdmitCommand` 的事务内提交逻辑。外层由继任操作持有唯一请求，内层生成既有 submit 命令及 `ClusterCommandDigest`。避免将继任操作直接作为 submit 请求传给原有的 kind 一致性检查。保留 `ato_cluster.tasks`、`commands` 的控制版本、命令次序和 `reserved` 容量语义。节点放置占用和返修预算占用分别记录。

### 4.5 跨主机与跨文件协议

工作流库到执行库、PG 到节点 SQLite、节点日志到任务库都使用下列协议。独立集群任务同时绑定公开 ID、`Placement.LocalTaskID`、`NodeBinding{Cluster,Node,Instance}`、repo、控制 version、owner/lease epoch 和 command digest。成员绑定 `ParentFence` 及第 6 节信息。命令和回执还带 `intent_id, step, effect_id, source_B, target_B, group_id, fence, payload_sha256`。

1. 权威先提交 prepare 意图，冻结源控制写并提高继任栅栏。节点在原 [LockTask、RecordFence 与命令日志](../internal/infra/storage/sqlite/node.go)下核实站点、当前任务行和未决效果。在执行 SQLite 写 `seal(intent, B, revision, watermark, fence, proof_sha)` 和发件记录，再回传。封条在进程重启后仍阻止启动。租约失效、重绑或 STOP 不能单方面解封。
2. 控制端核验来源实例、任务绑定、收据摘要及策略版本，再进入 4.4 的提交点。旧执行库保留封条直至收到与同一意图绑定的终局决定。部署失联时后继保持待应用。若已发布 abort，旧 prepare 晚到必须命中终局记录并拒绝重新封存。
3. 节点只接受当前权威的已提交决定。先按命令和目标读本地 inbox 与任务凭证。沿用 [独立任务 Apply](../internal/controlplane/cluster/node_task.go) 和 [成员 launchChild](../internal/controlplane/cluster/node_parent.go) 的 `ReadCommand → ReserveCommand → RecordPrepared → FinishCommand`。安装、准备与实际外呼各有独立回执。节点本地返写结果后由控制端 CAS 确认。新 lease 可接管核对，旧 effect 身份保持稳定。
4. 节点实例变化后，按原绑定向原实例或其已核实的持久日志查询。另一实例、同名节点、镜像、只读副本以及另一个项目的 SQLite 无权结算、退回占位或声明已停。旧节点的程序没有当前执行许可。找不回原执行证据时走第 7 节人工边界。禁止通过切换节点、复制工作树或重新 submit 获得并行执行权。

### 4.6 已提交目标的安装、启动及命令重放

把逻辑效果、节点命令与一次发出权分开保存。权威和节点按第 4.5 节交换 `effect_command(effect_id, command_id, digest, version, target_B, site, attempt, previous_run, run, epoch, manifest_sha, state, receipt_sha)`。命令 ID 唯一，原命令引用移到该子表。成员另设 `UNIQUE(effect_id, attempt)`。每次实际启动在执行库以 `(command_id, issue_seq)` 唯一绑定同一准备凭证、run、启动令牌摘要和 owner 栅栏。一个效果至多一个开放尝试，已发或未知时禁止签发下一许可。同命令、同载荷重放读原行，异载荷冲突。独立任务的 submit 和继任目标只创建一次。每个成员在同一代次内可能有多条已封存的命令。

**成员。** 按 [QueryChild](../internal/controlplane/cluster/node_parent.go) 持成员锁，核对父栅栏、generation、manifest 和本次 attempt 的确切 journal。首次启动仅当节点为 absent/prepared 且没有新 run，续办仅当仍为原 `resume_from` 且已 settled，并排除其他未决预留和已发效果，才可证明本尝试未发。还须检查第 5.6 节待确认的准备记录。存在本次已准备的新 run 时改按该 run 核实，不能出负回执。对原条目先 `FinishCommand({dispatch_not_issued:true})`，缺行时在仍有效的原栅栏下先留下同命令的终局拒发记录。在原锁内 CAS 关闭该 attempt 的发出权，负证据通过 outbox 送权威。权威收妥原命令摘要和负回执后封存其发出资格。重放须先读负回执，不能把 journal 的 recorded 当成成功启动。

[父图驱动](../internal/core/parent/engine.go)收到负回执后按原判据回到 `reserved` 或 `retry_pending`，按现有启动重试规则决定能否再试。下一次进入 `launching/resuming` 的 checkpoint 事务 CAS 增加 `launch_attempts`，把 [launchCommand](../internal/controlplane/cluster/node_parent.go) 据此算出的新 ID、摘要、前一负回执与同一 effect 关联，才允许发送。若旧回执已证明启动，只补原 run 的观察。未知时保留原命令、槽位和资格。在任何一次准备前重查 epoch、B、源封条和当前允许的命令，迟到的旧尝试只能回读旧终局。

**独立任务。** [保留命令的现有对账](../internal/controlplane/cluster/local_runtime.go)遇到无 run 或仍 launching 会返回未知。为继任 submit 增加按原 intent 的安装恢复分支。发出前在 [LockTask](../internal/infra/storage/sqlite/node.go) 和当前权威栅栏下建立不可重用的安装记录，绑定原站点、目标 ID、placement、spec、base、预期分支及路径、前一 run 和准备 ID。执行库保存写前阶段和完成见证，节点 journal 与效果表用同键取回。扩展 `Apply` 的保留分支及同命令的 `ReconcileStandalone`，先核对当前实例、owner、命令版本、授权和材料，再按下表从第一个未完成点续办。老协议缺少发出门证明时沿用原未知判定。

| 恢复时的持久位置 | 核实和续办 |
| --- | --- |
| 只有 `ReserveCommand` | 原实例持任务锁并排除旧持有者，复核版本、任务库和工作树记录。新协议强制在安装前写意图、在 launch 前写准备与发出栅栏。证实未越过这些位置、无其他命令或 run 且目录与 ref 均未建立时，CAS 接管原保留并续装。仅凭老协议的 reserved 或日志缺页不能宣称未发。 |
| 工作树已建，任务行未建 | 用创建前的安装记录和原仓库锁核对目标、本地 ID、仓库身份、预定路径、Git 登记、分支、HEAD、基线树和干净状态。能唯一归属才补 checkout 见证并沿用该树，调用一次同目标的 `CreateTask`。孤立 ref、部分生成、归属不明或不匹配则阻断，禁止删树重建。 |
| 任务行已建，尚无本次 run | 在创建行的事务写安装键。核对 origin、工作树、spec、reviewer、输入、行版本、queued、无活动执行且安装键相同。跳过 [prepareStandalone](../internal/controlplane/cluster/local_runtime.go) 的首次创建分支，锁定预分配 run ID，继续原 `RunInitial` 的准备。冲突行仍按 ID 碰撞处理。 |
| 已有 run，`RecordPrepared` 或准备确认丢失 | 按第 5.6 节读执行库同准备键和唯一 `run_prepared`，核实绑定及前一 run，补记原 run 并取得权威确认。若仍 `RunLaunching`、尚无启动 reservation、claim、executor 或子进程，且原发出者已被隔离并可证明从未越过启动门，CAS 续同一 run 的第一次启动。不得再次 PrepareRun。 |
| 已进启动或回执丢失 | 回查 [ReserveRunLaunch 与结算](../internal/infra/storage/sqlite/launch.go)、[ReconcileLaunch](../internal/core/runtime/launch.go)、claim、进程及运行终局。已领用或可证已运行则补同 run 的 `FinishCommand` 和权威确认，无需再发。仅原 launcher 可按原条件结算 `EffectNotIssued`。已结算的未发 run 走原失败控制，不重启已结算 run。令牌已保留且效果未证、仅进程消失或日志相互冲突时保留 unknown 和原许可。 |

节点、执行库与权威分别持久化同键进度。发送前把必要准备确认和当前命令资格纳入 `ReserveRunLaunch` 的条件检查，沿用原发出栅栏。对可证未发的独立准备步骤，原命令保持未完成，由当前 owner CAS 封存旧 `issue_seq` 并在原命令下接续缺失步骤。只有原尝试已失去发出权才能递增该序号。已封存的命令或序号永不再开放，未知尝试继续占有资格。第 7 节中“重试”均受上述证据和原启动策略约束。

接管保留命令时，恢复者持原任务锁，按安装键、当前 epoch 与 journal 版本取得唯一续办权。已存在的保留无需再次调用 `ReserveCommand`。发出前的条件写必须匹配该版本。原持有者和旧命令即使迟到也不能取得启动权。

## 5. 预算继承与并发扣减（4.3）

[执行循环](../internal/core/runtime/executor.go)的 `drive` 在同一个 run 内反复进入实现、验证和审阅。一次 run 可以包含多次 `OpenDispatch`，也能只做验证。当前 `prepareExecution` 初始化内存计数，`SaveProgress` 和 `SettleRun` 持久化阶段快照。继任链需要以每个实际动作和权威结果推进预算。准备 run 可以检查资格、绑定账本版本和应用既有的人批额度，不能预扣整轮消费。

### 5.1 首次接手和历史结算位置

1. 在源互斥和节点封条下核实合同、有效 reviewer、原生运行账本、批准问题和执行结果。独立任务从本链首任务开始。成员按父图历史、逻辑键、`run_prepared.generation` 和 admission 逐一指向相应执行记录。对同一节点的当前继任链核对全部有关 run，包括已停止、恢复、留存产品的复验、批准后尚未产出结论的准备记录。处理旧代历史时按当时生效合同和现有工作单边界解释。普通图中其他键、无关重试任务和其他工作单不并入。
2. 每个来源保存 `{B, node_instance, run_id, preparation_event, last_settled_event, last_review_id, verification_cursor, grants_cursor, spec_sha, limits_sha, history_digest}`。将派发开闭、worker 完成事实、检查批、处置事件、最终 verdict、问题答复和阶段快照按 run 内事件顺序回放。不同执行库的事件 ID 仅在原实例内有序，跨源按前后继决定顺序拼接。交叉核对预算计数、自动返修授权及有效上限。保留事件明细和计算版本。
3. `seed(group_id, source_B, watermark_digest)` 在创建事务中一次写入首个账本、历史事件键、已用量、追加凭证、水位和来源摘要。重读历史尾相同才允许提交。有已建组时按组和上次游标向后对账。重试复读已有种子。遇到阶段覆盖且缺少独立的分支回执、清理后缺必要凭据、未决派发、重复但不一致的消耗、缺少授权来源、任一适用维度无法推出或权限不足，暂停接手并给出缺失的来源及区间。不能用 P1-A 当前 `remaining_budget`、`attempt`、事件总数、累计值相加或缺省零作种子。
4. 没有 reviewer 时明确标记该维 `not_applicable`。适用维度只有在流水完整且证实没有相应消费时才可记零。迁移不回填无关历史。后续 run、resume 及同一逻辑节点的新代读取同一 G 的权威水位。executor 用账本初始化，stage 用于展示与交叉验证。

### 5.2 各维记账与资格

令 `M = max(1, worker_contract.max_attempts)`。沿用 [retryTrack](../internal/core/runtime/retry.go)、[验证返修判据](../internal/core/runtime/verification_rework.go) 和 [审阅限制](../internal/core/contract/review_policy.go)。分开维护累计审计数和当前策略使用的有效计数。只有既有规则能够改变计数窗口。切换 agent、task ID、run ID、generation、reviewer 摘要或节点都不构成清零证据。

| 维度及限额 | 权威消费事件 | 结算与继承 |
| --- | --- | --- |
| 执行失败 `execution_failures`，上限 `max_execution_failures=M` | `runWorkerStage` 到达 `WorkerFailed` 分支，每个真实 `worker_dispatch_open` 的最终失败一次 | 关联 `worker_finished`、派发结果、上报状态和实际分支。成功、等待输入、普通阻塞、未发出及原有传输退避不扣执行失败。用尽时沿现有 `WORKER_FAILED` 处理。 |
| 验证失败 `verification_failures`，重试阈值 M | 一次失败检查批次以 `OpenCheckDispatch` 的事件为锚。前置 guardrail 以 `guardrail_violation` 事件为锚。以 `DecideVerification` 核实最终分支 | 按 `checkFailure` 和 `guardrailFailure` 的实际增量。多个失败 criterion 结算一次。遵循 verification-only、结构化宿主环境、批次基础错误的各自条件。成功完整验证按现有 `VerificationFailures = 0` 开启下一段，保留已用流水。换人不能模拟通过。 |
| 审阅返修 `review_rework_rounds` | [SaveReview](../internal/infra/storage/sqlite/proof_reviews.go) 的单审或 [FinishReviewGroup](../internal/infra/storage/sqlite/proof_review_group.go) 的完成组在 `reviews` 落下一份最终 `request_changes` | 自动返修序列每轮扣一次。适用 `initial`、`resume` 中 `verification_only=false` 的最终回执。个人意见、交叉响应、格式重试、未完成组、blocked、approve 均不扣。复验的最终结论照实留档，按原续轮查询排除在可自动返修序列之外。 |
| 单指纹自动返修 | [DecideVerification](../internal/infra/storage/sqlite/verification_disposition.go) 的 `RepairAuthorized` 决策及其处置事件，按 `VerificationIssueKey(criterion_id, normalized_fingerprint)` 去重 | `fingerprint_v1` 对同一实现问题沿用一次自动返修授权。多问题一次裁决，所有键按序加锁，同批同键一次。已用尽、宿主、归因未知分别沿用 `verificationAction`。环境复检保留原绑定与次数。`observe_v1` 只沿原资格累计 `AutoReworks`，不设指纹上限。 |
| 已批准追加轮次 | 绑定原 `ReviewBudgetQuestion`、answer、授权人、原 run/product、批准量及首次应用的准备事件 | [ReviewBudget](../internal/core/task/question.go) 校验，按已批准的有效上限继承。以问题和答复事实至多兑现一次，保留已用及未用的增量。普通输入、建议文本、接手本身都不能增加额度。 |

指纹继承以 [VerificationIssueKey](../internal/core/ports/verification_disposition.go) 的 `criterion_id` 和 `normalized_fingerprint` 两个规范值比较。由原检查或 guardrail 证据重算，保留归因、策略版本与 action。agent、product、任务 ID 和 generation 参与事件身份与来源证明，不能改变指纹的消费域。仅 `fingerprint_v1` 对同键做单次机会的条件更新。观察策略的流水没有该上限。

实现时把 [SQLite reviewContinuation](../internal/infra/storage/sqlite/review_continuation.go) 的证据重放扩展到链。默认上限来自 `EffectiveAutoReviewRounds(max_review_rounds, auto_rework_limit, 0)`。对未决序列，若已用 `u`，绑定的人工答复授权追加 `n`，按原续轮逻辑应用 `GrantedLimit = u + n`，后续从已批准上限减已用量。已应用的授权不得再加一遍。已回答但未应用的授权保留原问题、答复和消耗位置，在第 5.6 节首次合格准备的权威事务中原子认领。未回答、错误绑定、已撤销或被取代的答复不计入已批准量。

按准备事件排序，每个 run 先应用已有授权，再按最终审阅 ID 顺序计 `request_changes`。只有满足原规则的 `approve` 或已核实的独立任务人工修复工单边界才结束原未决序列。以 `repair_source` 中的任务、运行、产物和空代次交叉核验工单边界，普通输入、图材料、继任初始化和 reviewer 变更均不得产生这类记录。续轮重放先用事件所属代次和当时有效配置核对签名，再沿 G 合并未决序列。

例如自动限额为 2，两次最终要求修改后收到 `+3`，有效上限为 5。第三次要求修改后换人，后继还有 2 次。若原审阅人改做作者，仍保存已用 3、上限 5 和授权来源。当前 `reviewContinuation` 会在 reviewer 摘要变化时断开历史。后续要将**额度延续**与**旧结论可用性**分开处理。传入账本中的 `Used` 和 `GrantedLimit`，通过源 B、原配置摘要、run/product 和审阅引用取回允许转交的 findings。旧批准、旧会话和旧产品不能绑定成新审阅的结论。换 reviewer 后再按新配置执行独立审阅。

执行、验证和审阅分别判定。继任链恢复时用组内的有效用量和额度初始化 `retryTrack`。沿用现有验证通过清零、自动返修条件、无进展判断、传输退避和人工决策路径。派发前只核对本动作适用的维度。用尽某一维时，阻止需要该额度的动作，返回原有暂停原因或审阅预算问题。

验证失败按 [checkFailure 和 guardrailFailure](../internal/core/runtime/verification_rework.go) 与 [verificationAction](../internal/infra/storage/sqlite/verification_disposition.go) 的顺序核算。先判检查批本身的 `Failure`，再判 `fingerprint_v1` 下是否有结构化宿主环境诊断，最后处理普通失败。观察策略的同指纹计数用于记录，只有指纹策略用已获授权次数作单键上限。两个策略分别保留原有资格、无进展和复验限制。只有完整验证通过的回执才开启新验证窗口。第 8.3 节 T08 分支表给出逐项增量。

`M` 约束可自动返修的活动窗口。保留产物的合法复验沿现行准入执行。仅供观察的失败、复检结论和既有窗口外的累计审计数保留在 `budget_event`。可返修窗口只在有对应风险时预留，已满时不能用复验申请新的 worker 许可。无上限的审计流水不参与有界维度的条件更新。

### 5.3 唯一键、事务和条件更新

| 表 | 字段、键和校验 |
| --- | --- |
| `budget_group` | `group_id PK, logical_key UNIQUE, head_B, ledger_version, policy_sha, source_cursor, history_sha, reconciliation_state`。头和版本与第 4 节关系同事务维护。 |
| `budget_dimension` | 主键 `(group_id, dimension, qualifier, series)`。一般维度 qualifier 为固定空串，指纹用规范 criterion 与 fingerprint 元组。series 由既有策略的起点事件确定。保存 `cap, consumed, reserved, version, last_event`。数值非负，有上限时加 `CHECK(consumed + reserved <= cap)`。 |
| `budget_event` | `event_key PK, action_key, G, dimension, qualifier, series, B, run_id, attempt, evidence_instance, ref_kind, ref_id, payload_sha, quantity, state, outcome_ref, decision, fence, version`。外键指向成员和维度。动作、维度、限定键和系列组合唯一。另设 `UNIQUE(G, B, run_id, evidence_instance, outcome_ref, dimension, qualifier)`。结算时 `outcome_ref` 必填，按原始回执核验，防止换 ID 复扣。 |
| `budget_grant` | 主键 `(G, source_B, question_id, answer_ref)`，绑定 `series, original_limit, used_at_grant, increment, effective_limit, applied_event, actor`。加 `UNIQUE(G, source_B, question_id)`，应用时 CAS `applied_event IS NULL`，验证同一问题只生效一次。 |

另设 `budget_action(action_key PK, group_id, binding_key, run_id, attempt, stage, intent_ref, payload_sha, permit_id UNIQUE, phase, result_sha, decision, version)`。准入许可与动作记录同事务产生。执行和检查动作可各持占位。审阅的风险归第 5.7 节的整轮行所有，每个外呼动作只引用那行。结果到达后补入终局引用并建立唯一映射。迟到回执不能用新的 product、round 或 owner 重定义消费键。

使用两层标识。派发前持久生成 `action_key`，含权威、G、B、run、attempt、动作类型和不可重复的意图号。消费键为下列规范字段的摘要。非空 `ref` 取执行库实际事件或审阅回执，不能由请求方传入任意随机值。集群同时绑定 public/local ID、节点实例、源事件实例和指令摘要。

```text
event_key = SHA256(canonical([
  group_id, dimension, qualifier, task_id, parent_task_id, child_key, generation,
  run_id, attempt, evidence_instance, ref_kind, ref_id, round
]))
```

执行维用 worker dispatch ID，验证维用 check dispatch ID 或 guardrail event ID，审阅维用单审开轮事件或建组事件与 round。对同轮面板聚合与 `reviews` 行先映射为唯一最终 verdict 引用，结算时填入 `outcome_ref`。指纹维绑定处置的源 dispatch 或 guardrail 及 issue key。追加轮次用问题与批准回执作为引用，带原结算 run。若同一动作涉及多键，按维度及限定键排序并去重，集合摘要随决定持久化。一个事件可在不同维度各产生一次合法记账。

**原子更新。** 锁住组头与预期的 B、run、owner、版本，查重后再作条件更新。以下展示单个有界维度的参数化事务骨架。两库用各自 SQL 占位符，PG 先锁组和所需维度行，SQLite 进入即时写事务。所有条件更新必须恰好命中一行。未命中整笔回滚，重读已有结果或返回额度不足、绑定变化。

```sql
UPDATE budget_dimension
   SET reserved = reserved + :units, version = version + 1
 WHERE group_id = :g AND dimension = :d AND qualifier = :q AND series = :s
   AND version = :v AND :units > 0
   AND consumed + reserved + :units <= cap
```

1. 在同一事务先取 `event_key`。已存在且绑定和 payload 相同则返回已记录的许可或结算结果。载荷、维度集合或真实事件冲突即拒绝并保留冲突证据。以唯一约束防止并发插入。条件更新与 `reserved` 行及动作准入记录一起提交。`fingerprint_v1` 下多指纹有一键不可用时整组拒绝自动返修，保存该次失败的控制端裁决。
2. 按结果计量的失败在结果权威写入时结算。动作开始前对可能触发的最后额度作条件预留，预留代表尚未判定的结果风险。结果确定后以 `WHERE state IN ('reserved','issued','unknown') AND version=? AND payload_sha=?` 比较交换原行，一起改写 `reserved -= units`、`consumed += delta`，其中 `delta` 按第 5.2 节为 0 或 1。正结果的零扣减也有回执。检查所有受影响的非负条件和版本，记录结算后余额及唯一结算证据。拒绝未持有对应意图却要求补一笔扣费的请求。
3. 按授权或派发计的机会，在授权动作的事务先占位。现有 `AutoReworks` 在 `worker_rework` 获准时加一，同事务将其转为已用，并将唯一的返修许可绑定到该决定和下一次合格 worker 意图。实际 `OpenDispatch` 原子认领此许可，重放沿用同一 intent。`fingerprint_v1` 已授权的指纹不会因进程退出、换任务、换代或消息丢失再次获批。授权之外的纯派发占位只有确定未发出才可释放。若要改绑已批准但未派发的许可，执行端须先持久撤销原派发资格并证明从未发出。权威按原处置、输入、产物与返修条件复核，CAS 改绑当前头的合格意图。原许可永久失效，批准流水与用量不变。未知时保留原绑定待对账。
4. 需要多维更新时将判据与事实一起提交。例如一次可修复的检查失败在同一决定中结算验证失败、核实 `failures+1 < M`、按策略核实指纹、写处置和修复许可。`fingerprint_v1` 遇已用尽的指纹则拒绝该次自动授权，当轮已确认的验证失败仍按现有分类入账。预算用尽产生原有 question 或阻塞回执。当前 run 的后续动作和后继创建必须检查所有相关占位已经结算。事务冲突后按同一键及权威游标重放，禁止单独重试计数加法。

最后一次额度的并发示例。执行失败已用 2、上限 3，两个不同 dispatch 同时申请。第一个事务把 `reserved` 从 0 改到 1 并持久化许可，第二个重读后条件不成立。若第一个 worker 真实失败，执行失败已用变为 3，保留回到 0。若成功则消费量仍是 2。若派发结果未知则保留仍为 1，只能对账。对相同动作重放三次，三个调用得到同一个许可及同一份终局，外部效果最多发生一次。

### 5.4 执行循环的写入位置

复用 [LocalRunTx](../internal/core/ports/storage.go)、[VerificationTx](../internal/core/ports/proof.go) 和 [VerificationDispositionTx](../internal/core/ports/verification_disposition.go)。后续给受继任链约束的动作增加 `BudgetBinding{group_id, B, fence, ledger_version, action_key, permit_ref}`。运行时的内存计数从事务返回的新计数刷新。一个 run 内每次循环重走相应动作准入，独立 task 的命令准备、成员的 `PrepareRun` 和检查续接都不能绕过。

| 时点 | SQLite 事务内的证据和约束 | 权威动作 |
| --- | --- | --- |
| `prepareRunWithHandoff`、`run_prepared` | 取第 5.6 节的准备键和原序列，记录 G、链头、来源水位、额度版本及待确认状态。存在其他未决效果时停止 | 按准备回执应用 grant 一次。准备对消费量的增量为 0 |
| [worker](../internal/core/runtime/worker.go) 的 `OpenDispatch` | 原有 owned、attempt 唯一、spec、prompt、input 快照与派发意图共同绑定动作。外呼前核对预算许可与启动见证 | 同事务记录实际派发资格。可能产生 `WorkerFailed` 时保留执行失败结果位置。多次成功派发不会耗尽失败额度 |
| `ResolveDispatch`、`worker_finished`、`runWorkerStage` | 派发效果与最终上报分类分开记录。补持久化规范的 worker 决策和状态，覆盖 STOP 插入、未报告与在 `worker_finished` 后崩溃的窗口 | 已派发只证明动作可能发生。按已核实的最终分支结算执行失败或零增量。缺最终结果则对账 |
| [OpenCheckDispatch、SaveChecks](../internal/infra/storage/sqlite/proof_checks.go) 与 `DecideVerification` | 批次开关与结果绑定同一产品、输入、attempt 和准则。guardrail 在记录违规证据时进入同一决定流程。处置复核真实检查和阶段、按同 run/attempt 回读 | 保留失败结算位置。按当前分支合并验证失败和指纹决定。崩溃在保存检查与处置之间时重放同一批的决定，禁止重跑外部命令来补证 |
| [reviewDispatchRef](../internal/core/runtime/review.go)、`BeginReviewGroup`、`StartReviewMember` | 单审派发或面板建组时锁住该轮可能的返修占位。成员逐个写持久派发引用，校验成员配置、产物、主体、阶段和响应身份 | 面板初审、交叉答复和格式重试映射同一轮。每一外部意图仅可发一次 |
| `SaveReview`、`FinishReviewGroup` | 验证最终 verdict、产品见证、input、配置、单审或面板完整性。写 `reviews` 与 `review_result_recorded` 的同一事务生成结算事实 | 第 5.2 节适用的最终要求修改一次扣一轮。其余终局按第 5.7 节结算。中断小组按原记录核对实际参与和效果，单个成员结果不能结算一轮 |
| [SettleRun](../internal/infra/storage/sqlite/run_settlement.go)、STOP 与 recovery | 关联已持久化的全部动作与回执，核对 owner epoch、阶段和实际结果。STOP 允许已发生动作结算 | 冻结水位，发布结算结果。终态快照不再重复增加已记账失败。未决动作继续冻结交接 |

### 5.5 双库扣减协议

单机独立任务把动作、额度行、事件与结果写在同一个 `Local.write` 事务。对其他拓扑，第 1.1 节所列权威持有唯一可用余额。执行节点保留动作凭证与待确认结果。工作流 SQLite 和 PG 都须提供下面的同一组条件写。对多个阶段在同一进程内直接调用 `Runs`、`Verify` 的情形，在 [Executor](../internal/core/runtime/executor.go) 和[宿主装配](../internal/transport/host/executor.go)注入私有预算端口。由本地主机或已认证的节点主机代理与权威交换许可和回执，执行器只接触本 run 的受限操作。禁止传递数据库凭据给 worker 或让展示服务代扣。

1. **登记待发。** 执行 SQLite 在原 owner 检查和动作意图事务写实际的 dispatch、guardrail 或 review 事件 ID，附 `awaiting_authority` 与 outbox。此次写入只允许向权威申请许可。执行端所有外呼路径要求 `admitted`，旧进程直接读出意图也不能派发。
2. **检查与受理同时提交。** 权威用 `ApplyBudgetEvent` 在组事务中核对节点、B、run、action、版本、有效策略和条件余额，写唯一事件、占位、动作受理和固定的 `permit_id`。未获许可的动作不能发出。回执附预期的执行实例、owner、阶段和一次性动作摘要。PG 在 `FOR UPDATE` 内完成多维判断，SQLite 在即时事务内完成同等操作。两者均以持久动作作为准入的线性化点。
3. **发出。** 执行库在本地 owner 写事务锁住该意图，核对权威栅栏和 STOP，CAS `awaiting_authority → admitted → issuing`，一次性占有发出权。与已有调用前的 `requireRunning`、父图启动及控制检查结合。授权已撤回、状态改变须写未发出见证并封死该 permit 的迟到应用。发出后的 STOP 走现有进程清理。占用发出权后崩溃进入效果对账。
4. **结果与下一步。** 单库把业务回执与账目同事务提交。分库在执行 SQLite 将真实结果、输入、阶段、判定所需证据和 outbox 同事务落盘，标记 `settlement_pending`。权威按相同 policy 和锁定用量验证结果分类，原子落唯一扣减、结果摘要和下一步资格。节点用同键核对并保存权威决定，再推进 runtime。指纹计算读取继承的 issue 账本和权威决定，在节点本地落可复查的 disposition。旧的按 task 加载事件只能作为历史证据。节点不得在结算未确认时再次自动重试、通过任务或发出下一步。
5. **重放。** 权威处于 `reserved` 或 `issued` 时，节点超时记录 unknown 并保留对应风险。只有经栅栏核实的 `EffectNotIssued`，或等价的未发出终局凭证，才可撤销待发占位。送达后有明确非消费结果的，记零结算。超时、丢包、STOP 请求、owner 变更和启动失败提示都不能退款。重放同事件比较 payload，返回原决定。旧节点只能对其未决事件补交可核对的原始事实，不能另开动作或覆盖已结算事件。

许可绑定站点、owner、额度版本、控制版本和 STOP 顺序。节点升到 `issuing` 前须取得权威对该动作的当前确认，权威原子登记 `issued` 并检查最新控制栅栏。已登记的在途效果纳入 STOP 与封存检查。失联时仅可留存已发动作的真实结果或补交凭证。封存先提交则拒绝新效果，动作先登记则在取得结算证明前禁止判定空闲。

例如冻结 `M=3`，同一 run 的第一个 attempt 发生 1 次执行失败，第二个 attempt 执行成功但验证失败，第三个 attempt 验证通过而面板要求修改。累计执行失败 1，验证失败流水 1 且当前连续失败 0，审阅返修 1。在指纹策略下，若第二个 attempt 授权了指纹 F 自动返修，则 F 的机会已用。下一 run 和下一任从这一状态开始。再出现 F 时依旧要走原策略的控制端复核。成功实现、检查通过和单个审阅成员回执不会合成新的“已派发 3 次”限制。

### 5.6 从已答问题到可执行的准备回执

**先验证批准事实。** 源封存时在同一个执行库快照核对 [问题写入](../internal/infra/storage/sqlite/run_settlement.go)、[答复与 occurrence](../internal/infra/storage/sqlite/control.go)、问题种类、授权人、answer 原文和事件、原 B、阻塞 run、原产品、配置及未决序列的最后 verdict。若提问 run 在派发前已耗尽，用其准备时记录的 continuation 反查同一序列。按 `ReviewBudget` 验量，复核授权时的 used 与上限、最新版问题状态及尾部所有应用事件。未决问题按原问答规则处理。已被取代、撤销或错绑的答复不得兑现，有效性或历史应用位置不明则暂停。

把上述证据连同 `series, used_at_grant, answer_ref, answer_sha, increment, applied_event` 写入封存快照和收据。提交时核对收据水位，插入或复读 `budget_grant`，按问题唯一约束排除重复。成员在 [ReplaceChildGeneration](../internal/infra/storage/sqlite/mirror.go) 把旧代 answered 问题标为 superseded **之前**必须已核实上述权威提交和不可变原件。该归档动作保留原批准的效力及应用位置。未归档前就失效的答复不得借归档重新生效。取证时用原站点、执行实例和 G 的序列位置核实原答复。跨库只交换批准事实和摘要，问题正文沿第 3 节的交付范围处理。

**创建资格与实际余额。** 已耗尽时，若同序列有唯一有效且尚未应用的批准，在第 4 节提交点用 `used_at_grant + increment` 试算后继的准备资格，要求水位仍匹配且能覆盖所需动作。提交只绑定 grant 和新链头。已用 2/2、批准追加 3 后直接换人或换代，可创建，账面仍为 2/2，待应用 3，可派发余额 0。已有应用凭证时只读现行上限。缺有效批准时维持原耗尽处置。并发旧 resume 若先取得准备权，接手须等其结算并刷新来源。

**链上的准备入口。** [prepareRunWithHandoff](../internal/infra/storage/sqlite/run_preparation.go) 现从当前 blocked 行及 active run 的 `RunResume` 取答复，`reviewContinuation` 也限同代 resume。已入链者由 `execution_head → G → series → budget_grant` 取来源并核对链上原问题和答复。新独立任务或成员的首次 `RunInitial` 与后续合格 `RunResume` 都能使用这条路径，沿用非 verification-only、有原审阅配置及未决序列的资格。无需伪造本地问题或 resume。继承准备信息增加来源指针、Used、GrantedLimit 和应用键，由 [准备事件解码](../internal/infra/storage/sqlite/run_evidence.go) 和 `prepareExecution` 读取，按已确认的绝对上限初始化。禁止同时把它作为本地 `review_budget` 加数再次应用。跨 B 的 `drive` 使用源系列的计数证明，`ReworkFindings` 仅从第 3 节获准的反馈投影恢复，不得按新 ID 和新 reviewer 去找旧产物或把旧结论带入新审阅。仅继承计数时，`drive` 可接收空反馈列表。旧证据仅供服务端判定资格和无进展。

**事务身份。** 新增 `budget_preparation(prepare_id PK, G, series, grant_key, target_B, run_id, kind, owner_fence, ledger_version, payload_sha, site, prepared_ref, state, decision_sha)`，目标 B、站点、run 唯一。准备键绑定已提交意图或原合法续办、执行站点、G、B、run 与准备参数，重放只读原键。一次 grant 同时仅能绑定一个待证准备。应用键为 `(prepare_id, instance, run_prepared.event_id, event_sha)`。在组锁下按预期头、系列、用量、版本和问题唯一行 CAS 认领，写 `applied_event`、`effective_limit=used_at_grant+increment`、维度 cap、账本版本、决定与应答同事务成功。已应用且同键直接读原决定，异键不得再增。单机独立任务在一次任务 SQLite 写事务中完成准备事件及上述权威更新。`applied_event` 指回这份 `run_prepared` 的全局应用键。给 `(G,source_B,question_id)` 建唯一应用行，核对 `answer_ref` 与封存摘要相等。异 run 只可沿用已应用的绝对上限。

**分库准备顺序。** 权威先在启动意图中分配确定的 run 和准备键，核对 grant 版本并独占准备资格。即使没有待应用 grant，也要复读已有的绝对上限和水位。准备尚未应用额度。拆开现有栅栏回调中相邻的 PrepareRun 和 Launch，保留每段原有的 STOP 与绑定检查。

1. 单机成员在 [WithLocalLaunchFence](../internal/infra/storage/sqlite/parent_launch.go) 中核实父图和该准备意图。集群成员在 [withChild](../internal/controlplane/cluster/node_parent.go) 的 `WithParentFence` 回调内做同一核对，集群独立任务沿 [命令栅栏](../internal/infra/storage/postgres/distributed_fences.go)核实版本。执行 SQLite 同事务落 run、唯一 `run_prepared`、来源 grant 键、准备键、`awaiting_grant` 和 outbox。节点 journal 幂等 `RecordPrepared`。回调只准备，先退出并释放工作流写锁或 PG 行锁。禁止从该回调再次开权威写事务或等待回执。
2. 回调外按原准备键送交已提交的执行库事件。工作流 SQLite 重新进入即时写事务，PG 重新按父行或任务行、组头、grant、维度锁序取锁。验证原准备票据、站点、执行库回执、绑定和 grant 版本，条件认领并写确定结果。权威承认的是原栅栏下已合法准备的事实。此时出现的 STOP 仍阻止启动。不能证明准备事实时保留占用，只有执行端先封死原准备并证明未落库才能撤销待准备资格。
3. 执行库核对同键权威决定并写 `grant_confirmed`、绝对上限及确认版本。将 [本地成员](../internal/core/parent/local.go) 和节点启动移至第二次短栅栏，重读 STOP、lease、B、epoch、run、输入、账本和准备确认。未确认时 `ReserveRunLaunch`、claim 和所有派发均拒绝。独立命令同样在确认后再经 `WithTaskCommandInputs` 同步校验并启动。执行库事务内不得反向等待权威写锁。
4. 准备已落、权威未认领时按原 outbox 和事件补第 2 步。认领已提交但确认丢失时查同一 `applied_event`，照原决定补第 3 步。已准备后停机或 STOP 时先对账这份事实。未发出或没有 verdict 不取消已应用的 grant。下一 run 或下次接手继承同一水位和余额。2/2 加 3 在首次应用后为 2/5，剩 3，第三次最终要求修改后为 3/5，剩 2。中断恢复不再申请原问题，也不增加已用。STOP 可随时落地，换代或再次接手须先核清 `awaiting_grant`。当授权尚未应用且证明从未准备时，撤销的仅是旧票据，原批准继续跟随 G。

### 5.7 一轮审阅和该轮的多次外呼

**一轮一份占位。** 以 `R=(G,series,B,site,run,attempt,round,product,input_sha,config_sha)` 建 `review_round`，另对同一执行、run、attempt、round 加唯一约束并比对全部载荷。单审在首个外呼前持久写开轮事件，面板由 `BeginReviewGroup` 绑定唯一 group ID 和开轮事件。用开轮事件及 R 产生第 5.3 节的轮消费键。自动返修序列按第 5.5 节开轮，检查剩余量并原子写 `open` 和一份占位。最后一轮也只占一次。复验和 verification-only 按原准入开零占位的观察轮。轮凭证只证明轮准入，每次外呼另验许可。

**一次调用一份许可。** 每个 [executeReviewAttempt](../internal/core/runtime/review.go) 都持久化 `(R,group_or_single,member_id,phase,format_attempt,verification_dispatch_open.ref,prompt_sha,predecessor_sha)`，以真实派发事件生成独立 `action_key`。同轮、成员、阶段及格式序号唯一，单审的空成员使用固定的非空槽键。事务先按逻辑槽键取得原 dispatch 或新建唯一事件，绑定同一原意图，禁止先外呼再补事件。权威校验轮仍开放、已持原轮凭证、控制栅栏和前序回执后发一个一次性 permit。这个子动作的 `units=0`，仅登记待发调用，跳过正数占位 SQL。重放同一请求返回同一许可和已知结果，执行端 CAS 发出一次。不同调用不能共用许可。

| 同轮下一步 | 持久前提 |
| --- | --- |
| 单审格式重试 | 上次发出效果已核清，原回执确认为现有可格式重试的 `INVALID_PROTOCOL`。新格式序号、提示摘要和 dispatch ref 绑定原轮及上一失败回执。复用轮占位，另领一次性许可。保留现有 adapter 限制和重试次数。 |
| 面板后续初审 | `StartReviewMember` 校验组、冻结成员、有效成员配置及 initial 槽位。按原顺序核实前一成员已 `SaveReviewMember`，本槽每次尝试另领许可。成员意见不改变轮余额。 |
| 交叉应答及其格式重试 | 同一组全部初审回执已存，锁定各初审摘要、同伴 finding ID、响应人、`ReviewResponse` 阶段和成员配置。按原组逐槽保存，重试同时绑定同一组、阶段、同伴集合和前次无效回执。缺前置结果、身份错位或载荷与获准尝试冲突时拒绝发出。 |

`verification_dispatch_resolved` 仅证明一次调用的派发效果。还须持久化协议校验、退出及只读见证、返回或错误和对应成员状态。同库原子落子动作决定，分库按第 5.5 节确认子回执后才可继续同轮。只在当前 owner、未 STOP、轮仍开放、无其他未决外呼且次序合法时发下一份许可。保留整轮占位直至以下终局，其他轮不能占用它。第 5.3 和 5.5 节的“下一步”在轮内只要求前一子动作结算，进入下一轮、返修或继任必须完成整轮结算。

| 轮的终局或中断 | 权威结果与恢复 |
| --- | --- |
| 有效单审或完整面板 | `SaveReview` 或 `FinishReviewGroup` 验证并保存最终 `reviews` 行。按 R 唯一映射 verdict 行、组和结果事件。执行库同事务写终局与 outbox。权威 CAS 关闭 R，有占位时释放一份，仅第 5.2 节适用的最终 `request_changes` 使 `consumed` 加一。重复聚合、相同回执及重启取回同一决定。 |
| 单审格式耗尽 | 按 `review_failed`、全部尝试终局、无合法 verdict 及执行清理证明封闭外呼入口，写唯一无 verdict 终局，消费 0、释放已持的轮占位。若最后调用已成功而存结论前崩溃，先按原证据补保存或对账。 |
| 面板中断或 STOP | 禁发剩余外呼。核实已发效果及未发见证，按 [FinishReviewGroup](../internal/infra/storage/sqlite/proof_review_group.go) 留 `incomplete`、`review_group_interrupted` 和逐槽终局。STOP 命中单审也先查已存 verdict。所有效果核清且无最终回执、已栅住迟到写入时，关闭 R、消费 0、释放占位。若有效最终回执先提交，仍按该终局结算。 |
| 任一成员效果未知 | 轮和动作转入对账，保留占位，停止同轮推进和接手。迟到回执按原 dispatch、owner 和载荷只补原动作。已中断组不得重开或据成员意见合成最终要求修改。全部核清后才按已证的整轮终局 CAS 结算。 |
| `RunRecheck` 或 `verification_only` | 保留同样的逐次许可、验收证据与中断对账。轮只作观察，自动返修占位及消费均为 0。最终要求修改走原阻塞路径，不进入自动返修序列，不领追加额度或派返修 worker。 |

## 6. 父图、成员绑定和下游重验（4.5）

### 6.1 父图转换

沿用[父子任务的准入与控制](parent-child-tasks.md)、[图修复的版本及影响校验](../internal/core/parent/graph.go)和[父图 checkpoint](../internal/core/parent/state.go)。接手只改变一个逻辑成员的执行绑定。父图拓扑、`depends_on`、deliverables、consumes、并行度、集成节点、final 位置及成员索引保持冻结值。

1. **计算影响。** 在版本一致的 checkpoint 按 `descendants(name)` 取目标、所有传递依赖它的消费者和 `__final__`。记录排序后的 `impact`，列出各节点的键、ID、generation、run、状态、已固定产物、输入、清单、各验收与待办的绑定，列出保留节点。未派发的节点保留明确状态。对旧图修订和依赖顺序计算摘要，连同影响集合并计算 `impact_digest` 供操作者绑定。兄弟同时依赖被换节点时它属于后代集。
2. **复核。** 本地获取 `AcquireParentLease` 并在工作流事务内检查完整 before 文档和控制 epoch。集群沿父图 lease 与 `parentFence` 核对 owner、fence、epoch、STOP、node instance、角色、成员的 generation/run 及 manifest。校验 `expected_graph_revision == len(snapshot.Graph)`、checkpoint 摘要、影响摘要、源产品和手工决策版本。重新检查 `maxGeneration`、工作树清理、冲突、在途决策和图状态。任何陈旧快照回到预览。原有 STOP 优先级和控制 epoch 的变更规则继续适用。
3. **封存。** 在持久意图中冻结影响集新增的派发、复用、派生验收和 final 通知。源必须已结算。遇在途消费者时保留旧 `ChildExecution` 和 STOP 路由。仅对操作者已绑定的影响集，按原控制权限和失效清理协议调用 `StopChild`、回读 `QueryChild` 并核实后代清理，按旧代保存回执。缺少停止授权则返回 blocker，先由有权主体完成持久 STOP。遇 launching、resuming、unknown 先查原命令和真实运行。终局无法确认时冻结受影响路径。若父 STOP、换代或并发变更抢先，按旧绑定核实已发效果并重新取证。
4. **提交。** 在同一权威事务中复用[父图状态转换](../internal/infra/storage/record/parent.go)和 [control.go](../internal/core/parent/control.go) 的历史归档及 `rebuild`。原子追加接手修订，写入撤回集合及交接输入，更新受影响成员的 `graph_revision`。目标和受影响后代 generation 各增加一次，旧 generation、run、manifest、artifact、approval、输入、执行结论和冲突处置完整进入 history。设置 `replace`，清空本代 run、旧重试入口、材料覆盖、固定 attempt、冲突决议、审批候选、重验窗口、集成结果及旧通知。正常转到重建队列，父 STOP 已结算时按下表保持停止，设置新一代的有效合同引用。旧资料可按原代次查阅。

   接手修订只为目标增加一条继任关系。对影响集内已有独立继任链的消费者，按逻辑键排序并锁住各自的组，结算旧代后在同一图事务把各自的 `head_B` 和栅栏推进到对应新代。每组继承自己的合同修订、结算水位和额度。无组成员沿用原重建规则。当前转换不为其新建预算组，图修复和再次重建也须重验已有组头。

5. **启动。** 按原 `resetting → pending`、依赖检查、预留、整合、启动及观察路径推进。旧执行目录清理和新代准入在同一成员锁下核对。父图 STOP 命中时保留原停止语义，恢复只处理当前执行。对未完成清理的成员，原有 `resetting` 占用槽位并持续阻止替换。派发要求旧代清理已被正面核实。

**修订格式。** 给 `GraphRevision` 增设可判别的 `successor` 变体，旧版无该标识的记录继续按原 repair 解码。新修订保存 `{revision, actor, key_hash, source_B, next_B, expected_epoch, parent_spec_sha, previous_revision_sha, before_spec_sha, effective_spec_sha, diff_sha, takeover_source_sha, budget_group, impact_digest, withdrawn, retained}`。只在接手专用转换中允许这项变化。原 `GraphDigest` 仅覆盖键、依赖和放置，换执行者时边摘要可以相同。修订序号和覆盖文档摘要必须推进。

在 [record 的图回放和 GraphAdditions](../internal/infra/storage/record/graph.go)中按序重放授权差异，校验父合同、上一有效合同、原/新 B、修订链摘要、影响集及永久边。旧图修复校验与现有修订及代次边界继续生效。修改 checkpoint 时须保留 `GraphChange`、`SameState`、历史前缀及节点数量检查。PG 的 slot、trace 和 member ownership 与图转换一起写。只有接手专用原语能写继任边和接手修订。普通 `SaveTransition` 对换代成员执行第 6.4 节的组头迁移。

稳定成员 ID 用于查找。既有 resume、answer、accept、resolve、input、recheck 和发布控制先在授权解析时捕获 B 与当前 checkpoint 版本，把它们连同已有期望值写入意图和命令。应用时对原绑定做 CAS。重放读取首次捕获的代次。跨越换代且无法复原原绑定的排队写请求拒绝应用。现有成员查询继续按稳定 ID 读取当前 checkpoint，历史回执按原代次解析。

#### 父 STOP 的提交与解除

[stop 与 cleanup](../internal/core/parent/control.go) 可把父状态结算到 `stopped` 并保留 `Stop=true`。[图修复](../internal/core/parent/graph.go) 与 `GraphAdditions` 当前都拒绝 STOP 下追加修订。普通 resume 会把有 run 的 stopped 成员送到 `retry_pending`，图中只有 pending 时又找不到恢复对象。为此分别设计**提交接手**和**显式恢复**两处转换。

| 首先提交的事实 | 权威转换 | 持久结果和下一步 |
| --- | --- | --- |
| 父未 STOP，A 为已结算 blocked | 按第 6.1 节核实空闲和控制条件，提交到新 B，置 `resetting`。 | 清理后转 pending，按依赖重新准入。 |
| 意图基于 epoch E，父 STOP 抢先提交 | STOP 提升控制 epoch，同锁将未提交旧意图标废，写 abort 决定及撤销 outbox。旧 CAS 和旧图修订均失效。 | 保留父停止。按原封条键收齐注销或未签发证明再释放互斥，迟到封存回执按终止决定撤销。未收齐前只准清理和对账。旧请求重放读原终局。结算后重新预览并以新请求授权。 |
| STOP 已结算，A 仍为该次被停的源代 | 仅 `CommitTakeover` 可在 `before.Stop=after.Stop=true`、父前后均为 stopped、控制 epoch 同值、A.state=stopped 且源 run 已结算时追加一个 successor 修订。按新快照提交边、组和换代，写 `held_successor(intent,revision,epoch,impact,new_bindings,cleanup_refs)`。 | 新代无 run，持久暂停。保留父 STOP 和停止时间，禁止启动、分配启动许可和恢复旧 run。已核实清理的成员可记为带暂停标记的 pending，其他成员保留清理引用。 |
| 接手先提交，父 STOP 命中 `resetting` 或其清理后的 pending | 父 STOP 封锁新代派发、推进 epoch，并给已提交影响集写同一暂停标记。保留边、新组头、旧代清理引用和已提交修订。扩展 STOP 路由，从换代前归档取执行上下文，按旧 B 的历史合同、run、目录和清单走 StopChild 与清理查询。 | STOP 驱动只将已清理的 `resetting` 写成带暂停标记的 `pending`。旧效果有疑问则保留清理占位和 stopping。旧代、后代及在途效果全部核清后才记父 stopped。清理结果没有新代启动权。 |

**两库共用的窄校验。** 在 [Transition](../internal/infra/storage/record/parent_store.go)、`DecodeTransition`、`GraphAdditions` 间显式传递仅由权威接手提交构造的已核实决定。原 `GraphRepair` 继续执行 `before.Stop` 拒绝规则。对停止中的例外，只在上表第三行的前后状态、源结算、无在途和无未清后代均可证时放行。要求原图修改所需的父 owner 身份，叠加第 2.1 节父及成员控制、影响集控制和提交授权。复查 before 全文、旧 B/run、epoch、修订前缀、代次上界、影响集、允许差异和封存证明。要求 `GraphChange=true` 且恰增一个 successor，禁止同笔 repair、清 STOP 或恢复原 run。SQLite 在 [saveTransition](../internal/infra/storage/sqlite/parent.go) 的父租约与工作流即时事务内核验。PG 在 [SaveTransition](../internal/infra/storage/postgres/parent.go) 的放置预解码和锁后复验传同一决定，取允许核对 STOP 的父栅栏，锁后重验 lease、slot 和当前 epoch。两库均走第 4.4 节的提交点。在停止例外中只采纳 `rebuild` 的节点和历史变化，覆盖其 queued 输出，父保持 stopped 并落暂停标记。

满足停止例外时 PG 借现有父控制命令的 claim 路径取得有效 lease，只有该命令未决才可因接手唤起 stopped 父行，回调保持禁止派发。

**单独解除。** 在 [prepareControl 与 resume](../internal/core/parent/control.go) 通用遍历前检查暂停标记。只有另一次具备父控制权、符合原作用域的显式 `CommandResume` 可以解停。请求绑定最新父 ID、STOP epoch、图修订和 checkpoint 摘要、暂停意图及影响集新 B、各自 run（含空值）、manifest、组头版本与清理水位。SQLite 持父租约，PG 持父 lease 和控制命令锁，在各自权威事务内重验权限、父 stopped、旧代空闲、暂停记录匹配和当前栅栏。清理仍在进行则等 STOP 驱动完成后重读。自动恢复、接手回执、旧成员恢复与旧父命令均无权解停。为本地控制日志和集群控制 payload 同步扩展暂停绑定。先校验命令自身的 epoch，再按 `ResumeMatches` 校验本次请求的绑定，任何旧记录均不得按当前任务 ID 重取预期值。

即使图中只有无 run 的新 `pending` 成员和待启动消费者，匹配暂停记录的父 resume 也满足 `found`。保留新节点 pending，清除暂停标记，父置 queued，写幂等控制回执，沿 [checkpoint.save(clearStop=true)](../internal/core/parent/state.go) 和两库 STOP CAS 一次清 STOP 并把控制 epoch 从本次解除前的 E 推进到 E+1。其余可恢复成员按原授权范围处理。对已替代源跳过 `rebuild` 与 `retry_pending`，整个过程无旧代试运行。恢复后按新 epoch 与新 B 重建命令，逐项重验依赖与额度。重放旧请求只读历史决定，旧 epoch 或旧 B 派发在权威和执行库两端均失去资格。

### 6.2 既有成员派发如何取得新合同

| 现有位置 | 后续实现的绑定要求 |
| --- | --- |
| `parent.load`、`checkpoint.execution`、`parent.Execution` | 各端从同一父定义和**已提交的修订序列**推导目标的当前有效合同。校验目标、身份及合同变更，再应用当前 manifest 上的 `contract.RebaseTask`。历史代次用对应的旧覆盖。节点镜像、集群远端、集成及重准入须能重建完全相同的 `Frozen.Digest`。 |
| [本地 PrepareRun、LaunchChild](../internal/core/parent/local.go)、[重准入](../internal/core/parent/readmission.go) | 保留 `StableTaskID(parent, child_key)`，正代次 checkout 用 `StableTaskID(parent, "execution/"+child_key+"/"+generation)` 的现有规则。核实旧工作树路径、派生合同、清单及当前 generation。禁止把旧代现存的 manifest 当成新代缺失清单去补录。 |
| [remote](../internal/controlplane/cluster/remote.go)、[node_parent](../internal/controlplane/cluster/node_parent.go) | 保留 `ParentFence{ParentID,ChildName,Owner,Fence,ControlEpoch,Generation,RunID,ManifestSHA}`。接手关联命令经版本化 payload 再绑定 graph revision、当前 B、派生 spec、预算版本和 intent。原 `launchCommand` 的命令摘要、journal 及节点镜像也要覆盖新增字段。节点按当前 snapshot 重新构造 execution，旧命令即使 run 曾为空也会因代次或摘要冲突而拒绝。 |
| `NodeRepository`、镜像、集成站点及执行站点 | 单独核对 `cluster_id,node_id,instance_id,repo_alias,repo_key` 以及站点职责、冻结能力、任务映射、放置和 grant。执行和集成分居两地时通过现有 bundle 身份验证与受控传输，集成机只负责它获准的效果。仅执行数据库持有适用 B 的实际启动凭证。 |
| `SaveTransition`、`AppendParentInput`、决策、清理、通知和命令回执 | 控制请求核对当前 epoch、lease、generation、run、manifest、输入和产物。使用原 CAS 和决策收据，拒绝旧 owner 的后到回执。只有历史日志保留旧事件。排队命令在应用侧重验，不能根据稳定 ID 自动补上新代。 |

授权差异只对目标成员的新执行合同生效。历史代次、兄弟、消费者与 final 继续读取各自的冻结配置。若执行者仍占用本成员的独立审阅位置，必须在同一接手意图中明确替换并独立授权。若其他冻结验收位置会让新作者自审其产物，或无法证明独立性，拒绝本次创建。该意图没有变更其他节点合同的权限。

### 6.3 合同正文、图回放与异站点镜像

**可独立回放的正文。** 在父 checkpoint 的每条 `successor` 修订内嵌版本化 `contract_change`，随 `graph_revisions` 一并持久化。正文含规范的授权字段差异及新值、原先有效的 reviewer 覆盖和配置正文、目标新冻结成员模板与有效 reviewer 正文、身份及权限决定的受保护引用。原模板取上一有效版本。摘要覆盖原/新 reviewer、合同版本、actor、修订序号、前后 B、上一修订摘要、授权决定与 `takeover_source_sha`。交接内容、凭据及私有授权原件留在原权威。父文档明细按 [GraphRevision](../internal/core/ports/team.go) 的稳定键归档。节点可见部分只含实际执行需要的冻结数据和摘要，审核引用按原权限解析。

提交在同一事务按 `(parent,revision)` 唯一保存正文摘要和链尾，将 `execution_contract[next_B]` 的规范模板、差异和前后主体引用及 `successor_link(predecessor=source_B, superseded_by=next_B, intent_id)` 与此修订绑定。正文引用不可变边键，边保存修订号和正文摘要。按 B 记录 `(effective_revision, contract_sha, reviewer_sha, manifest_sha, execution_sha)`。尚未整合的代次先登记模板引用，整合后一次绑定派生执行摘要。历史 B 和原父合同各留原件。

**权威读写次序。**

1. 在 [SQLite](../internal/infra/storage/sqlite/parent.go) 和 [PostgreSQL](../internal/infra/storage/postgres/parent.go) 同一读快照取父原文和预期摘要、checkpoint 中的完整修订序列、权威链尾和历史代次引用。先以 [ReadFrozenParent](../internal/core/contract/parent.go) 验父原文的规范摘要和仓库放置。PG 的 JSONB 和 SQLite 文本都按同一 canonical codec 核验。无修订的原始父定义从版本 0 派生。对原修复历史逐条按原规范算前缀摘要，将首个接手修订的 previous 绑定到已验证的旧前缀。以后每笔修复和接手都更新同一修订链尾。
2. [DecodeParent](../internal/infra/storage/record/parent.go) 以已核实的父原文建立初始定义。扩展 `readGraph` 从传入文档逐条取正文，校验连续 revision、前缀链、稳定成员 ID、前后代次、旧模板及 reviewer、diff、actor 和修订摘要。按第 2.3 节允许路径重放并逐字段比较新正文，按冻结成员仓库由 [Frozen](../internal/infra/storage/record/spec.go) 和 codec 重新解析、规范化、核对 agent、有效 reviewer 和合同摘要后才更新派生 `Definition.Children`。保留原父定义、`SpecDoc/SpecDigest`。纯解码只读显式输入，不查当前任务行或工作树。对旧版 repair 先按原规则验证已有回执和 `GraphDigest`，再把修复操作作用于当时派生的成员列表。新旧修订均使用规范序列化，原有历史前缀不可重排。
3. 权威读出前用同快照的永久边、执行合同及已提交链尾核对回放结果。写路径 `DecodeTransition` 对 before 和候选 after 使用同一权威父原件和各自 checkpoint 分别回放。逐项比对旧前缀。唯一新增 successor 正文取已封存的授权计划，核对本事务待写的边、合同及授权差异。校验 `GraphAdditions`、换代映射后才允许提交。父行、正文、永久边、合同、历史引用和链尾同时提交或一起回滚。普通保存从已提交链复读。对比时以版本化文档摘要和规范后的字段为准。追加前从权威行锁下重读 G、目标合同及链尾，校验决定与正文各自的 intent 一致。
4. A 最初为 W0/R0。修订 r1 让 R0 接手、R1 审阅，r2 再让 R1 接手、R2 审阅。以 r1 的有效合同校验 r2 的 before。后续普通 repair 在 r2 的有效定义上调用 `RepairGraph`，A 保留 R1/R2，新增修复成员按原规则从该时点的目标派生。每次换代都归档 `B → (effective_revision, template_sha, reviewer_sha, manifest)`。普通重建即使不追加修订也留映射。历史清理、证据和旧 run 读取自身版本，新代按最新适用版本派生。最后由 [checkpoint.execution](../internal/core/parent/state.go) 按该代自己的基线和输入树 `RebaseTask`，核对派生摘要。

**站点落地。** 节点在 `FenceParent/WithParentFence` 下从权威快照取得原父规范字节、权威摘要、含内嵌修订的 checkpoint、已提交链尾、所涉 B 和历史版本索引。命令摘要绑定父 ID、实例、revision、链尾、目标版本和 manifest。集成端与执行端各自接收获准的回放材料，按相同链验证合同及历史依赖，随本地镜像同事务保存原父文档、授权修订正文、索引、命令引用及投影摘要。重启后可独立复读。镜像仍按原规则剔除输入、私有交接和通知队列。实际派发还须取得当前权威栅栏。

[SaveClusterMirror](../internal/infra/storage/sqlite/mirror.go) 改写仓库前，先以权威原件重算 `parent_spec_sha` 并核对修订链与 `bindings`、实例和站点实际仓库。再仅用该站点冻结的 root/key 重写父文档对应字段，单算 `mirror_spec_sha`。持久保存两种摘要、站点和精确投影规则。镜像重开时先从留存权威原件验证来源、父摘要和修订，再重新投影并核对本地文档与摘要。镜像的 `DecodeParent` 显式接收已验证的权威基文与修订，图回放和依赖清单用权威父摘要，镜像行校验用本地摘要。派生成员以冻结执行站点仓库和同一 manifest 重定位，核对 `Frozen.Digest` 与 reviewer 摘要。[重准入](../internal/core/parent/readmission.go) 再核对派生合同、当前任务行、执行仓库与工作树。集成端另核自身放置，不得用集成端路径重写执行者合同。镜像保存及读取先走权威回放再走投影校验，`Prepare` 不得用重写前的原始成员集合覆盖回放结果。

缺正文、前缀被改、摘要冲突、修订断链、未知变体、历史版本缺失或镜像投影无法复算时拒绝准入，保留损坏位置。禁止回退原作者、当前镜像行或从摘要猜配置。回放只核验历史授权事实。当前准入仍须按第 2 节重验授权和实际主体。

### 6.4 普通重建同样推进已有链头

[resume 与 rebuild](../internal/core/parent/control.go) 和 [graphRepair](../internal/core/parent/graph.go) 都能改变 generation。把迁移放进两库共用的 `SaveTransition` 事务原语。取解码前后全图节点的代次差集，校验每项旧 B、历史前缀、影响集和新代恰好加一。用 `(parent_id,before_checkpoint_sha,control_key,impact_sha)` 唯一标识该批，逐项对 `(old_B,new_B)` 再建唯一约束。普通 resume 可在没有新增 GraphRevision 时换代。同代重试或重新观察同一个 pin 没有代次差，沿用组头。以下 `execution_head.binding_key` 与 `budget_group.head_B` 均指向当前 B。

1. **冻结。** 对每个已入链的变化键建立受原控制请求约束的冻结记录。保留旧 B、run、manifest、fence 和清理路由，禁止新许可。活动许可先停发，撤销已证未发的许可，已发动作按原键和旧账本水位结算。需 STOP 时按原控制权限处理。结果未知、活动进程、待确认准备、未关审阅轮或返修许可去向不清时，保留冻结与占位，按第 5 节对账。任一组未核清时整批不能提交换代。受理 resume 或图修复时先持久化影响集和原控制键，跨执行站点的清理走锁外步骤。最终保存只接收已封存的结算证明，过期的 owner、lease 或图快照不得补写代次。
2. **锁定和迁移。** SQLite 进入工作流即时写事务。PG 按第 4.4 节先锁父和相关站点，再按逻辑键排序锁所有已入链的目标、消费者及各自的组和维度。重算影响集，比对 checkpoint、冻结记录、控制版本、结算见证与 head_B。旧 run 必须已结算。按每个键 CAS 推进 `execution_head.binding_key`、`budget_group.head_B`、版本和派发 fence，归档旧合同，给新 B 写 `execution_contract` 和第 6.3 节的有效模板引用。保留原组 G、源水位、批准应用位置、指纹、各维用量与余额。图、历史、清理待办与控制回执同事务更新。只有实际换人的目标写继任边。普通 resume、repair 和上游重建都不增边或重放 grant。
3. **放行。** A 从 1 代普通重建为 2 代时，A 与每个已入链的消费者都取各自的历史、有效合同和原组。新修复键按原初始准入。独立兄弟无代次差、无额度写。执行库核对旧代清理回执与旧封条，安装当前代合同、清单、栅栏和组版本。核实 `resetting → pending` 完成、无 STOP、依赖与新基线齐全后才发新许可。旧命令和结果只能完成原键对账或历史补录，不得修改新组头、新运行状态、额度决定或验收。已结算的旧键重放只读首笔结算，未决旧动作使第 1 步不成立。
4. **回滚和重放。** 任一 CAS、约束或保存失败即回滚整笔图事务。原图和各组头仍在旧代，真实旧账结算保留。按控制键读权威结果，已提交则只补节点安装与回执。未提交且快照仍有效才按原计划重试，失效则记录撤销并按第 4 节清理冻结。恢复时逐项核对 `checkpoint.generation == execution_head.binding_key.generation == budget_group.head_B.generation` 及合同引用、水位和栅栏。失配拒绝派发，禁止另建组或单独前移某一头。

### 6.5 两种产物处理严格分开

| 权威观察 | checkpoint 和后续动作 |
| --- | --- |
| 已固定的**同一代、同一运行、同一产品**暂不可读 | 沿用 [revalidation.go](../internal/core/parent/revalidation.go) 的 `unconfirmed`。保留 pin、原 manifest、approval 与首次/末次原因，按原传输规则退避或等待显式复查。后代保留 `dependency_hold`，依赖尚未验证时禁止发布、放行消费者和宣布完成。查询超时、导出报错、单独的 `PRODUCT_CHANGED` 字符串均不足以撤销 pin。恢复后仅在完整原绑定匹配时结束观察。观察次数不消费 worker 预算。 |
| 现役绑定上**确认发生了产物变化** | 按 [observeCurrent](../internal/core/parent/engine.go) 的运行、基线、attempt、产品见证或已验证的导出差异确认。用 `invalidate` 撤销目标和受影响后代的旧可用性。读不到变化的具体绑定时保留未知，禁止将未确认当成改变。 |
| 经授权的继任切换 | 明确提交的新代次已经改变执行绑定。切换当笔就封锁旧代验收、物料与通知，按第 6.1 节保留历史和清理。新代实际产物就绪后再核定新依赖。即便碰巧 commit 或 tree 相同，新 generation/run 也不能继承旧批准。 |

**依赖清单。** 每个受影响节点重新走 `checkpoint.plan`、`DependencyGate`、`dependenciesCurrent` 与[执行侧清单核验](../internal/core/runtime/dependency.go)。依赖须在本轮已重新观察且处于 passed。按冻结依赖顺序重建每一项的 `node, task_id, generation, run_id, product_id, commit, tree, input_revision, input_material_sha256` 和适用的 bundle ID、站点、摘要。核对 parent spec、图修订、初始基线、实际整合 base、input_tree、冲突决议与 `manifest.Digest`。缺少当前输入覆盖、依赖证明、正确 bundle 或顺序一致性时阻止准入。预演缓存随输入变动标过期。重新整合使用真实 [MergeDependencies](../internal/core/gitops/workflow.go) 顺序，不能由 pair 或有序预演的缓存替代。

**验收和 final。** 每个必要消费者重新建立输入快照、生成产物并执行其冻结检查与审阅。重新计算 `AcceptanceBinding{ProductID,RunID,Generation,InputSHA256}`、手工标准、证据摘要和 decision occurrence。输入摘要绑定对应 integration manifest，另外验证任务输入前缀。旧 receipt、旧复验结果和旧成员回报只进入历史。调用 `CheckAcceptanceBinding` 前后各核一次，拒绝旧 epoch、失配的 run/产品/输入及过期的人工确认。

所有依赖均已按当前绑定验证后重新整合，绑定新 final generation、集成树和输入清单，以原 `FinalDefinition` 的 verification-only 路径重做冻结检查、配置的独立审阅及必要人工验收。必须校验 final 输出树与新整合树一致。禁止用旧 final 的 `RecheckFinalLocal`、checks-only 或已有批准替代新 final。父图只在 `complete` 再次核对所有当前绑定后记录当前 product 和对应通知。已发出的历史通知保留审计，旧投递重放不得宣告新图完成。

对正在重验的旧 pin，只有已核实的 `snapshotDifference.confirms` 或产品绑定完整的导出差异才能走产物变化分支。读证恢复后沿用原 pin 的前提包括生产者、run、generation、输入、基线、产物、commit、tree 和适用的 bundle 一致。观察失败次数写在成员自己的 `revalidation`，重启和换租约后保留。新代一律走首次准入和重新观察。

例子中 `A → C → D` 与独立 B 共同进入 final。A 接手时影响集为 A、C、D、final。B 用原代次重读产物、输入和依赖，证明一致才保留。C 用 A 的新清单重建，D 用 C 的新清单重建，final 用新 A/C/D 和已核实的 B 重融并重验。B 的预算、审批和运行不会因 A 的代次变化被扣除。B 的读证若暂时失败，final 等待 B 的原 pin 复查。

## 7. 失败恢复与不可恢复边界（4.4）

恢复者先按 `request_id` 解析权威意图和创建决定，再按 `effect_id` 核查目标站点原始日志、任务行、实际 run、派发和结果水位。恢复操作沿原控制循环、命令日志和持久观察推进。新增意图状态只管理接手事务的交付。任何第二次外呼都要有首个效果未发出的权威证明，且重新满足原派发条件。

| 中断点或冲突 | 要重读的事实 | 恢复动作与禁止越过的边界 |
| --- | --- | --- |
| 点击 STOP 后仍有运行、清理中、停止答复丢失 | STOP 标志、目标 run、结算相位、进程身份、后代、未决 launch/dispatch | 重读停止记录并走现有停止清理，等实际结算和空闲后刷新来源。禁止从“已受理”直接转继任。 |
| `EXECUTION_UNKNOWN`、`DISPATCH_UNKNOWN`、输入交付未知、review bridge 未关 | launch intent、命令与 node journal、进程出生身份、adapter 效果、输入接收、review 清理和预算事件 | 先核对同一效果。只按已存在的人工 recovery 能力记录可验证结论。旧运行未证明停妥时不创建或重派。 |
| 预览后恢复、补入材料、reviewer 变化、产物漂移、换节点或换代 | 权威 revision、`event_watermark`、当前 run、实例、声明与实际输入、产品、图影响 | 撤销未提交意图。源仍可走既有授权流程。重新读取和授权，拒绝原参数强行套用到新快照。 |
| 准备后主机退出、部分封条落地、答复迟到 | 原意图、封条清单及每个已发步骤的终局回执 | 续同意图补核查。确证未提交时依权威撤销决定清理。无法证实某节点有无封条则持续互斥。 |
| 权威提交前崩溃、锁超时或 PG 死锁回滚 | 先查唯一请求、源边和组快照，再读已提交阶段 | 查到提交转后续对账。仅已确认回滚且版本仍匹配的步骤可按原键重试。老意图若已被 STOP、撤权或输入变化撤销则终止。 |
| 权威已提交但结果丢失、生成工作树或准备失败 | 请求结果、唯一 `superseded_by`、组版本、后继 ID、命令和 checkout 见证 | 补写传输日志，重放待办至同一目标。若权限被收回则停在新端。即使新端尚未启动也不能恢复旧端或改发第二个继任。 |
| 节点已准备、启动响应丢失、owner/lease 切换 | `ReadCommand`、`PreviousRunID`、`RecordPrepared`、`ReserveRunLaunch`、claim、进程与 `FinishCommand` | `applied` 且绑定相同即复用同 run。确定未发出按原协议重试。疑似已发保留槽和原资格，记录未知。新 owner 先对账，旧 owner 的在线写全部失败。 |
| 额度占位后崩溃、确认已发但未收到结果 | 动作行、派发 intent、执行许可、`ResolveDispatch` 或验证退出凭证、worker 终局、检查或审阅终局 | 证实未发才撤销待发保留，确认结果才按原分类结算。数据库中尚无成功回执、调用超时或租约到期均不足以回收。 |
| 结果已落执行库而权威未确认，或权威已扣但确认丢失 | 同键 outcome 摘要、outbox、入站回执、额度前后版本 | 重放同键结算或补 ack。冲突事实隔离，同键或多通道重复回执保持一次效果。已支出的人工额度、已授权返修和已发生的失败不能靠取消请求回滚。 |
| 暂不可见的固定产物、在途下游、旧 final 答复迟到 | 当前图文档、成员和运行绑定、原清理目标、证据和人工批准快照 | 按第 6 节复读原 pin 或结算旧代清理。代次已失效的成功、接受、导出和通知只作历史记录。 |
| 预算、身份、输入或来源无法证明，账本摘要冲突，原节点日志不可恢复 | 保留最后可信水位、缺失区间、实例、决策及操作摘要 | 限制为只读核查、既有安全停止和具备权限的对账。明确列出人工需补的原始见证。事实不可重建时保持阻塞，禁止清零、猜测余额、伪造未发出证明或人工勾选放行。 |

**人工边界。** 将故障分成可自动重读、须经原有人审决策和缺乏可核实事实三种。可确定的序列化冲突、重复消息和已提交回执缺失复读原记录。需追加审阅额度、STOP 或执行恢复时由对应权限的主体给出绑定决定。未知效果、丢失账本、主体不可比、缺失证明链及相互矛盾的终局如无法用原始凭证消解，标记不可自动恢复，继续拒绝执行。运行台给出原操作标识、缺失证明类型和已授权的对账位置。对账完成后按原 intent 复查源版本和决议，任何新业务授权另走当前权限验证。

## 8. SQLite 与 PostgreSQL 验收矩阵

以下是后续实现的可复现场景和断言。共享判据函数与同一组合同、事件序列、故障位置和预期账目。测试须同时断言持久行、业务事件、运行绑定、实际 provider 调用数、审阅及验收回执，避免只比对操作返回码。本文档关的四条命令列在末尾。

**双库夹具。** SQLite 使用隔离文件、WAL、两个独立连接和独立请求日志。DAG 跑真实分开的工作流库和执行库。PG 用隔离临时实例、两个独立连接及真实 lease/command/slot，执行主机使用各自独立的节点日志和任务 SQLite。给两个执行站点相同的局部任务名、event ID、attempt、fingerprint，使用不同 node/instance 和仓库授权。先以 barrier 同时释放竞争事务，固定一次 A 先得锁和一次 B 先得锁。以相同请求和乱序回执重放，杀进程后关闭连接、重开库及驱动核对结果。外呼由本地可观测的测试适配器记录，禁止连接真实节点或用户仓库。

| 编号及对应合同 | 安排和故障注入 | SQLite 与 PostgreSQL 必须共同满足的断言 |
| --- | --- | --- |
| T01 · 4.1 | 本地、集群各用只读、control 缺 repo、缺 placement、执行主体撤权、目标实例漂移、仅项目分享和完整授权调用 | 各缺项拒绝，完整授权才可继续。预览、复制、仅建议和拒绝均不产生边、运行或扣减 |
| T02 · 4.1 | 原单审 R 接手，分别省略替换、分两次操作、缺 maintain、同主体别名、新单审 S 与合规同请求 | 前四种失败。最后只提交一份 `agent + reviewer` 差异，接手者 R 与新审阅者独立，旧配置可复读 |
| T03 · 4.1 | 面板成员接手、交叉应答、同 provider 不同身份、不同模型同账号、未完成组、作者只有 dispatch、实际派发时身份漂移 | 校验所有实际槽位与链上产物作者。身份未知阻止创建，派发漂移阻止外呼，部分或旧审阅不满足新代验收 |
| T04 · 4.1 | 分别篡改 scope、authorization、acceptance argv、保护路径、max_attempts、审阅上限、清单、成员 ID、allowed_kinds、设计文档摘要及继承权限 | 每组逐字段拒绝，原合同与图定义摘要不变。允许的差异可按原合同及授权回放得到精确新摘要 |
| T05 · 4.2 | 对比历史 run、生产者与复验 run、无产物明确原因、尾树 unknown、输入追加、删改引用、图或事件水位变更、伪造复制文本 | 绑定正确的当前来源才能封存。能证明无产物时记录原因。未知、错绑、过期和越权均拒绝，首轮获准引用各一次。逐派发比对见第 8.1 节 |
| T06 · 4.3 | 同 run 多 attempt，跨 run 两次继任，包含 transport 退避、真实 worker 失败、检查失败、真正通过、环境复检、面板结论 | 按第 5.2 节逐事件断言每维有效余额和累计。以 M=3 成功调度含更多成功动作的序列，证明没有 run 预扣或总派发上限 |
| T07 · 4.3 | 多次准备但无 verdict，单审与面板一次 `request_changes`，交叉答复、格式重试、`+3` 重放、换 reviewer 和换任务 | 已用 2、追加 3、再用 1 后余 2。每轮仅最终要求修改扣一次，每条批准至多应用一次。未批准或旧问题不扩额。按第 8.2 节对比原准备与直接换人 |
| T08 · 4.3 | `observe_v1` 与 `fingerprint_v1` 分开验证同一键跨任务、同指纹不同 criterion、多指纹部分耗尽、未知归因、宿主、批次错误和复验，逐项重放 | 按第 8.3 节分支分别核对验证失败、指纹授权、实际许可数和最终决定 |
| T09 · 4.3 | 两连接竞争最后一个执行、验证或整轮审阅额度。单键最后机会限 `fingerprint_v1`。相同请求键、不同动作键、相同及冲突载荷分别运行 | 有界维度不超额。相同事件返回同决定，异载荷冲突。所有水位满足 `consumed + reserved <= cap`。分开统计失败结算与获准调用，轮内及指纹断言见第 8.2、8.3 节 |
| T10 · 4.3 | 同一父图的 A、B 都命中指纹 F，A1→A2→A3，B 单独运行。再用另一父图同键、同仓独立任务、另一实例相同 event ID | A 链共用一组。B 的余额和事件游标独立，其他父图及独立任务互不影响。错误节点、错误执行库、过期 instance 的操作均失败 |
| T11 · 4.3 | 旧库有多 run、停止后丢阶段但保留最终审阅、先授权后崩溃、历史超出展示窗口、删去关键回执或授权来源 | 完整原始证据只初始化一次。无法反推时不建边，报告缺口。无关旧任务无新增业务记录，第二次接手沿用第一次水位 |
| T12 · 4.4 | 相同 `request_id` 并发、同键异参、不同键竞争、创建对 resume/自动恢复、STOP 对创建、旧版本控制重放 | 至多一个后继，受理后的重放返回相同 B 和决定。旧任务 `superseded_by` 可查，旧代无新启动。resume 抢先时来源检查失效 |
| T13 · 4.4 | STOP 已受理但子进程仍活、launch 只有保留、`EXECUTION_UNKNOWN`、`DISPATCH_UNKNOWN`、原生输入或桥接未知、清理失败 | 未知时零创建、零重复外呼。证明已停且完整结算后按新快照接手。父 STOP 与换代双顺序按第 8.4 节核对。调度租约失效不释放任何未决额度或许可 |
| T14 · 4.3、4.4 | 在写 intent、封条、业务 COMMIT、日志 Reserve/Prepared、占位、issuing、节点结果、权威扣减及返回回执的前后分别断电或丢响应 | 复启优先查相同决定，未提交保持原关系，提交后同目标向前恢复。未发出证据可释放占位，已发出凭原结果结算，未知冻结。迟到和重复结算不增加第二笔。按第 8.2、8.5 节核对追加授权、审阅和两类启动 |
| T15 · 4.4 | 旧节点失联、主库短断、另一站点复制本地 ID、变更实例、旧 owner 与新 owner 同时对账、STOP 与 permit 竞态 | 唯一原始效果可核实才推进。旧主不可发新效果。新站点未经绑定不得代报成功。失联期间本地镜像无权单独批新预算或重启 |
| T16 · 4.5 | 父图 A→C→D、B、final。并发图修复、父 STOP、过期 lease、旧 generation 命令和旧人工批准，C 已有独立继任链 | revision、epoch、generation、run、manifest 每项单独变更都能拒绝旧写。稳定成员 ID 可解析，新 checkout 与 admission 匹配，generation 只推进一次。C 沿用自己的组，B 的组头和余额不动。按第 8.4、8.6 节核对 STOP、合同和组头 |
| T17 · 4.5 | 先给固定 A 注入节点超时和无绑定的导出失败，再恢复同一 pin。第二组换为已证明的产物差异及继任换代 | 第一组保留验收与代次，观察次数与 worker 预算独立。第二组使目标、C、D、final 失效，清空旧产品与批准。B 须复核原绑定才可继续 |
| T18 · 4.5 | 下游运行中、旧 STOP 未决、迟到通过、同树新 run、错序依赖、旧 bundle、旧 final 检查与手工验收重放 | 旧进程清理完前没有冲突派发。迟到回执无法授予新代通过。新 manifest 覆盖全部依赖与输入，重跑必要节点及 final，最终只采纳新集成产物的完整凭证 |

每次竞争后，按 `predecessor` 聚合边数并断言最大值为 1。按 G、维度、限定键和策略窗口重放事件，核对已用、保留、批准水位和每个唯一键的原始凭证。将可执行的 run 与命令日志、已申请的启动和外部执行见证逐项比对，排查决定提交前已发的后继动作、提交后新增的前序动作或重复领取的自动返修许可。

### 8.1 T05 · 按实际派发核对交接

给 A 固定同一个 `StableTaskID`，保留零代的 blocker K、失败检查 F、审阅 R、产物 P 和差异 D。只批准转交 K。给足提示空间，拦截 worker 实际收到的完整 prompt，读取同派发的 `worker_handoff.facts`、delta、`ContextAssembly`、输入快照和持久 dispatch。按第 3.4 节的独立期望投影复算 `facts_sha256`、各 item 的 ref/digest、字节数和 `PromptSHA`。

| 固定位置 | 逐项断言 |
| --- | --- |
| A 零代仅交付获准阻塞 | 有效任务前缀原序一致，受控输入只交付 K 一次。未选项的正文、事件 ID、引用或派生摘要均不进入提示和持久装配记录。 |
| A 正一代首轮自动 handoff 能读到旧检查 | 在 `ReplaceChildGeneration` 后让同 ID 的 Runs/Events 同时返回上述旧事实。必需输入、重复选择和可选 handoff 同时命中 K，首轮合并后恰有一份 K。提示、`worker_handoff`、`handoff_delta` 和装配清单均无 F/R/P/D 的值、指针及其摘要。 |
| 恢复与重试 | 恢复的必需 handoff 引用本代执行及本次准许材料。同 run 第二次 attempt 有实际上一尝试反馈时，核对其 dispatch 和反馈摘要，只保留本代反馈与获准 K。逐次核对提示及持久摘要，旧代 F/R/P/D 在两条路径中均为零项。 |
| 再接手与下游重建 | 核对相同 ID 的前缀原件，下一代和重新建立的消费者未选前次附件时，自动装配及受控输入均不带 K，原任务有效输入仍按原作用域交付。 |

### 8.2 T07、T09、T14 · 追加授权、最后一轮和多次外呼

| 用例与切点 | 共同断言 |
| --- | --- |
| T07 原任务已准备 | 已用 2/2、批准追加 3 后由原任务准备。见一份来源问题、一处 applied、上限 5、余额 3。无 verdict 的准备重放及随后接手仍为 2/5。再一次适用的最终要求修改后为 3/5，余 2。 |
| T07 直接换任务或成员换代 | 已用 2/2、原问题批准 3，省去旧 resume。创建后上限 2、待用 3、零派发，归档前原答复可验。新 ID 的 `RunInitial` 与稳定 ID 的新代 `RunInitial` 分别验证，首个合格准备确认后为 2/5，余 3。没有 verdict 就停或再次换人仍余 3。错误绑定或事前失效的答复不扩额。 |
| T14 追加授权断电 | 上两行分别在准备事件落盘、权威认领和节点确认处断电或丢 ack。独立库与分开的工作流/执行 SQLite、PG/节点 SQLite 逐一读回。未确认时外呼 0。按同一准备键和事件补确认，应用键、额度变动及准备事件各一次，最终上限 5、已用 2、可用 3。无栅栏嵌套取锁。 |
| T07 最后一轮单审 | 仅剩 1。一次单审完成与单审格式重试都只占一轮。每次实际外呼有不同派发 ref 和许可。终局要求修改后占位 1→0、消费 1。格式耗尽且效果核清为 0，保留归零。 |
| T07 最后一轮交叉面板 | 仅剩 1。固定逐个初审、交叉应答和应答格式重试，核对每次外呼的组、槽、阶段、前序摘要和不同许可。中间一直 reserved=1，完整组最终要求修改及重复聚合合计扣 1。复验和 verification-only 另断言自动返修消费为 0。 |
| T09 最后一轮竞争 | 用上述单审、面板及格式重试争最后一轮，两个不同 R 只有一个开轮成功，获准轮内所有合格调用都能取得自己的许可。重放原外呼不增加执行次数。占位总峰值为 1，终局消费至多一次。 |
| T14 轮内中断 | 在单审格式耗尽、面板中断、STOP 及回执确认处断电。效果均核清且无最终 verdict 时占位 1→0、消费 0。成员效果未知时保留 1，迟到回执只核原动作，按原轮终局一次释放。已存终局重放不重扣。 |

### 8.3 T08、T09 · 按冻结验证策略对账

取 `M=4`、初始验证失败为 0、无进展限制未触发。保证除表内条件外均具备原自动返修资格。对照 [验证分支](../internal/core/runtime/verification_rework.go) 与 [处置记录](../internal/infra/storage/sqlite/verification_disposition.go)，分别读失败账、实际 `worker_rework` 授权和各键 `AutoReworks`。所有重放按原处置凭证返回。表中次数为该场景增量。

| 策略与固定事实 | 验证失败增量 | 返修授权及去向 |
| --- | --- | --- |
| `fingerprint_v1`，同一实现问题键 F 跨任务重复失败两批 | +2 | 同一 G 的第一批授权 1，第二批 0，`controller_review/fingerprint_rework_consumed`。F 已用 1。不同 criterion 的相同指纹独立。多键中一个已尽则没有任何新授权。 |
| `observe_v1`，同键 F 连续两批失败 | +2 | 两次结算后分别是 1 和 2，都小于 4，授权 2，同键 `AutoReworks` 观察值 2。无单指纹额度拒绝。 |
| `observe_v1`，未知归因的普通失败 | +1 | 沿用 eligible 和无进展判据。本夹具授权 1，未知归因本身不拦截。 |
| `fingerprint_v1`，未知非宿主失败 | +1 | 授权 0，`controller_review/diagnosis_required`。 |
| `fingerprint_v1`，结构化宿主错误 | 0 | 授权 0，`host_recheck`，保留原产物和宿主复检记录。 |
| `fingerprint_v1`，同批宿主与其他失败 | 0 | 只要含符合 `ExitCode == -1` 与环境码的宿主诊断，整批优先走环境分支，授权 0，其他键也不消费。 |
| 检查批 `checks.Failure` | 0 | 记录批次证据和验证决定，返回原错误，授权 0。 |
| verification-only 的 guardrail 违规 | 0 | 走 guardrail 原阻塞流程，授权 0。 |
| verification-only 的普通检查失败 | +1 | 保存失败，授权 0，不授权自动返修。 |
| T09 并发争单键最后机会，仅 `fingerprint_v1` | 两个不同的已证普通失败批各 +1，同批重放共 +1 | 不同批争 F 的自动返修共授权 1，F 消费 1，另一批走原控制端。分别重放胜、负两批，各自的失败均只记一次，授权分别为 1 和 0。观察策略只按已有资格竞争，不建指纹上限。 |

### 8.4 T13、T16 · 父 STOP 和成员启动

T13 核对源及空闲，T16 用同一组事务轨迹重放图、恢复命令和节点派发。以 A 为唯一可启动成员，其余是尚未满足依赖的消费者，分别在工作流即时写锁和集群父行锁前设 barrier。

| 固定顺序 | 断言 |
| --- | --- |
| A blocked，父图未停 | 创建成功且图推进一次，旧 B 被封，完成清理后仅当前代可启动。 |
| STOP 先提交，再接手 | 在旧封条已签发时提交 STOP。旧意图 CAS 失败，零边，撤销回执收齐后原互斥释放，迟到 prepare 不再封存。停妥后以仍为 stopped 的 A 原代重新预览并授权，见一条边、一个图修订、父 Stop=true、原停止 epoch 不变。重放旧命令和接手请求，旧代 retry_pending 与新旧代启动次数均为 0。 |
| 接手先提交，STOP 命中 resetting | 一条边已存。STOP 清理指向历史 B，确认旧代清理后新代 pending、父 stopped、暂停记录持久化。关库重开，只有 pending 也能以绑定正确的授权父 resume 解停一次，epoch 加一，两种顺序均只启动当前代一次。重放原启动、旧 resume 及旧代命令均不能启动旧代。 |

### 8.5 T14 · 分开核对同目标的安装与真实启动

每次中断都重放原提交、原命令及迟到回执。对照站点命令表、安装记录、工作树、task、run、启动见证与外部适配器计数。最终都只有一条继任边和一个目标 B。

| 中断位置 | 断言 |
| --- | --- |
| 独立 submit 仅保留、树已创建尚无行、已有行尚无 run | 每一处分别断电。用原命令和预分配目标续办。核实树后补行或复用匹配行，不再首次提交。可确证未发时恢复结束后一个 checkout、一行、一份准备、实际启动一次。 |
| 独立任务 run 已有，准备回写或启动确认丢失 | `RecordPrepared` 丢失按同 run 补记。未过启动门才可补第一次发出。已 claim 的原执行补回执，总启动一次。效果未知保留原资格，恢复期间额外启动零次。 |
| 成员首个命令收到成功确认 | 按同一 command 和 attempt 重放取得原 run，命令映射一条，实际启动一次。 |
| 成员取得未发出证明后再次启动 | 首命令封存负回执，首尝试启动 0。父图保存递增后的 `launch_attempts` 和新命令映射，二者同 effect、同代不同 ID。旧包迟到无发出权，下一次实际启动 1，总计 1。若未发出证据不成立，原资格保持未决，新增尝试 0。 |

### 8.6 T16 · 回放合同和推进预算组

| 固定对照 | 权威和节点断言 |
| --- | --- |
| 原父定义 | 关闭并重开工作流 SQLite 和 PG，核实原始定义可派发，零代按原清单重定位，原作者、审阅者及执行摘要与基线一致。 |
| 同成员连续两次同时换作者和审阅者，再普通修复 | 按第 6.3 节在工作流 SQLite 和 PG 重开，再在集群中给执行和集成站点分别设置各自的 root/key，依次持久化镜像、重开并重准入。核对权威和本地两种父摘要、代次历史的 W0/R0、R0/R1、R1/R2、修复后 R1/R2，以及基于该代 manifest 重定位后的执行合同与 reviewer 摘要。缺正文、摘要错或链断均拒绝准入，实际启动 0。 |
| A 继任一次 | A 0→1，checkpoint、执行头、组头均在 1 代，唯一永久边。记录 A、已入链消费者及独立 B 的各维水位、余额、配置和 fence。 |
| 继任后普通恢复重建、普通图修复重建 | 分别从上一行开始，走原合法 resume 触发 rebuild 和普通 repair。验证 A 1→2，图、执行头、组头同时到 2，合同引用绑定 2 代，原 G、消耗和批准水位相同，恰有一条历史继任边。B 各维不变。 |
| 上游普通重建，多个消费者已入链 | 让 C、D 各有独立组，冻结、清理并按旧键结算。未知时整批无换代，清理确认前零新派发。令任一组更新回滚，重开验证全图和各组仍在旧代。按原控制键重放只推进一次，C、D 各沿用原 G、合同及结算后的余额，兄弟 B 栅栏和余额不变。迟到旧许可与结算不能改写新代。 |

### 8.7 门禁与结果

独立审阅按 `successor_design_verify` 对照第 1 节到第 7 节与 T01–T18，记录每项结论、相应条文、反例及预期持久结果。若授权、主体独立性、历史用量、旧端互斥、成员绑定或 final 证据链缺少可验证的依据，标出缺失字段和矩阵编号，阻断执行关。后续实现按[开发与测试说明](development.md)在隔离夹具执行双库测试，保留事务前后行、请求键、效果键、预算水位、派发见证和故障注入回执。缺少任一库的实测回执时，该门禁保持待验。

本次设计关的文件和仓库检查在检出根目录执行。

```sh
test -s docs/successor-task-design.md
sh scripts/check_core_dependencies.sh
node scripts/check_tracked_artifacts.mjs
node scripts/check_doc_links.mjs
```
