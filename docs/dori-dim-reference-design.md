# ATO 任务编排与交付功能设计（Dori、Dim、SoduWork、SudoWork、Ruflo、OpenPals、CCG Workflow、Agent Teams AI 与 Linger）

状态为设计提案。2026-12-06 的参考基线为 Dori `9c3b095`、Dim Rust alpha `6ee758ad`、SoduWork `405c26cf` 和 ATO `f644a85c`。Dim 仅作设计参考，其 crate 和用例用于核对行为，ADR 与功能目录用于理解设计取舍。SoduWork 以公开 Hub、Runner 和适配器实现为依据；其桌面产品与 ATO 的对照限于静态源码。验收场景用于后续实施。[SoduWork 基线][sw] · [Dori 基线](https://github.com/sisyphuslabs/dori-superagent/tree/9c3b0958400a7ec0a1e019ce7d5e0d58a4401703) · [Dim 基线][dim] · [ATO 基线][ato]

本次另参考用户指定的 `sudoprivacy/sudowork`（下文写作 **SudoWork**），与上文 **SoduWork**（`mdiri-ai/SoduWork`）分别引用。Team 协作、托管任务及文件分享按开发快照 `039fe8d` 的源码分析；发行标签 `v0.2.20` 仅作版本定位。下文的 ATO 交付顺序和验收场景均为提案。[SudoWork 源码快照][sudo-base] · [发行版本清单][sudo-release]

动态分工、项目经验与运行回看另参考 Ruflo `c61201eb`。§1 说明主控怎样确定本次职责，§4 说明怎样比较退修前后的运行，§7 定义 ATO 自有项目经验，§8 列出实施依赖与验收。Ruflo 的角色定义、工作流和控制台是设计参考；项目经验由 ATO 自身登记、查询和交付。[Ruflo 角色示例][ruflo-roles] · [工作流入口][ruflo-workflows] · [运行比较][ruflo-compare]

2026-12-07 按 OpenPals `main@a0343cc8` 与 ATO `416af406` 静态核对并发派发、并行修改范围和断线后的任务观测。§2.4 列出可在 ATO 工作台及现有 Go 接口上实现的改进。当时 OpenPals 最近的发行版为 `v0.2.9`，源码引用固定到所读提交。[OpenPals 快照][op-base] · [发行页](https://github.com/chishan-ai/openpals/releases/tag/v0.2.9)

**部署依赖。** 角色分工、项目经验、任务回读和看板沿用 ATO 自身的接口与存储。单机使用 SQLite，集群使用 PostgreSQL；实际派发复用节点上已配置的执行端及其所需的模型服务或登录态。本文引用的编排项目仅提供设计依据。

外部服务随具体功能启用。聊天投递需要相应平台的机器人及授权，语音转写需要已配置的转写服务；主动取项需要外部控制器及其事件来源。远端发布与核验使用获授权的 Git 远端、代码托管平台、CI、制品库或其他目标。外部 hook 调用配置的程序或服务，主动模型探测使用节点获准的模型接口。只做本地报告和经验复用时，走 ATO 的本地交付路径。

2026-12-07 增补 CCG Workflow 对照。上游取 `main` 的 `310c23c8`（包版本 3.7.6），本次 ATO 对照取 `416af406`。§1.6 区分由模型遵循的策略模板、实际执行的 Hook、Go wrapper 与 DSH 插件。本次依据为静态源码与契约。[CCG 快照][ccg-base] · [包版本][ccg-package]

2026-12-07 补充 Linger 对照。§7.4 按 Linger `92989ff6` 与 ATO `416af406` 的源码、文档及测试用例比较，§8 给出实施顺序。Linger 的许可证是附有托管服务和前端标识等条件的修改版 Apache 2.0。这里采用设计思路，由 ATO 自行实现。[Linger 快照][linger-base] · [许可原文][linger-license]

## 产品目标和用户路径

用户在原线程要求“修复登录失败，合并到 main 后告诉我”。主控据此记录仓库、目标分支、交付方式和完成条件。用户可以在同一线程补充复现步骤；两个并行修复各自绑定任务，即使先后顺序变化，回复也能回到正确对象。工作台同时显示谁在处理、哪项验收已通过、哪个外部动作仍待核实、下一步由谁负责。

这条路径有三个可独立询问的事实。**任务验收**回答哪个 run 的哪个产物满足冻结规格；**交付核验**回答远端何时包含哪份代码或制品；**收尾**回答哪些工作树、引用和通知已经处理。三项分别记录、分别恢复。发布失败时，可以只续办发布。用户只要求一份本地分析报告时，读到通过检查的报告即可结束。

Dori 的 harness 提供 lead、lane、duty、backlog 与 PR 合并机制，Dori mode 提供聊天、工作日志与完成信号。Dim 提供同一会话中的调查分支、阶段工作流、完成评估和事件续读。SoduWork 从团队需求、经办人和交付版本组织验收，提供逐项证据和可导出的交付摘要。SudoWork 的成员邮箱、双向依赖和制品详情补足了子任务之间的交接视图。这些机制在 ATO 汇合到同一条执行链：来源系统接收请求，主控冻结任务，执行节点交付产物，独立验收者核对结果，获授权的发布者核实远端。[Harness](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/README.md#how-the-harness-works) · [Dori mode 操作契约](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/SKILL.md)

| 承担方 | 已有事实与写入口 | 本设计增加的职责 |
|---|---|---|
| 原主控、获授权的外部适配器 | 从原请求派发，执行获准的外部操作，可登记事项交付结果 | 整理 brief、认领 backlog、核验远端、保留可重放的收尾记录 |
| ATO 单机、集群及执行节点 | 冻结 spec、DAG、绑定 run 和产物、独立检查、人工决定、STOP 和恢复 | 扩充现有证据展示、启动诊断、主机容量和受控交接 |
| worker 内部协作者与 evaluator | 当前 attempt 持有调查分支、阶段会话、后台命令和评估意见 | 提供有来源的活动、阶段结果和返修建议，由 ATO 在相应层级登记产物与验收 |
| 渠道接收器和通知消费者 | 验证发送者、维护会话关联、消费路由和 outbox | 每任务状态卡、平台能力映射、入站编辑与多媒体材料 |
| 工作台、CLI、MCP | 通过任务 ID 查询 surface、trace、inbox、工件和事项 | 呈现同一组事实及责任方，提供待对账、受阻和已交付的筛选视图 |

以“完成后在原线程通知我”为例，四次确认对应四种业务身份。这样在重启或渠道切换后，控制端可以精确续办剩下的一步。

| 需要确认的事实 | 回读依据 | 允许继续的动作 |
|---|---|---|
| 补充说明进入了哪次执行 | task ID、run、各接收者的材料快照，以及产物或审阅回执的覆盖范围 | 仅对尚未覆盖的材料安排后续处理 |
| 哪份成果通过了验收 | run、产物、检查事件，人工项另带 occurrence，父任务取最终 checkpoint | 按原授权启动本地交付或发布 |
| 远端是否已接收成果 | 发布操作键、已验证提交、目标 ref 及实测的远端提交 | 对账后处理剩余资源 |
| 结果已到达渠道的哪一步 | 授权路由、delivery/attempt、平台消息 ID、最后可证实的一跳 | 确认对应投递或保留待核对状态 |

现有接口分别见[任务表面](task-surface.md)、[外部调度与交付](trigger-vcs.md)、[通知路由与 outbox](go/board-notifications.md)、[宿主验收](host-validation-handoff.md)。

### Agent Teams AI 的团队交接与代码审阅

2026-12-07 对照了 `777genius/agent-teams-ai` 的 `main@94ab220c` 与 ATO 本地 `416af406`。Agent Teams AI 的桌面端让用户向团队 lead 交代目标，成员可跨团队传递问题、在看板上交接并审阅代码。Dori 的 lead 分工说明谁负责交付，Dim 的阶段会话可定位一次调查。借鉴 Agent Teams AI，ATO 可以进一步说明指定成员收到哪条消息，以及审阅者能看清这次交付的哪些改动。以下依据固定提交的源码和用例，未运行桌面端或模型会话。[Agent Teams AI 产品说明][atai-readme] · [ATO 任务协作](task-collaboration.md)

| 用户要判断什么 | Agent Teams AI 如何处理 | ATO 已有依据与拟议改动 |
|---|---|---|
| 交接给哪位成员，对方接到了吗？ | 跨团队消息携带 `messageId`、会话及回复关联、目标成员和任务引用。普通发送写入目标 inbox，在线转发尽力而为。要求 `requireRuntimeDelivery` 时另取目标运行时回执，并将确认时间写入 outbox。以稳定标识重试可查回该回执。[发送与重放][atai-send] · [重启与错误收件人的用例][atai-dedupe] | §1.2 的输入已有修订与摘要。建议在交接详情将源消息关联到目标 task、接收者、实际 run 和输入修订，分别展示已入账、原生端已确认、产物已覆盖。相同正文发给两个成员可各自结算。同一会话的后续要求使用新的消息标识。批处理端仅能证明已提供材料时，原生接收显示未知。[ATO 输入回执](task-collaboration.md) |
| 卡在依赖、执行，还是审阅？ | 依赖边可展开阻塞方与被阻塞方。停滞策略分别检查执行者和 reviewer 的活动，审阅分支要求本轮开始审阅的证据。评论分类会区分“准备开始”和提到具体文件的进展，属于文本推断。[依赖边详情][atai-edge] · [停滞判定][atai-stall] · [评论分类][atai-touch] | 建议从 §1.5 的依赖边打开上游产物和下游等待项，在 §4.1 卡面给出最近证据的来源，例如“上游已交付，待父 checkpoint 登记”或“审阅已开始，暂无新回执”。成员自述列入活动记录。调度读取父 checkpoint，Observer 按执行节点采样判断是否静默。[父任务进度](go/parent-progress-and-validation.md) · [Observer 策略](observer-execution-policy.md) |
| 谁负责最后批准？ | 支持 Agent 批准、人工批准及 lead 签核后由人工批准。团队可覆盖全局默认，策略解析会标明来源。[审阅策略][atai-policy] | 建议在 §1.2 派发预览中按本次规格列出适用的宿主检查、独立 reviewer、人工验收及责任方。任务受理后按冻结规格显示还缺哪份回执。团队模板后来改了，旧任务仍指向原规格及对应的决定实例。[团队合同](go/team-workflow.md) · [人工决定回执](go/decision-receipts.md) |
| 这些改动能审到什么粒度？ | 变更记录有完整性和归属诊断。已知无改动、仍在执行且未见编辑、摘要有文件但缺少详情会得到不同提示。桌面端支持逐块驳回，提供上下文哈希时先匹配变更块，再在文件锁内核对当前内容。[差异可审阅性][atai-diff] · [逐块驳回][atai-apply] | ATO 工作台已支持按 run/attempt 选差异、按产物和 SHA-256 绑定行评、批量提交退修提案。建议在 §5 的文件列表上方增加覆盖摘要，例如“3 个变更文件，2 个可逐行审阅，1 个二进制文件”。缺整份快照时显示采集原因，完整且内容相同才显示零改动。修改经现有退修入口产生新候选，旧证据继续可读。[ATO 差异读取](../internal/transport/host/attempt_diff.go) · [工作台行评](../internal/transport/http/workbench_delivery.js) · [产物与行锚点校验](../internal/application/team_native.go) |

## 1. 请求、路由与待办

**1.1 请求转 brief。** 主控先判断用户是在询问、补充已有任务，还是授权新工作。状态查询直接读 surface；回复已绑定线程时显式选择当前 task、输入修订或 question occurrence；新任务才 validate/submit。brief 记录原请求引用、目标、交付物、适用仓库/节点、约束、成功信号、停止条件、未决问题。把执行要求映射进现有 spec，把渠道出处和发布要求记入主控交付计划。无法区分两个候选任务时，在原线程列出任务名与 ID 供选择。Dori 的 Placement 枚举服务于其产品，ATO 改用已经授权的仓库、节点及普通工作区。[Dori brief 校验](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/src/placement.ts) · [ATO 任务工作区](go/task-workspaces.md)

**1.2 主控分工与输入路由。** 项目已有只读 reviewer、worker 和原主控。默认由原主控汇总对用户说话；子任务的问题带回父任务及成员 ID。补充材料先落输入台账，再按节点的 live-input 能力和目标 run 递交，分别展示已保存修订、本次派发选取的输入前缀、已提供、原生端确认及产物已覆盖。Dim 的 Queue 与 Steer 在此映射为排队和受支持的在途转向。替代、撤回都生成新修订。STOP 期间追加输入保留 STOP；协议已确认但产物只覆盖旧修订时，新输入仍显示待处理。[Dim 输入恢复][input] · [ATO 输入契约](task-collaboration.md)

已发出的材料遇到回执丢失，先对账；忙碌且不支持实时输入的 worker 在既有续办入口读取。复用同一上下文要求任务绑定和身份均匹配，同仓库存在空闲 agent 只构成候选提示。[Dori 收件箱](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/src/inbox.ts) · [ATO 输入证据](task-surface.md#输入证据)

**用户只给目标时的动态分工。** 主控根据本次交付物、授权和项目约定形成普通任务规格，ATO 校验并冻结它。简单任务可直接交给一名 worker；要求独立复核时设置 reviewer 和具体 checklist；可分离的交付物及其依赖明确时，用现有父子 DAG。已有 reviewer 的任务命中一条历史经验，往往只需补一个检查项。临时职责写进 scope、checklist 或分工的 `deliverable`。反复使用的方法由项目维护为 Agent 指令或固定修订的 Skill，多个 provider 可引用同一修订。项目经验和 Skill 按内容修订，独立于 ATO 软件发版。首版无需维护内置职业目录。具名职责及专业人员之间的委派可参考 Raven、PentAGI；项目资源与授权沿用 ATO 的团队接口。[团队合同](go/team-workflow.md) · [Raven 登记与派发](raven-reference/raven-source.md) · [PentAGI 专业分工](pentagi-reference/source.md) · [Ruflo 角色文件][ruflo-roles]

**可复用派发模板与选择理由。** 在现有任务模板上提供“实现＋独立审阅”“并行变更＋集成验收”等可选起点，展开成普通 spec，预览每个成员的目标、Agent/Skill 修订、交付物、依赖、节点能力和验收项。用户点名的执行者与分工优先。项目事项已有审阅配置时，可只给 `role: reviewer` 让 ATO 从获准的可用 Agent 中选择；整个 `agents` 列表省略时沿用原规格。预览分别说明主控为何安排这项职责、服务端按哪些授权与能力选定该 Agent，明确候选落选原因。受理前重查授权、能力与容量，记录实际选择。缺少合格审阅者时报告具体缺口，目标或验收有实质歧义时再向用户确认。本次职责在受理时冻结。同合同返修走既有退修或重建，必要时按已有协议插入同合同、同节点的修复子项。若要改交付范围、验收条件或冻结的执行节点，首版按新规格取得授权，提交关联的新任务，分别保留两份合同与结果。[分工与冻结实现](../internal/application/team_placement.go) · [ATO 任务模板](go/task-workspaces.md) · [Ruflo 工作流入口][ruflo-workflows]

**1.3 外部待办与低频巡检。** 在外部控制器维护小型待办表，每项含来源事件 ID、仓库、brief 修订、优先级、创建时间、决策实例、派发请求键和结果 task ID。来源可为人工入列或已配置仓库中带指定标签的 GitHub issue。周期到达时先对账已受理请求、已关闭来源和在途任务，再按优先级、年龄和稳定 ID 选取有授权且依赖已满足的项。轮询和 webhook 将同一事项归到同一业务键，例如平台实例、仓库稳定 ID、issue ID 和本次获准派发的实例。控制器对该键唯一认领，冻结首次请求正文与派发键，记录各渠道观察 ID 及 brief 修订。调用 tasks 或 issue dispatch 后若响应丢失，以原键和原正文对账。受理后按来源编辑修订去重，任务仍可接收材料时走现有输入入口；已结案的任务保留来源关联，再次派工须有新的派发实例。每轮有容量上限，阻塞项单列。来源关闭且尚未派发时撤出候选；已运行的任务按自身控制协议处理。人工问题按发生实例只提示一次。控制器暂停时保存游标与认领记录。ATO 内部 DAG 继续负责已提交任务的依赖。[Dori 小时循环](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/docs/hourly-loop.md) · [ATO 触发边界](trigger-vcs.md)

SudoWork 的 CronBusyGuard 在进程内跟踪会话是否正在处理消息。外部巡检可据此推迟向忙碌会话送提醒；重启后按 task/run、原请求键和未结回执重新核对。会话空闲只影响提醒时机，真正派工仍需通过节点准入和任务租约。[SudoWork 定时任务忙闲判断][sudo-cron]

**1.4 调查分支、阶段与独立子任务。** 临时分头阅读实现与测试时，Dim 可从同一 Session 的指定事件开调查分支，各自压缩上下文并共用工作区。ATO 将现有执行端返回的调查结果按来源归入同一 attempt，需要隔离修改、冻结下游依赖、独立授权或验收时才声明 ATO 子任务。Dim Workflow 将脚本、参数与各阶段会话交由调用方持有。ATO 借鉴其阶段划分，由主控在提交前把已知依赖写入现有 DAG。父任务详情依次关联委派意图、子 run 启动、产物到达和父 checkpoint 登记。最后一项决定下游何时放行。旧代次迟到的产物留在历史。阶段会话结束后，仍可按 task/run 回查产物。[Dim 调查分支][branch] · [Workflow][workflow] · [阶段恢复用例][workflow-test] · [异步协作][collab] · [ATO 父子合同](parent-child-tasks.md) · [父任务进度](go/parent-progress-and-validation.md)

SoduWork 将协作分在三个层次。Harness 自行管理对话内子 Agent；插件工作流可以为不同工序指定执行者和复核者；Hub 将独立需求派给不同经办人或 Runner。ATO 可在 brief 写明经办人、预期交付版本与验收者；需要分步交账时，将有独立产物和依赖的工序映射到既有冻结 DAG。一次 prompt 内的分头调查由当前 provider 负责结算。桌面会话、办公插件及会话内切换 Harness 的交互由外部产品承载。[SoduWork 协作层次][sw] · [ATO 团队与交接](go/team-workflow.md)

外部时间窗口、IM 和 CI 事件按 §1.3 分别保存业务键与渠道事件 ID。对多个投递目标分别记账，来源已受理、任务已启动和通知已送达都有各自的回执。发送前中断可以从持久意图继续，发送后确认丢失须按目标回查。[Dim Scheduler][schedule] · [EventHub][hub] · [ATO 通知回执](go/board-notifications.md)

**1.5 成员与双向依赖。** SudoWork 的 Team 有一名 lead，成员拥有角色、后端、会话、模型和技能。其任务板维护 `blocked_by` 和 `blocks` 两个方向并检查环；任务进入完成、失败、取消或删除时都会拆边，任务板本身不触发唤醒。ATO 沿用原主控、worker、检查方和 reviewer 的权限。成员视图可按节点和角色分组，同一成员的两个 run 仍分别定位。执行端临时组队的成员只有在本次 attempt 报告了可靠关联时才显示；ATO 子任务继续使用各自登记的工作树。[SudoWork 团队模型][sudo-store] · [成员视图][sudo-members] · [依赖实现][sudo-board] · [ATO 父子任务合同](parent-child-tasks.md)

ATO 已在父任务 validate 的 `dependency_graph` 中返回节点、`depends_on` 和 `handoffs`。拟从同一份冻结图生成“依赖谁／被谁依赖”两个索引，按当前代次的父 checkpoint 标明各条依赖是否满足。声明了 `consumes` 时，连到提供方的交付项和实际验收产物；只有粗粒度依赖时只连到子任务。失败、取消、完成后均能回看原关系，返修换代时可对照“当时采用”和“当前待验”的版本。未满足的声明显示具体缺项，源数据没有产物 ID 时留空。调度仍按现有 DAG 和父权威的放行条件执行。

**验收。** 给同一事项的轮询与 webhook 分配不同观察 ID，分别按两种顺序及并发投递，每次试验只生成一个任务；首次受理后编辑 brief 只新增一条有来源的输入；外部调用成功、回填 task ID 前崩溃，恢复后读回同一结果；两个任务交错回复各自入账；正在等待决策的高优先项允许下一项获选；停用外部控制器后在途 ATO 任务仍可查询和停止。

### 1.6 CCG Workflow 与 ATO 的分工对照

| 设计问题 | CCG 3.7.6 的行为 | ATO 现有依据与设计取舍 |
|---|---|---|
| 谁决定要几个人做 | `/ccg:go` 模板让主控查看仓库，按任务类型和复杂度选策略，再按风险修正。`full-collaborate` 把分析、计划批准、实施和审查分成阶段。这些步骤写在 Markdown 中，由主控解释执行。[入口模板][ccg-go] · [完整协作策略][ccg-strategy] | §1.2 的模板预览可列出触发选择的具体事实，例如“API 契约变动，调用方要消费新版接口”。主控据此选择单 worker、独立 reviewer 或父子 DAG。受理沿用现有 validate/submit，按授权、节点能力和冻结规格处理。[团队分工实现](../internal/application/team_placement.go) |
| 下一轮或下一个人能看到什么 | Claude Hook 从项目任务目录按名称倒序取首个非终态任务，读出阶段和下一步。`context.jsonl` 支持按角色选材。派生队友时 Hook 改写其 prompt，调用 wrapper 时则把材料交给主控组织命令。[活动任务选择][ccg-task] · [阶段提示][ccg-state] · [材料注入][ccg-context] | §7.1 的接手摘要可展示当前阶段、等待条件和下一步，由明确绑定的 task/run 生成。§7.2 的成员材料需固定收件人、来源修订和实际摘录。同仓库并行处理两个任务时，也能分别核对主控已读、已向成员提供和产物已覆盖。[输入契约](task-collaboration.md) |
| 哪个结果可以放行下游 | Go wrapper 的 `--parallel` 校验缺失依赖和环，按拓扑层并行执行。整层结束后收集退出码和错误，跳过依赖失败项的任务。一个慢任务会延迟整个下一层。[并行执行实现][ccg-wrapper] | 一次 attempt 内的并行调查可以汇成一份报告。有独立交付物时用 §1.4 的父子 DAG。ATO 示例中 `join` 只依赖 `alpha`；其产物经父任务登记通过且有空余槽位时，即使 `beta` 仍在执行也能启动 `join`。详情应指明实际等待的依赖或产物。[父子任务合同](parent-child-tasks.md) · [示例规格](../examples/parent-task.json) |
| 同一工作区里谁改共享文件 | DSH 的 `ccg_team` 可声明 `owns` 路径。有存储时，雇用前检查同一父会话的既有声明，子会话启动后登记成员。目录或 glob 重叠可提前暴露分工冲突。检查与登记是两次操作。[雇用实现][ccg-team] · [路径重叠判断][ccg-owns] | §1.2 的分工预览可指出两个子项都计划修改同一接口文件，由主控指定交付方或安排集成时处理。该提示说明预期修改范围；实际隔离、依赖和最终集成由 ATO 工作树和父任务合同承担。[父任务集成](parent-child-tasks.md) |
| 两份审阅意见如何使用 | DSH 的 `ccg_crosscheck` 让多名成员读同一问题，逐份返回答案或错误，由持有上下文的主控解释分歧。[会诊结果实现][ccg-panel] | 调查阶段可保留互相矛盾的判断及证据。正式审阅已有 `review_panel`，指定 AGY 与 Codex 时还可用 `cross_review` 交换发现并记录修订意见。§5 的详情可按同一产物展示初评、回应和检查证据。批准能否沿用依现有组、run、配置及产物回执核对。[审阅契约](cli-and-spec.md) · [交叉审阅规格](../examples/cross-review.json) |

**接入边界。** 首期可由 ATO 主控和工作台提供派发预览与审阅详情。直接加载 `dsh-ccg` 有具体的版本和权限差异。插件声明的多项 DSH 依赖上界为 `<0.2.2-0`，本次 ATO worker 固定 `0.2.2-rc.2`，其专用 profile 禁用团队和子代理。已有 DSH 主控可通过 MCP 派发普通 ATO 任务；这条路径可独立采用上述设计。[插件依赖][ccg-dsh] · [ATO DSH 版本](../internal/provider/dsh.go) · [worker 契约](dsh-worker.md) · [主控入口](mcp-controller.md)

## 2. 聊天线程、状态卡和人工决定

**2.1 任务与线程关联。** 在现有 webhook 的消息关联上保存渠道、租户/应用、会话、线程或 topic、来源消息、task/root ID 及已知卡片消息 ID。按平台事件 ID 去重，按原消息 ID 和编辑修订识别替换。编辑已派发请求生成一条有来源的新材料，历史 spec 仍可还原。每次处理重查发送者和任务权限；机器人自己的消息及回显在入口过滤。飞书优先复用现有回复链，Telegram 使用 topic；Slack 采用 thread、Discord 采用 thread 及外部入站监听。每个适配器声明入站、原地编辑、归档、重开、附件等能力。缺少编辑能力时沿用查询链接和既有重要事件回执。[Dori 渠道能力表](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/README.md#where-dori-lives) · [ATO 飞书关联](feishu-webhook.md)

**2.2 一项任务一条状态卡。** 每个授权目标和根任务各有一个主卡，经授权的子任务可下钻。卡片显示任务名、总目标、当前阶段、最近有效进展、等待谁、交付证据和更新时间。平台 presence 仅表示连接状态。渠道首次发送沿用 begin/confirm。消费者按路由、根任务和消息 ID 保存期望修订、在途编辑及最后确认修订，每张卡串行发出编辑，等待时合并后续更新。重启遇到结果未知的编辑时，先对账。支持条件更新的平台按远端版本写入；可回读的平台待旧请求结算后核对卡面并修复。平台无法确认编辑顺序或卡面时，保留“平台展示未知”和当前任务查询入口。投递结果未知时保留待核对，确认消息已被删除后才按路由策略补建。终态、阻塞、人工请求仍按用户既有通知策略去重。普通进展支持静默原地更新，用户选择静默时禁止因此额外发帖或提及。完成后归档专属线程；新回复打开任务视图，是否续办取决于回复内容和当前权限。[ATO 通知回执](go/board-notifications.md) · [Dori 线程台账](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/scripts/src/messenger/thread-ledger.ts)

**迟到进度的定位与显示。** 以“停止回执已显示，旧 run 的进度又在原线程出现”为例，按同一 task、run、源事件与 delivery/attempt 串起四个时点：进度采样、ATO 开始外发、发送端返回回执、接收端入队或展示。接收方只报告入队时，展示时间标为未知；跨主机时间无法对齐时，用事件序号和回执关联判断顺序。ATO 已有进度窗口检查。先定位旧消息滞留在哪一端，再决定改动位置：仍在本地等候的普通进度，在发送前向执行权威复核 run 与终态；已交给渠道的进度，在可控消费者持久记录每个 run 的终态与最后展示修订，重放时合并或静默。原采样保留在历史；停止、失败和待人工决定各依原策略处理。无法控制接收顺序的渠道，在回执中标明可确认的最后一跳。[ATO Observer 发送逻辑](../internal/observer/delivery.go) · [SoduWork 事件确认][sw-outbox]

**父任务泳道的卡面与详情。** 沿用等待中、执行中、校验中、待处理、已结束五个固定列，空列保留，已通过项默认展开。单卡显示当前责任方和一句最具体的等待原因；点击打开双栏详情，第一屏回答下列四个问题。各摘要带观测时间并可回到原记录。[ATO 工作台](go/execution-workbench.md) · [父任务进度](task-surface.md) · [SudoWork 团队运行][sudo-run]

| 操作者的问题 | 拟展示的事实及来源 |
|---|---|
| 谁在处理？ | 区分计划节点、已领取的执行者和当前应行动的人。卡面优先显示实际接手的节点／角色；等待答复则定位当前问题。候选人或失联前的旧 owner 标明来源和时间。 |
| 它在等谁？ | 列出 §1.5 中尚未满足的直接上游、所需产物和缺失的回执。若子 run 已结算而父 checkpoint 尚未登记，写明“等待父任务登记产物”。 |
| 谁在等它？ | 从同一代次冻结图反查直接消费者，区分仍待本项的下游和已经取得该项产物的下游；仅展示调用者可读的任务。 |
| 已经交了什么？ | 展示当前已登记通过的提交或制品、通过的检查以及对应 run。只有阶段候选时显示候选和下一步；原始回执与历史产物从 §5 的详情展开。 |

**2.3 人工决定与材料。** 卡片用用户语言说明“哪个任务、需要决定什么、选项的影响”，回答和验收携带原 occurrence，过期卡跳到最新问题。按适配器能力展示有序选项或自由文本。关闭面板只记下界面动作。网页和聊天回答同一实例时，相同内容返回原回执，内容冲突返回 `DECISION_CONFLICT`。恢复执行仍走单独的控制入口。[Dim 问题用例][questions] · [ATO 决定回执](go/decision-receipts.md)

支持附件引用和可选语音转写，转写服务及可接收材料的目的地由渠道配置授权。保存来源消息与文件引用、派生文本修订和主体；空转写、无权限或下载失败时显示可重试的材料错误。语音转写产生的文本按普通任务输入处理，发布、验收等动作仍走各自授权入口。支持的平台可显示输入指示或编辑草稿，草稿进度留在渠道。初次接入列出该渠道确实拥有的读、写、文件与线程权限。[Dori 消息与转写](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/references/scripts.md) · [ATO 决定回执](go/decision-receipts.md)

**渠道入口与外发。** SudoWork 的渠道适配器把平台消息、会话绑定、配对与回应路由分开。ATO 可复用这个分工，让手机、聊天和 Web 的问题入口指向同一 occurrence。渠道能传文件或回消息，只证明那项动作已获得平台回执。公开发布的事实由外部发布者按 §6 另行回读。[SudoWork 渠道架构][sudo-channels] · [ATO 渠道及 outbox](go/board-notifications.md)

**验收。** 一百条进展只更新同一张卡；模拟接管前的旧编辑和新版编辑在平台倒序生效，支持版本校验的平台拒绝旧写，可回读的平台最终修复为新卡，其余平台标明最后确认的一跳；消息已送达但确认响应丢失只产生一条待核对记录；撤权后停止出站；从旧卡回答时拒绝已经换代的决定；同群 A、B 两个任务、重启、消息编辑、话题关闭重开均能追溯至正确对象。

### 2.4 借鉴 OpenPals 改进 ATO 工作台

**先让操作者看懂过期操作。** OpenPals 在任务认领时比较操作者所见修订与当前修订，冲突响应带回当前卡片。ATO 的事项派发已校验 `Expected`，也已支持用原请求键回读同一次操作。可直接改进工作台的冲突处理：两位操作者同时点击「派发」，落后的一方保留原操作上下文，刷新获准读取的事项，显示最新修订、已有派发回执及关联任务。尚未产生 task ID 时展示派发状态。响应丢失用原键重试；只有用户读过新修订并重新决定，才提交新的操作。[OpenPals 修订比较][op-claim] · [ATO 派发实现](../internal/application/project_dispatch.go) · [事项工作台](issue-workbench.md)

**在并行分工预览中提示写入范围重叠。** OpenPals 比较任务声明的写入路径，识别同一路径和目录包含关系，并指出相关任务。ATO 子项各有隔离工作树，独立修改仍可能在最终集成时相撞。建议在 §1.5 的父任务预览中，允许实现子项选填预计修改的仓库相对路径，仅比较同仓库、依赖关系允许并行的子项。例：A 声明 `internal/provider`，B 声明 `internal/provider/dsh.go`，预览标出 A、B 和具体路径，主控可调整分工、显式声明依赖或保留并行。按完整路径组件比较；未声明的子项显示“范围未知”。声明用于提示，权限、工作树、调度及产物放行沿用冻结规格。[OpenPals 路径比较][op-scopes] · [ATO 父子任务合同](parent-child-tasks.md)

**重连时先恢复任务视图，再解释哪些提醒已处理。** OpenPals 在事件序号仍有效时补增量，超出保留窗口时先发完整快照，再投递未确认唤醒。其每日预算耗尽分支也会确认唤醒，实际 Agent 此时处于暂停状态。ATO 已有 task surface、trace checkpoint 和按消费者确认的父任务回执。建议按 §4.3 在详情中分别显示最近一次状态采样、最后已处理回执和当前 run 的启动证据。重连只触发读取：trace 游标过期时刷新获准读取的 surface，标出历史缺口；父任务回执从该消费者已确认的位置续读，按 receipt ID 去重。两个游标各用各的来源。这样即使旧提醒在 STOP 后送达，工作台也能说明“提醒已处理，任务仍已停止”。[OpenPals 重连顺序][op-sync] · [预算暂停时的确认][op-budget] · [ATO 输入与回执](task-collaboration.md)

**已有保障作为回归基线。** OpenPals 将本机工具批准和任务板审阅分开，并允许自动工作树准备失败时回退到可写目录。ATO 的任务详情可按已有数据依次列出人工决定、审阅意见、宿主检查和当前获准产物。要求隔离的写任务沿用 ATO 工作树契约，将准备失败列入启动回归。首批优先交付事项冲突反馈与重连视图，均可复用现有读取入口；路径预警涉及新增可选字段，待规格预览和旧数据兼容用例就绪后交付。[工具批准][op-tool] · [OpenPals 任务审阅][op-review] · [工作树回退][op-worktree] · [ATO 宿主验收](host-validation-handoff.md)

## 3. 启动、会话交接与恢复

**3.1 启动见证。** 沿用 provider doctor、run environment 和原生会话见证，在时间线分列请求已受理、容量已预留、进程已创建、协议握手、目标任务输入已送达、首次活动。允许无终端的 batch/provider 以协议事件提供等价事实。启动诊断窗口到期时记录“启动尚未证实”和具体缺失的见证；是否允许重试由执行权威根据该 run 的进程身份与结果决定。将只读 attach/定位能力列入 provider capability，支持时从任务详情打开受权视图。接管既有会话要求原任务、节点实例、provider 会话和归属证明，先预览再绑定。[Dori 启动与接管](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/scripts/src/launch.ts) · [ATO run environment](go/run-environment.md)

**执行目录与会话身份。** Dori harness 的 lane 可以在调用者指定的 cwd 打开独立 tab；终端身份只证明会话归属。ATO 的 Git worker 继续由节点准备绑定的工作树，普通任务走私有工作区。时间线并列记录节点实例、provider、会话 ID、run、工作区登记 ID 和冻结 base。共享引擎按逻辑会话核对握手与关闭回执；关闭一项任务只释放该会话及其占用的资源。接管时发现同路径异任务、已有写 owner 或无法验证来源，返回冲突并提供只读诊断。[Dori lane 启动](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/src/lanes.ts) · [ATO 工作树实现](../internal/gitops/worktree.go)

**3.2 重启与跨运行时交接。** 首版从冻结 spec、输入修订、最后 checkpoint、产物、未答问题、STOP 和未结外部动作生成只读交接包，固定 task、run、epoch、代次和摘要。原任务按原授权在原节点恢复；旧进程生死未知先走 recover。换节点接手同一工作时，先核实原执行已停止并对账未结副作用，再按 §1.2 新建获授权任务；沿用原产物引用前核实可读性及摘要，已发出的外部动作沿原操作键对账。

同一任务跨节点续办单列后续试点。权威端先冻结新投递，确认旧执行及所拥有的进程已停止，再校验目标节点实例、授权和产物传输摘要。迁移与普通 submit 共用集群执行容量。迁移事务按稳定节点 ID 顺序锁定两端容量记录，复核原绑定、epoch、代次、STOP 和目标剩余容量。取得目标预留、结算仍属于该任务的原预留、更新绑定与租约、递增 epoch 并登记转移回执，一并提交后目标才能领取。容量不足时整个事务回滚，原绑定与预留状态可查，转移显示等待容量。提交应答丢失时，按原转移键读回绑定及两端预留。启动、输入投递、进程恢复及产物登记都须校验当前绑定；迟到的旧 epoch 只留历史。DAG 成员还需由父权威原子更新该成员的执行授权并据此接纳产物；具备该协议前只试点独立任务。转移操作可按原键对账，未知的输入保留待核对。[Dori 迁移日志与回退](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/docs/runtime.md#migrating-sessions) · [ATO unknown 对账](go/operator/recover-unknown.md)

SoduWork 的会话转移分为准备与提交：准备时固定转移 ID、选项和工作区包摘要；提交时再校验目标和已确认的模型选择代次。ATO 后续实现跨端转移时可复用这一做法。交接预览列出目标节点、固定 provider/model、包摘要及未决操作；提交按原请求键重读，材料、节点实例或模型选择发生变化时返回具体变化，由原控制方重新确认。派发响应丢失时，用原尝试与目标 Runner 的准入回执对账，区分确认受理、确认未启动和仍未知；节点离线或旧 Runner 缺少见证时保留未知。此项适用于 §3.2 的转移试点。[SoduWork 准备与提交][sw-transfer] · [派发对账][sw-reconcile]

**3.3 停止与会话清点。** 操作员发 STOP 后，卡片分别展示控制意图、provider 响应、宿主处置和剩余资源。暂停外部拉取、停止单个任务和停止节点上新准入分别记录。重启清点时将已登记 run 与实际进程/节点比对，列出未知 owner、遗留视图和等待人工判断的资源。回收以登记的所有权和进程启动身份为准。provider 确认取消后，若登记的子进程仍存活，继续显示清理待完成。Dim 的后台命令、协作者和等待操作分别追到各自的所有者。[Dim 后台活动][background] · [等待实验][wait][Dori pause](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/scripts/src/pause.ts) · [ATO 恢复和人工路径](go/operator/recover-unknown.md)

**3.4 能力、权限与运行期。** 在 validate 和详情中并列展示冻结的 agent、模型、工具、Skill 和 placement，节点声明/诊断，以及本次握手实际见证的版本与能力。启动前重查工具仍可用。provider 可声明用途、角色限制、适用条件及对应资格夹具。项目内新生成的工具作为工作区产物交付；要供后续任务使用，由宿主配置与资格核验引入。沙箱、网络、临时 MCP 和扩展绑定 run/attempt 以及配置代次。共享 daemon 只启用能够独立约束的角色。验收覆盖同名工具在不同节点有不同能力、预检后工具消失、撤权后旧连接重用会话 ID、只读审阅产生变更。[Dim 工具声明][tools] · [权限 ADR][permission] · [临时 MCP][mcp-temp] · [ATO provider doctor](../internal/provider/doctor.go) · [配置重载](config-reload.md) · [能力规范](cli-and-spec.md)

**模型能力实测。** ATO 的 TeamAgent 预览已有节点、角色、协议和适配器能力。拟在同一预览并列展示适配器就绪情况，以及当前节点、账号绑定、provider、模型和配置代次下的实测结果。SoduWork 为连接、图片输入、工具调用和流式输出分别发送小请求，限制总调用数、单次与总耗时。ATO 可从实际派发所需的一种能力试点；使用模型 API 的接入由获授权的节点按需探测，个人登录态 CLI 取对应 Harness 可提供的见证。每项显示来源、采样时间、通过、失败或未验证；配置变化或证据过期后保留历史并标出当前缺口。只读预览复用已有观测，另行发起实测才产生模型调用。外部控制器可以据此选择后续派发的已授权 TeamRef；运行中沿用冻结绑定。[SoduWork 能力探测][sw-probe] · [配置代次][sw-generation] · [ATO 适配器能力](../internal/provider/team.go) · [未来派发的策略讨论](https://github.com/Aias00/agent-task-orchestrator/issues/1)

参考 SudoWork 外部任务详情，在能力旁列出协议、适配器版本、来源修订、实测节点和记录时间。对流式活动、取消、续办、固定版本、请求去重、人工确认和 trace 导出逐项区分“已见证支持”“已见证不支持”“未验证”。本机发现了 CLI、预设启用了 Skill、MCP 配置已同步分别属于发现或配置事实；原任务的宿主见证决定可采用的能力。SudoWork 的 Moss 契约锁文件明确记录上游 revision 和实验成熟度，接入试点也应保留所核对的协议版本。[SudoWork 外部任务证据][sudo-external] · [契约来源][sudo-contract] · [ATO run environment](go/run-environment.md)

**3.5 请求恢复与副作用。** 按派发前明确失败、派发后结果未知、已结算、验收失败、已确认配额等待登记。适配器要能证明“尚未发出”或“结果对应本次请求”。断线或限流发生在不同提交点时，只有能证明可以安全重做的步骤才进入既有重试；使用原身份点读结果不会再次启动命令。配额恢复时复核 STOP、模型、身份和原授权。Dim 关于部分输出续接的提案可用于设计断线用例。[Dim 模型请求恢复边界][model-recovery] · [ATO 运行可靠性](runtime-reliability.md) · [配额恢复](go/operator/task-followups.md)

**3.6 唤醒与重启后的未读交接。** SudoWork 分开跟踪待唤醒、启动预留、活跃成员轮次和正在写信的操作；暂停期间可以合并后台唤醒。TeamRun 记录在内存中，重启时 RecoveryDrain 读取持久的未读邮箱并建立新的恢复轮次。ATO 可借鉴这组观测点，在 trace 串起“谁、因何事、要唤醒哪次执行”，来源可为人工输入、主机回执、同伴交接或恢复对账。派发请求、确认接手和结果入账各有自己的证据。[SudoWork 运行与完成条件][sudo-run] · [唤醒合并][sudo-wake] · [未读恢复][sudo-drain]

对同一 task/run/代次和发生实例合并重复提醒，输入正文和每一份证据仍分别入账。重启先读 STOP、原 owner、输入覆盖和父 checkpoint；已经处理的回执只补视图，已恢复成员的旧故障提醒标为历史，未确认接手时从原执行权威对账。成员空闲、队列排空只结束这轮协作观察；宿主验收和父任务放行分别由对应权威登记。

**验收。** 有 PID 而握手失败时显示缺失阶段；STOP 后重启仍保留 STOP；首版导出交接包后原任务仍固定原节点；迁移试点在目标领取后恢复旧节点，旧节点无法重启、投递或登记产物，重复请求只读回一次转移；跨租户接管拒绝；输入已发送且确认丢失，迁移不得重复注入；不能安全续办时能导出只读交接摘要。

## 4. 监督、主机容量与使用成本

**4.1 进展观测。** ATO 已能比较阶段、输出时间、工具事件、检查收据及工作树摘要，已区分 quiet、unknown、节点失联和 Observer 不可用。扩展工作台显示“最近一次真实变化是什么”，加入显式里程碑、checkpoint 和当前等待原因，列出采样来源、时间和 run。将长期无报告、终端显示工作但证据未变、已 ready 但交付未收尾等列为不同的巡检条目。长模型调用、等待 CI、等待人工分别呈现。可配置一次主控检查提示，采用原因和发生实例去重。时间、token、费用可提示超估，缺失数据标未知；只有原有明确故障和重试规则可触发执行处置。[Dori 活动观测](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/scripts/src/supervision-observe.ts) · [ATO Observer 策略](observer-execution-policy.md)

SudoWork 的团队 watchdog 遇到约 60 秒无流式输出时记录可疑静默，明确断连时才记录成员故障并通知 lead。ATO 按既有采样与通知策略组合证据：进程存活而测试无新输出时显示“测试仍在运行，最后输出于……”，保留已采进程活动并单列 Git 差异缺口；连接断开而宿主进程未核实时显示“连接已断，等待执行节点核对”；已确认进程退出且有未交付项时，显示运行编号、最后证据和处理责任方。限流按 §3.5 的提交点和配额回执处理。反复静默采样不会启动第二个 worker，也不会反复请求人工介入。[SudoWork 故障处理][sudo-crash] · [ATO Observer 策略](observer-execution-policy.md)

**4.2 节点准入与重任务槽位。** 把可用磁盘、内存、活跃 worker、宿主检查并发及采样时间纳入节点容量诊断。保留 DAG 的冻结并发上限，与节点当前可接受的新工作量分别显示。外部 backlog 可据此推迟提交；节点在真正启动前按现有租约原子预留。编译、全量测试等经任务规格授权的重步骤可声明资源类别，在执行节点共享有界槽位；普通任务不必占该类槽位。配置保留容量、高低水位和采样有效期，入队按年龄防止长期饥饿。指标过期时采用配置的保守并发并标原因，磁盘低于可安全写入阈值时暂停新增写任务。降低阈值只影响新准入；归还或回收槽位要核对 run 归属与进程处置。容量等待独立于执行失败次数。[Dori 主机守卫](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/scripts/src/host-guard.ts) · [重任务槽位](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/scripts/src/heavy-slot.ts) · [ATO 集群调度](../internal/cluster/scheduler.go)

**4.3 时间线和消费回执。** 工作台、CLI 和 MCP 通过 trace 读取固定 watermark 内的分页，再用 checkpoint 读增量。游标有效期为 24 小时；过期或来源变化时，按当前权限刷新状态、重开历史窗口，用来源和事件身份去重，注明无法补读的区间。节点离线时标明最后观测。

父任务另有 receipts 接口，按父任务、主体和 consumer 保存确认位置。ACK 累计覆盖指定游标及之前的回执。消费者按 receipt ID 在同一事务保存业务效果与去重记录；外部效果用该 ID 派生幂等键，对账成功后登记。自上次确认位置起，只推进到连续处理成功的末条回执，用其游标和 receipt ID 确认。并发处理遇到缺口时先保存后续成功项；重启或 ACK 应答丢失时读回权威确认位置，补齐缺口并按 ID 跳过已生效项。trace 分页只推进阅读位置。[ATO 累计确认契约](task-collaboration.md) · [Dim 交接实验][handoff] · [历史与增量用例][tail] · [分页模型][ranges] · [ATO run 时间线](go/run-timeline.md)

Runner 断线后补传事件时，可参考 SoduWork 将待发包和采集游标在同一事务落盘，通过流 ID、投递序号及内容摘要匹配已提交的 ACK，再删除对应包。队列按条数和字节数设上限，达到上限时保留原始归档和采集位置；恢复后从该位置续读。ATO 先核对已有 outbox、消费回执和历史覆盖，只在跨节点传输缺证的一跳补上关联。重放的是观察记录，执行命令的重试仍由原执行权威判定。此 ACK 只证明接收端持久接收；用户可见性按 §2.2 单独核对。[SoduWork Runner 持久队列][sw-outbox] · [ATO 通知路由](go/board-notifications.md)

**4.4 用量口径。** 分开显示 provider 报告的累计用量、上下文窗口占用、估算费用及带币种的实收。记录样本的来源、run/attempt、原生请求标识（如可核实）和覆盖范围。已包含在总量中的缓存、推理子项只作分解。同一样本回放一次或多次总额相同，来源未披露的项与实测零分别显示。[Dim ACP 计量边界][acp] · [上下文占用][usage] · [ATO provider usage](../internal/provider/usage.go) · [工作台口径](go/execution-workbench.md)

**4.5 比较两次 run，按事件回看父任务。** 在任务详情默认选上一次失败 run 和修复 run，以同一验收项 ID 对齐，列出输入修订、经验修订、产物文件变化、宿主检查结果和各自的证据入口。增删的条件单列，耗时、token 和费用只在范围与口径可比时给出差值。复用已有 `version_diff`、单次 run 详情和时间线。用户应能从“失败变为通过”直接打开两个不同产物的检查回执。[ATO 验收版本差异](go/parent-progress-and-validation.md) · [工作台用量口径](go/execution-workbench.md) · [Ruflo 运行比较][ruflo-compare]

父任务详情支持按事件前进或回退。以子任务检查通过、父 checkpoint 登记和下游进程启动三个可点读的事件解释一次等待；已取得跨节点时间依据时才计算耗时。按各来源保留的事件顺序和代次还原当时可见的成员及依赖。缺失启动、结束、时间或历史采样时标记覆盖缺口，结束时才取得的 token 数只出现在结束事件。验收用一个子任务已通过但父任务尚未登记的历史窗口，核对当时的下游等待原因，并从回放跳回原回执。[ATO 运行时间线](go/run-timeline.md) · [Ruflo 事件回放][ruflo-replay]

**验收。** 持续输出相同等待信息不刷新交付里程碑；节点离线显示最后观测时间；恢复采样后自动消除过期提示；两个控制器争最后一个槽位只成功一个；回收期间 PID 被复用仍不能抢占；正常长检查超过估时可继续运行；成本来源未配置时显示未知。

## 5. 完成信号、异议与独立验收

把完成条件写成能回答具体问题的声明。执行前由主控确定需要的条件和证据来源；worker 自报 ready 时给出证据引用。验证者读回同一对象，对每项记录期望值、实际值、观测方、时间、版本或摘要及结果。并列的必要条件全部满足才进入下一阶段。未配置外部交付的任务仍按既有冻结检查和验收处理。[Dori 完成信号实现](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/scripts/src/signals.ts) · [ATO 检查与审阅](../internal/verification/)

| 完成条件 | 谁核对，核对什么 | 失败及重试粒度 |
|---|---|---|
| 命令通过、文件内容正确 | 执行宿主用冻结的 argv、工作目录、退出码和可选输出匹配；文件检查相对工件根的路径、字节摘要或结构化字段 | 保存原检查回执、输入版本和产物。改了产物走现有 recheck 或退修 |
| PR 已合并、目标分支含交付 | 获授权发布者读 PR head、merge commit、目标 ref 和远端包含关系；直接推 main 走第 6 节另一条路径 | 未合并为未满足；API 超时为未知。凭据恢复后只重读远端 |
| issue 已关闭、包已发布 | 在预先确定的仓库和 registry 核对 issue ID、指定包及精确版本；需证明内容时加制品 digest | 有版本但摘要不同视为冲突；同一版本存在不能证明来自本次构建 |
| URL 可用 | 外部核验者按配置允许的 origin、路径、状态码及可选响应匹配读取，记录时间与有界摘要，重定向同样校验目的地 | 网络错误标未知；内容不符记未满足；需要持续可用性时声明采样窗口 |
| 人工确认、适用平台实机通过 | 人工确认绑定 occurrence 与产物；实机收据绑定平台、机器/节点、发行版本、commit、包 SHA-256 及要求场景 | 每个平台独立展示证据。缺某平台只补该平台；换包后重验对应项 |

worker、reviewer 或外部验证者可以提出异议并附“哪项条件、为何不满足、对应产物”。执行期走现有检查、guardrails、审阅、退修和人工验收。参考 Dim evaluator 对评估轮次的区分，ATO 将继续、返修或求助意见绑定到 criterion、execution 对应的 run/attempt、评估轮次、product 和证据。进入现有有界返修后，旧产物迟到的好评只记入历史。命令通过而人工条件未签时，详情列出仍缺的发生实例。父任务在集成后的树上独立验收。[Dim evaluator 配对用例][goal-test] · [ATO 候选产物绑定](../internal/parent/acceptance_candidate.go)

交付期异议写入交付记录，交给负责该条件的主体。Dori 的延迟关闭窗口可用于给主控时间收集回执；ATO 的人工决定始终需要显式发生实例，计时到期只触发重读。检查命令来自可信冻结配置，材料中的文字不能增加命令、网络目标或凭据权限。[Dori 异议协议](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/references/done-protocol.md) · [ATO 父任务验收范围](go/parent-progress-and-validation.md)

**固定版本的逐项证据。** SoduWork 为检查项提供可选的证据引用，从当前交付版本的清单生成可选项；附件核对 ID、大小及 SHA-256，提交核对 Git 对象 ID。ATO 可由已有 `criterion_evidence` 生成只读明细，每行列出冻结验收项、实际结果、证据来源、run、product、输入修订及可回读的检查、审阅或人工决定。缺少指纹的旧附件可按权限阅读并注明缺口。报告生成时用预期规格修订及产物核对读取对象；任一绑定变化就提示刷新。将当前事项文字与冻结规格分列，避免把后续编辑写进历史验收结论。[SoduWork 逐项引用校验][sw-refs] · [ATO 证据来源](go/operator/task-followups.md)

**provider 内部子 Agent 的结算。** SoduWork 给特定版本的 DeepSeek Harness ACP 增加过等待子 Agent 的兼容处理：父会话先进入 idle，子结果可能随后才到达。将这一时序作为对应 ATO 适配器的资格用例。核对同一 prompt 的会话身份、子活动与最终结果；在等待期间验证取消与 STOP。可信子结果仍待返回时保留在当前 attempt，证据不足显示结算未知。正式 DAG 子任务继续使用父 checkpoint。兼容判断限定在实测过的 Harness 版本与传输。[SoduWork DSH ACP 结算][sw-settle]

**产物摘要与证据详情。** SudoWork 在会话中聚合生成文件，同路径默认呈现最新一项；托管任务进一步展示版本、制品 ID、spec 摘要、原生验证、用量覆盖、清理和分页 trace。ATO 父任务详情顶部优先列出集成提交、可读取制品和最终检查结论；打开某项再看 task/run/attempt、输入修订、检查节点、判定范围、日志和 trace。分别标明 worker 自检、worker 核对的主机回执、独立验收；用量沿用 §4.4。生产端文件路径只作名称提示，跨机打开使用已授权的制品引用和摘要。[SudoWork 文件聚合][sudo-files] · [托管证据面板][sudo-hosted] · [ATO 主机交接](host-validation-handoff.md)

例如，第一轮已验收的报告和第二轮尚待检查的报告都叫 `report.md`。若第一轮授权仍有效，当前入口保留第一轮，第二轮列为候选。若第二轮源自显式子树重建，则按当前代次的父 checkpoint 显示“待验”；第一轮仅在“上次通过”中按旧产物下载。下游消费、发布预检和工作台共用当前授权判断，待新代次登记通过再开放。若文件已归档或读取权限被收回，按读权限展示可用性。刷新或下载摘要不会发起验收。

**验收。** 多个必要条件一真一假时显示缺项；worker 提供旧 run 的链接无法满足本次核验；403 或网络中断与对象明确不存在可区分；旧代次人工批准不能沿用；AI 报告“已发布”但 registry 尚未出现目标版本时保持待核实；普通本地任务无需访问 GitHub。

## 6. PR 审阅、远端交付与资源收尾

**6.1 交付计划与回执。** 发布意图在执行外部动作前落盘，由获授权的原主控或发布适配器持有。关联 task、验证 run、产物、策略修订、授权来源和目标。独立 Git 任务启用 `worker_contract.commit_on_completion` 且收尾成功时取宿主固定的提交，DAG 取当前代次已验收的最终集成产物。仅有补丁时，发布者须在已授权的集成工作树按冻结基线应用补丁，核对已验收内容与候选提交的对应关系，记录验证回执后才可发布。缺少绑定或证据时保留待核实与恢复引用。普通工作区报告用制品引用及摘要交付，人工前台结案记录负责人和实际完成的检查。下表是主控恢复所需的最小记录，字段为提案。[ATO 宿主固定产物](host-git-finalization.md) · [Dori 逐步 checkpoint](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/references/scripts.md)

| 字段组 | 建议保存值 |
|---|---|
| 业务绑定 | task_id、verified_run_id、product_id、可选 root/member/generation、仓库稳定 ID、目标 ref、PR 身份（适用时）、交付方式、必需信号和计划摘要 |
| 尝试 | 每一外部动作的稳定 operation_key、attempt、操作者、授权引用、开始时间、实际返回、最近核对时间 |
| 审阅/核验 | 产物到送审 head 的核验回执、送审 head、目标分支、已检查的 base 提交、policy revision、reviewer/verdict、checks/workflow 摘要、最终提交与当次观测的远端 tip |
| 收尾 | 绑定的工作树登记 ID、恢复引用、清理回执、最终通知路由及投递回执；每部分独立结算 |

回执状态按动作流转：`planned → issued → verified`；明确失败进入 `failed`；可能已发生但无响应进入 `unknown`。恢复先读远端及本地权威记录；能确认已生效时补登 verified，证实未生效且授权仍有效时才开始下一次尝试。按任务、目标、产物、动作和计划版本生成稳定键，竞争者只能有一个有效认领。后续远端变化另记观测时点；历史 verified 指明“何时观察到”，避免误读为当前状态。

**6.2 两种 Git 交付方式。** PR 送审前，发布者从当前验收回执取得 product、run 及产物绑定。直接送审宿主或 DAG 固定的交付提交时，核对 PR head 的完整 SHA；经过集成、变基或应用补丁时，从记录的集成基线和已验收改动独立重建预期结果，比较预期 Git tree 与送审 head 的 tree，记录基线、两份 tree ID、head 及产物引用。需要业务判断的冲突按原授权解决，验证候选后重新固定映射。映射缺失或内容不符时保留恢复引用并报告具体缺项。

| 方式 | 执行顺序和通过条件 |
|---|---|
| 仓库要求 PR | 授权绑定仓库稳定 ID、PR、目标 ref、核准 head 与策略修订。只读 reviewer 在隔离 checkout 审阅固定版本；发布者在合并或入队前复核当前产物授权、产物到该 head 的核验回执、PR 绑定、必需 checks、适用 workflow 和分支保护。严格策略要求至少一个通过的检查。合并或入队须由平台在写入时同时约束核准 head 与授权目标，例如使用限定目标分支的队列并核对入队身份；只有 head 条件且无法约束改投时，停止自动写入。队列模式按仓库策略核对实际受测的合并组版本及最终合并回执。记录 merge/squash/rebase 结果、原 head 的映射和授权目标分支的包含关系。 |
| 用户已授权直接合并到 main | 固定已验收产物，在临时集成工作树读取最新远端 main，集成并执行仓库要求且已授权的验证。正常推送后重新读取远端 tip，验证交付提交可从目标分支到达。non-fast-forward 时刷新远端、重做受影响的集成和检查；出现业务语义冲突或分支保护拒绝时保留引用并报告。若策略允许改写提交身份，预先定义原产物到发布提交的映射与内容核对。 |

PR 审阅可按仓库策略另验作者身份、修复代码对应的回归证据及显式例外理由。允许使用仓库自己的检查约定，避免把特定项目的 commit 前缀、邮箱规则或测试文件命名硬编码进所有任务。仓库、目标 ref、head 或策略修订变化后重新核准；目标分支正常前进时按仓库策略重验受影响的集成检查。reviewer 异常退出、同时给出矛盾结论、无法读取所需 CI 均记录具体原因。Dori 已在匹配 SHA 的合并、检查非空和 workflow 状态读取上实现这些细节。[Dori 合并门禁](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/src/gate.ts) · [PR 内容检查](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/scripts/src/verify-pr-check.ts)

**6.3 留存与清理。** 推送或合并得到肯定的远端证据后，逐一处理本任务的工作树、此次临时集成工作树和恢复引用。核对登记 ID、当前路径、所有权、已验证产物及未保存更改。用户主 checkout、其他任务的树和后来产生的文件留给各自所有者处理。执行端的阶段会话关闭、日志轮转或现场归档后，task/run/product 仍须定位到产物、适用检查和交付回执。临时外部会话由创建者结束。[Dim 运行档案][workflow-test] · [worktree 管理][worktree]

清理失败时显示“远端已核实，待清理”；重试仅处理未完成的清理。最终通知受路由去重，附交付提交、远端目标及清理结果。[ATO 工作树归档与登记](go/operator/worktree-archive.md) · [Dori 关闭流程](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/scripts/src/done-flow.ts)

**一次崩溃恢复的示例。** 任务 T 的最终验收 run R 固定了产物 P，主控把集成提交 C 正常推到 main 后断线。下次接手能读到 `push = issued` 和恢复引用 C。主控从原仓库读回 main 的 tip D，核对 C 可从 D 到达，补写 `push = verified`，记录 C、D 和观测时间。此时工作台可显示“已发布，待清理”。随后按登记 ID 清理工作树，最后以原业务键结算通知。如果无法访问远端，保留恢复引用和 `unknown`，用户能看到阻塞在远端核对这一步。

**6.4 在 ATO 内呈现。** 第一版独立任务由主控以 task ID 检索自己的持久交付记录，并把可读回执引用随结果返回。有事项关联时，复用 `POST /api/v1/issues/{issue_id}/deliveries` 登记回执链接或错误。在工作台将现有 URL 标作“调用方提供的链接”。下一步扩展同一事项接口接受可选的结构化观测摘要及其来源，保留 `revision` 并发校验、幂等键和事项写入／任务可读鉴权。普通登记者提供的 URL、SHA 和结构化字段一律标“调用方提供”。要标“发布者已核实”，服务端还需将认证主体与该计划授权的发布者匹配，核对原操作键、仓库、目标 ref、run、产物和可回读的远端观测回执。清理由发布者依据其权威账本中的 verified 回执及 §6.3 的所有权检查放行。独立任务如需服务端统一展示，在既有任务证据读取面投影已授权宿主保存的回执，缺少可信来源则只显示原任务结果。ATO 控制服务继续由已有主体负责记录和授权，GitHub 凭据保留在发布者一侧。[当前交付写入口](../internal/application/historical_delivery.go) · [现有交付边界](trigger-vcs.md)

**6.5 可复制的交付与验收摘要。** 建议先从同一份只读投影给 CLI 和工作台提供可复制的 Markdown。抬头标任务、生成时刻、当前状态、仍待完成的动作及责任方；正文先列固定交付物、远端目标与核验回执，再列 §5 的逐项证据、人工决定、结案方式和工作树清理状态。按当前读权限生成，导出附件时使用需登录的稳定引用；受限材料、带凭据或临时签名的下载链接不写入摘要。旧任务缺冻结正文、可读回执或文件时写明缺项。[SoduWork 验收摘要][sw-summary] · [ATO 前台结案回执](host-validation-handoff.md)

例如此前工作树修复的摘要应能读出：GitHub `main` 已核实含交付提交 `1eb5cf1`；最终全量测试按要求中止，最终独立审阅已取消；原 run 已停止，任务由负责人前台结案，工作树已移除。前一轮通过的检查另列其 run 和适用产物。只要求本地报告的任务则展示报告及验收依据，省去远端发布栏。[交付提交](https://github.com/Aias00/agent-task-orchestrator/commit/1eb5cf1489f07ea34eabc3ab79871486957d3990)

**6.6 文件分享与多目标投递。** SudoWork 的 ShareOne Skill 可把文档或网页托管为可访问链接。这给 ATO 一个通用交接方式：产物保留一份，由外部发布工具按目标处理。以版本宣传为例，选定同一版封面、正文长图、视频和文案；每个目标分别绑定素材摘要、账号授权、操作键和结果。托管成功可结算“材料可读取”；接口受理、审核中、实际公开、操作者手动确认分别保存来源，模拟投递明示为演练。结果未知先核对本目标，失败或撤权仅影响该目标。社交账号授权与发帖留在发布工具；ATO 汇总经授权的交付回执。本次参照依据是 ShareOne 的内容托管和渠道消息能力，四个社交平台的实际发帖需分别取得发布资格。[ShareOne 行为说明][sudo-share] · [SudoWork 渠道架构][sudo-channels] · [ATO 外部交付边界](trigger-vcs.md)

**验收。** 同仓库另一 PR 目标正确且 CI 全绿，但 head 缺少已验收改动时，送审前拒绝该映射，入队、合并及清理次数均为零；审完 SHA A 后追加 B，A 的回执无法合并 B；head 未变但 base 改投时，普通合并与入队都应在写入前停止，两分支均无新增写入；CI 全跳过且配置严格策略时被拒；squash 后以平台记录关联原 head；远端 main 后续正常前进仍可凭祖先关系核实；推送成功但应答丢失能补回执；宿主在清理中途重启能完成剩余项；路径被另一任务复用时拒绝清理；普通事项写入者贴出相同 SHA 仍只显示其声明，清理保持未启动；关闭宿主提交时，用可核对的补丁到提交映射完成发布，缺映射时待核实；仅要求本地交付的任务不会生成发布意图。

## 7. 工作日志、经验复用与可扩展适配器

**7.1 交接日志。** 由原主控维护请求、来源、当前负责方、已固定的输入和产物、下一步、未决问题和副作用回执索引。工作台从 task surface、trace、inbox、产物和已关联交付组合“接手摘要”。重启先从源头校验状态，再呈现摘要；摘要中对历史状态标时间。长期运行只保存有界摘要和原证据引用，按任务读权限过滤。用户能从摘要跳到具体 run 的原回执。[Dori worklog](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/scripts/src/worklog.ts) · [ATO run 时间线](go/run-timeline.md)

把冻结目标、用户修订、worker 自述、工具输出、宿主实测、review 意见分别标注来源和覆盖范围。沿用有界 handoff delta，大材料通过资源引用和事件点读，截断后仍可找到原失败检查、被替代输入和最新有效修订。原文依其所有者和当前授权回读。脱敏报告列出基线、输入修订、适用产物、未覆盖断言及证据缺口；证据清理后标不可用。会话原文留在执行端。[Dim 输入通道][prompt] · [Recall][recall] · [读取所有者][owner] · [Timeline 导出][export] · [报告][report] · [附件][attachments] · [ATO 交接摘要](../internal/runtime/handoff_delta.go) · [项目资源](go/project-resources.md)

### 7.2 项目经验：从一份审阅回执到下一次派发

**资产、范围与归属。** 拟在 ATO 增加项目资源类型 `experience`。稳定身份为项目、名称和不可变修订。单机使用项目 SQLite，集群使用项目 PostgreSQL 权威库。只部署 ATO 即可从任务证据登记、检索、选用、冻结及回查。首版用于具有明确项目归属的独立、父子和最终审阅任务；无项目归属的任务仍可按原规格提交。普通工作区与集群各沿用现有准入条件。Dori 的 lessons 提供从复盘中提炼经验的参考，Dim 的 Recall 提供循源回读的参考。[Dori lessons](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/skills/dori-mode/scripts/src/lessons.ts) · [Dim Recall][recall] · [ATO 项目资源存储](../internal/storage/projectsql/team.go)

| 登记对象 | 保存内容与责任 |
|---|---|
| 判断 | 一条记录回答一个可复用的问题。保存触发条件、建议、理由、例外、模块、任务类型、适用版本、核验日期及适用时的有效期；区分主控分工依据和执行者所需事实 |
| 证据 | 引用项目内的 task、run、产物、审阅发现、检查回执或人工决定。正文限于可向项目读者披露的摘要，打开原始证据时再校验任务权限 |
| 维护 | 记录作者、状态、核实依据和替代关系。主控从任务详情起草，首版由有权维护项目资源的管理员保存。以预期修订和幂等键写入；编辑竞争时读回后合并 |
| 本次使用 | 在派发意图上另存经验名称、固定修订、采用理由、实际摘录、摘要和目标分工；启动后关联 task、run、attempt 和适用的 generation。旧运行回读当时采用的版本 |

**登记和查询。** 主控在退修或完成时先查同主题，已有判断可补证据或缩小适用范围。新判断先记候选；转为已核实须给出足以支撑其适用范围的证据。单次审阅发现能证明当次遗漏，将结论推广到一类任务需要相应依据。用户明确提出的项目约定可登记对应人工决定。默认查询先按项目和授权过滤，再在每条记录的最新修订中选已核实且适用者，按模块、任务类型和关键词匹配，返回匹配字段、例外及证据入口，并列按稳定名称排序、分页。候选可单独查阅；已过期、撤回或被取代的条目退出默认推荐。版本无法核实、证据已清理或两条建议冲突时展示具体缺口，由主控判断。项目无合适经验时照常派发。稳定且需反复遵循的方法可由维护者明确发布成项目 Skill。[现有资源校验与权限](../internal/application/team_resources.go) · [Agent 与 Skill 修订](go/team-workflow.md)

**从预览到接收者。** 主控可以只引用某条经验决定分工，把理由记在派发回执中；执行者确需的部分才选为摘录。预览列出目标、修订、原文片段和每个接收方。ATO 从项目权威库读取指定修订，核对原文片段、字节摘要和现有输入限额，改写的要求作为当次说明另记。具名 child 的 worker、单个 reviewer、联合审阅成员分别寻址；父任务材料留在父任务，final 只向其已配置的 reviewer 交付 Agent 材料。worker 提示、审阅包及受支持的实时输入均须应用相同接收范围。接收范围决定谁的提示中出现该文字，工作台读取另按当前任务权限。经验仅提供参考，宿主仍以冻结条件和当前产物独立验收。

**联合审阅与退修。** 定向范围覆盖 ATO 组装的每一轮提示。启用交叉审阅时，现有实现将首轮结论转给同组成员；预览及提交均拒绝仅向其中一人投递的摘录，并列出会接收回执的成员。可改为各成员独立审阅，或由主控显式选给整组。独立审阅的原始 finding 和派生摘要沿用该审阅材料的接收范围；向 worker 或其他成员组装退修反馈、交接摘要时，只引用获准共享的材料。若修复需要额外说明，由主控提供可交给 worker 的新输入。目标节点无法执行这些约束时拒绝定向交付。[交叉审阅回执](../internal/verification/reviews.go) · [worker 退修反馈](../internal/runtime/material.go)

**已有基础与拟议接口。** 当前 Go 的 `input-add --source-ref` 可给追加摘录带来源；单机普通任务支持首轮纯文本材料，已有审阅包会收集有效任务输入。需要补齐的是项目经验修订、首次受理时的定向快照和按 run 回查。CLI、REST、MCP 和工作台共用以下 Go 应用操作。[输入来源结构](../internal/ports/proof.go) · [worker 材料组装](../internal/runtime/material.go) · [审阅包](../internal/verification/package.go) · [输入修订](task-collaboration.md)

| 拟议入口 | 实际操作 |
|---|---|
| 项目资源 GET/POST `/api/v1/projects/{project_id}/team/experience` | 登记、核实、更正、取代，按条件查询或读取指定修订。写入返回修订和服务端摘要 |
| 项目派发预览及 `POST /api/v1/issues/{issue_id}/dispatches` | 校验经验归属、修订、接收方、权限与能力。预览与提交共用解析逻辑，派发回执记录实际采用的分工与快照 |
| 现有任务 evidence、运行详情及项目经验详情 | 按 run、成员和代次读取快照、投递见证、当次审阅或检查结果；从新发现回到对应经验登记反例 |

例如，用户只要求“修复重建后审批页取错产物，并独立核对兼容性”。主控可在一个独立任务中安排实现和审阅。若已有父任务及具名分工，以下为拟议的派发片段：`repair` 是已有子任务，`compat` 是该任务已配置的联合审阅成员，示例使用各成员独立审阅模式。只用于主控决策时可省略 `materials`。

```json
{
  "experiences": [{
    "name": "approval-after-rebuild",
    "revision": 2,
    "reason": "改动涉及历史审批读取，兼容性审阅须覆盖新旧产物。",
    "materials": [{
      "excerpt": "旧审批需能回读，新产物按新代次放行。",
      "recipients": [{"child": "repair", "role": "reviewer", "reviewer": "compat"}]
    }]
  }]
}
```

**经验撤销何时生效。** 入队时将选定快照与持久派发意图一同保存。首期以项目库首次提交 `markIssued` 为批准这次使用经验的时点。该事务与经验撤销按同一项目资源串行，在事务内复核固定修订、适用性、当前使用权限与接收范围，将快照摘要、主体和原生请求键绑定到发出记录。普通内容更新保留已选版本。撤销先提交时，待派发项得到拒绝回执，原生提交次数为零；批准先提交时，随后撤销仍允许这一次使用已冻结的快照。详情分别展示预览、入队、项目已批准发出、原生已受理。[现有项目派发事务](../internal/application/project_dispatch.go)

**恢复与修订。** 批准发出后中断，先用原主体、操作、原生请求键和正文查询原生回执。查到则关联同一 task；确定未受理时可按原请求继续，结果未知时保留待对账。已记录的经验批准仅适用于这份快照。项目、仓库、节点的执行授权、STOP 和回读权限仍由各自入口核验。执行节点确认任务、成员和摘要匹配后才启动。同键变更正文、目标或修订按冲突处理。替换和撤回都追加修订，绑定原材料及接收范围；扩大接收范围需另选材料并显式指定新接收者。已发出的字节保留历史，后续组包取最新有效修订。原 STOP 和子树重建条件继续生效。旧输入保持其原有可见范围；新字段缺省兼容历史摘要，旧 run 无经验来源时标“未记录”。定向交付上线前需校验目标节点支持该协议，持久格式变化执行显式迁移。

**定向材料如何结算。** 任务台账的修订和摘要固定当时的完整历史；按 run、代次、角色、成员与 attempt 另存该接收者所选材料 ID、有效修订、摘要及准备／提供回执。原生端有确认能力时另记确认，batch 的实际读取显示未知。worker 的产物覆盖其实现材料，审阅回执绑定同一产物和该成员的材料摘要。完成时分别核对冻结规格要求的实现与审阅，列出仍缺回执的成员和材料修订；不含定向材料的任务沿用原有 `covered_revision` 语义。[现有输入覆盖](task-collaboration.md)

例如，worker 按修订 1 交付后，仅给 reviewer 追加修订 2。尚未开始的审阅按新快照组包，worker 的产物继续覆盖修订 1。单机独立任务仅完成组包时，撤回与提供操作在同一事务边界竞争；撤回先提交则丢弃旧包，已关联的原生拒收也可按现有入口撤回。若已提供或可能送达，则用替代修订明确新要求，保留旧包和投递见证。集群独立任务的撤回窗口截止于首次宿主领取前；已派发子项按替代路径处理。旧包的迟到结论只入历史。旧材料可能已进入上下文时，使用干净会话在同一产物上按新摘要重审。只有 worker 实现材料变化或产物失效才重新执行相应实现；已结算子项按既有显式重建入口处理。[输入修订契约](task-collaboration.md)

**7.3 事件扩展、发行资格与统计。** 从现有事件/outbox 派生已授权的里程碑、ready、阻塞、故障和交付通知。外部 hook 使用配置固定的 argv 或认证客户端，事件变量作为数据传递；限制可见字段、执行时长和重放键。通知 hook 故障进自身回执，发布或审阅类 hook 则必须提供对应的成功证明。发行场景按目标平台和包摘要登记安装、服务就绪、创建首个任务、得到第一份有效结果的实机收据，复用宿主检查及制品清单。统计仅汇总等待时间、核验结果、重试原因、资源槽位利用率；沿用已有可见性和 telemetry 设置。运维交付可参考 Dori 的容器依赖固定与校验和，在 ATO 现有发行流程登记验证过的运行环境。[Dori hooks](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/src/hooks.ts) · [实机资格](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/src/builds.ts) · [容器参考](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/docs/container.md) · [ATO 发行与回滚](go/operator/go-release.md)

**验收。** 故障后可按 task 恢复到最近一份有证据的 checkpoint；候选经验需经选择才进入 brief；撤销先于项目批准时派发被拒，先获批准的原请求可按冻结快照对账；旧任务仍可查当时固定的资料；hook 反复失败仍能查询原任务结果；同版本不同包不能共用实机收据。

### 7.4 Linger 的分工、派发回看与经验修订

Linger 面向个人 Agent 协作，用户在房间里与主 Agent（Meta）对话，每项委派由独立副本（AlterEgo）执行，再把回报送回主会话。ATO 已有原主控、worker、reviewer、隔离工作树和宿主验收。下列提案复用这些入口，部署只需 ATO 和项目已配置的执行端。[委派生命周期][linger-delegate] · [ATO 父子任务合同](parent-child-tasks.md)

| 用户要回答的问题 | Linger 的做法 | ATO 已有基础与拟议改动 |
|---|---|---|
| 这次谁负责、交给谁？ | 团队协议按 Agent 标识列出入口、等待对象和交接目标，测试覆盖并行分发与汇合。[协议快照][linger-team] · [拓扑用例][linger-topology-test] | §1.2、§1.5 已有职责选择与冻结 DAG。由冻结规格生成只读分工单，显示当次职责、选用的 Agent 修订、交付物和上下游。运行时再附同代次父 checkpoint 已登记的产物。主控可以动态定责，项目只需为反复使用的方法维护 Agent 或 Skill 修订。[分工冻结](../internal/application/team_placement.go) |
| worker 回报后，下游能开工吗？ | 后台副本成功结束一轮会进入 `idle`，向 Meta 回报；侧栏可展开任务说明，另列执行端活动。[委派用例][linger-lifecycle] · [说明展开用例][linger-input] · [活动视图][linger-activity] | 在同一任务详情分别呈现派发与追加输入、执行端回报、宿主验收及父 checkpoint。前两者按 run/attempt 定位，后两者绑定适用产物与代次。沿用 ATO 的隔离工作树和获准制品引用，下游按冻结依赖放行。[父任务进度](go/parent-progress-and-validation.md) |
| 当时究竟发了什么？ | 侧栏可以回看主控的 brief 和补充说明。一次派发还涉及执行端的指令模板与动态上下文。[任务侧栏说明][linger-delegate] · [提示词边界][linger-prefix] | 当前 `worker_dispatch_open` 已记整段 worker 提示的 `prompt_sha256`、输入摘要与组装信息。先让工作台按 attempt 展示这些事实，再补记模板修订、各段字节数及省略理由。仅在存在获准留存、身份和摘要均匹配的派发原文时提供展开；其余明确显示“仅有摘要和组装记录”。回看范围限 ATO 交给执行端的文本。[派发记录](../internal/storage/sqlite/runs.go#L691) · [材料组装](../internal/runtime/material.go) |
| 加入职责和经验要多花多少 token？ | Linger 按模型上下文窗口选择指令档位，显式划出静态前缀；测试会更换房间和 Agent，比较同档模板的前缀字节。[档位选择][linger-tier] · [前缀复用用例][linger-prefix-test] | ATO 当前 worker 组包上限为 128 KiB，按字节计。先区分固定指令、职责、经验摘录与任务输入的体积，再用同模型、同任务做有无摘录的配对测量。将估算 token 与 provider 返回的输入、缓存及计费用量分别展示，缺失项标未知。稳定前缀作为后续实验，完整保留冻结合同、隔离要求和输出约定。[材料预算](../internal/runtime/material.go) · [用量归集](../internal/provider/usage.go) |
| 哪份证据还支持这条分工经验？ | Wiki 修订校验来源；已有引用在重排或增加来源后保持标识稳定。[修订规则][linger-wiki] · [来源用例][linger-sources] | §7.2 的项目经验修订保留稳定的任务、run、产物和回执引用，记录新增证据、反例、撤回理由和已清理证据。主控可仅用它解释本次分工；确需执行者读取时，才定向投递选定摘录。编排内核只处理已选输入及其来源，沿用项目权限。[输入与回执](task-collaboration.md) |
| 任务在等节点还是等模型？ | 模型网关可直接观察端点队列，按优先级和到达顺序分配端点容量。[模型调度][linger-model] · [排队用例][linger-queue-test] | §3.4、§4.2 将节点槽位和端点等待分开呈现。槽位以 ATO 租约为据，端点排队仅在执行端提供相应证据时显示，同时注明来源与时间。只有节点记录时，端点状态显示未知，保留现有准入策略。[节点槽位](../internal/storage/postgres/slots.go) |

## 8. 实施、兼容与验收

先按各参考项目涉及的故障窗口核对现有 Go 实现，再实施有缺口的能力。通用功能可在既有 Codex、DSH 等 provider 上独立交付。各包交付条件如下。

| 工作包 | 依赖与主要交付 | 通过条件 |
|---|---|---|
| 0 契约基线 | 从既有 [run 时间线](../internal/integrationtests/run_timeline_test.go)、[决定回执](../internal/integrationtests/decision_receipt_test.go)、[宿主交接](../internal/integrationtests/host_check_handoff_test.go) 和 [Observer 去重](../internal/observer/failure_dedupe_test.go) 建立覆盖表 | 每个故障窗口明确状态写入方、公开回读入口及预期副作用次数 |
| A 请求与分工 | 复用 validate/submit、input、事项派发和父 checkpoint，建立来源映射、分工理由和模板预览 | 重复事件只派发一次，选定职责、材料覆盖及依赖放行都能查回相应代次（§1、§7.2） |
| B 渠道与决定 | 依赖 A 的来源绑定和现有 outbox；先飞书/Telegram，再按能力接 Slack/Discord | 卡片编辑、人工决定、入站重放、撤权均可跨渠道核对（§2） |
| C 启动与恢复 | 复用 provider doctor、run/epoch/STOP；首版交付启动见证、原节点恢复与只读交接包；同任务迁移单列试点 | 能区分握手、输入确认、用户暂停、进程清理及结果未知（§3） |
| D 观察、容量与成本 | 复用 Observer、节点租约和 trace，从节点执行入口预留容量，向待办提供只读容量信息 | 同来源有效游标续读无缺口，过期重同步时标出未覆盖区间；槽位不超发，用量不重复累计；退修前后检查可对齐，回放能定位等待或观测缺口（§4） |
| E 验收与返修 | 复用宿主检查、reviewer、决定实例和最终产物，关联外部完成信号 | 缺项可定位，迟到评估不能通过新产物（§5） |
| F 发布与清理 | 依赖 E；在外部发布端实现 PR 与直接合并回执，工作台展示独立收尾进度 | 送审 head 可追溯至已验收产物，换头或改投后的旧授权失效，区分事项登记与发布者核验，支持推送丢响应、远端分支前进及部分清理后的对账（§6） |
| G 交接、复用与发行 | 先复用现有任务证据维护项目经验，再与 A、C、E 关联定向输入、工作日志、项目 Skill、hook、实机资格与报告 | 按 run 回读经验快照和真实交付状态；撤销按项目首次批准发出的提交顺序生效，实机收据绑定确切发行包（§7） |

**SoduWork 相关交付顺序。** E 与 F 先用已有回执产出 §6.5 的只读摘要，覆盖正常验收和前台结案；B 与 D 同期选一条迟到通知，定位最后可证实的一跳。复现明确后，在对应组件验收终态后的普通进度合并。C 再按实际派发需求试点 §3.4 的模型能力诊断，记录实测次数、耗时和未知覆盖。§5 的子结果晚到用例纳入相应 provider 的资格验证；跨端转移沿用 C 的唯一 owner 前提。

**项目经验分期（A、D、G）。** 首期由 A 与 G 交付 ATO 项目内经验登记和检索、动态分工预览、入队快照、首次批准发出时的经验校验及按 run 回读。主控可只用经验决定职责，项目可沿用现有模板、Agent 和 Skill；该期可独立验收。第二期接通成员定向快照、审阅回执与反馈范围，先验首次派发，再开放运行中追加、替换及撤回；单机、集群和混合版本均按节点能力准入。第三期由 D 与 G 交付运行比较、父任务回放和从审阅发现登记更正。每期都以空经验项目回归原有派发路径。

**SudoWork 参考项的交付顺序。** 优先用工作包 0、A、D、E 的既有读面交付父任务泳道详情：按 §1.5 取双向依赖，按 §2 回答四个问题，用 §4 的最近见证解释等待，从 §5 打开适用产物。第二步由 B、C、D 补足追溯所缺的来源事件、唤醒去重和重启对账；首版缺证的字段直接标未知。第三步由 F、G 接入已有外部发布者的交付摘要。三步可用现有 ATO provider 独立验收；SudoWork 的桌面端、Moss 服务和 Team 运行时留在各自产品中。若以后从 SudoWork 会话发起 ATO 任务，可另行评估其作为受限 MCP 客户端的授权与回执。

**Agent Teams AI 参考项的交付顺序。** E 先用现有 attempt diff 和文件级缺口生成可审阅范围摘要，D 在父任务详情关联阻塞方、当前等待项和最近见证。出现跨团队交接需求时，再由 A、B 的适配器保存源消息与 ATO 输入修订的映射，沿用已授权的任务输入入口。桌面直接修改文件的操作留在外部编辑器，ATO 上的修改走既有退修和验收。

**数据演进。** 原始请求和既有冻结 spec 的摘要照旧回读。新字段为可选；旧任务未提供的事实显示“无此记录”。第一版的 backlog、渠道消息绑定和发布回执分别由拥有该外部动作的组件持久化。新索引对认领键、事件键或卡片绑定施加唯一约束。需要跨进程更新时用版本比较和事务；跨库提交使用“持久意图、执行、对账、投影”的顺序。只有新增核心持久字段的工作包才安排对应 SQLite、PostgreSQL 或项目协作库的显式迁移，并覆盖旧版只读回显和降级边界。权限过滤发生在分页和汇总之前。

**启用与退场。** 新渠道、主动取项、外部核验、跨端转移、资源槽位分别启用。先以只读投影或 dry-run 对照现有任务，再在一个授权项目打开写入。关闭时先停止接受新操作，对已 issued/unknown 的动作保留原所有者及对账入口；对账完成后停用消费者。两套消费者切换时使用相同业务键，避免给用户推送双份完成消息。公开发行实现按 ATO 的 MIT 项目独立实现协议；Dori 采用 Sustainable Use License 1.0，直接引入其源码、素材或脚本需另行核对使用与分发条款。[Dori 许可证](https://github.com/sisyphuslabs/dori-superagent/blob/9c3b095/LICENSE) · [ATO 许可证](../LICENSE)

**Linger 参考项的交付顺序。** A、D、E 先用冻结规格、派发事件和验收回执交付只读分工单及按次派发回看。G 在 §7.2 的项目经验修订中加入逐条证据变更。D 取得分段字节基线后再试验稳定前缀并比较 provider 实测用量。C、D 在执行端能提供排队证据时补充端点等待视图。

### 端到端验收

在飞书或 Telegram 发起 A、B 两项任务，A 是有依赖子项的代码交付，B 是本地报告。A 收到补充材料，运行期间模拟节点失联，恢复后读回同一任务及输入修订；B 在 A 等待人工时独立完成。A 最终产物通过验收后，分别在直接推送和 PR 两种配置下验证远端回执。在“远端已产生副作用、本地尚未结算”处中断发布者，再次启动后只对账和清理。最终原线程各有对应的结果，工作台可从任务追溯到决定实例、验证 run、产物、外部证据及收尾结果。用现有 ATO 执行端验收。同一获授权主体经 ATO 的 REST 和 MCP 入口用同一操作、原请求键及原参数重放 A，应返回原 task ID，任务数和 run 数均不增加。另用既有老任务和不启用新功能的项目核对兼容性。

**项目经验闭环。** 在仅部署 ATO 的项目内先完成一项含审阅的任务，从其回执登记示例经验并核实为修订 2。首期仅提供下一项任务的目标，验证预览能解释独立复核的理由，入队、批准发出、原生受理与旧 run 回读均可核对修订 2 的同一份快照。发布仅适用于旧格式的修订 3 后，新任务按修订 3 匹配，纯文案任务可跳过。第二期以唯一可识别的摘录定向给独立审阅的 `compat`，让它在 finding 中逐字引用；检查另一成员的实际提示、worker 退修包和交接摘要均未带入该摘录。开启交叉审阅后，同一专属请求在预览及受理都被拒绝且零启动；显式选给全组后允许双方实际收到。另验跨项目查询、撤权、未知投递、无确认的 batch、旧数据及停用新功能。

**父任务泳道验收：ATO Go 重构。** 用既有 provider 建“任务派发”“结果回写”“端到端联调”三张卡，第三张显式消费前两项产物。按以下顺序在看板、status 和 trace 核对同一批事实：

1. 前两张卡在各自工作树并行。打开联调卡能看到两个上游；从任一上游能反查联调卡。固定五列始终可见，切换泳道仍可打开相同任务。
2. 派发子 run 已结束，故意推迟父 checkpoint。看板给出待登记的责任方；登记后联调卡仍显示缺少回写产物。让回写先失败，再返修通过；失败代次保留依赖和证据，只有两项当前产物均获准后才放行。
3. 使用集成候选处理一次“给示例仓库 README 补启动命令”的请求。示例任务号关联接单运行、实际差异和最终状态；执行主机的检查回执回到重构项目的联调卡。先在写完文件后暂缓宿主检查，示例任务显示执行中或校验中，联调项待核验。再让宿主结算并记录同一 task、run、产物的终态事件。投影尚未读到该事件时显示待同步；注入投影已处理该事件却仍显示执行中的故障，只有此时判状态回写失败。正常路径须核对终态与预期交付均匹配。
4. 检查期间暂停输出、暴露 Git 采样缺口，再令控制端断连重启。可见最后进程观测和缺失来源，重读同一回执不会重复启动。恢复后父任务摘要可打开最终集成提交、对应检查和历史候选；权限受限者只能读到其获准的成员与产物。

### 效果评估

Dim 把分支协作、上下文压缩、进展更新和事件订阅写成可重复的任务场景。ATO 已有同场景比较单 worker、DAG 和 reviewer 的合成编排基准。可用 ATO 自身的夹具复现这些场景，在同一输入、同一候选产物与同一最终检查下比较三种执行方式。模型措辞可以不同，判断依据取自实际回执与产物。[Dim 场景夹具][scenarios] · [ATO 现有编排基准](go/operator/task-followups.md)

- **调查型任务**：给出重试实现和遗漏边界的测试，一条调查线读实现，另一条读测试。检查最后能否引用正确位置、说明遗漏的断言；记录开线次数、重复读取和耗时，判断分支的协调成本。
- **交付型任务**：两个组件各有交付物，其中一个接口在返修后改变。比较单 worker、DAG 和带 reviewer 的执行；核对最终验收是否针对集成后的树，以及哪个下游被重新验证。记录漏验、重复宿主命令和人工介入次数。
- **交互型任务**：进行中补充一条输入，执行端随后失联，用户从另一个渠道答复。独立核对新输入是否被产物覆盖、答复实例是否匹配、通知与真正需要的人工动作各有几次。

合成场景给出可重复的状态和副作用断言。评估真实模型时记录版本、配置、样本数、通过率、耗时及用量覆盖，分别报告失败样本。单次运行用于核对路径，多次可比样本才用于取舍默认策略。

### 故障窗口与公开入口断言

| 故障注入位置 | 恢复后应从公开入口观察到的结果 |
|---|---|
| 同时编辑经验；入队后、批准发出前撤销经验 | 并发编辑按预期修订返回冲突。撤销先提交的派发得到拒绝回执，原生任务与启动数均为零。 |
| 批准发出后、原生受理前撤销经验，再重启派发端 | 其他授权有效且未 STOP 时，原键和冻结快照可完成一次受理、一次初始启动；用新键再选已撤销经验被拒。 |
| 原生已受理但应答丢失，随后撤销经验 | 重放找回同一 task，启动次数不增加；有读权限者按 run 查回原快照及定向摘录。 |
| 宿主已写检查终态，通知尚未入队 | 用原 run、product 和检查事件找回应通知的事实。重复恢复两次，检查命令的可计数副作用共一次，授权路由只有一个逻辑通知。 |
| outbox 已开始外发，外部消息 ID 尚未确认 | 用原 delivery/attempt 对账；有外部凭证才能确认，未能确认时保持未知。重新打开工作台不会触发发送。 |
| 子 run 已结算，父 checkpoint 尚未记录 | 同一代次只登记一次产物和依赖回执；下游只在父权威登记通过后放行。旧代次迟到回执保留但不能推动新代次。 |
| trace 翻页期间有新事件，或 checkpoint 超过 24 小时 | 第一窗口固定 watermark；有效 checkpoint 能读到新增事件。游标过期后重新同步，核对可读事件及明确的历史缺口。 |
| 父任务游标已确认到 40，41 失败、42 已产生业务效果；消费者重启，随后 ACK 应答丢失 | 缺口期间确认位置仍为 40。重启补办 41，按 receipt ID 跳过 42 已完成的效果，再以 42 的游标和 receipt ID 累计确认。重连读回 42，两条业务效果各一次。 |
| 仅给 reviewer 追加材料；单机在组包后、提供前撤回，集群在首次宿主领取前撤回 | 撤回胜出，旧包提供次数为零；按最新有效材料审阅。单机 worker 已交付的用例中，worker 启动次数不增加。 |
| reviewer 已收到旧材料，或投递确认丢失；另测集群已首次领取 | 直接撤回被拒，替代修订可登记。旧会话可能已获材料时，用干净会话重审；只有新摘要对应的回执可结算，旧包、旧结论与实现产物仍可分别回读。 |
| 活跃轮次收到补充材料、STOP 或过期评审 | 原生输入确认、产物覆盖、取消和验收分别可查。旧输入、旧评审均不能使新产物通过，STOP 后不自动启动。 |
| 收到 worker、检查节点或 ACP 会话的响应前失联 | 只有可关联的终态才能结算。重新读取证据不执行命令。恢复操作与下一次 resume 有各自回执。 |
| 清理阶段或用量记录提交后进程退出 | 重开后只续办属于原身份的清理，对重复用量样本去重。原产物、检查、成本覆盖及未决资源均可查。 |
| 同仓库 PR 目标正确且检查通过，但 head 属于另一份产物 | 重建的预期 tree 与送审 tree 不符（直接交付时 SHA 不符）。保留恢复引用，入队、合并及清理次数均为零。 |
| Git 发布者收到远端结果前退出 | 保留发布意图和恢复引用。点读远端确认目标后只补清理，原任务、检查和推送均无重复副作用。 |
| 暂停期间重复唤醒，重启后又读到同一主机回执 | 输入及回执逐条可查，STOP 保持生效；恢复同一发生实例最多启动一次，旧故障提示可回看。 |
| 新旧候选的文件同名，或一个发布目标返回未知 | 正常新增候选保留仍获准的版本；显式重建后当前项待验，历史下载可读，下游及发布预检拒绝旧版本。发布者仅对账该目标，其他目标的回执仍有效。 |
| 普通 submit 与迁移竞争目标最后一个槽，分别让双方先取得容量锁；迁移提交应答丢失 | 每次仅一方取得最后一个预留。迁移落败时可查原绑定与原预留，迁移成功时该任务只在目标节点占一份预留。按原键对账后两端计数与提交结果一致。 |
| 节点迁移冻结输入后断线，或资源预留后复用 PID | 试点中目标领取新 epoch 后旧节点恢复，旧 owner 无法领取、注入输入或登记迟到产物；DAG 仅在有父权威变更协议时验收新绑定。未证实退出的进程不重派，槽位需经身份核对才能归还，待对账输入不重复注入。 |
| 终态回执已展示，随后重放旧 run 的进度包 | 在支持合并的接收端，工作台及原线程仍显示终态；有效的新 run 可独立展示。采样、外发、回执和可观测的展示记录各自能定位；未知的一跳明确标注。 |
| Runner 离线至队列满，重连收到重复或错序 ACK | 未确认包和游标可恢复；错误流、序号或摘要不能删除包。重复投递只产生一次消费效果和零次新增执行。 |
| 导出时产物或需求修订发生变化，或查看者失去附件权限 | 提示刷新或标出不可用项。重新导出的逐项证据只引用当前可见的固定版本，保留测试中止、人工结案及历史验收的区别。 |
| 同一适配器已就绪，模型配置改变或实测超时 | 预览能区分适配器就绪、旧代次实测和当前未知。无授权的查询不会发起付费探测，耗尽预算后停止探测。 |
| ACP 父会话 idle 后子结果晚到，或等待时收到 STOP | 正常路径待同一 prompt 的子结果结算后再交宿主验收；取消路径可查剩余子活动和终态。其他会话的结果无法结算本次派发。 |

用临时 HOME、ATO_HOME、CODEX_HOME、合成 Git 仓库和可计数的本地副作用覆盖上述窗口。关键交接使用真实 SQLite 与独立子进程终止；涉及集群权威、租约和撤权的场景另用临时 PostgreSQL 与节点夹具。可将 STOP、代次变化、回执迟到的有限交错先写成小模型，再用公开入口用例验证实际实现。记录夹具覆盖、真实 provider 资格和实际部署三个层次；Go 实现变更沿用仓库规定的 vet 与隔离 race 套件。[Dim 故障实验][handoff] · [有限模型与实际边界][ranges] · [ATO 维护约定](../AGENTS.md)

### 参考覆盖索引

Linger 的团队交接、派发回看、用量、经验来源及端点排队见 §7.4，实施顺序见 §8。

CCG 的策略路由、定向材料、并行依赖、文件分工和多模型会诊见 §1.6。

| 功能域 | Dori 的参照 | Dim 的参照 | SoduWork 的参照 | SudoWork 的参照 | 对应设计 |
|---|---|---|---| --- |---|
| 受理与协作 | brief、lane、backlog、duty、收件箱 | Workflow、调查分支、协作、队列与转向、Scheduler/EventHub | 需求经办人、Harness 内分工及 Hub 并行派发 | Team 成员、双向依赖、忙闲判断 | §1、§2 |
| 运行与恢复 | 启动、接管、共享 host、暂停、迁移日志、重启清点 | 能力/权限、临时 MCP、后台任务、请求恢复及阶段档案 | 交接准备与提交、准入回执、模型分项实测 | 唤醒合并、未读交接恢复、协议版本 | §3 |
| 观测与资源 | freshness、guard、heavy slots、工作日志 | 历史分页与增量、用量、上下文窗口、有界报告 | Runner 持久事件、精确 ACK、队列背压 | 成员静默与故障诊断、用量覆盖、分页 trace | §4、§7 |
| 验收与交付 | 完成信号、异议、固定 head 的 PR 审阅与合并、清理、实机资格 | 对应轮次的 evaluator、独立阶段档案、worktree 归属 | 证据指纹、固定版本摘要、子 Agent 结算 | 会话文件聚合、托管任务的制品和验证 | §5、§6、§7 |
| 扩展与验证 | 渠道、线程、语音、经验、hook、容器和统计 | 工具注册、Recall、故障窗口和场景评估 | 迟到通知、配置变化、父会话先于子结果进入 idle 的用例 | 渠道配对、ShareOne 托管、Moss 契约来源 | §2、§7、§8 |

[Agent Teams AI 的团队交接与代码审阅](#agent-teams-ai-的团队交接与代码审阅)对照 §1.2 的输入回执、§1.5 的依赖、§4.1 的活动观测和 §5 的差异证据。§8 列出交付顺序。

补充参考的落点：Ruflo 的专业职责与任务模板用于 §1.2，运行比较与事件回放用于 §4.5。§7.2 将 Dori 的经验提炼、Dim 的循源回读及前次专业分工调研整合为 ATO 项目资源，由 §8 的项目闭环验收核对。Ruflo 的 `agent_spawn` 登记角色、通用 `task_complete` 记录调用方结果；ATO 的启动、独立检查与产物授权仍分别以 §3、§5、§6 的回执为准。[Ruflo Agent 登记][ruflo-spawn] · [任务完成实现][ruflo-complete] · [Multica 团队交接参考](multica-collaboration-delivery.md)

OpenPals 的修订冲突反馈、写入范围比较和断线补读对应 §2.4 的 ATO 工作台改进。[任务状态机用例][op-hub-test] · [镜像续读用例][op-mirror-test]

[atai-readme]: https://github.com/777genius/agent-teams-ai/blob/94ab220c1e3cc13a014153b32825a81e2d18610d/README.md
[atai-send]: https://github.com/777genius/agent-teams-ai/blob/94ab220c1e3cc13a014153b32825a81e2d18610d/src/main/services/team/CrossTeamService.ts#L133-L373
[atai-dedupe]: https://github.com/777genius/agent-teams-ai/blob/94ab220c1e3cc13a014153b32825a81e2d18610d/src/main/services/team/__tests__/CrossTeamService.runtimeDedupe.test.ts#L176-L329
[atai-edge]: https://github.com/777genius/agent-teams-ai/blob/94ab220c1e3cc13a014153b32825a81e2d18610d/src/features/agent-graph/renderer/ui/GraphBlockingEdgePopover.tsx
[atai-stall]: https://github.com/777genius/agent-teams-ai/blob/94ab220c1e3cc13a014153b32825a81e2d18610d/src/main/services/team/stallMonitor/TeamTaskStallPolicy.ts
[atai-touch]: https://github.com/777genius/agent-teams-ai/blob/94ab220c1e3cc13a014153b32825a81e2d18610d/src/main/services/team/stallMonitor/TaskProgressSignalClassifier.ts
[atai-policy]: https://github.com/777genius/agent-teams-ai/blob/94ab220c1e3cc13a014153b32825a81e2d18610d/agent-teams-controller/src/internal/reviewFlow.js
[atai-diff]: https://github.com/777genius/agent-teams-ai/blob/94ab220c1e3cc13a014153b32825a81e2d18610d/src/shared/utils/taskChangeReviewability.ts
[atai-apply]: https://github.com/777genius/agent-teams-ai/blob/94ab220c1e3cc13a014153b32825a81e2d18610d/src/main/services/team/ReviewApplierService.ts#L438-L533

[linger-base]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/README.md
[linger-license]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/LICENSE
[linger-delegate]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/docs/task-delegation.md
[linger-team]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/apps/teamhub/internal/teammd/topology.go#L61
[linger-topology-test]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/apps/teamhub/internal/teammd/topology_test.go#L27
[linger-lifecycle]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/apps/teamhub/tests/integration/task_delegation_lifecycle_test.go#L164
[linger-input]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/apps/web/src/features/rooms/task-sidebar/adapters/task-input-bubble.test.tsx
[linger-activity]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/apps/web/src/features/rooms/task-sidebar/adapters/runtime-trajectory-view.tsx
[linger-prefix]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/apps/node-services/src/agent/prompt/prefix-boundary.ts
[linger-tier]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/apps/node-services/src/agent/prompt/instruction-tier.ts
[linger-prefix-test]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/apps/node-services/tests/agent/agent-features/context-instructions.test.ts#L317
[linger-wiki]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/docs/wiki-and-memory.md
[linger-sources]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/apps/node-services/tests/llm-wiki/wiki-candidate-validation.llm-wiki.test.ts#L379
[linger-model]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/docs/model-scheduling.md
[linger-queue-test]: https://github.com/simplexai-labs/linger/blob/92989ff6af968e00d0827c095656d4000d6318a2/apps/node-services/tests/agent/runner-gateway/model-queue.test.ts#L77

[op-base]: https://github.com/chishan-ai/openpals/blob/a0343cc8c238c4669392be2a121140578d5c2ba2/README.zh.md
[op-claim]: https://github.com/chishan-ai/openpals/blob/a0343cc8c238c4669392be2a121140578d5c2ba2/packages/host/src/hub/tasks.ts#L244-L302
[op-scopes]: https://github.com/chishan-ai/openpals/blob/a0343cc8c238c4669392be2a121140578d5c2ba2/packages/host/src/hub/tasks.ts#L94-L136
[op-sync]: https://github.com/chishan-ai/openpals/blob/a0343cc8c238c4669392be2a121140578d5c2ba2/packages/host/src/node/sync-session.ts#L188-L252
[op-budget]: https://github.com/chishan-ai/openpals/blob/a0343cc8c238c4669392be2a121140578d5c2ba2/packages/host/src/bridge/agent-bridge.ts#L1111-L1149
[op-tool]: https://github.com/chishan-ai/openpals/blob/a0343cc8c238c4669392be2a121140578d5c2ba2/packages/host/src/bridge/agent-bridge.ts#L311-L325
[op-review]: https://github.com/chishan-ai/openpals/blob/a0343cc8c238c4669392be2a121140578d5c2ba2/packages/host/src/hub/tasks.ts#L375-L427
[op-worktree]: https://github.com/chishan-ai/openpals/blob/a0343cc8c238c4669392be2a121140578d5c2ba2/packages/host/src/bridge/agent-bridge.ts#L1041-L1092
[op-hub-test]: https://github.com/chishan-ai/openpals/blob/a0343cc8c238c4669392be2a121140578d5c2ba2/tests/room-hub.spec.ts#L473
[op-mirror-test]: https://github.com/chishan-ai/openpals/blob/a0343cc8c238c4669392be2a121140578d5c2ba2/tests/mirror-store.spec.ts#L109-L282

[ccg-base]: https://github.com/fengshao1227/ccg-workflow/tree/310c23c878966a8f4ab6163d2a03883e1c0e0185
[ccg-package]: https://github.com/fengshao1227/ccg-workflow/blob/310c23c878966a8f4ab6163d2a03883e1c0e0185/package.json
[ccg-go]: https://github.com/fengshao1227/ccg-workflow/blob/310c23c878966a8f4ab6163d2a03883e1c0e0185/templates/commands/go.md
[ccg-strategy]: https://github.com/fengshao1227/ccg-workflow/blob/310c23c878966a8f4ab6163d2a03883e1c0e0185/templates/engine/strategies/full-collaborate.md
[ccg-task]: https://github.com/fengshao1227/ccg-workflow/blob/310c23c878966a8f4ab6163d2a03883e1c0e0185/templates/hooks/task-utils.js
[ccg-state]: https://github.com/fengshao1227/ccg-workflow/blob/310c23c878966a8f4ab6163d2a03883e1c0e0185/templates/hooks/workflow-state.js
[ccg-context]: https://github.com/fengshao1227/ccg-workflow/blob/310c23c878966a8f4ab6163d2a03883e1c0e0185/templates/hooks/subagent-context.js
[ccg-wrapper]: https://github.com/fengshao1227/ccg-workflow/blob/310c23c878966a8f4ab6163d2a03883e1c0e0185/codeagent-wrapper/executor.go
[ccg-team]: https://github.com/fengshao1227/ccg-workflow/blob/310c23c878966a8f4ab6163d2a03883e1c0e0185/dsh-ccg/src/team.js
[ccg-owns]: https://github.com/fengshao1227/ccg-workflow/blob/310c23c878966a8f4ab6163d2a03883e1c0e0185/dsh-ccg/src/memory.js
[ccg-panel]: https://github.com/fengshao1227/ccg-workflow/blob/310c23c878966a8f4ab6163d2a03883e1c0e0185/dsh-ccg/src/crosscheck.js
[ccg-dsh]: https://github.com/fengshao1227/ccg-workflow/blob/310c23c878966a8f4ab6163d2a03883e1c0e0185/dsh-ccg/package.json

[sudo-base]: https://github.com/sudoprivacy/sudowork/tree/039fe8d9934d1932b98552a858b02efd52dbbdde
[sudo-release]: https://github.com/sudoprivacy/sudowork/blob/v0.2.20/package.json
[sudo-store]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/apps/desktop/src/process/services/team/TeamStore.ts
[sudo-board]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/apps/desktop/src/process/services/team/TaskBoard.ts
[sudo-members]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/packages/renderer/src/pages/team/components/TeamMemberListTab.tsx
[sudo-run]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/apps/desktop/src/process/services/team/TeamRun.ts
[sudo-wake]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/apps/desktop/src/process/services/team/SlotWakeGate.ts
[sudo-drain]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/apps/desktop/src/process/services/team/RecoveryDrain.ts
[sudo-crash]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/apps/desktop/src/process/services/team/CrashRecovery.ts
[sudo-cron]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/apps/desktop/src/process/services/cron/CronBusyGuard.ts
[sudo-channels]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/apps/desktop/src/channels/ARCHITECTURE.md
[sudo-external]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/packages/renderer/src/pages/external-agents/ExternalTaskEvidence.tsx
[sudo-hosted]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/packages/renderer/src/pages/hosted-agents/HostedTaskEvidencePanel.tsx
[sudo-contract]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/packages/contracts/task.source.lock.json
[sudo-files]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/apps/desktop/src/process/services/deliverables/DeliverablesService.ts
[sudo-share]: https://github.com/sudoprivacy/sudowork/blob/039fe8d9934d1932b98552a858b02efd52dbbdde/apps/desktop/skills/shareone/SKILL.md

[sw]: https://github.com/mdiri-ai/SoduWork/blob/405c26cf896cae57495eb8d63673c02c8e98a7ff/README.zh-CN.md
[sw-outbox]: https://github.com/mdiri-ai/SoduWork/blob/405c26cf896cae57495eb8d63673c02c8e98a7ff/hub-backend/app/services/runner_event_outbox.py
[sw-transfer]: https://github.com/mdiri-ai/SoduWork/blob/405c26cf896cae57495eb8d63673c02c8e98a7ff/hub-backend/app/services/conversation_handoffs.py
[sw-reconcile]: https://github.com/mdiri-ai/SoduWork/blob/405c26cf896cae57495eb8d63673c02c8e98a7ff/hub-backend/app/services/dispatch_reconcile.py
[sw-refs]: https://github.com/mdiri-ai/SoduWork/blob/405c26cf896cae57495eb8d63673c02c8e98a7ff/hub-backend/app/services/acceptance_evidence_refs.py
[sw-summary]: https://github.com/mdiri-ai/SoduWork/blob/405c26cf896cae57495eb8d63673c02c8e98a7ff/hub-backend/app/services/acceptance_summary.py
[sw-probe]: https://github.com/mdiri-ai/SoduWork/blob/405c26cf896cae57495eb8d63673c02c8e98a7ff/hub-backend/app/services/model_capability_probe.py
[sw-generation]: https://github.com/mdiri-ai/SoduWork/blob/405c26cf896cae57495eb8d63673c02c8e98a7ff/hub-backend/app/services/model_capability_generations.py
[sw-settle]: https://github.com/mdiri-ai/SoduWork/blob/405c26cf896cae57495eb8d63673c02c8e98a7ff/hub-backend/app/services/dsh_acp_settlement.mjs
[ruflo-roles]: https://github.com/ruvnet/ruflo/tree/c61201eb94c4c47dae03239f0f6da2de43cba23d/plugins/ruflo-ai-team/agents
[ruflo-workflows]: https://github.com/ruvnet/ruflo/blob/c61201eb94c4c47dae03239f0f6da2de43cba23d/plugins/ruflo-workflows/README.md
[ruflo-compare]: https://github.com/ruvnet/ruflo/blob/c61201eb94c4c47dae03239f0f6da2de43cba23d/plugins/ruflo-console/hooks/data/wf-compare.ts
[ruflo-replay]: https://github.com/ruvnet/ruflo/blob/c61201eb94c4c47dae03239f0f6da2de43cba23d/plugins/ruflo-console/hooks/data/wf-replay.ts
[ruflo-spawn]: https://github.com/ruvnet/ruflo/blob/c61201eb94c4c47dae03239f0f6da2de43cba23d/v3/@claude-flow/cli/src/mcp-tools/agent-tools.ts#L577
[ruflo-complete]: https://github.com/ruvnet/ruflo/blob/c61201eb94c4c47dae03239f0f6da2de43cba23d/v3/@claude-flow/cli/src/mcp-tools/task-tools.ts#L422

[ato]: https://github.com/Aias00/agent-task-orchestrator/tree/f644a85c23d19c73aba8a53a17468df3977faff0
[dim]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/README.md
[branch]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/timeline-branches.md
[workflow]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/plugins/Workflow.md
[workflow-test]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/crates/dim-workflow/tests/script_owner_flow.rs
[goal-test]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/crates/dim-goal/tests/goal_evaluator_flow.rs
[schedule]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/plugins/Scheduler.md
[hub]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/plugins/EventHub.md
[collab]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/plugins/Collaboration.md
[input]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/input-queue-recovery.md
[prompt]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/model-prompts.md
[recall]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/plugins/Recall.md
[questions]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/crates/dim-agent-questions/tests/questions_flow.rs
[tools]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/architecture/rust-agent/plugins/ToolRegistry.md
[handoff]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/examples/timeline-handoff-verification.md
[tail]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/tests/integration/tests/timeline_tail.rs
[ranges]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/examples/query-range-verification.md
[background]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/background-task-list.md
[wait]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/examples/wait-contract-experiment.md
[permission]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/adr/009-permission-decides.md
[mcp-temp]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/plugins/TemporaryMcp.md
[worktree]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/worktree-management.md
[model-recovery]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/plugins/ModelRecovery.md
[export]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/appserver/timeline-export.md
[acp]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/acp-gateway-implementation.md
[usage]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/adr/023-context-usage.md
[owner]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/adr/021-reads-follow-the-state-owner.md
[report]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/plugins/Report.md
[attachments]: https://github.com/arcships/dim/blob/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/docs/design/plugins/Attachments.md
[scenarios]: https://github.com/arcships/dim/tree/6ee758ad61b4ba13f2972fe8cae19eef26efaaab/xtask/scenario-eval
