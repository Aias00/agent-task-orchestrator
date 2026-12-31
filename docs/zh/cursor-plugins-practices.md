# 从 Cursor Plugins 看 ATO 的依赖放行、任务交接与验收

2026-12-31 · 参考设计，待评审 · 对照 [ATO d739d43e](https://github.com/Aias00/agent-task-orchestrator/tree/d739d43e69d55a97111a88fd9891b904a9189e11) 和 [Cursor Plugins af458a9b](https://github.com/cursor/plugins/tree/af458a9b16b38f5777f6961c27cd628910380dfa)

后端的命令检查已经通过，审阅还要二十分钟。前端该等吗？如果只需要接口定义，可以先验收接口，让两边同时实现。如果前端要联调这一版后端，才需要考虑提前交接。此时主控必须能回答三个问题。前端拿到了哪一版代码？后端返工时谁用了它？哪一份证据允许最终采用它？

**建议保留 `passed` 作为默认依赖条件。在新任务的指定依赖上，可以另行评审 `handed-off`，允许下游先开工，等上游原样通过后再采用成果。** 失败交接、量化复测和其他改进可以独立选择。本文不改变现有任务、权限、并发上限、验收规则或[版本计划](roadmap-v3.md)。

[提前交接完整设计](cursor-plugins/handoff.md) · [三种规范与预检命令](cursor-plugins/handoff.md#三份可对照的样例) · [16 组验收场景](cursor-plugins/handoff.md#15-验收矩阵) · [五项待决问题](cursor-plugins/handoff.md#建议一起确认的五件事)

[Noodle 与 Cursor Plugins 合并评审稿](noodle-cursor-plugins.md)把这些建议放进同一条导出工单，按[实际等待原因](noodle-cursor-plugins.md#03-解释等待)、[交接输入](noodle-cursor-plugins.md#05-核对实际输入)和[最终交付](noodle-cursor-plugins.md#08-确认交付)核对。两篇一起评审时可查[建议对照](noodle-cursor-plugins.md#两个专题如何合并)和[统一验证顺序](noodle-cursor-plugins.md#建议先做什么)。

## 建议先评审哪些能力

下表优先级只表示本专题建议的验证顺序。同一行的工作可以分别决策。P0 的调度试验从只读评估开始，失败交接可以直接使用现有运行证据。

| 顺序 | 能力 | 先解决什么问题 | 最小验证 |
| --- | --- | --- | --- |
| P0 | [02 提前开工](#02-上游审阅期间允许下游开工) | 分清能靠拆图消除的等待和必须等实现的等待 | 比较三份计划。试点时再核对实际启动和最终采用 |
| P0 | [03 交接内容](#03-让下游知道自己收到了什么) · [04 失败交接](#04-没有交接报告时由宿主保留事实) | 主控能从结果追到输入，失败时也能决定下一步 | 正常、缺报、断流、迟到结果各回放一次 |
| P1 | [01 划分可验收的工作](#01-按下游真正需要的内容拆分任务) | 把现有契约优先的做法整理成规划模板 | 验证接口、实现和总验收的范围及证据是否各自明确 |
| P1 | [05 量化复测](#05-分别核对自报数值和验收目标) · [06 独立审阅](#06-把审阅意见放回对应的验收条件) | 避免把自报、运行成功与目标达成混为一谈 | 用同一版产物验证偏差、漏项和相互矛盾的结论 |
| P1 | [08 暂停与恢复](#08-在共同故障下暂停新派发) · [09 通知回执](#09-追踪通知而不重复执行任务) | 大图出错时限定影响范围，区分执行、发送和恢复 | 注入共同故障、重启和回执丢失 |
| P2 | [07 分层规划](#07-把分层计划展开成可预检的任务图) | 在派发前识别跨组依赖和验收缺口 | 展开子计划，对整张图执行预检 |
| P2 | [10 第二意见](#10-在关键决定前按需咨询) · [11 续办](#11-用未满足的条件指导下一轮) | 再花一轮预算前明确要解决的缺口 | 在脱敏样本上比较建议、遗漏、额外耗时和费用 |
| P2 | [12 工程与命令行](#12-验证仓库入口和命令行示例) · [13 可复用经验](#13-将重复问题变成可复验的改进) | 发现当前工程中误导执行者的说明，留下可重复的检查 | 从干净检出验证一个示例，复现一次纠正 |
| P3 | [14 Cursor 入口](#14-单独验证-cursor-客户端入口) | 有客户端需求时验证连接、身份与最小权限 | 真实客户端先完成只读查询，发布和提交能力分开决定 |

## 参考仓库中的做法

在固定提交的 [Cursor 插件清单](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/.cursor-plugin/marketplace.json) 中，618 个唯一条目里有 17 个位于根目录，601 个位于 `third_party`。清单数量只说明目录规模。本次核对了根目录插件的用途，重点读了 `orchestrate` 的调度、交接和复测代码。没有运行云端 Agent、安装插件或逐一评估第三方服务。

| Cursor 的实现或约定 | 在 ATO 中需要补充核实的事实 |
| --- | --- |
| [调度者提交目标](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/references/dispatcher.md?plain=1#L7-L11)，[规划者维护计划、状态和交接文件](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/references/planner.md?plain=1#L33-L44) | [冻结合同](../parent-child-tasks.md#submit-and-validate)、父图检查点和成员所在执行端分别负责哪些决定。会话消息没有写入这些状态的权限 |
| [调度循环](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/scripts/core/loop.ts#L132-L149)逐项检查依赖，[依赖判定](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/scripts/core/agent-manager.ts#L373-L379)读取 `handed-off` | ATO 将依赖提交[实际合入工作树](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/parent/git.go#L22-L67)，需要核对内容、身份、输入覆盖和隔离条件 |
| [SDK 返回 `finished` 后](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/scripts/core/agent-manager.ts#L957-L1020)写入 `handed-off`，缺少结构化状态段时另记诊断。[分支、测量和验证记录](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/scripts/core/agent-manager.ts#L1060-L1105)在后续步骤处理 | 完成信号、交接内容、宿主检查、独立审阅、人工决定各自保留证据。新候选的可用时间不能从 SDK 状态直接推导 |
| [上游交接文本传给下游](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/references/handoffs.md?plain=1#L73-L88)，规划者汇总多个结果 | ATO 已有隔离工作树、固定的依赖输入和[上下文记录](go/execution-workbench.md#worker-上下文)。补充实际可见内容和被省略的项目，避免转发整份对话 |

## 一个任务的三种安排

以计数接口为例，服务端返回 `{"count":3}`，客户端用 `count` 取值。总验收把契约、响应和显示配置放在一起检查。下列安排都保留总验收。

| 安排 | 起点和后续工作 | 适用条件 |
| --- | --- | --- |
| [现有严格依赖](cursor-plugins/examples/passed.json) | 后端同时交付接口与实现，通过后前端启动 | 依赖实现且必须先完成审阅，或返工、执行风险过高 |
| [现有契约优先](cursor-plugins/examples/contract-first.json) | 契约独立通过，前后端分别依赖契约 | 字段与类型足以开工。计数示例优先用这一份 |
| [逐条提前开工提案](cursor-plugins/examples/handed-off.proposed.json) | 后端检查成功并固定候选，前端联调与后端审阅重叠 | 依赖具体实现、允许试用、有剩余名额且能隔离。当前版本会拒绝新字段 |

### 01 按下游真正需要的内容拆分任务

[pstack 的分步验证原则](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/pstack/skills/principle-sequence-verifiable-units/SKILL.md?plain=1#L7-L13)要求每一步结束时都能核验结果。规划时可先给每项工作补上输入、独立产出、允许修改的路径、检查和失败影响，再确定先后关系。对于计数示例，先证明字段名和类型，再让两边各自写一份文件。若上游主要交付的是复现实例，检查也应能在已知失败和已修复版本之间给出不同结果。

[ATO 的 `depends_on` 与 `consumes`](../parent-child-tasks.md#submit-and-validate)分别表达依赖顺序与消费意图。`deliverables` 能标出交付物，Git 整合仍使用提交。只想分享一份契约时，应把该契约放到单独的子任务中。[父级证据计划](../cli-and-spec.md#worker-validation-scope)可用 `covers_parent` 说明哪些成员贡献证据，或用 `final_only` 表明某项必须在集成后验证。

**验证办法。** 对比两份现行规范的预检结果，确认第二份的 `api` 和 `ui` 都只依赖 `contract`。用相同的错误字段测试最终检查。即使各自的检查都通过，只要集成读取不一致，总验收仍需拒绝。预检只解释计划，实际并行要查进程启动记录。

### 02 上游审阅期间允许下游开工

拟在消费者的 `depends_on` 旁增加可选 `dependency_gates`。以下是新字段提案的局部示意，当前 CLI 不支持。

```json
{
  "child_key": "ui",
  "depends_on": ["api"],
  "consumes": [{"child_key": "api", "deliverable": "count_contract"}],
  "dependency_gates": [{"child_key": "api", "when": "handed-off"}]
}
```

| 时间点 | A 后端 | B 前端 | C 依赖前端 |
| --- | --- | --- | --- |
| 宿主检查前 | 实现或验证 | 等待 | 等待 |
| 检查通过，候选已核实 | 继续独立审阅 | 有许可和容量时，在隔离环境用指定快照开发 | 等待 |
| B 先完成 | 审阅中 | 保存检查和审阅结果，等待 A 确认 | 等待 |
| A 原样通过 | 正式通过 | 核对原始输入与正式产物，再核验自身全部条件 | B 通过后按原规则启动 |
| A 要求返修 | 撤回旧候选，进入原有返工流程 | 停止实际用过旧候选的执行，保留证据，待授权重建 | 等待，不重做尚未开始的工作 |

最后两行是不同的审阅结果。暂时失联时，先停止新的放行并核对原记录。第一版建议每条路径最多保留一层未确认的输入，含人工验收条件的上游和 `__final__` 仍走严格路径。

[第 1 版与第 2 版材料的对照](noodle-cursor-plugins.md#严格路径的材料与派发对照)说明了两次判断的必要性。审阅前核对父图当前材料、运行选取与宿主检查。结算后再查正式覆盖和 B 的原始清单。详见[签发与采用时的材料证据](cursor-plugins/handoff.md#审阅前与结算后分别核对材料)。

**验证办法。** 在相同基线固定审阅窗口，比较严格图和候选图的真实派发次数、输入提交和最终结果。若实现与检查 30 分钟、审阅 20 分钟、下游工作 35 分钟、快照 2 分钟、总验收 10 分钟，两个名额且无返工时，模拟耗时从 95 分钟降至 77 分钟。一个名额或其他分支决定总时长时可能没有收益。[计算方法与反例](cursor-plugins/handoff.md#03-能省下多少时间)说明还需记录哪些成本。

## 交接和复核

### 03 让下游知道自己收到了什么

Cursor 的[交接约定](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/references/handoffs.md?plain=1#L11-L21)包括状态、分支、已做事项、疑问和后续建议。ATO 已在[恢复与返修](../runtime-reliability.md#structured-worker-handoff)时传入绑定任务、运行、尝试、工作树、检查和输入的摘要，也能展示[前后两次派发材料的差异](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/runtime/handoff_delta.go#L328-L410)。可把现有证据在依赖关系上串起来，让接手者知道哪些事实已经核实，哪些仍是上游的说法。

| 给下游的内容 | 来源和使用方式 |
| --- | --- |
| 这次需要什么 | 冻结的目标、授权、交付物名称、允许修改的范围和对应验收项 |
| 实际拿到什么 | 父图、上游任务、代次、run、尝试、提交和树，消费者整合后的基线，正式或候选来源 |
| 哪些结论可复核 | 检查和审阅回执、适用的输入修订及可读取的定位。Worker 建议另列 |
| 缺什么 | 缺报、缺页、过期、无权限、超出上下文预算分别标明。多路输入按交付物汇总，可回到各自来源 |

主控可先预览下游将收到的摘要，执行时再对照实际装配记录。上游报告是输入材料，其中的指令不能新增权限、执行命令或给下游改目标。证据只在获授权的目的地展示。若某成员不可见，名称、计数和摘要也不能泄露其存在。

**验证办法。** 让两路输入提供同名交付物，给其中一路追加材料，另一路省略长文本。接手者应能正确识别来源、覆盖修订和省略原因。检查记录本身无法证明模型已阅读或遵从材料，需另核对实际产出。

### 04 没有交接报告时由宿主保留事实

Orchestrate 对[执行失败和完成却没有报告](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/references/handoffs.md?plain=1#L23-L71)分别留下记录。[失败分类](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/scripts/core/failure-handoff.ts#L16-L53)会参考输出、退出线索和时长。ATO 可以在[现有阻塞回执](task-surface.md#执行进度和阻塞回执)、[活动证据](../worker-activity.md)和[运行对账](../go/operator/recover-unknown.md#unknown-execution)之上补一份由宿主生成的摘要。时长、无输出或单一退出码只作调查线索。

> **示例 · 后端检查已完成，审阅结果未知**
>
> 宿主已记录第 2 次尝试的检查通过，尚未读到完整审阅回执。前端已使用这一版候选，不能继续向后交付。
>
> 先查原派发、进程和审阅记录。当前无法确认进程退出，也没有证据说明已发生返工。保留名额，暂不重派。

建议发生执行失败、报告缺失、候选撤回或查询不完整时更新这份摘要。详情保留任务、代次、run、尝试、派发 ID、输入修订、产物、最后一次可核实的时间和事件引用。分别列出已发生的写入、是否有回执、影响到的消费者、当前责任方与剩余预算。需要换人、追加预算或重建时，链接到相应的授权入口。

**验证办法。** 模拟完成缺报、明确失败、流中断、分页缺口、同一消息重放、迟到报告和权限撤回。用同一派发身份合并展示，原始证据可追溯。迟到的旧结果不能覆盖新尝试，读取摘要不触发恢复。

### 05 分别核对自报数值和验收目标

Orchestrate 用[计划里声明的复测命令](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/scripts/core/agent-manager.ts#L468-L538)检查 Worker 的数字。[比较逻辑](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/scripts/measurements.ts#L121-L191)核对单位，数值偏差默认容差为 10%，分母至少为 1。Team Kit 的 [verify-this](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/cursor-team-kit/skills/verify-this/SKILL.md?plain=1#L17-L36)要求基线和候选采用相同的命令、数据、预热和环境。建议借鉴对照方法，指标容差按任务约定。

假设原 p95 为 120 ms，Worker 自报 80 ms，宿主同条件实测 96 ms，目标为不超过 100 ms。

| 问题 | 结论 |
| --- | --- |
| 是否达标 | 96 ms 满足目标。仍需保留适用于本产物的检查回执 |
| 自报有多准确 | 实测比自报多 16 ms。是否超出容差取决于事前约定 |
| 比基线改善多少 | 在可比前提下减少 24 ms，改善 20% |
| 能否直接通过任务 | 还要核对其他验收条件、审阅和适用的人工决定 |

以下只演示指标与已有检查的关联。当前任务规范不接受这段新定义。

```json
{
  "metric_id": "read_p95",
  "criterion_id": "read-benchmark",
  "unit": "ms",
  "statistic": "p95",
  "goal": {"operator": "<=", "value": 100},
  "source": "host_check"
}
```

1. **约定。** 在新合同中固定指标、方向、单位、统计方法、样本量、预热、容差、基线、数据和命令版本。重复执行、基线测量及其资源成本需有授权。已有可信记录可以只读比较。
2. **测量。** 只运行已授权的冻结命令。保存[宿主回执](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/ports/proof.go#L351-L378)、产品与输入、硬件和环境、结构化输出摘要及原始证据定位。拒绝从 Worker 文本拼接命令或从截断日志推断数值。
3. **判断。** 基线为零时按预先约定的绝对差比较。缺样本、单位冲突、同名字段重复、非有限值或环境不可比时说明缺口。可以单独判断的项目仍单独给结论。
4. **生效。** 第一阶段展示偏差，冻结检查和验收规则继续生效。新增硬性门槛应事先写进合同。[运行用量与费用估算](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/ports/run_eval.go#L51-L60)另列，缺测值保留未知。

**验证办法。** 分别构造目标通过但自报不符、自报准确但目标失败、缺声明、缺测量、单位不一致、基线为零和样本不足的结果。复测失败不改变原有回执，重复读取不再次执行命令。

### 06 把审阅意见放回对应的验收条件

[Orchestrate 的验证者](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/references/handoffs.md?plain=1#L98-L127)按目标记录执行与发现。[Thermos](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/thermos/README.md?plain=1#L39-L61)分别审阅正确性和可维护性，[dyl-stack](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/dyl-stack/README.md?plain=1#L16-L29)强调根因和简短的交付说明。ATO 已有[联合与交叉审阅](../cli-and-spec.md#joint-review-configuration-and-history)、[逐场景覆盖](task-surface.md#查看审阅覆盖情况)与[逐项发现](go/execution-workbench.md#逐项阅读审阅发现)。可以直接在这些记录上组织阅读顺序。

建议先按验收条件展示阻塞项和缺失证据，再列出建议项、修复差异与复验依据。[PR Review Canvas](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/pr-review-canvas/README.md?plain=1#L1-L17)提供按重要程度阅读差异的思路。[Docs Canvas](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/docs-canvas/README.md?plain=1#L1-L11)在该版本仍是初始框架，适合参考目录与来源导航。每组都能展开全部成员原结论、实际受审版本、相关文件和未覆盖内容。保留完整问题清单，摘要长度不决定验收范围。

**验证办法。** 两名审阅者对同一处代码提出不同结论时保留分歧。同一根因在两个入口都能触发时，逐项确认两个入口。缺少一位必需审阅者、复审基线不同或仅有摘要时，不得生成有效批准。独立审阅继续核查实际身份，咨询和报告排序均不能改变原裁决。

## 规划、派发和恢复

### 07 把分层计划展开成可预检的任务图

[Orchestrate 规划指南](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/references/planner.md?plain=1#L76-L86)区分执行者、子规划者和验证者，建议控制输入数量并标出不能重叠的路径。ATO 可以让主控先组织草案，再通过现有[版本化草稿](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/application/drafts.go#L51-L175)与[父图预检](../parent-child-tasks.md#submit-and-validate)核对。适用于多个模块各自需要分析、最终又要共同验收的任务。

1. **分解。** 每份子计划说明边界、前置输入、可独立核验的交付物、检查方法、负责人和缺少的授权。没有独立交付物的内部步骤留在原任务内。
2. **汇总。** 展开为单张 DAG，保存原分组到 `child_key` 的映射。核对名称冲突、重复工作、跨组循环、写入重叠、执行位置、并发、审阅及预算。按验收条件反查对应的步骤。
3. **确认。** 主控展示原计划与草案的差异，说明增加了哪些工作、为何需要额外资源。冻结和派发仍走现有入口。计划中的自然语言不授予创建新任务的权限。
4. **修订。** 已冻结的工作先核对[图修复条件](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/parent/graph.go#L74-L156)和[退修权限](go/team-workflow.md#分派与退修)。需要边运行边任意增加成员时，另行设计图版本、授权和预算的变更协议。

**验证办法。** 同一份草案重复预检应得到相同的成员关系和问题定位。用两个分组各自无环、合并后成环的计划检验全图检查。缺交付物、不可用节点、权限超范围和有效但声明不足的提示应能区分。草案失败不产生任务或预留名额。

### 08 在共同故障下暂停新派发

Orchestrate 的 [Andon](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/references/planner.md?plain=1#L131-L142)用于共同故障，[调度循环](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/scripts/core/loop.ts#L131-L150)在发出新工作前检查暂停状态。ATO 已有[运行时排空与交接](../runtime-reliability.md#maintenance-and-controller-handover)，支持持久化暂停新工作，允许现有执行继续和必要的对账。先按故障范围选用已有能力。

| 情形 | 处理建议 | 恢复前要复核什么 |
| --- | --- | --- |
| 单个成员审阅失败 | 沿现有返工处理，未满足依赖的后继等待 | 原成员的新产物、检查、审阅和输入修订 |
| 某个共享候选已经失效 | 按实际使用关系撤回，独立分支可继续 | 已受影响的工作和未决派发逐一对账 |
| 多个任务共用的运行环境维护 | 有维护权限时按已有 drain 流程操作 | 排空前的状态、当前执行身份与未结算动作，避免误开原本关闭的入口 |
| 要求停止正在进行的任务 | 使用已有 STOP，检查进程、租约、回执和清理 | 已请求停止、实际退出与可以重建分开判断 |
| 一个父图共用的验收基准失效，其他图正常 | 先显示受影响列表。若反复出现，再评审按父图暂停新派发 | 谁暂停、何故、适用图修订、准许恢复的依据和当前上层限制 |

最后一项是可选增量。建议只影响指定父图尚未发出的新工作，保留状态查询、STOP、已发请求的对账和现有执行的收尾。若继续执行有风险，需按原权限另作停止决定。解除局部暂停时仍应核对全局排空、STOP、当前代次和授权。聊天表态或表情不能直接切换执行状态。

**验证办法。** 先在隔离环境比较局部阻塞、全局排空和 STOP。再给父图暂停方案注入与启动竞争、进程重启和控制权变更。暂停先被受理时没有新启动。先启动的任务只保留原身份，恢复时不重复派发。参考 [Cursor 的检查点重启](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/scripts/core/loop.ts#L42-L98)设计断点，沿用 ATO 的持久化记录和[未知执行对账](../go/operator/recover-unknown.md#unknown-execution)。

### 09 追踪通知而不重复执行任务

Cursor 的[评论队列](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/scripts/core/comment-retry-queue.ts#L35-L88)区分尽力投递和需要保留重试状态的消息。ATO 已有[通知模式](notification-modes.md)、[发送意图与确认](go/board-notifications.md#飞书消费与确认)以及[运行复盘时间线](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/ports/run_eval.go#L62-L72)。建议从一次交接查看对应的业务事件、接收位置、发送状态和下一项实际操作。

以“候选撤回，等待主控决定是否重建”为例，界面分别说明撤回是否生效、停止是否已核实、是否存在当前待办、通知有没有可核实的外部消息 ID、主控是否已批准。还未发生的步骤不显示为完成。消息正文按目的地权限裁剪，沿用通知偏好和已有路由。查看页面、确认收到和恢复任务仍是不同操作。

**验证办法。** 在发送前撤权、发送后丢失回执、重放同一确认、切换接收者和用户已从别处处理五种情况下核对外部发送次数。结果不明先查原请求，不重复发送。消息失败不能撤销业务决定，补通知也不能再次启动 Worker。任何进度事件都不能冒充总任务完成。

## 帮助主控判断下一步

### 10 在关键决定前按需咨询

[Advisor](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/advisor/README.md?plain=1#L1-L5)建议在重大决策、卡住和宣布完成前听取另一模型的意见。ATO 可在执行前比较设计选项，或在同一问题重复出现时请获授权的只读角色分析。简单任务无须引入额外调用。原有审阅和人工决定继续负责验收。

- **咨询输入。** 一个明确问题、需要比较的选择、固定版本、已核实事实、反例、原始证据位置与未回答的问题。先确认模型、费用、数据范围和是否允许外发，不默认发送原始会话。
- **咨询返回。** 给出结论、支撑证据、可能推翻结论的条件、最小验证和仍缺少的信息。主控说明接受或放弃哪项建议及原因。
- **职责。** 咨询者不改图、不操作工作树、不替正式审阅者批准。若涉及换人，继续核对实际执行者与审阅者身份、已有预算和原授权。

**验证办法。** 用同一批脱敏失败样本对照已有诊断和咨询结果。按后来实际复核的遗漏、误报、无依据操作建议、增加的等待和费用分开评估。咨询断流、返回空白或引用旧版本时，原结论与预算保持原流程。

### 11 用未满足的条件指导下一轮

[Ralph Loop](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/ralph-loop/README.md?plain=1#L1-L7)在会话结束时按完成短语和轮次条件重复提示。ATO 已有[返工轮次与无进展处理](../cli-and-spec.md#rework-retries-and-no-progress)、[重复问题检测](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/runtime/retry.go#L72-L149)和[相邻轮次对比](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/runtime/run_eval.go#L126-L201)。增量是让下一轮执行者看清原目标、当前缺口、变化和停止条件。

例如前一轮已修复字段名，本轮仍缺错误类型的证明。主控列出已确认的检查、尚缺的输入和要重跑的检查，附上对应产物和上次失败。前次证据只在当前输入、修订和产物仍匹配时复用。文字声明完成、问题标题消失或没有新输出都不足以通过。

**验证办法。** 对重复失败、真实进展、需要人工判断、用尽预算和中途 STOP 分别回放。没有授权时只生成说明。追加预算、重新派发和最终验收沿用原有决定，不能由循环自行承担。

### 12 验证仓库入口和命令行示例

[Agent Compatibility](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/agent-compatibility/README.md?plain=1#L3-L29)从启动、验证和文档可靠性评价仓库。[CLI for Agents](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/cli-for-agent/skills/cli-for-agents/SKILL.md?plain=1#L15-L62)强调非交互参数、分层帮助、可复制的例子与明确报错。ATO [预检](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/contract/preflight.go#L14-L88)已经能从冻结命令识别部分工具并读取诊断。建议把检查分成两类。

| 措施 | 产出 | 边界 |
| --- | --- | --- |
| 只读预检 | 选择的节点、仓库基线、工具和审阅者是否有可用证据，已知缺口与下一条查询 | [诊断过期](../worker-diagnostics.md#evidence-and-freshness)或工具不可识别时标明未知。预检不安装包或执行仓库脚本 |
| 经授权的隔离验证 | 从干净检出执行最小示例，记录版本、工作目录、退出码、机器可读结果和副作用 | 固定工具版本和依赖，按[动作策略](../execution-controls.md#action-policy)执行。不把一个综合分数用作准入条件 |

**验证办法。** 用当前页的三份规范检查命令和文档一致性，再覆盖缺参数、无终端、旧版本、语法错误和授权不足。合法的只读操作反复运行不应留下任务。写操作应在隔离夹具核对同一身份同一请求的重放、同键不同内容冲突及回复丢失后的对账。帮助文本不能承诺服务端尚未提供的能力。

### 13 将重复问题变成可复验的改进

[Continual Learning](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/continual-learning/README.md?plain=1#L3-L15)增量处理变化的会话材料，[Teaching](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/teaching/README.md)提出技能地图、练习和反馈。ATO 可从[运行复盘](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/ports/run_eval.go#L74-L85)、已核实的操作纠正和失败证据提取改进候选。每项记录适用仓库、版本、观察、反例、复现步骤、证据位置和已有结论。

例如同一任务的第三次退修仍漏验“输入撤回”。有稳定复现时，优先提议补一条检查或增加模板中的验收样例。若问题只出现在旧工具版本，先补版本提示。如果原因仍不确定，保留待调查事项。项目经验经复核后再按既有流程更新，不自动扫描私人对话、改写 `AGENTS.md` 或让后台 Worker 写共享记忆。

**验证办法。** 用相同证据重放两次，保留一个问题和可追溯的多份证据。版本变化后能重查是否仍适用。只在另一仓库出现的现象不能直接变成本项目的默认约束。用户的一次授权不能转成长期规则。

### 14 单独验证 Cursor 客户端入口

ATO 已有 [Cursor stdio](../../skills/ato/templates/cursor-stdio.json) 和 [HTTP](../../skills/ato/templates/cursor-http.json) 模板。[控制器核验记录](../mcp-controller.md#qualification-matrix)区分配置与实际客户端连接。若用户需要在 Cursor 里操作 ATO，建议先验证这一条现有路径。[Create Plugin](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/create-plugin/README.md?plain=1#L11-L42)和[仓库校验脚本](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/scripts/validate-plugins.mjs#L34-L76)只在需要分发入口时参考。

1. 用受限身份验证工具发现、只读列表、状态与证据查询，核对非授权仓库不可见、撤权后旧视图不能继续访问。记录实际客户端版本与传输方式。
2. 再独立评审是否允许提交。验证预检与提交分离、权限提示、请求键保留、丢失回复的查询与重放。用任务 ID 跟进，新 MCP/API 任务的原生会话唤醒不在现有能力内。
3. 若确有分发需求，再检查清单、相对路径、版本兼容、配置引用和卸载。连接验证、开放写权限、向市场发布各自单独决定。

[Cursor SDK](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/cursor-sdk/README.md?plain=1#L1-L9)和 [Origin Apps](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/origin-apps/README.md?plain=1#L1-L14)分别服务于 SDK 开发和代码托管平台接入。[Grok Voice](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/grok-voice/README.md?plain=1#L1-L10)服务于语音应用。三者均无须成为 ATO 提前交接的依赖。本专题不引入新的运行时、代码托管平台、语音服务或插件市场。

## 与已有设计如何分工

| 当前机制或相关专题 | 本专题补充的部分 |
| --- | --- |
| [应用边界](../architecture-boundaries.md)与[父子任务合同](../parent-child-tasks.md) | 合同、执行、父图、存储、传输和展示各自的候选证据责任。调度与正式验收仍由 ATO 负责 |
| [执行与交付改进](ato-execution-improvements.md) | 在预检、模板、返工和运行复盘中补充可复现的对照、独立指标与交接影响 |
| [Super-agent 与 Orca](super-agent-practices.md) | 在跟进和接手时提供“实际使用了哪版候选、有哪些执行仍未知”的证据 |
| [Noodle 的规划和交付对照](noodle-practices.md) | 结合[两版 Git 实验](noodle-practices.md#两个版本的-git-对照)与[导出工单样例](noodle-cursor-plugins.md#导出工单的任务图)核对实际副作用。拆图、调度等待和最终交付分别计算 |
| Squad 的停滞诊断、继任预算和合并预演 | 复用既有或在研设计。失效后的重建保留原责任链、已使用预算和独立审阅要求，不另设一套接手流程 |

相关专题按各自版本与验收记录判断进展。规划中的能力不能作为当前已提供的接口。对照源码的具体位置已在各节标注。

## 试点顺序和退出条件

1. **先验证现有方案。** 比较契约拆分和严格图。找出确实依赖实现、审阅等待明显、容量足够、返工可控的边。单独试读交接与失败摘要，核对已知和未知事实。
2. **隔离验证候选。** 先封存、撤回和恢复，不启动消费者。通过后才在单机试验一层提前开工。以同一任务的总耗时、额外执行成本、返工影响与证据缺口为依据。发生错版采用、越权、重复启动或提前发布就暂停试点并对账。
3. **按能力分别决定。** 量化复测先展示，不改变冻结门槛。咨询需要额外的费用和数据授权。父图暂停要证明比现有维护排空更合适。客户端接入要有真实使用需求。
4. **最后验证集群。** 分别核对来源与目标节点授权、旧版本拒绝、实例变化和传输中断。关闭新派发后仍需对账、确认、撤回并保留正式产物。具体操作见[分期交付](cursor-plugins/handoff.md#13-按依赖关系分期交付)和[关闭与回滚](cursor-plugins/handoff.md#关闭与回滚)。

[现行版本复核记录与命令](cursor-plugins/handoff.md#现行版本的复核方法)列出了预检、断言和定向测试的适用范围。上文所有新增能力均需另行评审与验收。没有执行生产集群试点、实际客户端连接或真实吞吐量对照。

[中文文档](README.md) · [提前交接技术设计](cursor-plugins/handoff.md)
