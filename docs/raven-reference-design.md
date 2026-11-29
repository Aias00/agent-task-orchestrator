# Raven 源码参考与 ATO 增量设计

## 结论与优先级

- **P0，先做运行证据关联。** 借鉴 Raven 的会话、委派和轨迹关联方式，让 ATO 操作者能从当前任务定位某次 runtime turn、内部 agent 活动及其后续产物检查，保留缺失或未知。首版用现有事件与 evidence 查询，优先覆盖原生 Codex。将模型活动、执行事实、验收事实各自绑定到其原始证据。
- **P1，做可核对的跨轮交接。** 扩展 `runtime_handoff` 的来源引用和材料覆盖信息，保留完整冻结任务。先把上一轮结束、未覆盖材料、外部动作待核对等事项明确交给下一轮。外部上下文沿用 `task_material` 及现有 revision 流程。
- **P2，按需做改进候选。** 从脱敏且有确定来源的 incident 或失败收据出发，在既有工作树和评估任务中比较候选与基线，由有权限的主体单独应用。首轮只考虑工程范围内的经验或技能，生产自更新、全局偏好改写及控制器自改权限排除在设计范围。
- **暂缓动态编排，保留既有 DAG。** 模型推断的分解可以作为提案交给控制者。实际执行走现有显式提交，已提交父任务的图、权限、放置和验收保持冻结。Raven 的共享会话、活动任务板、远程 ACP 和 benchmark 工具链均有各自的使用条件，ATO 无需移植其运行系统。

本次固定 Raven [`8a8c36db19b56fc4bfb2f77f90d50736db5e6148`](https://github.com/EverMind-AI/Raven/commit/8a8c36db19b56fc4bfb2f77f90d50736db5e6148) 与 ATO [`d5f8b8f21072a46405f7778ddc0be8b6d7431cb7`](https://github.com/Aias00/agent-task-orchestrator/tree/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7)。结论只适用于所读版本的静态源码。ATO 基线已含五项运行可靠性、原生 Codex app-server 和 `observer_only`。没有核验正在运行的服务版本。隔离分支 `9ffb100` 经 Git 祖先关系检查未进入此基线，交接和宿主重验按基线接口设计。参见 共享记忆中的分支交付记录（`projects/agent-task-orchestrator/host-validation-handoff-20261129.md`，2026-11-29）及 [基线协作兼容说明](task-collaboration.md#storage-and-rollout)。

| 阅读入口 | 内容 |
| --- | --- |
| [Raven 固定源码分析](raven-reference/raven-source.md) | Host bridge、DAG、会话与轨迹、远程执行、记忆、Evolver 和许可证 |
| [双侧能力矩阵](#双侧能力矩阵) | 参考机制、固定 ATO 落点与增量 |
| [ATO 增量契约](raven-reference/ato-design.md) | 证据、交接、候选、权限和迁移 |
| [实施与验收](raven-reference/rollout-and-acceptance.md) | 依赖图、端到端场景、验收与待决策 |

## ATO 的执行和结算主线

下文 ATO 固定链接保留本地基线的永久路径。若远端尚未同步该提交，按链接中的文件、行号在本地基线查询。

CLI、REST、MCP 通过现有任务操作和 principal 授权准入。local 用 SQLite 持有 task/run 和事件，用请求日志记录带键的写。cluster 用 PostgreSQL 持有固定放置、任务、控制命令、lease/epoch、容量，再由节点以 journal 和本机锁执行同一运行器。提交/命令回执只证明准入或持久记录，状态查询再读取各自的执行事实。 [`LocalRequest.perform` 与 submit/control](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/local_application.py#L10-L104) · [`Journal.perform`](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/request_journal.py#L62) · [集群落盘与栅栏](distributed-control-implementation.md#租约fencing-与失败窗口)

`execute_run` 按 task/run 与 PID 出生身份认领，冻结材料，构造原始合同与有限交接，记录 dispatch 意图并走 adapter。native transport 只有匹配 thread/turn 的终态能确认该次生成结束。实现交付由宿主在目标工作树核对 guardrails、产物快照与独立命令，按冻结配置运行 reviewer，再由 Store 结算。人工 criteria 要求独立 human receipt，当前 product/run/base 失配则证据保持历史。 [`execute_run` 和 `_execute_claimed_run`](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L332) · [`claim_run_execution`](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/store.py#L979) · [`criterion_evidence`](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/evidence.py#L25-L59)

父任务从冻结图创建独立 task ID、generation 与 final acceptance。Engine 按依赖、容量与 STOP 对账并派发，只有绑定当前 run、材料与 manifest 的验证结果能让依赖放行。子状态回执与 DAG checkpoint 一同落盘，消费者按游标拉取并独立 ack。最后集成产物通过 final verifier 后才可结束父任务。Observer 读取持久通知队列并记录投递。集群以执行节点观测和已授权的查询为准。 [`Engine._reconcile_execution`、`tick`、`_settle`](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/engine.py#L125) · [`collaboration.capture` 与消费游标](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/collaboration.py#L52-L135) · [`Observer.dispatch_pending`](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/observer.py#L18)

未确认投递、未知外部动作和 PID 清理各自留证。Operator reconciliation 绑定同 run 和恢复 token，先检查进程清理，再记录证据摘要，继续运行需要显式 resume。Observer 周期采样能显示 quiet、unknown 或 node_unreachable，执行和 reviewer/host checks 仍允许持续，单独的 RPC、锁、STOP 和清理等待有界。 [`runtime_recovery.record`](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_recovery.py#L23-L58) · [运行可靠性](runtime-reliability.md) · [Observer 政策](observer-execution-policy.md) · [联合审阅实现](joint-review-implementation.md)

## 双侧能力矩阵

Raven 证据编号对应[源码分析各节](raven-reference/raven-source.md)中的固定提交链接。ATO 完成度按源码中相同用途判断，所有拟议增量见[设计契约](raven-reference/ato-design.md)。

| 能力 | Raven 机制与证据入口 | 固定 ATO 落点与完成度 | 增量价值与决策 |
| --- | --- | --- | --- |
| Host 与异构 harness | §1 `AgentRegistry.apply/backend`，CLI/OpenAI/ACP 分工与会话路由 | **已具备** task owner、worker/reviewer 分工与 adapters。本地和节点已有 doctor/capability，Codex 可选 native，ACP 主要为 configured reviewer。 [adapter 基类](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/adapters/base.py#L34) · [节点能力](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/cluster/node.py#L29) | 按实际工具链声明/观测能力和缺口，避免把存在的命令误当已验证。通用桥接移植无直接收益。 |
| 分解、依赖、并发及取消 | §2 `validate_and_order`、`run_dag`、共享 gate、session scope、控制工具 | **已具备** 用户提交冻结图，Engine 明确排序、容量、STOP、阶段/子树回收。 [Engine tick/dispatch](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/engine.py#L297) · [父子任务](parent-child-tasks.md) | 主控可先生成静态候选，落已授权输入，人工/控制者显式提交。 |
| 路线变更 | §2 等待裁决/重分配与 `_commit_replan` successor/carry | **部分具备** 同一图的显式 resume/rebuild、generation 和后代废止。运行时图编辑与模型授予执行不适用。 [Engine reset/control](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/engine.py#L203) | 参考后继版本和可见承接，延期 live replan，真实执行仍走冻结图。 |
| 父子身份、产物与放行 | §2 跨节点输出引用、registry `has_output`、judge 和 aggregate | **已具备** manifest、工作树产物、最终验证、当前 generation、人工收据。 [Engine verify](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/engine.py#L125-L201) · [产品](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/products.py) | 只借引用路径。Raven judge/文字结果适用诊断，ATO 独立 checks/review/accept 分工保持。 |
| 会话、轨迹与续读 | §3 SessionManager、trace/span、SessionIndex 和离线 replay | **部分具备** run/event、耗用和 incident、app-server 匹配终态、父子 receipt。缺少同一证据视图的统一关联与显式缺失。 [native Session](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/adapters/codex_app_server.py#L107) · [运行证据](runtime-reliability.md#incidents-and-usage) | P0 先做有界 timeline。模型内部 agent 仅观测。全量原始会话和自动 replay 延期。 |
| 进程、断连与未知 | §2 display overlay，§3 RemoteRun claim/attach/resume | **已具备** 所有权/出生身份、未决 dispatch/steer、operator reconciliation、退避与 STOP 清理。 [`runtime_recovery`](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_recovery.py#L11) · [`request_stop`](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L769) | P0/P1 表达证据出处和等待动作。不能采用以显示 interrupted 决定重跑或释放容量。 |
| 跨设备控制 | §3 远程 SSH node daemon、帧 offset、原请求接回 | **已具备** 固定 placement、独立调度器、共享 PostgreSQL、lease/epoch、节点 journal、产物绑定传输。 [WorkflowScheduler](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/cluster/workflow_scheduler.py#L8) · [FencedBackend](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/cluster/workflow_node.py#L18) · [集群实现](distributed-control-implementation.md) | 借鉴重连可见性，保留 ATO 单权威与固定节点。不增 SSH 执行入口。 |
| 活动与通知 | §2 progress、线程完成和用户 STOP 静默，§3 主机续领结果 | **已具备** checkpoint+receipt、pull ack、Observer outbox、状态来源及错误。 [父级回执](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/collaboration.py#L52-L135) · [Observer](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/observer.py#L18) | P0 添加指向事实的链接，不新增通知队列、主动重发或新收件人。 |
| 压缩与记忆 | §4 checkpoint/source refs、Task Board、Skill Forge | **部分具备** runtime handoff、task_material revision、共享 Basic Memory/skills。 [handoff](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_handoff.py#L23) · [输入选取和覆盖](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/task_material.py#L121) · [协作文档](task-collaboration.md) | P1 用可追查的摘要和精确 coverage。完整目标/授权/验收始终在冻结合同。独立记忆引擎不适用。 |
| 改进闭环 | §5 Evolver 的候选/评估/晋升及实验 Curator 的固定文档与测试源码，角色隔离有限 | **缺失** 通用候选协议与回退记录。已有独立评估骨架、评审持久证据和产品 CAS 基础。 [独立检查](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/product.py#L374) · [结算](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/store.py#L689) · [联合审阅](joint-review-implementation.md) | P2 将小范围检查结果作为候选证据，经另行批准应用。模型无权自改冻结 spec/评估门槛。 |
| 模型内自更新及战绩复用 | §5、§6 实验流程与作者指标 | **不适用** 生产运行器和当前任务授权。任务历史保留产品与来源。 [证据校验](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/evidence.py#L25) | 无运行期自升级，不能跨任意 commit 沿用 passed。 |
