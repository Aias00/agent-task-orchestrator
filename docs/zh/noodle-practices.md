# 从 Noodle 看 ATO 如何安排工作、调整计划和核对交付

2026-12-31 · 设计建议，待评审 · 对照 [ATO d739d43e](https://github.com/Aias00/agent-task-orchestrator/tree/d739d43e69d55a97111a88fd9891b904a9189e11)、[Noodle v0.1.5](https://github.com/poteto/noodle/releases/tag/v0.1.5) 和 [Noodle 82d2921](https://github.com/poteto/noodle/tree/82d2921c52370f23f29086de81ccfb600939c037)

同一条工单先要求复现导出超时，后来又要求修复。主控要判断已有工作能复用多少，哪些步骤可以并行，新补的大样本有没有进入验证。即使工作分支上已经有修复提交，还要核对最终验收、目标分支和工单回写。

**ATO 可以借鉴 Noodle 的调度方式，在派发前解释为什么这样安排，在执行后逐项核对哪些要求已经兑现。** 下文 13 项均为候选。已有能力按上述源码版本描述，示例中的建议和验收条件供评审使用。

[Noodle 与 Cursor Plugins 合并评审稿](noodle-cursor-plugins.md)沿用这条导出工单，提供[可预检的四成员任务图](noodle-cursor-plugins.md#可以直接预检的版本)、[27 项建议对照](noodle-cursor-plugins.md#两个专题如何合并)和[统一验证顺序](noodle-cursor-plugins.md#建议先做什么)。本页保留 Noodle 的原始编号、源码依据与两版 Git 实验。

## 五个方向可以怎样并行验证

| 方向 | P1 先用现有证据验证 | P2 将已有步骤串起来 | P3 利用可比记录改进 |
| --- | --- | --- | --- |
| 需求识别 | [02 决策简报](#02-标出本轮要做的决定) | [01 待办与任务关联](#01-关联待办与已有任务) | — |
| 计划编排 | [03 技能与模板建议](#03-说明技能和模板何时适用) | [04 计划草稿与预检反馈](#04-让预检结果回到计划草稿) | — |
| 调度与执行 | [06 等待原因与解除条件](#06-解释任务在等什么) | [05 执行者、审阅者与节点组合](#05-按阶段选择执行者审阅者和节点) | — |
| 变更与交付 | [09 交付差异](#09-分开核对验收交付和回写) | [07 补充材料覆盖](#07-从补充材料追到验收证据)、[08 返工影响](#08-在返工前解释影响范围) | — |
| 工程质量与复盘 | [10 事故回归](#10-用事故场景核对真实副作用)、[11 契约一致性](#11-让示例提示和实际行为一致) | — | [12 决策复盘](#12-把当时的选择和后来的结果放在一起)、[13 经验转改进](#13-把复盘结论送到合适的改进流程) |

优先级仅表示本专题建议的验证顺序。各项可独立评审，不改变[演进总纲](roadmap-v3.md)的版本安排。

- **首批六项可并行。** 02、03、06、09 分别从简报、模板、父图和交付回执做只读样例。10、11 直接检查当前行为，后续可继续复用。
- **第二批按所需证据分开推进。** 01 先核实来源权限和关联依据。04 可从手选模板开始，05 可用现有规格预览。07、08 可以分别从材料回执、退修预览起步，两者联合展示时要能指向同一产物。
- **跨任务复盘需要可比样本。** 12 需要当时的选择依据和后续结果。13 中可稳定复现的单次事故可以立即提出回归建议，跨任务推广要有更多证据。

## Noodle 怎样把项目经验变成调度建议

1. **项目描述使用条件。** 例如在技能的 `SKILL.md` 中写 `schedule: 缺少可重复的导出超时样例时，在修复前安排复现`。这是示例。Noodle 会把带有该字段的技能登记为可调度的任务类型。
2. **调度者提出计划。** [简报构建器](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/mise/builder.go#L80-L123)把待办、容量、事件和技能写到 `.noodle/mise.json`。调度 Agent 读取简报，向 `orders-next.json` 写入订单。一张订单可以包含多个阶段，各阶段可指定执行模型。
3. **执行循环落实计划。** Go 代码[读取并合入提案](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/orders.go#L296-L362)，[选择可派发的阶段](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/loop_cycle_pipeline.go#L389-L405)。普通工作阶段结束后，主线快照会[检查阻塞消息、工作树改动和合并模式](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/cook_completion.go#L116-L154)，再决定是否进入合并队列。

这三个步骤各自回答一个问题。技能说明何时值得做，提案说明打算怎样做，运行证据说明实际发生了什么。若某个条件必须满足才能发布，就要在对应动作之前核验它。[两个版本的 Git 对照](#两个版本的-git-对照)展示了检查时机为何重要。

## 一条导出工单如何走完

假设用户在原复现工单中追加了两项要求，希望修复超时并整理既有字段说明。字段定义已经固定，整理说明不依赖修复结果。以下是拟议的主控视图，执行步骤以目标、范围和验收条件已获授权为前提。

| 时点 | 主控应能说明什么 |
| --- | --- |
| 收到工单 | 已有任务负责复现，新评论增加了修复目标。先查原任务的复现材料，避免重复调查 |
| 形成计划 | 复现与字段说明可以并行。修复依赖复现样例，压测依赖修复产物。按约定为修复配置独立审阅，最终验收检查集成版本 |
| 等待派发 | 如果复现已通过但父图尚未登记产物，先等登记。登记完成后再看图内并发名额与节点容量 |
| 追加大样本 | 运行时已确认接收，当前产物仍覆盖旧修订。查看下一轮选取记录和压测证据，暂时不能声称大样本已达标 |
| 需要返工 | 重新检查修复、压测与最终验收。字段定义未变且文档产物绑定仍有效时保留文档。若字段也有变化，重新核对依赖 |
| 确认交付 | 最终验收通过后，按约定核对目标提交。若目标已核实而评论写回失败，只跟进写回，不重复执行修复 |
| 事后复盘 | 将迟到材料和重复回写加入测试，核对模板是否说明样本规模。用可比记录判断延迟主要来自等待、实现还是返工 |

如果修复已经通过命令检查、独立审阅仍在继续，压测能否先跑取决于它需要的输入、授权与容量。参见合并稿的[开工与正式采用](noodle-cursor-plugins.md#04-判断开工时机)。出现新样本或审阅退修时，分别按[实际输入](noodle-cursor-plugins.md#05-核对实际输入)和[返工范围](noodle-cursor-plugins.md#07-限定返工范围)处理。下文等待原因表按现行严格依赖解释。

## 需求识别

### 01 关联待办与已有任务

Noodle 的[待办格式](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/adapter/types.go#L11-L49)保留来源扩展字段。[解析器](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/adapter/sync.go#L13-L49)可以留下有效行并报告坏行，遇到超长行还可能提前停止读取。ATO 的 [GitHub 接收器](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/webhook/github.go#L732-L772)已按仓库与投递 ID 识别重放，[事项工作台](issue-workbench.md#从草稿到验收)可关联已有任务。

**建议把投递、事项和工作目标分开判断。** 在工单旁显示可见的来源对象、相关任务、关联依据和最近观察时间。相似标题可以提示用户查看。只有可核实的映射才能把 GitHub Issue 与 ATO 事项关联起来。[外部调度者](trigger-vcs.md)继续负责业务去重。

**验收样例**　重放同一投递沿用原结果。同一 Issue 的复现和修复请求可对应不同目标。不同仓库的 `#42` 分开。分页中断或来源不全时保留未知，不因没查到任务就自动创建新任务。

### 02 标出本轮要做的决定

Noodle 的[调度简报](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/mise/types.go#L11-L68)汇总待办、容量、近期结果、事件和技能。[事件读取](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/mise/builder.go#L163-L225)有数量上限，打开文件失败时也可能返回空列表。ATO 的[本机简报与事件查询](../task-brief.md)已有待答事项、人工验收、阻塞、近期事件和游标。

**建议在选中目标后按需展开变化、影响、可选动作和证据缺口。** 例如“复现条件已补齐，修复可以进入预检。压测目标仍缺失，需补充后才能判断是否达标”。每个判断都能回到授权可见的事件或[原始验收条件](../task-goals.md#read-the-projection)。

**验收样例**　同一事件重放只显示一条变化。父图检查点与成员执行事件沿用各自游标。游标失效提示重新同步，不能把历史缺口解释成没有进展。默认 `brief` 保留现有待答优先顺序和 3,072 字节目标。集群或旧版缺少对应数据时标出可见范围。

## 计划编排

### 03 说明技能和模板何时适用

Noodle 从 [SKILL.md 的 `schedule` 字段](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/internal/taskreg/registry.go#L26-L50)提取使用条件，交给[调度技能](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/.agents/skills/schedule/SKILL.md?plain=1#L27-L69)组合步骤。ATO 已有[版本化模板与私有草稿](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/application/drafts.go#L51-L175)，[团队 Agent](go/team-workflow.md#固定资源和节点选择) 能引用固定的技能修订。

**建议同时列出可组合的候选。** 模板给出任务结构，技能描述工作方法。每项标明适用依据、缺失输入、前后依赖和所用版本。以导出问题为例，缺少稳定样例时先复现，已有可用样例时直接准备修复，同时列出审阅与压测各自需要的材料。自然语言提示只参与推荐，权限和验收继续由现有合同约束。

**验收样例**　同一需求分别提供空白材料、已有样例、已有活动任务和无可用模板四种情况。结果应能解释为什么补充、跳过、复用或暂缓。查看候选不创建草稿、不启动 Worker、不预留节点。更新技能后旧引用保持原版本，普通读者看不到私有角色指令。

### 04 让预检结果回到计划草稿

Noodle 先把提案写到 [`orders-next.json`](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/orders.go#L296-L388)，再把[上次提案的错误](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/schedule.go#L285-L319)带回调度提示。ATO 的[父任务预检](../parent-child-tasks.md#submit-and-validate)已返回依赖图和交接声明，[证据计划](../cli-and-spec.md#worker-validation-scope)说明子项如何对应父级要求。

**建议根据选定的候选生成可审阅的草稿差异。** 说明每条依赖需要什么产物、哪些步骤可以并行、哪个验收条件缺证据。将问题定位到节点或字段，区分规格错误、声明缺口和执行环境不可用。保留用户的编辑，保存、提交和派发沿用各自的授权入口。

**验收样例**　循环依赖被拒绝。`unassigned` 交接和 `unmapped` 验收项沿用现有提示语义。`consumes` 说明消费哪些产物，调度顺序由 `depends_on` 确定。草稿修订变化时先展示差异，重复预检不留下任务或工作树。

## 调度与执行

### 05 按阶段选择执行者、审阅者和节点

Noodle 的[质量技能](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/.agents/skills/quality/SKILL.md?plain=1#L1-L10)偏好由另一家模型供应商复核，[调度规则](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/.agents/skills/schedule/SKILL.md?plain=1#L71-L83)分别考虑模型与运行位置。ATO 已经[过滤候选、检查容量并复核绑定](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/application/team_placement.go#L75-L230)。[Worker 诊断](../worker-diagnostics.md#evidence-and-freshness)还区分安装、登录、模型访问和配额的核实状态。

**建议在同一份计划里列出每个阶段可用的执行者、模型、审阅者和节点。** 例如“实现节点还有名额，审阅端已安装，模型访问尚未验证”。给出角色能力、证据时间和可见的限制。跨供应商可以作为偏好，审阅独立性仍要根据实际身份和适用规则核实。

**验收样例**　离线、满载、缺能力、诊断过期要给出不同解释。未授权节点的名称和数量均不显示。显式选定的节点不可用时保留原选择。派发前重新核对权限、节点实例和容量，不能自行切回本机。

### 06 解释任务在等什么

Noodle 的[派发计划](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/internal/dispatch/dispatch.go#L35-L128)记录占用、容量和待审等原因。空提案会[暂缓下一次调度](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/loop_cycle_pipeline.go#L55-L63)，[简报变化时重新评估](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/loop_cycle_pipeline.go#L257-L266)。ATO 的[父图调度](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/parent/engine.go#L443-L503)已经检查依赖、图内并发上限和节点容量，[工作台](go/parent-progress-and-validation.md)也能看到等待对象和产物。

**建议在等待对象旁说明解除条件和下一步。** 不能只凭 `pending` 判断任务为何未启动。下表按可核实的状态区分等待与需要介入的情况。

| 可见证据 | 给主控的解释 | 何时重新判断 |
| --- | --- | --- |
| 上游未通过 | 下游等待上游验收 | 上游状态或产物变更 |
| 执行端已完成，父图尚未登记产物 | 等待父图确认当前代次的产物 | 新检查点出现 |
| 上游只覆盖旧材料，父图已报 `INPUT_PENDING` | 指明当前修订和缺少的覆盖 | 新覆盖证据或受控恢复决定出现 |
| 依赖满足，图内并发数已达上限 | 等待同一张图中的成员释放名额 | 占用变化 |
| 指定节点容量已满 | 保留指定节点，等待名额释放 | 收到新的容量观察 |
| 执行结果未知 | 先核对原派发与回执，暂不重派 | 权威端完成对账 |

**验收样例**　反复读取相同事实只呈现一条建议，名额释放、回执到达、权限变化或观察过期时重新判断。合并重复提示不得推迟 STOP、租约续期、检查或恢复对账。Noodle 的五分钟等待值仅用于理解上游实现。

## 变更与交付

### 07 从补充材料追到验收证据

Noodle 的[调度者界面](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/ui/src/components/SchedulerFeed.tsx#L81-L98)可接收中途指示，[运行时](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/cook_steer.go#L37-L79)区分调度会话和执行会话。ATO 的[材料协作协议](../task-collaboration.md#input-and-execution)与[输入回执视图](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/web/workbench/src/components/task/input-receipts.tsx#L11-L103)已经区分选取、投递、接收和覆盖。

**建议从一条补充要求直接追到它影响的运行、产物和检查。** 例如用户在运行期间追加了大样本。要分别回答这条材料发给谁、哪次运行选中了它、哪个产物覆盖了它，以及哪份性能检查使用了相应样本。

| 最新证据 | 可以向用户确认的结论 |
| --- | --- |
| 材料已保存，批处理仍在使用旧修订 | 已记录，等待后续运行选取 |
| 运行时确认接收，产物覆盖仍停留在旧修订 | 已收到，当前产物尚未证明覆盖 |
| 产物已覆盖修订，缺少对应性能检查 | 已覆盖材料，大样本性能待核实 |
| 当前产物的检查明确使用该样本并通过 | 对应性能条件通过，其余验收项另行核对 |

**验收样例**　把同一份通过回执换成旧代次或其他产物的回执，当前要求应恢复为待核实。父任务材料保持在主控范围。补充意见不自动恢复任务、改写冻结条件或向全部子任务广播。

[导出工单的接手查询](noodle-cursor-plugins.md#今天怎样查这条依赖)展示了如何分别核对 Git 清单、整份材料快照与单条补充。[审阅中追加材料的回放](noodle-cursor-plugins.md#严格路径的材料与派发对照)说明执行端已完成时，父图仍可能拦住下游。

### 08 在返工前解释影响范围

Noodle 可以[修订活跃订单的余下阶段](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/orders.go#L334-L395)，改动当前阶段还可能[取消正在执行的会话](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/loop_cycle_pipeline.go#L87-L145)。ATO 的[退修流程](go/team-workflow.md#分派与退修)已有预览和批准两步。[父图引擎](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/parent/graph.go#L76-L191)会核对图修订、代次、运行和产物，列出受影响的节点、阻塞项与可保留的结果。

**建议把返工理由与已有预览放在一起。** 从失败的验收项指向待修节点，沿依赖解释哪些通过结论会失效，哪些可以保留。环境故障先显示复检途径。超出原目标或授权的改动另列，等待明确决定。

**验收样例**　沿用[现有导出返工用例](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/parent/graph_rework_test.go#L185-L312)。退修 `export` 会影响 `export`、`integration` 和 `__final__`，保留独立的 `docs`。预览不写入任务状态。审批前若产物发生变化，需要重新核对。未知执行先对账，修改提议不应终止运行中的 Worker。

### 09 分开核对验收、交付和回写

[两个版本的 Git 对照](#两个版本的-git-对照)中出现过“实现已合入、复核失败、待办完成回调未触发”同时成立的情况。ATO 已有[父级最终验收](../parent-child-tasks.md)、[本机独立任务的远端交付回执](../go/remote-delivery.md)、[事项交付记录](trigger-vcs.md#历史回执和未结事项)和 [GitHub 回写](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/webhook/github.go#L1009-L1071)。各自能证明的事实不同。

**建议先确认该任务约定的交付目标，再核对同一运行和产物的记录。** 每项标明对应的任务、版本、提交、目标及观察时间。只有能建立关联的记录才放在一起。父图核对最终集成产物，独立任务按其支持的交付方式核对。

| 当前事实 | 应显示的结论 | 不自动执行的动作 |
| --- | --- | --- |
| 子任务通过，`__final__` 还在运行 | 集成验收待完成 | 发布中间产物 |
| 目标分支已有提交，适用的审阅失败 | 标明两个证据指向的版本，提示核对分歧 | 宣告通过或回滚 |
| 上次已核实，本次远端读取失败 | 保留历史成功时间，当前状态未知 | 重推或宣告交付丢失 |
| 已核实交付，已有评论 ID，写标签失败 | 保留评论 ID，标出待补的步骤 | 重跑实现、发布或重复创建评论 |
| 创建请求已发出，未取得可用评论 ID | 写回结果未知，核对原请求和目标端记录 | 按失败直接重发或推断目标已经收到 |
| 合同仅要求本地交付 | 以本地约定判断 | 追加远端发布要求 |

**验收样例**　旧代次、目标分支改写、重复回调和部分授权不能造成错误的完成结论。`last_verified` 只证明当时的观察。若使用 squash 或 rebase，源提交不在目标历史中时另查集成证据。PR、CI 和分支保护仍需分别核实。

可按[最终验收版本](noodle-cursor-plugins.md#从最终验收追到目标版本)核实交付起点。[模拟回写对照](noodle-cursor-plugins.md#评论有无回执恢复方式不同)中，创建响应残缺时现行版本会再次发出创建请求。上表的未知结果处理是改进建议。

## 工程质量与复盘

### 10 用事故场景核对真实副作用

Noodle 的[场景目录](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/testdata/supervised-merge-gate-parks-pending-review/expected.md?plain=1)把输入、待审记录、派发次数和工作树数量放在一起。ATO 已有[预检无副作用检查](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/testkit/integrationtests/workflow_service_regression_test.go#L52-L83)、[父图恢复回归](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/testkit/integrationtests/unified_dag_recovery_test.go)和[跨端交付样例](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/controlplane/presentation/remote_delivery_test.go#L30-L65)。

**建议按一次事故保存最小输入、操作顺序、故障点、观察时刻和预期结果。** 在同一场景下核对任务记录、用户看到的状态以及实际发生的动作。异步合并要等到待审、完成回调或后续阶段启动等可观察的时刻，再读取分支。

| 场景 | 建议同时检查 |
| --- | --- |
| 只预检或提交无效规格 | 新任务、Worker 启动和工作树创建均为零，目标分支未变 |
| 等待指定审批 | 待审记录存在，受审批保护的动作尚未执行。允许先保存候选时分别核对候选与目标分支 |
| STOP 后收到迟到的成功回执 | 旧回执不能触发后续派发或完成通知 |
| 受理成功后响应丢失 | 同一请求重放取回原结果，任务数、工作树和外部回写不增加 |
| 已声明交付但进程失败 | 分别核对退出状态、宿主检查、产物、目标提交和回写次数 |

**验收样例**　在隔离夹具中分别模拟状态正确但多启动一次 Worker、页面仍显示待审但目标分支已提前移动。前者应由计数断言捕获，后者应由真实 Git 引用断言捕获。

### 11 让示例、提示和实际行为一致

Noodle 的[同组并行说明](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/docs/concepts/scheduling.md?plain=1#L109)与[派发测试](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/internal/dispatch/dispatch_test.go#L585-L612)存在差异。[订单提示生成](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/schedule.go#L378-L384)在不同 Go 工具链下也有不同结果。ATO 已有[任务契约](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/contract/schema.go)、[分发示例测试](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/contract/compat_test.go#L511-L536)和[受角色及阶段限制的工具发现](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/transport/mcpbridge/discovery.go)。

**建议给每条重要承诺配一个可执行的例子。** 先让示例走实际规范化和校验入口，再检查给主控的精简提示是否保留关键约束，最后验证运行结果。操作示例能解析，只说明格式可读。声称能并行，还需观察首轮实际启动数。

**验收样例**　生成结果只剩空对象、权限信息丢失、只读示例产生写入，都应触发明确失败。按支持的工具链检查字段和约束的含义。文本长度变化只用来定位问题。

### 12 把当时的选择和后来的结果放在一起

Noodle 的[调度规则](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/.agents/skills/schedule/SKILL.md?plain=1#L71-L83)提到成本和失败后的任务拆分。[快照总额](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/state_snapshot.go#L55-L110)汇总当时活跃的会话及启动会话，不能直接当作项目累计费用。ATO 已有[运行复盘数据](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/ports/run_eval.go#L7-L85)和[用量回执](../runtime-reliability.md#incidents-and-usage)。

**建议先回答“这项工作慢在哪里”。** 把当时可选的方案、选择理由、实际执行位置和技能版本与后续等待、检查、审阅和返工记录并列。比较不同方案时标明任务类型、基线、验收范围和缺失数据。旧任务只展示能核实的记录。

**验收样例**　并行分支耗时总和与实际经过时间分开。累计值和增量样本重放不重复计数。费用缺失保留未知，不同币种分列。样本不具可比性时不据此调整模型排序或预算。

### 13 把复盘结论送到合适的改进流程

Noodle 的 [reflect](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/.agents/skills/reflect/SKILL.md?plain=1#L31-L62)优先考虑把可自动判断的教训写成检查，[meditate](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/.agents/skills/meditate/SKILL.md?plain=1#L1-L31)回顾重复或过时的内容。ATO 可沿用[团队技能修订](go/team-workflow.md#固定资源和节点选择)、项目文档、事项和现有测试。

**建议按问题性质提交带证据的改进候选。** 每项保留适用范围、复现方法、反例和验证办法。

| 观察 | 建议去向 |
| --- | --- |
| 要求等待审批，实际提前移动了目标分支 | 添加覆盖真实 Git 引用的回归场景 |
| 多次复现都遗漏样本规模 | 提出模板或技能修订，说明哪些任务需要该信息 |
| 某工具链下的提示字段缺失 | 记录受影响版本、复现命令和固定样例 |
| 尚无法确定的问题 | 保存为待调查事项，列出证据缺口 |

**验收样例**　重复发现同一根因时补充原证据。一次超时不能产生全局禁用模型的规则。建议不自动改写技能、冻结合同或历史记录，也不启动周期任务。

## 两个版本的 Git 对照

[Noodle v0.1.5](https://github.com/poteto/noodle/tree/eaa1d5cce36f73e33e81d4855bb2fc47e33d0b24) 发布于 2026-03-03。2026-03-19 的主线快照 [82d2921](https://github.com/poteto/noodle/compare/v0.1.5...82d2921c52370f23f29086de81ccfb600939c037) 比发布版多 49 个提交，但 [VERSION](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/VERSION) 仍写着 `v0.1.5`。下表按提交区分两者。

在 macOS arm64、Go 1.25.0 下，每个版本用同样的七个场景各运行三轮，共 42 次。每次新建没有远端的 Git 仓库，运行真实的循环、工作树和合并队列，用模拟会话控制成功、失败和事件。需要改动的场景在工作树中写入并提交文件，比较本地 `main`、实现提交、会话启动次数和模拟待办回调。各场景三轮结果一致。

| 场景 | 发布版 v0.1.5 | 主线 82d2921 |
| --- | --- | --- |
| `supervised` 有实现提交 | 未调用批准即合并，完成回调一次 | 先停在待审，主分支未动。显式批准后才合并并回调 |
| `manual` 已有订单 | 启动执行会话 | 同左 |
| `manual` 只有待办 | 启动调度会话 | 同左 |
| `auto` 同一订单的实现、复核均设 `group=2`，有四个名额 | 首轮只启动实现。合入后才启动复核。复核会话失败时订单失败，提交仍在主分支，完成回调为零 | 同左 |
| `auto` 两个独立订单 | 首轮启动两个会话，各用一个工作树 | 同左 |
| `auto` 工作树有提交，执行会话失败 | 未合入，完成回调为零 | 同左 |
| 在上一场景中先发 `stage_yield` 再失败 | 合入，完成回调一次 | 同左 |

审批差异可对照[发布后的修复](https://github.com/poteto/noodle/commit/b03265715d17d34dcd780bd691424f67c0cd28cf)和[上游回归用例](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/loop_merge_reconcile_test.go#L211-L271)。手动模式的两例只观察启动行为。`stage_yield` 的结果可对照[异常退出处理](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/loop/cook_completion.go#L216-L245)。这些是对固定版本的观测，不能据此断言 ATO 也存在同样的问题。

**工具链差异。** 主线快照选定的 15 个 Go 包在 Go 1.25.0 下通过 454 个顶层竞态测试。Go 1.27.3 下通过 451 个，另有 3 个 [schemadoc 测试](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/internal/schemadoc/render_test.go)失败。订单结构提示片段从 1,868 字节缩至 119 字节，返回标题、空对象和错误信息。差异涉及 [RawMessage 的类型识别](https://github.com/poteto/noodle/pull/32)，不推断其他构建环境的表现。

**两边的基线复核。** 围绕上述候选另选了 Noodle 32 项（Go 1.25.0）、ATO 33 项（Go 1.27.4）现有测试做竞态检测，均通过。Noodle 部分与前述 454 项有重叠。下面的命令可在 ATO 仓库根目录用[隔离运行器](../development.md#go-test-suites)复查其中六项，覆盖证据计划、预检、迟到材料、远端交付、STOP 和用量去重。远端交付测试使用本机临时裸仓库。

```sh
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race -count=1 \
  -run '^Test(ParentValidateEvidencePlan|WorkflowServiceValidationPreviewHasNoEffects|MaterialNativeReceiptDoesNotCoverLateInput|RemoteDeliveryPublicCLI|C10ParentStopInvalidatesClaimedCompletion|MixedCumulativeAndDeltaUsageWithRetries)$' \
  -- ./internal/testkit/integrationtests
```

这些检查验证了现有机制，13 项候选仍需按各自场景验收。本次没有测试真实供应商、生产集群、云端吞吐或线上费用。

## 与已有方案的分工

- [Cursor Plugins 专题](cursor-plugins-practices.md)补充依赖边上的候选试用、失败交接、量化复测和通知回执。两篇共同的[交付判断](noodle-cursor-plugins.md#08-确认交付)分别核实最终验收、目标版本、事项回写与消息接收。
- [任务执行与交付改进方案](ato-execution-improvements.md)已讨论统一预检、模板、定向返工、交付提醒和运行复盘。本专题补充选择依据、草稿错误反馈、跨步骤的证据核对和可复跑的事故场景。
- [Super-agent 与 Orca 的跟进设计](super-agent-practices.md)讨论阻塞、通知与接手。这里的 05 和 06 解释派发前的候选与正常排队。
- 与 Squad 参考设计分开评审。持续停滞诊断、接手授权与预算、Git 合并冲突预演、外部 PR/CI 刷新由该专题讨论。这里的 08 解释父图返工范围，09 只核对已有回执。
- 沿用 [ATO 应用边界](../architecture-boundaries.md)和[执行控制](../execution-controls.md)。主控按当前授权读取证据，所有写操作继续通过原接口校验。Noodle 项目的[一次专注一份计划](https://github.com/poteto/noodle/blob/82d2921c52370f23f29086de81ccfb600939c037/.agents/skills/schedule/SKILL.md?plain=1#L15-L25)是项目策略。本文不将它设为 ATO 默认行为，也不引入第二套调度器。
