# CowAgent 固定源码分析与 ATO 能力完善设计

CowAgent 最值得 ATO 借鉴的是把一次交互拆成可关联的输入、执行记录和回执，以及把会话复盘产出的经验变成可检查、可撤销的变更。ATO 已有任务材料、原生 Codex 输入回执、DAG 子任务收据和 Observer。优先补齐它们在断线、升级和迟到证据下的解释与去重，然后再试点有来源的知识材料。工作流、任务权限和成功判定继续由 ATO 掌握。

| 优先级 | 借鉴与建议 |
| --- | --- |
| P0 | 补齐现有回执的恢复语义。优先统一普通任务和父任务已有的原会话发送栅栏，提供可从断线恢复的现有状态与证据视图，明确输入持久化、原生确认与产品覆盖的区别。 |
| P1 | 以已有材料与 handoff 引用 Basic Memory 记录。按版本与来源固定本次使用的内容，给复盘候选加独立评估、授权、CAS 和撤回。原生子 agent 先做只读关联，在有稳定协议证据的适配器上试点。 |
| P2 | 暂缓通用周期触发与证据跨执行复用。有真实需求时，先以合成证据验证单个已授权触发或单项检查复用，仍经过 ATO 准入和产物门。 |
| 明确不建议 | 引入 CowAgent 的聊天前端、全渠道网关、模型/工具循环、Python 插件宿主、独立记忆库或任务调度器。现有 ATO 合约也不适合 CowAgent 的空闲追办、重启回队、自动切模型、无可信回执重发和整页长期记忆覆盖。 |

## 阅读导航

- [CowAgent 源码链路与差距矩阵](cowagent-reference/source-analysis.md)涵盖渠道、团队、记忆、知识、复盘、调度、模型与许可证。
- [ATO 增量设计及接口契约](cowagent-reference/design.md)涵盖写入归属、证据、失败、版本兼容和迁移。
- [实施包与验收矩阵](cowagent-reference/acceptance.md)包含依赖、验收输入与可观察结果、端到端场景、自审及待决策项。

## 固定基线与核验范围

| 项目 | 核验结果 |
| --- | --- |
| CowAgent | 本地稀疏只读副本 HEAD 是 master 固定点 `817e6dc4701f12dae85c22e2929a7e7026faed1f`，工作树干净。证据引用固定 Git 对象对应的路径和行号。基于 tree 核对稀疏范围，Docker Compose blob 的按需获取未成功，其配置和健康检查细节保留待核；源码入口和后台机制本身可从本地源文件追踪。 [CowAgent 固定源码](https://github.com/zhayujie/CowAgent/tree/817e6dc4701f12dae85c22e2929a7e7026faed1f) |
| ATO | 任务 HEAD 与本地 `refs/heads/main` 同为 `a56573469b3941c542b9c48fa59f6cf5e97a74ec`。该提交带入单回环端口，父提交 `d5f8b8f` 合入可靠性 `b63f888` 与 Observer 策略 `141d52d`。`9ffb100` 不在该提交祖先中，其宿主交接影响只纳入实施协调。 [ATO 固定源码](https://github.com/Aias00/agent-task-orchestrator/tree/a56573469b3941c542b9c48fa59f6cf5e97a74ec) · [Observer 策略](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/observer-execution-policy.md) · [共用回环端口](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/colocated-http.md) |
| 运行版本 | 当前 worker 沙箱拒绝宿主进程表读取，服务、Observer、节点和已启动 Run 的实际版本为未核实。上线前应从现有 `runtime-status`、执行宿主启动身份、节点心跳和能力字段分别确认，并检查代理路由的运行版本。包版本或 Git 合入记录只能证明对应源码或响应端版本。 [runtime_control 的身份与清单](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_control.py#L20-L30) · [维护与交接](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/runtime-reliability.md#maintenance-and-controller-handover) |

本轮交付中文分析与设计，静态核对源码、文档范围、链接与差异格式。实现、行为测试、压测、真实 provider 和部署均未执行。文中“源码”指固定提交可见逻辑，“推断”指据该逻辑推导的边界，“宣传”指作者公开描述。“建议”中的字段、开关和接口是后续设计。
