# QwenPaw 固定源码分析与 ATO 能力完善设计

## 结论与优先级

**优先吸收 QwenPaw 对会话、运行、输入和投递边界的显式记录。** ATO 已有 durable task、DAG、运行恢复、原生 Codex、材料与产物验收。先统一状态解释并补齐普通原生通知的发送不确定性，再把续跑交接材料变成可定位、可核对适用版本的事实索引。QwenPaw 的工作区、会话和插件能力声明可提供参考，权限与验收仍由 ATO 的任务权威负责。

| 优先级 | 建议 |
| --- | --- |
| **P0 先做** | 在共享 task 接口体现输入、执行、产品验证、通知的 责任方、时间和回执，向 CLI/REST/MCP 提供一致投影。优先采用现有字段。 |
| **P1 两个小包** | 普通原生通知复用已有 outbox claim/unknown，补全重启后的对账。沿 `task_material`、revision、`runtime_handoff` 加有限来源和证据引用，完整保留冻结目标、授权和验收。 |
| **P2 有需求再启用** | 只给既有 adapter 补版本化能力描述与准入解释。Codex 继续用 ATO 的 opt-in ephemeral app-server，保留原生强终态和独立宿主检查。 |
| **P3 人工试点** | 按项目以证据索引提呈经验，复用 Basic Memory/skills，显式评估、批准、CAS 应用和回退。 |
| **延期或排除** | 全频道入口/UI、市场、共享依赖热加载、个人助理记忆库、全工作区回滚、自建 Cron/Heartbeat、Code Mode 和运行中自动换模型。原生跨 run 续会话、独立插件进程、只读 advisor 需先证明确有缺口，再各自验收。 |

## 阅读索引

- [QwenPaw 源码调用链](qwenpaw-reference/source-trace.md) 覆盖 AgentScope、运行时、频道与队列、Cron/Heartbeat、Skills/插件、外部 harness、文件/记忆及模型降级。含许可证与第三方声明。
- [ATO 基线、权威归属和增量契约](qwenpaw-reference/ato-design.md) 从入口到独立验收定位模块，并给出状态、落盘、作用域、失败边界、兼容与替代方案。
- [实施依赖、端到端场景与验收设计](qwenpaw-reference/rollout.md) 给出依赖图、实施包、升级回滚、具体验收输入/动作/证据与自审。

分析以 [QwenPaw 固定提交](https://github.com/agentscope-ai/QwenPaw/commit/0853f0cad2ad76e7b96bb87ec9afe4e2a77e727b) 和 [ATO 固定提交](https://github.com/Aias00/agent-task-orchestrator/commit/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7) 为界。QwenPaw 的强项是面向会话响应的工作区和运行时，任务完成可按对话或调度行为解释。ATO 的成功要绑定冻结任务、授权、输入与独立验收。宿主断连或消息送达无法代替这条证据链。ATO 基线含五项运行可靠性能力和 observer_only。实际服务与节点版本和独立宿主交接分支 `9ffb100` 分别核对。结论是源码静态阅读，参考项目行为、作者指标、真实 provider 和实现建议的行为仍待分别验证。

## 能力矩阵

下表状态评价的是 ATO 固定基线相对于该行抽象能力的现状。参考项目每行都指向固定源码路径、符号和余下未知。关于覆盖/故障的静态推断在对应节标注。

| 参考机制与证据 | ATO 对应模块及状态 | 增量决定 |
| --- | --- | --- |
| AgentScope 内置 reply/model/tool/permission loop 与 QwenPaw Runtime/hook 边界。 [Q1](qwenpaw-reference/source-trace.md#q1-入口到-agentscope-的模型与工具循环) | **不适用**于 ATO 自管模型工具循环。已有 `executor` 与 `adapters` 编排外部 worker，`reviewer` 独立核验 | 保持 adapter 契约，借鉴“事件的来源和层次”。不新增 ReAct 宿主 |
| Workspace 为每 agent 装配持久上下文，按 session/user/channel 保护读写。 [Q1](qwenpaw-reference/source-trace.md#q1-入口到-agentscope-的模型与工具循环) · [Q2](qwenpaw-reference/source-trace.md#q2-channel-路由并发steerstop-和外部投递) | **已具备任务级隔离**。ATO `worktree`、repo scope、principal 和 placement。宿主独立检查和只读 reviewer | 只对现有 binding 做一致可读投影，保持 repo/task 范围 |
| Channel 分享入口、按会话/优先级排队，SSE 多订阅者和断连重接。 [Q2](qwenpaw-reference/source-trace.md#q2-channel-路由并发steerstop-和外部投递) | **部分具备**。ATO `request_journal`、`cluster/store`、`workflows/engine` 管控制队列，`observer`/pull 暴露状态，无通用聊天 channel | P0 沿 task/status/receipts 看排队与占用。通用 channel UI、全频道路由不纳入 |
| Console 活跃 turn steer 按 client message ID 持久收据、依序注入。旧进程 turn 转取消态。 [Q2](qwenpaw-reference/source-trace.md#q2-channel-路由并发steerstop-和外部投递) | **已具备**。 `task_material`、`runtime_live`、`codex_app_server` 已实现追加、批处理快照和 opt-in live steer。unknown 有恢复流程 | P0 分清 stored/offer/ack/covered。保留原生未知和产物覆盖。引入素材来源时沿现有 revision |
| shared response driver 留平台意图、持久 unknown 和人工 resolve。 [Q2](qwenpaw-reference/source-trace.md#q2-channel-路由并发steerstop-和外部投递) | **部分具备**。 `observer.dispatch_pending` 的 parent completion/watchdog 有 durable claim，其他原生通知走旧分支，`workflows/collaboration` 有 pull/ack | P1a 扩展既有投递边界，回复收据不等于已读或同意。保留现有 origin 授权 |
| Cron JSON 定义、调度/执行/历史、进程内 scheduler handoff 和 inbox。 [Q3](qwenpaw-reference/source-trace.md#q3-cronheartbeat-与重启) | **缺失通用日历触发**。任务持久编排、admission、drain、重启恢复和 node fencing 已具备 | 不建第二 scheduler。若有固定触发需求，通过授权外部触发和现有提交 key 接入 |
| Heartbeat 读文件触发 agent，SSE keepalive 和 cron keepalive 各有用途。 [Q3](qwenpaw-reference/source-trace.md#q3-cronheartbeat-与重启) | **不适用**于触发任务。观察和告警已在 `observer`、`watchdog` 完成 | heartbeat 不等于活性、进度证明或重新执行理由，保持 observer_only |
| Skill pool、版本来源、导入/同步及 runtime 筛选。 [Q4](qwenpaw-reference/source-trace.md#q4-skillsplugin-sdk-与外部-harness) | **部分具备**。repo/installed skills 由各 adapter/发行环境读取，ATO 有 `task_material` 和授权边界 | P1b/P3 吸收来源与版本、CAS 和显式应用。不建市场或同步全局 skill |
| SDK typed contributions、generation guard、依赖/热载。 [Q4](qwenpaw-reference/source-trace.md#q4-skillsplugin-sdk-与外部-harness) | **部分具备**。已知 adapter、doctor、运行身份、node capability。无动态 SDK | P2 静态 descriptor 即可。若后续多团队独立发版有实证，再评估插件独立进程与版本并存 |
| 可选 Codex/Qoder 的 native history、session/thread 续接及投影。 [Q4](qwenpaw-reference/source-trace.md#q4-skillsplugin-sdk-与外部-harness) | **部分具备**。 `adapters/codex_app_server` 默认 opt-in fresh ephemeral，ATO 另有结构化 handoff 及 origin queue。无该 Qoder 集成 | 不重造 app-server 或导入 native 会话。区分协议兼容、能力声明、可信终态和 provider 支持 |
| 文件导航、检查点 preview、独立 Git 存储及 restore 分支。 [Q5](qwenpaw-reference/source-trace.md#q5-文件检查点长上下文和记忆来源) | **已具备任务侧产品快照**。`worktree`、`product`、host Git、cluster bundle 和 criterion receipts。交互式 checkpoint rollback **不适用** | 复用 diff/base/HEAD/hash 作为可核对材料，失败恢复沿任务/产物约束 |
| 会话上下文压缩/恢复、分层历史和 ReMe 记忆加工。 [Q5](qwenpaw-reference/source-trace.md#q5-文件检查点长上下文和记忆来源) | **部分具备**。已有 `runtime_handoff` 和材料快照，项目历史经验有外部 Basic Memory。无 ATO transcript 压缩 | P1b 优先确定事实索引，P3 人工提呈经验。不迁新记忆库 |
| 可选模型、受控 fallback、独立 Advisor/decision model。 [Q6](qwenpaw-reference/source-trace.md#q6-模型路由advisorcode-mode-与实际降级) | **部分具备**。冻结 model/adapter、`runtime_failure` 记录失败及 replay safe，独立 reviewer/panel。自动换模型 **缺失且默认不采纳** | P2 在 admission 提示兼容。失败后保持证据，建议模型无法批准权限或发布。有需求再独立试点 |
| Code Mode 在 worker 进程和宿主工具中编排批次。 [Q6](qwenpaw-reference/source-trace.md#q6-模型路由advisorcode-mode-与实际降级) | **不适用**于 orchestrator。adapter 自主管理模型工具，ATO 有 task/DAG 控制接口与沙箱 | 不再引入执行器内的脚本调度器 |
| 模型发起子 agent、应用内状态或 fork。对话/cron 成功。 [Q1](qwenpaw-reference/source-trace.md#q1-入口到-agentscope-的模型与工具循环) · [Q3](qwenpaw-reference/source-trace.md#q3-cronheartbeat-与重启) | **已具备显式父子 DAG/验收**。 `workflows/engine`、`product`、`evidence`、`joint_review` | 模型内部子 agent 仅供观测。授权调度子任务仍走 task spec 冻结和产物依赖，人工 accept 与独立 review 保持独立 |

## 交付边界

本次只提交设计文本供主控静态核验。源码浏览不产生外部运行证据。计划中若需要复验真实效果，应在新的任务中使用隔离 fixture 先验收，再以另行授权检查实际服务和 provider。
