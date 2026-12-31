# ATO 任务规划、交接与交付设计 · Noodle 与 Cursor Plugins

2026-12-31 · [P0 只读路径](#本轮实现与复查入口)与 [P1 写入及隔离试验](#p1-手动保存明确确认与回执核查) · 原始对照 [ATO d739d43e](https://github.com/Aias00/agent-task-orchestrator/tree/d739d43e69d55a97111a88fd9891b904a9189e11)、[Noodle v0.1.5 与 82d2921](noodle-practices.md#两个版本的-git-对照)、[Cursor Plugins af458a9b](https://github.com/cursor/plugins/tree/af458a9b16b38f5777f6961c27cd628910380dfa)

导出超时的修复已经通过命令检查，独立审阅还没结束。**压测现在能不能开跑？**

**依赖这版实现的压测要等 `fix` 正式通过并登记产物。** 字段说明、固定样本和压测工具可在各自授权内先准备。若拆分后仍有明显等待，再评估新任务能否在指定的直接依赖上试用 `handed-off`。当前 ATO 只支持正式依赖，默认 `passed` 保持不变。候选只在隔离测试中封存和撤回。

**预检后可以手动保存私有计划，最终失败后可以核对影响并明确确认返工。新投递的 GitHub 评论丢失回执时先查证。** 下面用同一张导出工单说明，在每一步能查到什么、哪些结论还需要补证。

| 主控要回答的问题 | 判断依据 |
| --- | --- |
| 能开工吗 | 父图核实直接依赖、授权、当前观测、图内和节点名额。候选提案只改变指定边的开工资格 |
| 能采用吗 | 实际输入、产物、检查、审阅与适用人工决定均匹配。若曾试用候选，逐项确认消费者的原始清单 |
| 总任务通过了吗 | 全部正式成员有效，`__final__` 对同一集成版本完成全部父级验收，父图已作出决定 |
| 约定目标收到了吗 | 从验收版本追到指定目标及必要 CI。工单回写和通知另查，本地交付不追加远端要求 |

[分期与决策](#建议先做什么) · [导出工单样例](#导出工单的任务图) · [27 项建议对照](#两个专题如何合并) · [接手查询](#今天怎样查这条依赖) · [交付对账](#从最终验收追到目标版本) · [提前交接技术设计](cursor-plugins/handoff.md) · [复核记录](#对照版本复核)

本稿合并两篇的工作流程与验证顺序。[Noodle 专题](noodle-practices.md)保留调度分析和 Git 实验，[Cursor Plugins 专题](cursor-plugins-practices.md)保留插件分析与三种拆图对照。下表列出本轮落地范围，其余提案和试点条件仍待评审。冻结合同、运行配置及[演进总纲](roadmap-v3.md)保持原样。

## 本轮实现与复查入口

下文的[对照实验](#对照版本复核)记录了 ATO `d739d43e` 的原始结果。复查以下四项只读改进时，请从包含本轮改动的同一提交构建 CLI 和工作台。

| 接手时的问题 | 现在从哪里查 | 判断边界 |
| --- | --- | --- |
| 这份工单已有哪部分证据，计划改了什么 | [目标与预检](go/execution-workbench.md#从原目标到预检)列出可回查的回执、未映射项、直接依赖与祖先材料。连续预检比较成员、父验收项、基线和并发变化 | 复用前仍需核实版本和范围。预检不提交任务，也不保存新草稿 |
| `bench` 在等什么 | [父任务概览](go/parent-progress-and-validation.md#从概览核对交接)列出图内名额、等待原因、选用的上游版本、材料修订、登记和检查 | 等审阅、等登记、材料缺口、节点名额和观测未知分开显示。没有提前启动消费者 |
| 报告错了，还是上游方案超标 | [导出回放](../../internal/testkit/integrationtests/export_workflow_test.go)用原命令复算。[返工影响预览](go/execution-workbench.md#父任务验收与交付)按当次失败回执列出候选、下游和范围外仍通过的成员 | 候选来源是覆盖映射。预览不判责、不重启，定向返工需要另行确认 |
| 哪一版通过，送达了哪里 | 工作台从最终清单追到成员产物，再用普通状态的冻结验收项逐项核对。交付记录、外部回写和渠道通知分别列出 | 缺项、旧代次或材料不符时保留缺口。历史记录不能证明远端当前状态，渠道已送达也不能证明已读 |

**同一份工单的复查方法。** 在仓库根目录使用 Git、Node.js 和 Go 运行以下命令。浏览器回放按[工作台测试说明](../../web/workbench/README.md)设置 Playwright。

```sh
cases='ExportWorkflow.*|FinalRejectionSelectiveRebuild|FinalRepairGuidanceVisibility|Handoff.*|GitHubWriteback.*'
cases="$cases|GitHubIssueIdentityAcrossRepositories|GitHubWebhookAdmissionSubmitAndWriteback"
cases="$cases|ParentProgressValidationFlow|ParentRequirementCoverage|ParentOverviewStatus|DeliverablePreflight"
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race -run "^Test($cases)$" \
  -- ./internal/testkit/integrationtests ./internal/controlplane/presentation ./internal/core/contract \
  ./internal/transport/cli ./internal/webhook
node --test web/workbench/tests/plan-preview.test.mjs web/workbench/tests/parent-delivery.test.mjs
```

**从成员详情复查父任务登记。** 配置好 Playwright 后单独跑下面的完整用例。它会启动临时本机 HTTP 服务，使用两个父任务核对登记前后的状态。较大的父任务中，15 个成员已有 13 个登记，其余两个在宿主通过检查。打开第 14 个成员的链接并刷新，页面应显示等待父任务登记。父图推进后再核对登记数，期间不能把候选产物计入已通过的成员。

```sh
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race -run '^TestExecutionWorkbenchFlow$' \
  -- ./internal/testkit/integrationtests
```

**导出工单的两组结果。** 导出回放使用临时 Git 仓库、真实父图和 Node 检查，替换启动器、Worker 和审阅适配器。正常组有四次成员派发、四次模拟审阅，最终验收派发一次，清单包含四份成员产物。两个父级命令共用一次宿主检查事件，各有自己的回执。对 `bench` 和 `fix` 做两次影响预览后，父检查点和派发次数均不变。追加材料组在 `fix` 审阅中加入第 2 版，父图显示 `INPUT_PENDING`，`bench` 和最终验收均未派发。

**复测要分别看两项结果。** 把页大小从 125 改为 120，1,001 行仍需 9 页。沿用旧报告时，`page-budget` 通过，`integrated` 拒绝过期的边界。错报 8 页或如实报告超限的 11 页时，两项均拒绝。

**工单关联与回写。** [模拟 GitHub 投递与响应](../../internal/webhook/github_test.go)覆盖四次投递。同仓重放复用原记录，另一仓库同号工单、原仓库另一次投递的追加要求各有独立记录。共三条待处理记录，后续是否属于同一目标仍需核对。评论 ID 已保存、标签失败时，两轮只创建一次评论。创建响应缺少可读 ID 时，原始对照曾发出两次创建请求。[P1 现行策略](#评论有无回执恢复方式不同)只对新投递生效。测试没有向外部仓库发送请求。

### P1 手动保存、明确确认与回执核查

| 动作 | 现在可以做什么 | 停下来的条件 |
| --- | --- | --- |
| [保存私有计划](issue-workbench.md#在派发预检中保存私有计划) | 选择项目，读取自己的未发布草稿。校验并预览后手动保存，保留任务规格、目标和原有来源。仅使用原有草稿权限 | 另一窗口先保存时保留当前编辑，核对最新修订和差异后再提交。保存不发布、不派发 |
| [确认定向返工](go/team-workflow.md#根据最终失败定向返工) | 从当前最终检查回执或审阅意见选择原有成员。先在关联事项保存反馈和提案，逐项核对重建、撤销和保留范围。任务所有者另填理由并确认同一摘要 | 证据、权限、控制代次或实际输入改变时重新核对。旧审批不能代替本版验收。普通退修仍使用原流程 |
| [核查新评论回执](github-integration.md) | 先持久化创建意图。回执不明时读取原目标，唯一可信匹配才补记评论 ID，随后续办未完成步骤 | 来源不明、无法完整读取或匹配不唯一时保留待查，避免重复创建和提前加标签。旧记录不回填 |
| [隔离封存和撤回](cursor-plugins/handoff.md#单机隔离封存试验) | 在单机临时仓库核对材料和检查，分别封存未提交内容和已提交 HEAD，验证意图、引用及登记后重启 | 仅有测试夹具。下游和最终验收零启动，未增加生产入口、预算或自动恢复 |

[返工回放](../../internal/testkit/integrationtests/targeted_repair_test.go)使用临时 Git、SQLite 和真实 HTTP 会话。服务端将最终失败绑定到本次运行，工作台模型直接校验返回的预览。重复确认只提交一次图修订，`alpha` 和 `__final__` 进入新代，`docs` 保留原运行和产物。追加父任务材料或改动最终工作树都会拒绝旧确认。独立的浏览器回放还覆盖了下游 `join` 一同失效、刷新后读取、回执丢失重试与撤权。

```sh
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race -run \
  '^Test(PrivatePlanBoard.*|TargetedRepair.*|GraphRepair.*|FinalRepairGuidanceVisibility|IsolatedHandoffCandidate|GitHubComment.*)$' \
  -- ./internal/testkit/integrationtests ./internal/core/parent ./internal/webhook
node --test web/workbench/tests/plan-drafts*.mjs web/workbench/tests/targeted-repair.test.mjs \
  web/workbench/tests/execution-topology-browser.test.mjs
```

## 导出工单的任务图

工单最初只要求复现，后来追加修复和整理字段说明。假设新增目标已获授权，已有材料只能说明症状，仍缺可重复的样本。字段 `count` 已约定表示总行数。以下用四个子任务及一次最终验收说明工作如何衔接。

```mermaid
flowchart LR
    subgraph work["子任务 · 并发上限 2"]
        direction LR
        r["repro<br/>复现"] -->|"sample"| f["fix<br/>修复"]
        f -->|"export_plan"| b["bench<br/>验证边界"]
        r -.->|"复用 sample"| b
        d["docs<br/>说明 count"]
    end
    work -->|"全部正式通过"| v["集成四份产物<br/>最终验收"]
    classDef member fill:#e7f0ff,stroke:#4977b7,color:#142f54
    classDef finalCheck fill:#dff5ed,stroke:#27826d,color:#134c3d
    style work fill:#f6f8fb,stroke:#98aac2,color:#203955
    class r,f,b,d member
    class v finalCheck
```

图内实线是 `depends_on` 的两条直接依赖。虚线只表示 `bench` 还会读取祖先 `repro` 的样本。`docs` 和 `repro` 都可在首轮就绪。图外的 `__final__` 由 ATO 对四份正式产物统一验收，父任务无需再增加一个写代码的子任务。

### 可以直接预检的版本

[完整任务规范](noodle-cursor-plugins/export-workflow.json)把真实压测简化为可离线重算的分页问题。示例只要求 1,001 行最多用 10 页。页数可以用于演示交接和证据核对，**不能证明导出延迟下降或超时已经解决**。真实工单仍需要约定性能指标、环境和样本。

| 成员 | 读入 | 一组合法输出，文件均在 `examples/export-demo/` | 宿主检查什么 |
| --- | --- | --- | --- |
| `repro` | 原始样本规模 | `sample.json` 为 `{"rows":1001,"oldPageSize":100}` | 宿主重算旧方案需要 11 页 |
| `fix` | `repro.sample` | `plan.json` 为 `{"count":1001,"pageSize":125}` | 宿主核对行数与页大小，重算得 9 页。125 是可选值 |
| `bench` | `fix.export_plan` 与 `repro.sample` | `report.json` 为 `{"rows":[1,125,126,1001],"pages":[1,1,2,9]}` | 按实际页大小复算首行、整页、多一行和总量 |
| `docs` | 已有字段约定 | `fields.json` 为 `{"name":"count","unit":"rows"}` | 核对名称和单位，独立于修复实现 |

在仓库根目录使用已初始化的 ATO 本机环境运行以下命令。新建空 `ATO_HOME` 时先按[工作区说明](go/task-workspaces.md)初始化该临时环境。`repo` 相对规范文件解析，`base_ref` 取本次预检时的 `HEAD`。预检只读取计划，不创建任务、启动 Worker 或执行验收命令。

```sh
ato project validate --repo . --spec docs/zh/noodle-cursor-plugins/export-workflow.json
```

| 读取预检结果 | 本例应看到什么 | 能据此判断什么 |
| --- | --- | --- |
| `data.dependency_graph.nodes` | 四个节点，`fix` 直接依赖 `repro`，`bench` 只直接依赖 `fix`。每个节点有规范化后的 `spec_sha256` | 调度顺序来自直接依赖。`order` 是拓扑顺序，不能用来断言实际启动顺序 |
| `data.dependency_graph.handoffs` | 三条 `declared`，均为 `provider_passed`。两条 `relation=direct`，一条 `relation=ancestor` | 两条直接依赖和一项祖先材料引用。`consumes` 不增加派发条件，也不按文件裁剪 Git 提交 |
| `data.evidence_plan` | `page-budget` 为 `child_mapped`，贡献项是 `bench.boundary-pages`。`integrated` 为 `final_only` | 可以由失败条件定位证据提供方。集成时仍要执行两个父级检查，子项通过不能免检 |

比较草稿时固定仓库和目标节点。本轮在两个独立检出中分别用修改前后的 CLI 预检三份有效规范。在每个检出内，父规范摘要、基线、验收条件、映射与交接计划均相同。跨目录的本机仓库身份可能不同，不直接比较摘要。

### 只改一条依赖的提案

如果要对照提前开工，在同一份规范的 `bench` 子对象中增加下列字段，其他内容不变。**当前版本拒绝该字段**，返回 `INVALID_SPEC`，退出码为 2。可直接预检的文件只含现有字段。

```json
{
  "dependency_gates": [
    {"child_key": "fix", "when": "handed-off"}
  ]
}
```

`bench` 对 `fix.export_plan` 已有匹配的消费声明。`repro` 虽然提供另一份输入，却是间接祖先，不能在 `bench` 上给它设置提前开工。`fix` 自己取得的 `repro` 输入也必须已经正式确认。[现行依赖规则](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/task/rules.go#L20-L53)和[交付物校验](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/contract/deliverables.go#L44-L122)分别约束调度与声明。[提案校验规则](cursor-plugins/handoff.md#建议的校验规则)另行约束候选。

## 两个专题如何合并

Noodle 从工单、技能和容量出发形成计划。Cursor Orchestrate 从依赖、交接和复测推动执行。在 ATO 中，两者可以共用同一份父图和检查证据。原来 13 项和 14 项建议各归入下表一处。编号列可回到原分析，第一列指向合并后的设计。

| 合并后的环节 | Noodle | Cursor Plugins | 主控得到的判断 |
| --- | --- | --- | --- |
| [01 识别需求变更](#01-识别需求变更) | [01 来源关联](noodle-practices.md#01-关联待办与已有任务)、[02 决策简报](noodle-practices.md#02-标出本轮要做的决定) | — | 复用原复现材料，区分新增目标与重复投递 |
| [02 编排与预检](#02-编排与预检) | [03 技能与模板](noodle-practices.md#03-说明技能和模板何时适用)、[04 草稿反馈](noodle-practices.md#04-让预检结果回到计划草稿) | [01 可验收单元](cursor-plugins-practices.md#01-按下游真正需要的内容拆分任务)、[07 分层计划](cursor-plugins-practices.md#07-把分层计划展开成可预检的任务图) | 把分组展开成一张图，定位声明与证据缺口 |
| [03 解释等待](#03-解释等待) | [05 角色与节点](noodle-practices.md#05-按阶段选择执行者审阅者和节点)、[06 等待原因](noodle-practices.md#06-解释任务在等什么) | [08 暂停范围](cursor-plugins-practices.md#08-在共同故障下暂停新派发) | 分清在等依赖、名额还是对账，保留可继续的分支 |
| [04 判断开工时机](#04-判断开工时机) | — | [02 提前开工](cursor-plugins-practices.md#02-上游审阅期间允许下游开工) | 按直接依赖选择严格等待或候选试用，分别核对开工与采用 |
| [05 核对实际输入](#05-核对实际输入) | [07 材料覆盖](noodle-practices.md#07-从补充材料追到验收证据) | [03 交接内容](cursor-plugins-practices.md#03-让下游知道自己收到了什么)、[04 失败交接](cursor-plugins-practices.md#04-没有交接报告时由宿主保留事实) | 沿输入清单查到本次产物和检查，缺报时仍可追溯 |
| [06 复测与审阅](#06-复测与审阅) | — | [05 量化复测](cursor-plugins-practices.md#05-分别核对自报数值和验收目标)、[06 逐项审阅](cursor-plugins-practices.md#06-把审阅意见放回对应的验收条件) | 将自报、实测、目标、审阅和人工决定逐项对齐 |
| [07 限定返工范围](#07-限定返工范围) | [08 影响预览](noodle-practices.md#08-在返工前解释影响范围) | [11 续办依据](cursor-plugins-practices.md#11-用未满足的条件指导下一轮) | 解释谁需重建、谁能保留、还缺哪个决定 |
| [08 确认交付](#08-确认交付) | [09 交付差异](noodle-practices.md#09-分开核对验收交付和回写) | [09 通知回执](cursor-plugins-practices.md#09-追踪通知而不重复执行任务) | 分别核对最终验收、目标版本、回写和通知 |
| [09 验证实际行为](#09-验证实际行为) | [10 事故回归](noodle-practices.md#10-用事故场景核对真实副作用)、[11 契约一致性](noodle-practices.md#11-让示例提示和实际行为一致) | [12 仓库与命令](cursor-plugins-practices.md#12-验证仓库入口和命令行示例) | 从干净检出核对命令、进程、Git 引用与真实副作用 |
| [10 复盘与改进](#10-复盘与改进) | [12 可比复盘](noodle-practices.md#12-把当时的选择和后来的结果放在一起)、[13 经验应用](noodle-practices.md#13-把复盘结论送到合适的改进流程) | [13 改进复验](cursor-plugins-practices.md#13-将重复问题变成可复验的改进) | 用同口径结果判断是否值得扩大，优先补能复现的测试 |
| [11 可选咨询](#11-可选咨询) | — | [10 第二意见](cursor-plugins-practices.md#10-在关键决定前按需咨询) | 在具体决策点补充只读分析，单独核准数据和费用 |
| [12 可选客户端](#12-可选客户端) | — | [14 Cursor 入口](cursor-plugins-practices.md#14-单独验证-cursor-客户端入口) | 有使用需求时先验证现有 MCP 的只读路径 |

### 为什么要分别核实状态和动作

- [Noodle 的两版 Git 实验](noodle-practices.md#两个版本的-git-对照)用真实临时仓库和模拟会话完成 7 个场景、两版各 3 轮。`supervised` 在发布版出现批准前合入，所测主线会等批准。同组的实现与复核首轮只启动一个会话，复核失败时实现可能已经合入。先发 `stage_yield` 再失败也观察到合入。因此要在指定审批点直接检查分支、进程与回写次数。这些发现只适用于所测 Noodle 版本。
- [Cursor 的依赖判定](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/scripts/core/agent-manager.ts#L373-L379)读取 `handed-off`。[SDK 报告完成时](https://github.com/cursor/plugins/blob/af458a9b16b38f5777f6961c27cd628910380dfa/orchestrate/skills/orchestrate/scripts/core/agent-manager.ts#L957-L1020)，即使缺少结构化状态段，也可能进入该状态并另记诊断。ATO 会[把依赖提交合入下游工作树](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/parent/git.go#L22-L67)，必须知道下游究竟拿到了什么、采用依据何时生效。
- 由此产生两项可分开的工作。先在当前严格路径解释每次等待和实际动作，再决定哪些边值得承担提前执行与撤回的成本。失败交接、复测和交付核对可以独立投入使用。

## 从工单到正式交付

以下各节说明主控应依据什么作决定。原有入口按对照版本描述。新版入口与授权范围见[本轮实现](#本轮实现与复查入口)。候选消费仍待评审。一次查询只展示调用者有权查看的事实，写操作仍由管理该任务的 ATO 服务重新校验。

### 01 识别需求变更

[事项工作台](issue-workbench.md#从草稿到验收)可以关联已有任务，[任务简报](../task-brief.md)可以展开变化和证据。建议将这两处已有信息组织成一条决定记录。对导出工单，主控可以这样说明。

> 原任务只负责复现。新增评论要求修复和补充字段说明。已找到症状记录，尚缺可重复的样本与压测目标。可以先预检复现和文档安排，性能目标待确认。

- **识别同一次投递。** 仓库与投递 ID 相同的重放复用原记录。同号工单跨仓库分开处理。分页中断或游标失效时补查缺段，保留最后观察时间。
- **识别同一个目标。** 通过可核实的来源关联、[原始目标](../task-goals.md#read-the-projection)与验收范围判断复用。已有正式样本且仍适用时，直接将它列为新计划的已知输入。已冻结的复现任务不自动扩展为修复任务。
- **识别缺少的决定。** 摘要只列本次变化、影响、可用选择和缺失证据。保留待答优先级。外部工作去重仍由[外部调度者](trigger-vcs.md)负责，来源标题相似或没有查到记录都不足以自动创建工作。

### 02 编排与预检

在[模板与私有草稿](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/application/drafts.go#L51-L175)中先列每个候选的适用条件、版本和所需材料。缺样本时推荐复现，样本充分时说明可跳过的工作。多组规划结果汇总到同一张 DAG，保留原分组到 `child_key` 的对应关系。只在有独立产物、检查和授权边界时拆出成员。

| 草案中的问题 | 预检或评审应如何回应 |
| --- | --- |
| `docs` 只写已知字段却排在 `fix` 后 | 建议移除多余依赖。若字段本身还需设计，改为先验收共同契约，再让两个成员并行 |
| 两个分组各自无环，汇总后 `repro` 又等待 `bench` | 对整图预检，定位循环。跨组写入同一文件则提示核对写入边界与集成顺序 |
| `consumes` 指向非祖先或 `covers_parent` 指向 `final_only` | 对照版本拒绝规格。把错误定位回相应的草稿节点，保留其他手工编辑 |
| `bench` 错填 `fix` 的交付物名，或 `page-budget` 未映射 | 分别展示 `unassigned`、`unmapped` 提示。直接依赖未列消费声明时可见 `coarse` |
| 仓库、工具或模型证据过期 | 单列执行环境问题、观察时刻与复核办法。不能因格式有效就宣告可运行 |

**分别展示规范是否有效、声明是否齐全、环境是否就绪。** 上表的 `unassigned`、`unmapped`、`coarse` 都能随成功预检返回。建议先让主控查看草稿差异，标出可复用的产物和能解除等待的依赖。草稿修订变化后重新比较，保存、提交与选定运行位置各走原有权限。预检不执行项目脚本，也不预留名额。

比较下面三种安排时，保留同一业务目标、检查、独立审阅和交付要求。改变任务边界的方案另列成本。

- **先固定契约。** 字段已约定时直接并行写说明。若接口还需设计，参考[契约优先样例](cursor-plugins/examples/contract-first.json)，先验收共同契约，再分别实现和使用。
- **先准备验证条件。** 有独立交付物和验收条件时，样本、脚本或环境准备可与修复并行。核实它们是否会挤占修复名额。真实采样仍要绑定该版实现和环境。
- **先做可确定复算的检查。** 分页数可由宿主命令直接算出，可评估提前反馈能否减少返工。样例仍保留独立报告与审阅。若要合并成员或改变报告要求，需另行确认。

### 03 解释等待

把[阶段资源选择](go/team-workflow.md#固定资源和节点选择)、[环境诊断](../worker-diagnostics.md#evidence-and-freshness)和[父图检查点](go/parent-progress-and-validation.md)放在同一条依赖旁。分别列出可见的执行节点、执行者、审阅者、模型访问与检查条件。审阅独立性按实际身份核实，不能只看模型名字。预览与正式派发之间还要[再次核对容量与输入](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/parent/engine.go#L443-L516)。

| `bench` 看到的事实 | 主控的解释及再次判断的时机 |
| --- | --- |
| `fix` 的命令已通过，审阅中 | 现行路径等待正式通过。阶段和执行观测分列，显示 `review` 但进程状态未知时先对账 |
| 执行端报告 `fix` 完成，父图尚未登记本代产物 | 等父图下一检查点，按任务、代次、运行和产物核对登记回执 |
| 父图已保存第 2 版材料，执行端产物只覆盖第 1 版 | 核对 `INPUT_PENDING` 和缺失的修订。单等登记无法补齐材料，按当前状态预览补验或重建 |
| `fix` 审阅中，`docs` 仍在运行，两者占满两个名额 | 即使提案允许试用也继续排队。`docs` 结算并释放名额后再算可重叠时间 |
| 图内有名额，但指定节点已满或诊断过期 | 等该节点容量变化或获得新观察。保留指定位置，不擅自改派 |
| 发出启动请求后没有确定答复 | 核对原派发、节点实例、进程与回执。未知执行保留名额，不重复启动 |

单个成员失败沿原返工处理。共享环境维护按已有[排空机制](../runtime-reliability.md#maintenance-and-controller-handover)暂停新工作。要停止已有执行时按 STOP 核验退出。若失效基准只影响一张图，可另行评审按父图暂停新派发，保留查询、STOP、对账和已发动作的收尾。解除局部暂停仍须遵守上层排空、权限与当前图修订。

### 04 判断开工时机

选择顺序取决于下游真正要使用的内容。

| 实际需要 | 建议安排 | 出现什么情况就继续等 |
| --- | --- | --- |
| 稳定字段或独立样本 | 按正式依赖拆出最小契约。已经固定的字段说明直接独立 | 契约本身还在变，或下游需要实际实现 |
| 可验证的某版实现 | 默认等 `passed`。关键路径上确有余量时，才评估指定边的 `handed-off` | 没有试用授权、隔离条件、匹配声明、空闲名额或可核验的候选 |
| 受批准保护的结果、外部发布、最终集成 | 按现有严格路径执行 | 适用的检查、审阅、人工决定或正式产物有任何一项未核实 |

**提前开工提案有两次判断。**

1. **允许启动。** `fix` 的上游依赖已正式确认。宿主在独立审阅前核实本次生产尝试和全部必需检查绑定同一产物，核对父图最新材料、运行所选快照和检查使用的修订与摘要。证明一致才固定候选。父图按直接边核实声明、授权、隔离和可用名额，派发前重查 STOP、控制权、材料和候选版本。`bench` 记录实际整合的输入清单。审阅中的 `fix` 仍占名额。
2. **允许采用。** 等 `fix` 正式通过、产物覆盖当前材料，再核对候选身份、提交、树、检查与 `bench` 的原始清单。逐项追加确认回执，保留原清单及摘要。`bench` 自身的材料、检查、审阅和适用人工决定仍需通过。若已结算且进程已回收，等待确认期间释放名额，不重复派发。

**签发时可能还没有正式覆盖回执。** [隔离回放](#严格路径的材料与派发对照)中，检查回执已绑定第 1 版材料，`covered_revision` 仍为空。审阅中追加第 2 版后，第 1 版即使审阅通过也不能放行下游。提案将[审阅前的材料核对](cursor-plugins/handoff.md#审阅前与结算后分别核对材料)与结算后的正式覆盖分开，不提前填入正式字段。

首版建议只允许一层未确认输入。等待确认时，`bench` 不能获批、被记作通过、向后交接或启动 `__final__`。含人工验收条件的上游保持严格。仅缺观测先暂停使用并对账，确认已失效才撤回。完整规则见[候选证明](cursor-plugins/handoff.md#05-由宿主固定候选保留两类证明)、[两次判断](cursor-plugins/handoff.md#06-开工和正式采用各有一次判断)与[启动竞争](cursor-plugins/handoff.md#并发的先后顺序)。

### 05 核对实际输入

建议从消费者展开两类输入。其一是父图交来的 Git 版本，其二是发给该任务的补充材料。两类输入分别保存来源与摘要，检查回执指向实际适用的产物。不能用其中一种的回执补另一种的空缺。

| 摘要要回答的问题 | 最少核实的信息 |
| --- | --- |
| 原来打算交接什么 | 父任务与图修订、消费者、提供者、`depends_on`、交付物声明、授权范围、验收项 |
| 实际交接了什么 | 任务 ID、代次、run、attempt、派发 ID、节点实例、正式产物或候选 ID、提交与树、整合次序和整合后基线 |
| 谁收到哪次补充 | 目标任务、材料修订、内容摘要、运行选取、提示装配、实际可得的接收回执与产物覆盖修订 |
| 能证明什么 | 宿主检查、验收项、受审版本、证据位置和观察时间。区分未提供、已过期、无法观测和上下文省略 |

**追加 1,251 行样本时，先判断它改变了什么。** 按每页 125 行重算需要 11 页。下面三条路径不能混用。

- 若只是询问新规模的表现，说明已有报告覆盖 1,001 行。11 页是算术结果，真实延迟仍未知。原检查继续按冻结条件解释。
- 若是在原范围内补充压测材料，明确发给 `bench`。父任务材料留给主控。依次核对保存、选取、投递、接收、产物覆盖和对应检查。运行中收到材料也不保证覆盖。已固定的子产物按[现有重建流程](../parent-child-tasks.md#repair-after-final-acceptance-fails)处理后才可补入。已完成的任务另立后续工作。
- 若要将“1,251 行也不超过 10 页”设成新的硬条件，每页至少需要 126 行。即便用 126 重算得到 10 页，原验收的 `old-pages`、`page-budget` 和 `integrated` 仍拒绝换掉的样本。先确认目标、授权和验收变化，再从输入发生变化的上游评估影响。

遇到断流或报告缺失时，宿主按同一派发身份汇总最后可核实的操作、已发生的写入、证据缺口和下一位处理者。例如“`fix` 的检查已入账，审阅结果未知，`bench` 已用过该候选，当前停止新增使用并等待对账”。上游文字只能作为材料。缺报不自动归因于失败，查看摘要不会恢复执行。详见[材料协作](../task-collaboration.md#input-and-execution)与[未知执行](../go/operator/recover-unknown.md#unknown-execution)。

#### 今天怎样查这条依赖

对已有的本机父任务，先从概览取 `fix`、`bench` 和 `__final__` 的实际任务 ID，分别记作 `FIX_ID`、`BENCH_ID` 和 `FINAL_ID`。`PARENT_ID` 是父任务 ID。只查有权限且已产生的记录。预检不产生 ID。概览是文本，以下其余输出从 JSON 的 `.data` 读取。

```sh
ato status "$PARENT_ID" --overview
ato status "$FIX_ID" --check-history
ato task-surface "$FIX_ID" --details
ato project evidence "$PARENT_ID" --child-task-id "$BENCH_ID" --section manifest
ato project evidence "$PARENT_ID" --child-task-id "$FIX_ID" --section manifest
```

**先定位等待原因。** 对照 `fix` 的 `stage.stage_id`、`execution.state / verified`、`checks` 和 `review`。若执行端已 `completed` 但尚无[当前登记回执](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/infra/storage/record/parent_receipt.go#L114-L142)，查父图的下一检查点。若 `task-surface` 的 `task.reason` 是 `INPUT_PENDING`，先查 `task.inputs` 中还缺哪一版。

**从消费者反查提供者。** 有了 `bench` 的[输入清单](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/controlplane/presentation/member_evidence.go#L27-L70)，从 `manifest.dependencies[]` 取 `node=fix` 的条目，按 `task_id / generation / run_id / product_id` 核对 `fix` 的 `registered_receipt`。从 `fix` 清单再追到 `repro`。

**再查实际内容。** 依赖项的 `commit / tree` 与 `bench` 整合后的 `manifest.base_commit / input_tree` 分开核对。回放中两次提交不同，树相同。`consumes` 说明用途，工作树中的文件说明可读，模拟 Worker 的读入和宿主复算才说明这次用到了哪些内容。中间提交可能更改祖先文件。

```sh
ato input-list "$BENCH_ID" --limit 20
ato task-surface "$BENCH_ID" --details
ato status "$BENCH_ID" --check-history
ato project evidence "$BENCH_ID" --section checks
# 从 bench 的 manifest 查询结果取 registered_receipt.receipt_id 的完整值
ato receipts "$PARENT_ID" --consumer coordinator --receipt-id "$RECEIPT_ID"
```

**核对材料和检查。** `coordinator` 是本例的回执消费者。查[单条父回执](../task-collaboration.md#read-one-receipt)无需 ACK。先核对 `receipt` 中的 `child_task_id / generation / run_id / product_id`，确认 `current_generation` 与 `current_run` 均为真，再比较完整摘要。下表中 `manifest` 和 `checks` 指查询分区，均从该分区的 `.data` 开始。

| 要核对的对象 | 对照字段与判据 |
| --- | --- |
| Git 整合清单 | `manifest` 分区的 `input_sha256` 对父回执 `receipt.input_sha256` |
| 一条补充材料 | `input-list` 的 `stored_revision` 和 `inputs[].id / revision / digest`。有下一页继续读。单条摘要不能与[整份快照](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/task/input.go#L172-L200)互换 |
| 本次运行选取的材料快照 | 按 `run_id` 找 `run_history[].input_snapshot`。同一修订的 `sha256` 对 `checks` 分区的 `input_sha256`、父回执 `receipt.input_material_sha256` 与产物 `product.task_input.sha256` |
| 交到哪一步 | `task-surface` 的 `details.input_receipts[]` 在本例依次显示 `selected → prepared(worker) → provided → prepared(reviewer) → covered`。按修订与派发核对。用 `task.inputs.coverage` 和产物查正式覆盖 |
| 哪一项检查适用 | `checks` 分区的 `input_revision` 对所选快照修订。按 `result.receipt_ids` 找 `status` 的 `criterion_evidence[].evidence.receipt_id`，再核对运行与产物。读条件本身，确认检查确实涉及该样本 |

查询间若代次、运行、产物或检查点变化，重新读取相关记录。字段缺失、观测过期、无权查看或缺页时保留缺口。当前没有候选使用回执，执行时间重叠不能证明采用过候选。总任务另查[最终验收版本](#从最终验收追到目标版本)。

### 06 复测与审阅

将[宿主检查回执](../cli-and-spec.md#check-receipts-and-recovery)和[审阅发现](go/execution-workbench.md#逐项阅读审阅发现)归到对应验收条件。先核对版本和输入适用性，再判断是否达标。对同一项保留阻塞意见、未覆盖范围、不同审阅者的原结论和后续复验证据。

| 观察 | 可确认的结论 | 尚缺什么 |
| --- | --- | --- |
| `bench` 在 `report.json` 填写 8 页，宿主算出 9 页，目标最多 10 页 | 重算值在目标内，自报偏差为 1 页 | 本例还要求报告准确，`boundary-pages` 与 `page-budget` 都拒绝错误末项 |
| `fix` 页大小从 125 改成 120，报告仍列 125 和 126 两个旧边界 | 1,001 行仍为 9 页，单看 `page-budget` 会通过 | `boundary-pages` 与 `integrated` 拒绝旧报告。新边界应为 120 和 121，旧版审阅也不能沿用 |
| 每页 1,000 行，报告列 `[1,1000,1001,1001]` | 六项全过，实际只有三种不同输入 | 若要求四个互异边界，需先明确新的取样条件 |
| 新说明随 `bench` 产物被标为已覆盖 | 能确定该产物的材料修订 | 仍要看检查读取了什么。原命令只复算固定文件，不能证明另测过 1,251 行 |
| 检查均通过，必需审阅者缺席或受审版本已变 | 可以展示该版的命令回执 | 仍需适用的独立审阅和已约定的人工决定 |

真实压测应在执行前约定指标方向、单位、统计量、样本、预热、环境、命令和允许的复测成本。把基线变化、与自报的偏差、是否达到目标三项分列。缺少可比条件时保留未知。不得从报告拼装命令，也不引入通用容差。示例只提供离线算术检查。

### 07 限定返工范围

先查失败证据和实际输入，再选择恢复入口。[已有退修预览](go/team-workflow.md#分派与退修)可解释正式产物的依赖影响。候选试用还需记录准确的使用者，以便区分尚未启动和已读过旧提交的工作。

| 事实 | 要做的判断 | 可保留的工作 |
| --- | --- | --- |
| 最终检查因环境不可用而失败 | 恢复前置条件后，按原授权对同一集成产物复检。若为 Git 冲突，在对应集成位置处理 | 未失效的成员结果 |
| 只有 `bench` 报错，确认 `fix` 内容与样本均有效 | 预览重建 `bench` 及最终验收，说明失败项和待复测内容 | `repro`、`fix`、`docs` |
| 正式 `fix` 需要改代码 | 按图预览 `fix`、`bench`、`__final__` 的失效与复验。批准时重查图修订、代次和产物 | 仍有效的 `repro` 与独立 `docs`。字段定义变化时另核对 `docs` |
| 提案中 `fix` 审阅退修、换代或输入过期 | 先撤回旧候选，关闭新启动。已使用者受控停止并核实退出，已完成者隔离结果。确认重建后等新上游正式通过再跑 | 还未使用的下游继续等待，其他分支照常。旧证据留存供核查 |
| 只知道节点失联，或 STOP 后收到旧成功回执 | 先按原派发对账。STOP 仍生效，迟到回执不得复活旧任务 | 保留未知执行的名额和已有证据，避免重复派发 |

预览只说明影响。执行已获授权的退修前，重查图修订、任务代次、运行、实际输入、产物、剩余授权和 STOP。任何绑定变化都需刷新预览，执行未知先对账。续办材料列出未满足的验收项、已有证据、上轮差异、剩余预算和停止条件。保留同一逻辑节点的历史、预算消耗和审阅回避要求。兄弟分支分别核算，不从暂停、通知或换人推导额外授权。具体竞态与重建见[候选撤回](cursor-plugins/handoff.md#07-上游变化时按实际使用范围处理)。

### 08 确认交付

一条工单可以同时处在“总验收已通过、目标提交已核实、评论写回失败、通知回执未知”四种状态。建议在同一页分行显示，每行带上证据位置、最近核实时间和可执行的下一步。导出示例只用于本地预检和隔离回放。远端动作只适用于另有相应交付目标和授权的任务。

| 问题 | 可采信的依据 | 不确定或失败时 |
| --- | --- | --- |
| 总任务是否通过 | 全部正式成员、集成清单、`__final__` 对该产物的全部检查、审阅和适用人工决定 | 明确未满足的条件。工作分支已有提交仍可能处在待审状态 |
| 约定目标是否已收到 | 指定仓库、分支或 PR、实际集成提交和必要的 CI 结果。普通合并核对提交关系，squash 或 rebase 另核对集成证据 | 保留上次核实记录和本次未知原因。只约定本地时不增加远端要求 |
| 事项是否已回写 | 对应工单、业务事件、原请求、评论 ID 及已完成步骤 | 回复丢失先查原请求。确认部分失败后只续未完成步骤，复用已有评论 |
| 通知投递到哪一步 | 发送意图、接收位置与外部消息 ID 分别核对。`sent` 只证明队列或渠道给出投递回执，用户是否已读仍未知 | 沿原路由对账，不重跑修复。确认收到不会批准、恢复或再次交付 |

#### 从最终验收追到目标版本

```sh
ato project evidence "$PARENT_ID" --child-task-id "$FINAL_ID" --section manifest
ato project evidence "$FINAL_ID" --section checks
ato status "$FINAL_ID" --check-history
ato status "$PARENT_ID" --check-history
ato task-surface "$PARENT_ID"
```

1. **确认验收对象。** 对齐父图、`__final__` 的任务 ID、代次、运行、产物和四份正式依赖。回放中父级 `acceptance_detail.version.commit` 对应最终清单的 `manifest.base_commit`。最终任务的 `product.commit` 可以为空，`criterion_evidence[].evidence.base_commit` 可能仍是初始基线。缺证时不能用任一分支头补值。
2. **确认验收决定。** 用父级 `acceptance_detail.version.product_id` 核对 `checks` 的 `product_id`，再查 `result.passed` 与失败项。按 `result.receipt_ids` 的集合与 `criterion_evidence[].evidence.receipt_id` 配对，逐项确认 `page-budget` 和 `integrated`。数组顺序、批次 `finished` 都不能说明通过。再查父级 `requirement_coverage`、`acceptance_detail.requirements`、适用决定和父图终态。仅见 `pending` 时先查材料、查询权限及[当前工作树证据](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/transport/host/local_query_evidence.go#L53-L88)，不直接重跑。
3. **确认交付目标。** 将验收版本映射到约定仓库、目标引用及实际集成提交。普通合并查包含关系，squash 或 rebase 查来源版本、PR 或集成记录与目标差异。必要的 CI 要对应约定检查的版本。保留本次观察到的目标头和时刻。已有提交却缺适用批准时，记录分歧并核查，不自动回滚。

[本机远端交付回执](../go/remote-delivery.md)适用于本机独立 Git 任务。[事项查询](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/core/application/project_delivery_facts.go#L42-L95)汇集历史事实，不能单凭它确认父任务当前的远端版本。另见[事项历史回执](trigger-vcs.md#历史回执和未结事项)与[通知确认](go/board-notifications.md#飞书消费与确认)。

#### 评论有无回执，恢复方式不同

[原始对照的回写逻辑](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/webhook/github.go#L1040-L1106)按已保存的评论 ID 选择写入方式。下面是同一模拟 HTTP 传输上各处理两轮的结果。计数只含创建评论和添加标签的 POST。

| 注入点 | 创建评论 | 添加标签 | 可以确认的结论 |
| --- | ---: | ---: | --- |
| [已获评论 ID，首次加标签失败](https://github.com/Aias00/agent-task-orchestrator/blob/d739d43e69d55a97111a88fd9891b904a9189e11/internal/webhook/github_test.go#L414-L487) | 1 | 2 | 第二轮复用了评论 ID |
| 首次创建返回 `201` 和截断的 JSON，标签正常 | 2 | 1 | 创建请求重复发出。模拟传输不能证明真实 GitHub 最终生成几条评论 |

**P1 新投递会先查证。** 对相同的截断响应，缺少可核实评论时，两轮只有 1 次创建、0 次加标签。接收器用原凭据核实发布者，分页读取原事项，只有目标、发布者、请求标记和正文都匹配的唯一评论才能补记 ID。[重启测试](../../internal/webhook/github_comment_test.go)另覆盖了已写入却未保存回执、原评论删除后补建、令牌变化、同名标记和分页缺失。无法确认时保留 `comment_receipt_pending: true`、`done: false`，不重跑任务。已有投递沿用旧策略。

## 如何验证和改进

### 09 验证实际行为

用同一工单构造正反场景。每次记录固定版本、输入、故障注入点、观察时刻、任务状态、实际进程、Git 引用、回执与外部调用次数。用明确的检查点或测试屏障等待异步动作，不靠固定延时猜测。下表包含后续提案的验收要求。已执行的场景分别见[本轮复查](#本轮实现与复查入口)和[原始对照](#对照版本复核)。

| 场景 | 可判定的预期结果 |
| --- | --- |
| 从干净检出重复预检、调换子项顺序 | 规格摘要、依赖图与证据计划一致。环境观察时间可以刷新。没有新任务、工作树和 Worker |
| 首轮有两个名额，`fix` 未就绪 | 具备执行条件的 `docs` 与 `repro` 可各启动一次，`fix` 和 `bench` 不启动。再以单名额做对照 |
| 在 `fix` 审阅处暂停夹具 | 严格图中 `bench` 启动零次。提案图仅在有空余名额且候选有效时启动一次，并从实际工作树读到指定提交 |
| `fix` 用第 1 版通过检查，审阅期间分别保持原样、追加第 2 版 | 两组进入审阅时都没有正式覆盖。前者结算登记后放行，后者在父图显示 `INPUT_PENDING`，不得用旧检查放行 |
| 合并后提交与依赖提交不同，或交换两个 `input_sha256` | 分开核对直接上游及整合后基线，分别对清单和材料摘要。错误配对应被识别，不能靠相同的树、材料条数或阶段名通过 |
| `bench` 先完成，上游随后通过或退修 | 通过分支核实原清单，不增加启动。退修分支不采用旧结果。两条路径在未确认期间都没有总验收或对外发布 |
| 发出审批请求、执行失联或重启后重放 | 审批保护的引用保持不动。未决派发先核对原身份。观察进程数和分支，不能仅看页面文字 |
| 新样本发给错误成员，或运行时已接收但无适用检查 | 分别显示 `bench` 尚未选取材料、已接收待核对覆盖或产物已覆盖但缺少复测。旧检查不能为新目标背书 |
| 最终验收的证据仍指初始基线，或回执顺序变化 | 从父级验收版本对到最终清单，按回执 ID 核对条件。缺少目标版本或适用 CI 时不能报已交付 |
| 目标交付成功，已获评论 ID 后加标签失败 | 沿用原 ID，创建评论、修复和发布次数均不增加 |
| 创建响应丢失或保存 ID 前中断 | 按提案先对账。唯一匹配才绑定，无匹配或歧义保持未知。记录实际请求数，与现行重复请求的反例对照 |
| 读取权限收窄或证据分页中断 | 不泄露隐藏成员的名称、数量和摘要。已授权范围内的缺页标为不完整，不推断全部通过 |

同时检查规范、CLI 帮助、示例、主控提示与实际行为。对候选试用补齐[16 组专项验收](cursor-plugins/handoff.md#15-验收矩阵)，包括启动与撤回竞争、混合依赖、断线、旧节点和关闭后的恢复。

### 10 复盘与改进

先比较严格图和契约拆分图，定位真正需要实现的边。若拆图即可解除主要等待，可以停止候选评估。对剩下的边，在严格路径上找出审阅期间其他前置条件已满足、图和节点同时有名额、授权仍有效的时间段。结合关键路径估算最多能缩短多少等待。登记延迟还含调度时间。缺历史容量或时钟不可比时保留未知。

- **耗时。** 试验获准后，以进入对照的父任务为单位，保持同一基线、任务边界、检查、审阅配置、硬件与并发条件。比较从受理到最终验收决定的墙钟时间，含制成快照却没用上的任务。分列排队、审阅、人工等待与恢复。列出两组总数、成功配对的任务数及失败、取消、未结束、缺证的数量与原因。发布和回写另计。
- **代价。** 按实际启动的消费者代次和清单区分全部确认、任一撤回和待确认，扇入只计一份。另列仅预留和无人使用的快照。记录额外准备、传输、作废的执行分钟、重建和实际用量。累计与增量回执去重，费用缺失保留未知。
- **复用。** 将“总页数相同却沿用旧报告”保留为回归样例。多次出现样本缺失时提出模板或技能修订，附复现与反例。一次事故不改变默认模型、预算、历史数据或共享规则。

#### 另一个名额何时空出来

把 Noodle 工单里的独立 `docs` 分支放进 [Cursor 专题的时间演算](cursor-plugins/handoff.md#03-能省下多少时间)。取 `repro` 已通过、`fix` 刚开工为第 0 分钟。假设 `fix` 的实现和检查用 30 分钟，审阅 20 分钟，`bench` 用 35 分钟，最终验收 10 分钟。两个名额，无返工。试验组在审阅前已经花了 2 分钟制作快照。以下均为模拟，时间单位为分钟。

| `docs` 释放名额的时刻 | 严格路径下 `bench` 开工 | 试验组 `bench` 开工 | 严格路径总用时 | 试验组总用时 | 试验结果 |
| ---: | ---: | ---: | ---: | ---: | --- |
| 0 | 50 | 32 | 95 | 77 | 节省 18 |
| 45 | 50 | 45 | 95 | 90 | 节省 5 |
| 51 | 50 | 51 | 95 | 96 | 多用 1 |
| 90 | 50 | 52 | 100 | 100 | 由文档分支决定完成时间 |

设 `d` 是 `docs` 释放名额的分钟数。严格组第 50 分钟释放 `fix` 的名额，试验组第 52 分钟释放。如果 `docs` 更晚结束，试验组第 52 分钟就能直接使用正式产物。

```text
严格总用时 = max(d, 85) + 10
试验开工时刻 = min(52, max(32, d))
试验总用时 = max(d, 试验开工时刻 + 35) + 10
节省时间 = 严格总用时 − 试验总用时
```

| `d` 的范围 | 节省时间（分钟） | 影响 |
| --- | ---: | --- |
| `0 ≤ d ≤ 32` | 18 | 快照完成时已有空位 |
| `32 < d < 52` | `50 − d` | 第 50 分钟持平。第 51 分钟虽早于本组审阅结束，整单仍多用 1 分钟 |
| `52 ≤ d ≤ 85` | −2 | 快照未用上，额外成本全部落在关键路径 |
| `85 < d < 87` | `d − 87` | 较晚完成的文档抵消部分损失 |
| `d ≥ 87` | 0 | 两组都在等文档 |

**能重叠多久与整单节省多久要分别报告。** 假设可比父任务只有两类。未撤回时平均净省 `G` 分钟，撤回时相对同样返修的严格组平均净亏 `L` 分钟。当 `G`、`L` 均为正，令 `p` 为这些父任务中发生撤回的比例，预期节省 `(1−p)G−pL` 分钟，平衡点为 `p=G/(G+L)`。不能用单条边的撤回率代替 `p`。有其他结果时逐组报告。费用和机器分钟另算。

### 11 可选咨询

当关键决定仍有争议，例如审阅等待能否覆盖返工代价，可在数据范围、外发与费用已获授权后，请只读角色对同一份脱敏证据给出反例和验证方法。以事后核实的遗漏、误报、耗时和费用评估。咨询输出不能替代正式审阅或人工批准，咨询不可用时保留原流程。

### 12 可选客户端

有 Cursor 使用需求时，先用现有 [stdio](../../skills/ato/templates/cursor-stdio.json) 或 [HTTP](../../skills/ato/templates/cursor-http.json) 模板核验真实客户端的发现、只读查询和撤权效果。再分别决定是否测试提交幂等、配置分发或市场发布。两项可选能力都不构成父图交接的依赖。

## 建议先做什么

原专题的优先级各自保留。**首批四项用同一份导出工单验收。** 接手人应能解释计划为何这样拆、当前在等什么、哪份结果需返工、哪一版已验收及交付到哪里。没有目标端证据时，交付状态保留未知。

| 首批工作（P0） | 用现有入口验证 | 交付时应能证明 |
| --- | --- | --- |
| 01、02 需求与计划 | 对照重复投递、追加目标、可复用样本。整图预检并定位草稿差异 | 能说明为何复用、拆分或暂缓。错误、提示和环境缺证分开。重复预检无写入 |
| 03、05 等待与交接 | 从 `bench` 反查 `fix` 与 `repro`，串起容量、父登记、实际版本、材料和检查 | 区分等审阅、等登记、材料过期、容量不足与观测未知。换代、缺页、权限变化都不会拼出错误结论 |
| 06、07 复测与返工 | 复算旧报告，用已有退修预览分别处理报告错误、上游失效和环境故障 | 能指出重验条件、需重建的成员及仍有效的 `docs`。预览不重启、不消耗新预算 |
| 08 验收与交付 | 对齐最终清单与逐项回执，核实约定目标，模拟回写失败和未知结果 | 区分未验收、未交付、回写失败和通知未知。查询不会触发执行或发送 |

**09、10 用来验证首批结果和评估后续收益。** 每条工作都留正反例、观察时刻、实际动作次数和证据缺口。原有查询入口保留。本轮能证明 `fix` 审阅中没有派发 `bench`，缺少真实审阅用时及同时段的节点余量，无法据此估计线上能节省几分钟。[时间演算](#另一个名额何时空出来)只解释哪些条件会改变结果。

| 后续决策 | 前置条件与范围 | 停止或退出办法 |
| --- | --- | --- |
| P1 计划保存、定向返工与回写恢复（已实现） | 沿用现有权限。基于最新草稿和影响预览再核对图、运行、产物、输入与目标端证据 | 绑定改变则刷新，未知结果保留待查。旧图不自动改写，原有预检与恢复入口保留 |
| P1 候选封存试验（已完成） | [隔离试验](cursor-plugins/handoff.md#单机隔离封存试验)只做封存、登记、暂停、撤回和重启。未启动消费者。先核对等待收益和[五项决定](cursor-plugins/handoff.md#建议一起确认的五件事)，实际消费需另行授权 | 无净收益可停止。错版采用、越权、重复派发或提前发布立即暂停试点并清点在途工作 |
| 集群扩展 | 单机正确性、实测净收益与成本支持扩展后另行评审。分验本机 SQLite、SQLite 控制端与 PostgreSQL 控制端，覆盖混合版本和故障恢复 | 关闭新签发和试用后保留确认、撤回、STOP、对账和正式产物。清点和恢复演练完成后再评估降级 |
| 独立评审 | 父图局部暂停、额外复测、11 咨询、12 客户端各自确认需要、数据范围和费用 | 可逐项关闭，不影响严格依赖。不默认增加付费调用、自动恢复或对外发布 |

### 各层负责什么

| 所在位置 | 复用的事实与建议增量 |
| --- | --- |
| `internal/core/contract`、`task`、`application` | 复用规范化、证据计划、依赖判定和草稿修订。建议共用等待原因和可选动作依据。新策略只有在候选试验获批后才进入冻结合同 |
| `internal/core/parent`、`runtime`、`verification`、`gitops` | 父图决定开工和最终采用，执行宿主证明实际输入、进程和检查。候选使用记录与正式产物分开，Git 引用和账本中断后可对账 |
| `internal/infra/storage`、`internal/controlplane` | 按现有权威端保存回执和重放身份，集群核对节点与授权。先过滤不可见成员再做关联与计数。展示逻辑留在控制面 |
| `internal/transport`、`web/workbench`、`internal/webhook` | CLI、HTTP、MCP 与工作台对同一观察给出一致解释。外部写回沿用原请求身份和既有权限，读取摘要不执行操作 |

沿用[应用边界](../architecture-boundaries.md)。[执行与交付改进](ato-execution-improvements.md)负责已有的预检、模板、返工与复盘方向，[Super-agent 与 Orca](super-agent-practices.md)讨论阻塞跟进与接手。停滞诊断、继任预算、Git 冲突预演与 PR 刷新沿用 Squad 专题的分工。这里补齐同一工单跨步骤的事实关联与验证办法。无需增加第二套调度器。

## 对照版本复核

对照 ATO `d739d43e`，macOS arm64、Go 1.27.4、Node.js 24.22.1、Git 2.54.0。文档和示例来自本次工作区。独立检出该代码版本时，需把附带的 JSON 放到相同相对路径。原始预检使用 `2.13.0+local.main.d739d43e69`，复查用对照提交直接构建的 CLI。

**预检。** [导出规范](noodle-cursor-plugins/export-workflow.json)通过。同仓库、同基线重复预检的图、证据计划和规范摘要相同，观察时间可刷新。调换子项顺序后摘要相同。仅将 `max_parallel` 设为 1，依赖图不变，规范摘要改变。删除祖先消费声明后剩两条声明，直接依赖不变。漏列直接消费、错填交付物名、去掉父项映射分别产生 `coarse`、`unassigned` 和 `unmapped`，均退出 0。循环、引用非祖先、映射到 `final_only`、只增加[候选字段](#只改一条依赖的提案)均以 `INVALID_SPEC` 拒绝，退出 2。

### 严格路径的材料与派发对照

将导出规范改绑临时 Git 仓库与基线，保留四份成员合同、审阅要求和六项命令。用本机 SQLite、真实父图、Git 整合、Node 检查及 CLI 查询。用测试替身记录派发、写入四份样例、读回所用文件、暂停审阅并注入材料。四组都给 `bench` 一条合成说明。首轮以后按指定次序驱动任务结算。以下记录的是调度行为，不能推算真实模型并行速度。

| 组别 | 首轮派发 | `fix` 审阅中 | 下一步及结果 |
| --- | --- | --- | --- |
| 两个名额 | `docs`、`repro` | `bench` 零派发 | 四名成员各执行一次、模拟审阅各一次，最终验收一次，父任务完成 |
| 一个名额 | `docs` | `bench` 零派发 | 本次随后依次派发 `repro`、`fix`、`bench` 与最终验收，父任务完成。该顺序不构成承诺 |
| 两个名额，另给 `fix` 第 1 版材料 | `docs`、`repro` | 通过的检查绑定第 1 版，覆盖为空 | 结算后登记 `fix`，`bench` 与最终验收各一次，父任务完成 |
| 上一组基础上，在审阅回调中追加第 2 版 | `docs`、`repro` | 先核实第 1 版检查，再追加 | 执行端 `completed`，产物只覆盖 1。父图推进后阻断 `fix`，无当前登记回执，`bench` 与最终验收均零派发。负例到此结束 |

后两组在追加前均有 `stored_revision=selected_revision=prepared_revision=1`，`covered_revision=null`，`pending=true`。负例在父图下一检查点显示已存 2、已选 1，父状态 `summary.primary.reason` 与 `fix` 的 `task-surface` 中 `task.reason` 均为 `INPUT_PENDING`。仅查顶层 `reason` 会漏掉这次阻断。模拟审阅期间也可同时看到 `stage_id=review` 和 `execution.state=unknown`。夹具没有真实模型进程可供核验，不能据此诊断线上故障。

**一组完整的对账示例。** 取双名额正常组，按[接手查询](#今天怎样查这条依赖)和[最终验收版本](#从最终验收追到目标版本)核对。下列前缀只用于展示同一轮内的对应关系。复查时比较本轮完整值，临时仓库和运行生成的 ID 会变化。

| 观察点 | 该轮读数 | 对主控判断的影响 |
| --- | --- | --- |
| `bench` 实际整合 | `fix` 提交 `a600b350`，整合后基线 `a48328de`，两者树均为 `26a9c118` | 可用同一树的内容复算。追溯来源仍要用清单和登记回执 |
| `bench` 的三种摘要 | 单条材料 `05dfde54`，Git 清单 `1de91f60`，材料快照 `37286eb8` | 父回执的两项摘要分别对上后两者。检查批次使用材料快照 |
| `__final__` 的两个父项 | 检查证据基线 `3c1d93c7`，父验收版本与最终清单均指 `12de7787`，两项回执匹配 | 本地父任务完成。若另有交付目标，应从 `12de7787` 开始追踪 |

回写另用[两组模拟 HTTP 对照](#评论有无回执恢复方式不同)。上述实验均走现行代码，没有试用候选。

### 六条离线检查

在独立临时目录按[表中四份文件](#可以直接预检的版本)构造数据。原 12 组加 4 组边界，共 16 组、96 次，63 次通过、33 次按预期拒绝。每组都从原样例独立变更，分别执行四个子项和两个父项的 `checks`。即使一条拒绝也独立执行其余五条，未列出的检查均通过。真实调度仍受依赖约束。

| 离线输入 | 应拒绝的检查 |
| --- | --- |
| 页大小分别取 125、120、101，并按各自边界重算报告，共 3 组 | 无。样本页数分别为 9、9、10 |
| 改为 120 却沿用 125 的报告，或把 126 行的页数写成 1，共 2 组 | `boundary-pages`、`integrated` |
| 把报告末项改成 8 | `boundary-pages`、`page-budget`、`integrated` |
| 把 `unit` 改为 `pages` | `field-definition`、`integrated` |
| 把 `oldPageSize` 改为 99 | `old-pages`、`integrated` |
| 把 `plan.count` 改为 1,000 | `new-plan`、`boundary-pages`、`integrated` |
| 页大小改为 100 并重算报告，或改为 0 保留原报告，共 2 组 | `new-plan`、`boundary-pages`、`page-budget`、`integrated` |
| 样本增到 1,251 行，同步更新 `count` 和报告，页大小仍为 125 | 除 `field-definition` 外，其余五项均拒绝 |
| 页大小 1,000，按新边界重算报告 | 无。末两个输入相同仍满足当前条件 |
| 1,251 行、每页 126，或 1,000 行、每页 125，同步更新 `count` 和报告，共 2 组 | `old-pages`、`page-budget`、`integrated` |
| 另放一份无关 JSON | 无。六条内容检查无法代替变更范围护栏和审阅 |

### 现有回归

下列命令在 6 个 Go 包运行 17 个顶层测试，含子用例共 40 条通过记录，无跳过。包括本地临时 Git、模拟执行、定向退修、材料回执、人工验收、STOP、远端交付和回写部分失败。与两篇原专题有重叠，不能相加作为独立覆盖数。离线样例检查单独执行。

```sh
cases='DeliverablePreflight|ExplanationAndDependencyShareBoundFacts|ProgressDependencyWait'
cases="$cases|GraphRepair(AtomicTargetedReworkAndGuardrails|BlocksStoppedAndUnknownDescendants)"
cases="$cases|ParentDependencyIndexFiltersMembersBeforeLinking|GitHubWritebackPartialFailureReusesComment"
cases="$cases|WorkflowServiceValidationPreviewHasNoEffects|ParentValidateEvidencePlan|MaterialNativeReceiptDoesNotCoverLateInput"
cases="$cases|Workflow(ConcurrentWorkersHaveDistinctPlacements|PinnedProductHandoff|ManualAcceptanceBinding|RebuildCompletedUpstream)"
cases="$cases|C10ParentStopInvalidatesClaimedCompletion|MixedCumulativeAndDeltaUsageWithRetries|RemoteDeliveryPublicCLI"
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race -v -count=1 -run "^Test($cases)$" \
  -- ./internal/core/contract ./internal/core/task ./internal/core/parent \
  ./internal/controlplane/presentation ./internal/webhook ./internal/testkit/integrationtests
```

扩展回归在 4 个包中运行 21 个顶层测试，含子用例共 28 条通过记录，无跳过。覆盖迟到材料、当前登记、重新准入、展示权限、最终版本与回执。不同包的同名测试分别计算，重复运行不增加覆盖数。

```sh
cases='Workflow(CLIParentRoundTripAndMemberTrace|DiamondSharedAncestor|BlockedBranchLeavesIndependentSlot|AcceptanceDetailUsesBoundHostChecks|ReceiptConsumerAndCursorBinding|BoundInputAcrossTransports|LateChildInputFencesDescendants|FinalMaterialPreservesManualGate|SubtreeEpochRaceKeepsStop)'
cases="$cases|Parent(RequirementCoverage|RecoversUnknownFinalVerification|JoinsExactBranchProductsAndFinalDiff|AdmissionRecoversWithoutDuplicateRuns)"
cases="$cases|FinalCheckProductBinding|TaskSurfaceConcurrentInputAndHistoricalCoverage|TeamWorkflowGraphCASAndStop"
cases="$cases|MemberEvidence(KeepsPublicBindingAndOmitsBundleInternals|ShowsOnlyCurrentRegisteredProductReceipt)"
cases="$cases|GitHubStateMappingAndStatusComment|RevalidationKeepsFirstCauseAndStopsRetrying"
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race -v -run "^Test($cases)$" \
  -- ./internal/core/parent ./internal/controlplane/presentation ./internal/webhook ./internal/testkit/integrationtests
```

按[开发与测试](../development.md#go-test-suites)准备运行环境。上面两组命令运行已有回归。四组导出工单和残缺响应的对照另用临时测试替身完成。未用本示例派发真实 Worker、连接生产集群、压测导出服务或发布产物。`handed-off` 仍是待评审设计，候选路径的运行验收须在实现后另做。

[中文文档](README.md) · [Noodle 原分析](noodle-practices.md) · [Cursor Plugins 原分析](cursor-plugins-practices.md) · [提前交接技术设计](cursor-plugins/handoff.md)
