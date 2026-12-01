# PentAGI 对 ATO 的参考设计

PentAGI 同时掌握模型循环、工具调用和执行环境，因此可以观察一次任务里的角色委派、工具结果和计划调整。ATO 的增量价值在于让**外部执行器交出的事实可关联、可恢复、可核对**。优先扩展现有 evidence 和 adapter 边界。ATO 的冻结任务、独立检查、产物授权及集群栅栏继续由现有控制面负责。

| 优先级 | 值得借鉴的机制 | 推荐落点 |
| --- | --- | --- |
| P0 | 关联运行、原生子活动、工具结果与宿主证据，区分中断、未知和已验证终态 | 复用 task event、evidence 分页和节点侧证据。先提供本地与集群一致的只读视图 |
| P1 | 将监督建议绑定到观察时的输入、Run 和 generation。固定上下文的来源与覆盖证据 | 在现有 Watchdog、handoff、task material 和 review 入口上加小型契约。模型建议只作可选材料 |
| P1，按需求启用 | 为已有 sandbox 和宿主执行能力提供可核验的启动及清理回执 | 先复用进程身份、sandbox preflight 和 recovery；无受管资源需求时无需部署容器 |
| P2 | 复用同快照的检查证据，受控沉淀经验 | 优先用于诊断和现有 checks-only review 复用。Basic Memory 和 skills 继续由现有入口管理 |

**明确排除**复制 PentAGI 的模型循环、自动工具链、容器镜像与 daemon socket 授权。ATO 保留现有 CLI 适配器、任务接口和承载环境。也无需加入第二套队列、图记忆、GraphQL、产品 UI 或默认外部遥测。计划调整需要通过已有授权和冻结生成边界。原生子 Agent 默认记录为观察对象。

## 阅读导航

- [固定源码调用链](pentagi-reference/source.md)包含入口、模型与工具职责、状态恢复、Docker、记忆、观测、身份和许可证的逐项证据。
- [增量契约与实现落点](pentagi-reference/contracts.md)包含运行活动、建议和上下文、资源回执、证据复用与经验更新。
- [迁移、实施包与验收](pentagi-reference/acceptance.md)包含兼容矩阵、依赖、端到端场景、验收和自审。

## 基线与证据口径

- 本 worktree `git rev-parse HEAD` 为 ATO `a56573469b3941c542b9c48fa59f6cf5e97a74ec`。其祖先 `d5f8b8f` 合入可靠性和 observer_only，HEAD 增加单回环端口的 UDS 分流。cluster 源码要求 schema 5，Node RPC 为 wire 1。本轮未访问运行中服务、节点或数据库。2026-11-29 的共享记忆 `projects/agent-task-orchestrator/colocated-http-20261129.md`所述历史部署以当时的 readiness 和部署清单为来源，记录了混合版本及 PostgreSQL schema 1。不能据合入 main 推定现场已经迁移，也不能将历史现场报告当成本次探测。后续由操作者通过已授权的 `runtime-status` 与服务启动身份、实际 schema、节点声明逐项核对。[ATO HEAD][ato-head] · [可靠性基线][ato-runtime] · [单端口说明][ato-ports]
- 本地 PentAGI 稀疏检出的 HEAD 为 `cffed9485aa1cca70762cd08a57ac62a80406258`。根目录文件从检出读取，文件目录从该提交的 Git tree 核对，缺失 blob 使用同提交的公开源码，个别仍无法读取的细节列入待验证项。文中「源码」表示静态观察，「推断」表示依据所示路径能推出的边界，「宣称」来自 README 或商业页面，「未验证」表示缺可用源码或尚无本轮运行证据。[PentAGI 固定提交][pentagi-head]
- 本轮只交付独立分析与设计，完成文档范围和格式静态核对。无实现、行为验证、基准测量或部署。

## 能力差距

| 参考机制与证据 | ATO 对应入口或模块 | 源码对照 | 增量收益与决策 |
| --- | --- | --- | --- |
| Flow → Task → Subtask，顺序执行并可细化后续计划。[计划][p-plan] | `workflows/engine.py` 的 `tick`、`_dispatch_pending` 及冻结 DAG | 已具备独立可调度子任务。参考的运行中计划更灵活，控制边界不同 | P1 收建议，只有已有显式控制可重建已声明 child。新增目标或拓扑走另行授权和新 spec |
| 同一消息链内，主角色委派给专业角色，记录 Agent 和 Tool 证据。[模型循环][p-chain] | `adapters/base.py`，`executor._execute_claimed_run` | 部分具备。已记录 adapter 结果、原生使用量及投递回执，缺统一的原生子活动视图 | P0 统一只读关联。批处理只记录可证明的 adapter 边界 |
| PostgreSQL 行与消息链持久化，启动载入活跃 Flow 并补齐缺响应。[恢复][p-restart] | `runtime_failure.pending`、`runtime_recovery.record`、`Store.claim_run_execution`、`cluster/journal.py` | 已具备更严格的执行不确定性与授权恢复 | 沿用 dispatch intent、node journal 和 recover，不照搬自动续跑及链路填充 |
| 显式 Stop、Finish、Report，清理与结束可分别失败。[关闭][p-stop] | `executor.request_stop`、`process.stop_pid_group`、`runtime_control` | 已具备进程栅栏。容器/外部资源身份未统一 | P1 只有接入受管资源时加同一执行端回执，清理未知继续占用 |
| 角色工具表与宿主 executor 分工，工具记录和输出摘要。[工具执行][p-tools] | `adapters/sandbox.py`、`WorkerRequest`、`reviewer.py`、`product.run_checks` | 部分具备。宿主可管自身动作，外部 CLI 内部工具由原生运行时执行 | P0 支持可证明的原生事件。P1 核对生效执行边界，缺强制执行契约时不承诺逐工具授权 |
| 工具调用计数可请 Adviser，另有重复检测与硬终止。[监督][p-monitor] | `observer.serve`、`watchdog.Sampler`、executor 的返工和无进展门槛 | 已具备周期观察和确定性返工边界。缺带观察版本的建议 | P1 提供建议收据，禁用基于静默或工具计数的自动终止 |
| 消息链压缩与上下文重建。[上下文][p-window] | `task_material.freeze/offer`、`runtime_handoff.build`、`runtime_live.Delivery` | 已具备输入快照、对话 receipt 和 covered。可补充材料使用边界与摘要来源 | P1 用现有 handoff 附来源与范围，完整 spec 恒传 |
| pgvector 跨相似经验检索，Graphiti 以 Flow group 提供时间/实体查询。[向量][p-vector] · [图记忆][p-graphiti] | Basic Memory 与 skills，ATO `task_material` | 记忆由外部已有系统承载。ATO 缺候选到授权应用的一致证据 | P2 可选引用及 CAS 更新流程。暂缓加入第二个记忆库存储 |
| Flow trace、Langfuse/OTel、Grafana 指标与 GraphQL 活动订阅。[入口/观测][p-main] · [订阅][p-events] | `runtime_usage`、`task_status.explain`、`workflows/collaboration.py`、`observer.dispatch_pending` | 已具备汇总、durable receipts 和 outbox。缺少通用活动游标与显式缺口 | P0 扩展现有 evidence 页。外部 sink 和实时推送以后按需求评估 |
| REST/GraphQL Bearer 与用户、角色、实例 namespace。[鉴权][p-auth] · [命名空间][p-tenant] | `server/service.py`、`cluster/service.py`、三角色 UDS 分流 | 已具备 principal/repo 授权和独立 node 认证。实例身份可作为诊断证据 | P0 分发前继续验证权限，由服务填 provenance，禁止客户端声明 owner |
| 任一 Flow 的执行容器可置于远程 Docker。[Docker][p-docker] | `cluster/store.py`、`cluster/workflow_store.py`、`cluster/workflow_node.py` | ATO 已具备 authority/租约、node journal、固定 placement 及产物传递 | 保留现有控制面。远程容器只是执行位置，吞吐与容灾需实测 |
| Reporter 写任务结果并发布通知。[报告][p-report] | `product.py`、`evidence.criterion_evidence`、`joint_review.approval_blocker`、`Engine._plan_accept` | 已具备独立 check/review/human accept；模型报告仅为参考 | P2 记录历史证据的当前适用性。改变产物或材料后通过现有检查与验收路径 |

## 判断原则

产品结算依赖冻结 spec 和同一产物的证据。分别记录模型声明、PID 与启动身份、心跳与节点可达性、工具完成、可信原生终态、宿主检查、独立审阅和人工验收。单一信号无法代替后续关卡。STOP 保持优先，unknown 保留容量和效果不确定性，恢复沿用当前权限、回执和代次栅栏。Observer 每隔周期采样。运行和静默持续时间仅来自观测，通信、锁、停止和清理允许短时限。设计兼容单机轻量入口与当前瘦身后的共享任务接口。

[ato-head]: https://github.com/Aias00/agent-task-orchestrator/commit/a56573469b3941c542b9c48fa59f6cf5e97a74ec
[ato-runtime]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/runtime-reliability.md
[ato-ports]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/colocated-http.md
[pentagi-head]: https://github.com/vxcontrol/pentagi/commit/cffed9485aa1cca70762cd08a57ac62a80406258
[p-plan]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/subtasks.go
[p-chain]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/performer.go#L180-L259
[p-restart]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/flow.go#L1200-L1236
[p-stop]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/flow.go#L820-L857
[p-tools]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/tools/executor.go#L262-L400
[p-monitor]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/helpers.go#L80-L185
[p-window]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/window_compaction.go
[p-vector]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/tools/memory.go#L94-L176
[p-graphiti]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/tools/graphiti_search.go#L107-L204
[p-main]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/cmd/pentagi/main.go#L68-L171
[p-events]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/graph/subscriptions/controller.go#L350-L432
[p-auth]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/server/auth/auth_middleware.go#L200-L269
[p-tenant]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/config/tenant.go
[p-docker]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/docker/client.go#L125-L161
[p-report]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/task.go#L355-L397
