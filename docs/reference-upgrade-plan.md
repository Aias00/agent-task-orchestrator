# ATO 改造升级方案

2026-11-29 · ATO Codex worker 汇编，主控核对修订 · 设计交付，尚未实施。

## 一页总览

建议先完成四项基础改造：统一任务解释、修复 trace 分页、补全冻结合同交接、补齐通知持久投递；再扩展多端待办、能力见证和可选观测；最后按实际需求启用证据复用与经验改进。以下 12 个包已按根因去重，52 条审查发现和九份原方案的建议分别在附录 A/B 追溯。

| 工作包 | 要解决的问题 | 优先级与交付位置 |
| --- | --- | --- |
| UP-01 | 同一任务的状态、原因、动作与依赖解释保持一致 | P0，S1 |
| UP-02 | 超过 200 条的事件仍可分页、续读和精确定位 | P0，S1 |
| UP-03 | 每轮收到完整冻结合同，区分材料已存、已发和已覆盖 | 核心 P0/S1；来源与装配 P1/S2 |
| UP-04 | 普通通知有发送前持久意图、合法回执和结果 CAS | P0，S1 |
| UP-05 | 两端竞答、迟到答复及丢响应能定位同一业务决定 | P1，S2 |
| UP-06 | 在不阻塞 STOP/终态的前提下关联原生工具和内部活动 | P1，S2；writer 默认关闭 |
| UP-07 | 解释验收来源和适用性，再试点可证明安全的单项复用 | 证据/shadow P1/S2；实际复用 P2/S4 |
| UP-08 | 区分节点能力声明、安装诊断和当前绑定的真实见证 | P1，S2–S3 |
| UP-09 | 按权限聚合跨任务待办，节点失联时展示最后可靠记录 | 本机 P1/S2；集群 P1/S3 |
| UP-10 | 将有来源的经验整理为可审阅候选，按外部 owner/CAS 应用 | P2，S4；先候选，应用按需 |
| UP-11 | 核对实际执行环境与清理；外部资源仅在真实存在时接入 | P2，S4；基础见证是 UP-07B 的前置 |
| UP-12 | 经授权的周期任务复用现有提交与幂等链 | P2，S4；优先已有外部控制器 |

S0 先冻结共享契约，S1 交付基础修复，S2 完成本地和节点扩展，S3 集成跨节点读模型，S4 启用具备前提的试点。各包具体接口、事务、异常和回滚见第 2 节；依赖图与集成责任见第 4 节；24 组未来验收场景见第 5 节。S4 的条件项无需全部启用才算 S1–S3 完成。

## 1. 目标、范围与现状

把故障恢复、任务说明和交付取证收口到 ATO 现有任务接口。第一批解决可确认的缺口：trace 参数失效、普通通知送达误判与崩溃窗口、冻结检查合同传递不全。随后扩展证据关联、跨节点视图与受控试点。执行对象仍是 standalone、parent、child、final acceptance；现有 DAG 独占冻结 placement、依赖、代次、容量与产品授权。final 沿用集成树与现有验收路径。公开接口继续使用 task，不增加第二调度器或新的 workflow 对象。

**现状**以本工作树的 [ATO 分析基线 2686d3e75c91754a36e385a2a0ff4306954dc3ea](https://github.com/Aias00/agent-task-orchestrator/tree/2686d3e75c91754a36e385a2a0ff4306954dc3ea) 为准。九份修订审查用于裁定发现，三十八份原设计、源码分析及交付/验收材料用于确定建议范围。**拟议**指本文的接口、字段、迁移及实施顺序，示例值均为合成数据。**待验证**包括运行版本、实际协议兼容、并发时序、性能、外部回执能力和部署行为。本轮只完成静态文档验收；方案审阅、后续实施授权、宿主行为验收、原九个任务的人工作业 accept 和部署各自进行。

| 层 | 基线代码与权威 | 拟议增量 |
| --- | --- | --- |
| 任务与控制 | 本地 SQLite `Store` 及本地 DAG store；集群 PG 管冻结 placement、期望状态、命令、输入 revision、租约、代次和容量，节点 SQLite 与 `NodeJournal` 持原执行及副作用证据 | UP-01 统一解释；UP-03 完整合同与交接；UP-05 人类业务决定；UP-08 能力和节点授权。STOP 先登记、再验证 PID 与出生身份和原生绑定，按原流程清理、结算 |
| 读模型 | `executor.task_status_view`、`task_status.explain`、`workflows.interfaces`、`runtime_usage`、父 `collaboration` 回执 | UP-01/02 统一投影与任务证据续读；UP-09 按 principal 汇总已授权的待办。跨库返回独立来源与水位 |
| 投递与观察 | `Observer.dispatch_pending`、notifications、watchdog、现有 `events` 和 adapter 回调 | UP-04 同一普通通知发送围栏；UP-06 可丢样的类型化观测。消息、ACK、活动及模型状态无控制或验收效果 |
| 交付与知识 | 宿主执行冻结 checks，受配置审阅有只读 mutation tripwire，人工决定和 Git 发布走原有绑定。Basic Memory 和 skills 有独立 owner | UP-07 每项证据与受限复用；UP-10 候选；UP-11 执行边界/按需资源回执；UP-12 可选外部周期触发 |

`observer_only` 继续对 worker、reviewer 和宿主检查使用 `execution_deadline=null`。采样、静默、工具计数、连接中断、未见进程或 lease 到期均不能据此结束任务或释放未知占用。短 RPC、握手、锁、显式 STOP/清理仍可有界。未知执行、输入或副作用绑定原 run，由现有 recovery token、证据摘要和已认证操作者对账。核实后继续执行须另行走现有 resume/rebuild。确认收据、查看建议和投递通知均不隐含答复、人类验收、发布或恢复授权。

### 与报告基线的差异

- LobeHub、QwenPaw、Raven、Tianshu-harness 的审查以 `d5f8b8f21072a46405f7778ddc0be8b6d7431cb7` 为 ATO 基线。其后 `a56573469b3941c542b9c48fa59f6cf5e97a74ec` 增加可共用回环监听，local、cluster、node 仍按路由和角色独立鉴权。CowAgent、Persona、prime-agent、trae-agent、PentAGI 的审查已采用这一基线。[d5f8b8f 至当前差异](https://github.com/Aias00/agent-task-orchestrator/compare/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7...2686d3e75c91754a36e385a2a0ff4306954dc3ea)
- `f1f74fc23e342d32caaa98496168ed8a508dcd76` 将宿主 MCP 排除列表接入 Codex batch/app-server 和启动入口。当前基线又加入 `adapters/codex_network.py:worker_network`，支持宿主显式配置下的 macOS workspace-write 本地 socket、独立代理和短临时路径，显式网络策略优先。夹具须覆盖两项，禁止借观测改变启动策略、暴露内网控制或放宽 sandbox。[a565734 至当前差异](https://github.com/Aias00/agent-task-orchestrator/compare/a56573469b3941c542b9c48fa59f6cf5e97a74ec...2686d3e75c91754a36e385a2a0ff4306954dc3ea)
- 这些提交未改 `store/observer/codex_notify/task_arguments/task_material/runtime_live/executor` 及 DAG 结算、证据分派主体；下列缺口在当前工作树重读确认。旁支 `9ffb100f1f9ed9a80b9b3b5e03991f70bedaeb8d` 非当前祖先，其中同名 `worker_handoff` 承载宿主交接语义。未来集成按 producer/subtype 区分，并保留现有 `facts.binding.attempt`。历史故障、报告引用和源码比较均不用于宣告现场版本或运行结果。

| 当前静态事实 | 接入依据 |
| --- | --- |
| `evidence` 接收整数 cursor/limit，trace 过滤掉二者；CLI 有直读分支。服务、成员节点最终读取默认最近 200 行，按窗口内 ID 升序。父协作 receipt 已有独立 cursor/ack | `task_arguments.OPERATIONS`、`interfaces.evidence_operation`、`Store.list_events`、`collaboration.read_receipts/acknowledge` |
| 仅 parent completion/watchdog 已走 claim/begin；普通 completion/failure/question 仍直发；exit 0 无合法回执会返回 `(True,None,"")`。结果更新按 notice ID，未核对 attempt 和 target。现有 claim 只取 pending 或过期 claimed | `observer.dispatch_pending`、`Store.claim_notification_delivery/begin_notification_delivery/update_notification`、`codex_notify.send_queue_notice` |
| 冻结 spec 有完整 checks，worker prompt 的 criterion 列表只传 id/kind/description；非零 revision 才写 prepared material offer。resume 或 turn>1 产生现有 handoff，attempt 在 facts.binding 中 | `executor._build_worker_prompt/_execute_claimed_run`、`task_material.offer`、`runtime_handoff.build` |
| `on_activity()` 是节流 touch，`runtime_event` 已由 executor 注入 `runtime_live.Delivery.event` 并在事务内验证 owner 与持久化原生输入事实；app-server 已校验原生 thread/turn | `adapters.base.WorkerRequest`、`runtime_control.activity_recorder`、`adapters.codex_app_server.Session` |
| 宿主按冻结命令执行检查；receipt hash 可跨 run 相同，实际 check 来源应查行身份。cluster 现有按任务读取和节点/仓库 grants，本地 CLI inbox 是单用户 operator 全局视图 | `product.run_checks`、`Store.criterion_checks/_require_host_evidence`、`evidence.criterion_evidence`、`cluster.service.ClusterService`、`inbox.list_inbox` |

### 共用接线、数据与升级约定

- 新字段用可选版本化对象；旧 envelope、spec/hash、输入 canonicalization、历史回执、产品 ID、请求重放和旧 reader 释义保留。缺旧字段返回 `unknown`，无相应能力返回 `unsupported`，不回填推测事实。旧响应和严格客户端用原模式。正向兼容在 reader 先行后开放 writer；含 gated 产品或未知副作用时回滚到能解释新行的兼容版本。
- 提交/控制继续通过 `task_arguments.OPERATIONS/MCP_OPERATIONS`、`cli.py`、`server/http.py:routes_for/openapi`、`server/mcp.py:create_server` 及 `local_application` / `ClusterService.call`。证据以 `workflows.interfaces.evidence_operation/task_evidence` 为唯一 section/选项分派，接 `Service._read`、本地 CLI/成员读取、`ClusterService._read → NodeService.evidence`、`cluster.workflow_service.read_child → workflow_evidence` 四条路径。先解析已获权范围内的 task/成员、repo、node 与操作，再读 cursor、行或引用；任务和引用需分别鉴权。对外通过同一脱敏投影，绑定内部映射由节点或控制面生成。
- 本地与集群节点 SQLite schema 当前均为 5，集群 PG 为 5、node wire 为 1。首批读路径尽量仅查原表。需要新索引、列、持久 cursor 实例或 PG 索引时独立版本迁移及兼容夹具，不能把关闭开关当成 DB 降级。获授权后在 drain/兼容 handover 下确认 controller、node、Observer、executor 的生效版本与 PID/birth，盘点未决 intent 和保留记录，备份后显式迁移，按节点灰度。旧 owner 的执行按其实际见证继续，版本不明时禁新写能力。回滚先关新增写、停止旧发送者重入、保留历史和 unknown，必要时在停写下做已演练的逆迁移及审计导出。SQLite 与 PG 不跨库共用事务。
- 权威写在同一事务做绑定核对、幂等与事实提交。新增长操作和通知 I/O 置于事务外，现有宿主 Git ref CAS 继续由原短结算围栏保护。重放同键同内容返回原结果，异内容冲突；不明副作用只对账。传输 Journal 按认证 principal、操作、请求键与规范化摘要记传输重放，业务 receipt 绑定实际事实及其权威。时间戳用于鲜度和展示，顺序、CAS 以行 ID、revision、当前 owner、epoch、generation 等绑定为准。
- 全文规范默认还包括独立宿主验收、冻结授权、Git 工作树隔离、review tripwire、无 provider 查询副作用，以及旧终态与回执的可追溯性。下节每包注明例外和具体责任。

## 2. 工作包

### UP-01 · P0 统一状态、原因、动作与依赖解释

**来源与价值。** QwenPaw §3/F-003，LobeHub `control.md`/F-001，Tianshu-harness §B/F-006/007，Trae Agent P0/F-001，Persona P1，PentAGI §2。去除一个任务在 status、execution 和依赖预览中的平行推导。依赖无。风险是旧客户端误读、解释与真实 gate 漂移。

**接入与契约。** 保留 `task_status.explain` 作为唯一 phase/reason/action 派生入口，`projections.py` 负责共享响应组装。用 `executor.task_status_view`、`watchdog.collect/reduce_sample/public_status`、`task_material.progress`、`runtime_live.progress`、`runtime_failure.latest_failure`、UP-07 的证据读组件提供事实。提取 `Engine._dispatch_pending/_reconcile_execution/_settle` 现有的纯依赖/产品可用性判定，执行端在围栏下重判，`interfaces.child_view/parent_view` 及预览复用同一逻辑。无需 RPC、reserve、integrate、provider probe 或写入就能解释给定快照。未观测的 live 操作给 unknown。已停止、取消、awaiting_acceptance、旧 product 或 unknown 的前置均不放行。

拟议响应 `progress={version:1,phase:"dependency_wait",reason_code:"DEPENDENCIES_PENDING",snapshot_ref:"g3/v12",activity:{state:"quiet",source:"observer",observed_at:123},work_change:{state:"unknown"},acceptance_milestones:[],next_actions:[{operation:"inspect_evidence",task_id:"…",binding_ref:"…"}]}`。`phase/reason_code` 直接取 explanation。保留 `blocked_by: string[]`，增 `dependency_details[]`（上游 task/代次、产品、判定、理由、引用及观测来源），细分仅挂在既有 phase 下。分列 activity、可比 worktree 摘要变化、宿主 checks、review、人类决定与发布里程碑。保留 watchdog 旧 `progressing` 综合含义，失败收据只显示结果。可比失败有可靠来源时给有界且可过期的 hint，静默和工具数量无控制作用。

**读一致性与兼容。** 单 SQLite 或 PG 短只读快照获取同一绑定；跨节点将摘要标 `observed_at/source/stale`，epoch/代次或快照版本变动时仅给旧观察或 unknown。读端无持久化、幂等取同快照；动作提示在序列化前按 principal 权限和目标裁剪，执行时由原入口重验 STOP、owner、repo 与 action scope。CLI `ato status`、REST/MCP status 与 `evidence(section=execution)` 同投影。依赖预览后续以 `section=dependency_preview` 暴露，缺现场绑定显式降级。无需 schema 变动，关闭新增块即可回退。

### UP-02 · P0 trace 分页、失效与精确取证

**来源与价值。** CowAgent `design.md` 路径一/F-001/004，Raven P0/F-002，Trae Agent P0/F-002，LobeHub `runtime.md`，PentAGI §1。让超过旧 200 条窗口的执行事实可续读和点查。依赖 UP-01 的证据引用与可见性契约，可并行准备实现。风险是游标越权、数据库恢复后 ID 复用及旧端误解。

**接入与契约。** 扩展 `Store.list_events` 的同表读能力，按 `(task_id,id)` 或 `(task_id,run_id,id)` keyset 读取；用现有索引，按查询计划再决定显式迁移。父 receipts 的 PG/SQLite 累计 ack 游标照旧。保留旧 `trace` 和无新参数的 `evidence(section=trace)` 默认 200。对新客户端推荐 `evidence(section=trace, trace_version=1, page_cursor?, run_id?, event_id?, limit?)`。CLI 对应 `ato project evidence TASK --section trace --trace-version 1 --run-id RUN --limit 20`，REST GET 任务 evidence 和 MCP `ato_evidence` 同参数。旧数字 `cursor` 只对本 section 兼容为经鉴权绑定后的独立起始下界，`limit` 单独传则返回所请求上限及新页字段，数组仍用 `events`；游标组合含义冲突、点查带分页参数、其他 section 带 trace 参数均返回 `USAGE`。文档说明新可靠续读只用 `page_cursor`，该整数入口不延续上一次水位。满页以多读一行决定 `has_more`，缺省和最大页均为 20，另限制公开字节数。点查授权后的 `(source_instance, task, run?, event_id)`，超窗可查，错 run 或跨任务同 ID 给原有不可见/不存在错误。以带 run 过滤的 trace 承接 Raven timeline，通过引用关联 checks/usage/incident，无单独 timeline 或第二日志。

**拟议页。** `{trace_version:1,task_id:"…",run_id:"r7",source:"node-a",source_instance:"db-k3",observed_at:123,high_watermark:250,events:[{id:20,run_id:"r7",kind:"worker_dispatch_open",evidence_ref:"…"}],has_more:true,next_cursor:"…",gap:null}`。允许条目摘要截断并保留精确引用；输出按允许字段和字节 cap，旧 trace 的开放细节不能透传新敏感事件。页末回 `next_cursor:null` 和专用 `checkpoint_cursor`（已扫描到固定上界），下次用后者开新窗口。

**事务、失效与回退。** 首屏在单源短读事务内定上界，后续查询 `after < id ≤ high`，按同源上界重试，新增事件进入下一窗口。签名且不透明的 token 绑定版本、principal/仓库/公开 task、run 和过滤器、来源/库实例、上下界、保留水位和有效期。集群由控制面核权后为节点传递最小授权范围，使用外层绑定或等效签发，不能把一个节点 token 转到另一个节点。源实例跨普通重启稳定，备份恢复、替换、重建必须轮换独立于被还原快照的实例见证或使旧 token 全失效。签名不合法、越权作用域、授权撤销拒绝；合法 token 过期、连续性缺失、低于保留水位或指向未来时返回 `resync_required` 与可公开原因，客户端重读 status/inputs 再开页。离线返回明确不可用和最后采样，旧 cursor 不推进；不能伪合并 PG receipts 和节点事件。开放前完成旧数字参数负控与 source 恢复夹具。回退兼容 reader，停用新游标和点查并报告 unsupported，保留原事件行。

### UP-03 · P0 完整冻结合同、输入与运行交接

**来源与价值。** Tianshu-harness §A/F-001–005，Raven P1/F-004/005，prime-agent `contracts.md` P0/F-001/003/005/006，QwenPaw §4，LobeHub `runtime.md` 材料装配，Persona P2/F-006，CowAgent 路径三，Trae Agent P2，PentAGI §2。把完整合同、是否派发和是否覆盖绑定到同一轮。依赖 UP-01/02 的引用接口；写路径可先做。风险是漏传 checks、过窗引用、权限扩张与输入/发布竞态。

**接入与拟议字段。** `executor._build_worker_prompt/_execute_claimed_run` 从原冻结 spec 构建 canonical 合同，含完整 objective/scope/authorization/禁止项、sandbox、guardrails、base/依赖、全部 criteria 的描述与结构化 `checks[]`（实际冻结命令 argv 的结构、顺序、cwd 及规范允许的设置），以及执行主体责任。当前 checks 是有序 argv 数组，cwd 由宿主固定为任务 worktree；不新增任意 cwd 或环境输入。以冻结 `spec_sha256`、完整 `criteria_sha256`、`contract_view_sha256`、`prompt_sha256` 分别标识权威、结构、角色投影与派发文本。对仅供宿主/受限的字段使用授权可访问的冻结引用及 withholding 提示。有权 worker 能看到其应接收的结构化合同，宿主才持检查执行权。必要合同不能完整提供时在派发前报告 `context_budget_exceeded` 或明确缺失，保留完整合同及冻结授权。只压缩历史摘要和可选上下文，装配清单记录必选块、引用、已纳入/省略原因，终端文本和 prior model notes 仅作不可信资料。审阅包 `review_package.collect` 保持原角色和只读边界。

| 执行边界 | 拟议持久证据与行为 |
| --- | --- |
| initial / attempt 1 | `task_material.freeze` 选一次输入前缀（包括 revision=0），生成完整合同和 dispatch 绑定，handoff 显示 `not_applicable`，不造先前事实 |
| 显式 resume / attempt 1 | fresh run，按现有 gate 重新 freeze 并 `runtime_handoff.build`；记录 `worker_handoff` 的结构事实、来源、剩余 criteria、问题、依赖 manifest、未决操作、回执及可选 model_notes 摘要 |
| 同 run turn 2 或合法返工 | attempt 增加，复用该 run 冻结前缀；新 handoff/dispatch 可引用上次失败。同 run turn 不等同新 run 或原生 turn ID。检查专用执行继续使用自己的 verification dispatch |
| 任一 worker dispatch | 复用 `worker_dispatch_open/resolved`，在既有 open detail 绑定 `dispatch_id`（现有 event ID 的版本化引用）、`role=worker`、task/run/attempt、epoch/generation、owner、spec/criteria/input/prompt 摘要、layout、snapshot 和 handoff/event 引用。相同 fenced dispatch 重读原指针，不跨意图自动重放 |

例如 `execution.handoff={version:1,status:"prepared",facts:{binding:{run_id:"r8",attempt:2,generation:3}},dispatch_ref:"e:141",selected_revision:3,covered_revision:2,missing_refs:[]}`。优先扩展现有 `section=execution` 的 `handoff/context_assembly` 字段，保留嵌套 attempt 并为同名历史宿主交接按 producer/subtype 显式解码。CLI/REST/MCP 共用，受限读者仅看摘要；已授权 input_add/input_list 使用原 actor、request_id 与范围。

**事务与失败。** SQLite 权威 append、按 `(task,actor,request_id)` 幂等及 revision 分配同事务；PG 已有 authority/父 `PgWorkflowStore.collaborate` 锁下追加，`task_material.synchronize` 在已验证 node/run/lease/epoch/generation 下复制连续前缀，拒绝缺链和异摘要。冻结后再到的材料保持 stored。现有 `task_input_offer` 是 `prepared_for_adapter`，保留非零记录及关联，不能当 ACK。派发围栏前以短事务写完整绑定并核对 STOP/owner，提取/装配与外部运行放在事务外。prepared 后未有 intent 表示只有准备证据；open 后崩溃保持未知，只有原有明确 pre-effect 证据可走安全重试；STOP 在 open 后未调用 adapter 走现有 resolved 分支。原生 `Delivery.event` 单独保存 offer/ack/reject，匹配 thread/turn/attempt/epoch/revision；拒绝排到下轮，无确认保持未知，迟到只按原恢复边界核对且绝不更新新 run。batch 有 prompt 派发证据时仍无消费见证。`Store.settle_owned_run`/`task_material.require_fresh_completion` 和 PG 发布 fence 一起检查当前输入前缀、产品/依赖、STOP 与 owner；ACK 不推进覆盖，有必选引用缺失、产品跨 revision 或输入发布竞态时给 INPUT_PENDING/原阻塞，不发布过期范围。

**来源材料与迁移。** 在 `task_material.validate_material/append/freeze` 的新能力模式加可选 `source_ref={version:1,system:"basic_memory",project:"…",scope:"project",locator:"…",checksum:"…",applicability:"…",witness:"controller_attested",excerpt_sha256:"…"}`，复用已有 actor/source/revision/hash 字段。只有带新引用的请求进入新版本化摘要字段，旧请求按原字节重放；不能以新字段回填旧 revision。只解析授权 repo 的固定 commit/blob、实际受限打开的文件及验证过的依赖 artifact（防 symlink/换文件竞态），外部 note 由有权控制端回读并提交固定摘录，跨节点只传范围内的有界内容。索引命中或摘要不等于核心材料已交付。mandatory 缺失不得覆盖。新增事件 detail/可选快照字段先解码再写，保留旧 hash 与 replay。旧节点可走不依赖新协议的完整宿主合同；强制新引用能力不可用时留待调度/续办，不能降格成已覆盖。回退先停新引用/扩展采集，用兼容 reader 继续解释，完整合同修复沿原边界运行。

### UP-04 · P0 现有通知的持久投递与结果 CAS

**来源与价值。** QwenPaw §3/F-001/002/004、CowAgent 路径二/F-002/003、Persona P0/F-001 同一根因。复用 `Observer.dispatch_pending`、`Store._insert_notification/claim_notification_delivery/begin_notification_delivery`、`codex_notify.send_queue_notice`。依赖 UP-01 的公开摘要，安全写路径可独立先交。风险是重复投递、错误目标及历史通知重放。只覆盖 ATO 已授权的原会话。

| kind | 接入及 begin 前的守卫 |
| --- | --- |
| completion/failure | `executor._terminal_notice`、`Store.settle_owned_run/_settle_host_git` 的原事务，保留 origin、终态/产品或失败绑定、原有抑制规则。故障摘要不得扩大可见范围 |
| question | `inbox.ask_question` 与 UP-05 合并 question、打开事件、同权威 outbox 入队；begin 复验仍为当前开放发生实例，已答/已替代可取消 |
| parent_task_completion | `Engine._settle` 原有产品/current DAG 校验和 dedupe_key；复验冻结 origin、完成/当前产品、非 STOP。PG/节点跨库只以已提交的权威证据进行幂等调和，未获证不发送，集群无可验证 native origin 时用 pull |
| watchdog | `watchdog` 告警产生器现有键、静默和节流；原告警镜像从同一已结算 notice 派生或同事务更新，镜像不取得发送权 |

**拟议记录和事务。** 在已有 notifications 加可空 `delivery_protocol:2, attempt_id, target_binding_digest, target_revision, intent_at, source_ref, policy_version, receipt_witness`，以原 notice ID/dedupe_key 为唯一权威，`receipt_id` 仍是合法回执，临时 claim token 与 attempt 分开。附属 trace 仅审计。在同一 SQLite 事务持久化 claim，begin 以 `id+claimed+claim_token+target_revision` CAS 并复验本库 origin/目标、策略和业务发生实例，从 `claimed` 持久写入 `unknown` 和 attempt/binding，然后事务外一次发送。跨权威只读的策略/业务见证要在 begin 前复核，无法确认即延缓。如并发答复落在 begin 之后，提醒可能已进入原队列，打开时必须重取最新发生实例。begin 前可明确取消、静默、标不支持或确定无副作用失败。领取前崩溃和 begin 前过期 claim 可安全重领；begin 提交后即使尚未调用发送也保持保守的 unknown。超时、退出 0 无可信 ID、异常、错 target 均不能到 sent。

**结果与核销。** 为现有 sender 增结构化 receipt witness：受控 queue 进程和此次调用能证实恰有一条合法 message ID，解析到相同规范化目标，且关联原 begin 的 attempt 和 binding。非可验证的 sender 保持 unsupported 或在已有 intent 上留 unknown。结果改为 `finish_notification_delivery(id, attempt_id, target_binding_digest, target_revision, receipt)` 的条件更新，仅允许同一个 `unknown` 意图到 sent，同回执重放无副作用，异回执或旧 attempt 拒绝覆盖。迟到只能核销原绑定的历史投递，不能把作废目标变成当前目标。正常 claim 永远跳过 unknown。有可信 transport 查询能力才允许原意图核销，现阶段缺能力的保持调查；不因升级/TTL/改目标自动重发。示例 `delivery={version:2,notice_id:"n3",kind:"question",state:"unknown",attempt_ref:"a9",reason:"DELIVERY_UNCONFIRMED",target_binding_digest:"…",receipt_id:null}`。receipt 证明 queue 受理，其呈现、人读、回答与接受独立。

**入口与迁移。** CLI/REST/MCP 从 status 或 `evidence(section=execution)` 读摘要，按任务/目标范围裁剪，公共回执无 claim token、正文或原生目标。当前写仅执行宿主 SQLite/Observer，PG 读状态只返回权威投递见证或 unavailable，无第二 outbox。显式 SQLite 迁移先部署兼容 reader，排空旧 sender 并按原 Observer 锁/写版本阻止旧版本混写。旧 sent/unknown 及键原样，无法证明未发送的旧 pending 隔离并标迁移不确定，退休 workflow 行原样。退出时关发送后回退兼容版本，不恢复普通直发。回滚要保留新意图、历史去重和原发送凭证。

### UP-05 · P1 待答发生实例与人类业务回执

**来源与价值。** Persona `ato-design.md` P0/F-004/005，CowAgent 父回执边界、QwenPaw 原生控制边界。依赖 UP-01 与既有 answer/accept，和 UP-04 共同冻结 question 出现与投递接口。收益是两端竞答和跨库丢响应时可证明记录了哪次决定；风险是把提示、transport ACK 或本机账户误认作真人证明。

**接入。** `inbox.ask_question/record_answer`、`Store.create_question/answer_question`、`local_application.control`、`Engine.validate_answer/record_answer` 和 `PgWorkflowStore.enqueue` / 节点命令接线。发生实例从 authority 的 question ID 与不可变版本和 task/run、适用 generation 构造。重新提问产生新 question 或新 occurrence，旧卡失效。已有 ID 唯一的历史入口按原规则可答当前旧行；新要求严格绑定或允许替换的发生实例仅接受经协商的新参数。示例 `answer(...,question_id:"q7",occurrence_version:2,expected_run_id:"r8",expected_generation:3,request_id:"key7")`；回 `decision={version:1,receipt_id:"d1",state:"recorded",actor_ref:"human:…",origin:"mcp",occurrence_version:2,recorded_at:123}`。Actor 从入口注入，可存在验证过的非秘密设备引用。共享 OS 身份只证明本机受信 operator。远程独立 human scope + repo/node grants，worker/reviewer 不带 human 凭据。

**状态与事务。** question write + 单次 decision receipt + `question_answered` 在 question 的 SQLite 权威同事务，附带有限的业务字段、请求作用域和受保护 payload digest，减少暴露答案。校验开放、绑定相符、未重置；CAS 一次 `open → answered`（或基线关闭），相同 occurrence/内容返回同一业务事实并保留原主体；不同内容拒绝。受控的外层 `request_journal.Journal.perform` 仍存请求重放，丢响应后由业务 receipt 恢复，不重写第二个决定。节点执行的答复由 PG 命令与 `NodeJournal` 先记意图，再由节点落业务事实并可调和；`queued`/dispatch unknown 与 `recorded` 分开。旧代次反馈只能补历史。answer、accept、recover、resume 各走原入口和绑定，问答结算不改产品/验收。第一期只读展示可区分 transport、answered、accepted、父 consumer ACK，presented 如确有消费者需求再加独立的 audience/consumer/occurrence 幂等凭证。

**接口与回滚。** task-scoped `ato inbox/answer`、现有 REST inbox/answer、MCP `ato_inbox/ato_answer` 增可选绑定与回执；集群转发同一语义。本机受信 operator 可用现有全局 inbox。先读后写，SQLite 用可空版本化业务记录（已有 events，同事务和定向唯一键），PG 先用现有命令记录保存 receipt 引用和版本，无需跨数据库事务。旧绑定不足显示 unknown，不补过去 actor/呈现。回滚保留业务记录并只允许兼容 writer 处理新严格实例。

### UP-06 · P1 类型化活动与工具观测

**来源与价值。** Raven P0/F-003，PentAGI §1/F-002–004，Trae Agent P1/F-003–005，LobeHub `runtime.md`/F-002，CowAgent 路径四，prime-agent P1，Tianshu-harness §B。依赖 UP-02、UP-08 能力标识和本包合成夹具。收益是定位原生结果、失败与证据缺口；风险是敏感标识泄漏、数据库争用阻碍控制、误认内部 subagent 为 ATO child。

**接入和契约。** `adapters.base.WorkerRequest.on_activity()` 原调用签名/节拍保留。复用 `runtime_event` 作为注入入口，在 executor 包装：现有原生输入和控制事件保持 `runtime_live.Delivery.event` 的同步持久回执、原返回值及故障语义，新白名单观测 kind 只投有界异步通道，老 adapter 兼容。首批只选 `codex_app_server.Session.receive` 经固定协议、匹配 thread/turn/item 及能力见证的样本；名称、阶段、结果来源严格枚举。acpx 和其他 adapter 有等价证明后增量映射，batch 先关联已有 dispatch/exit。内部角色、parent activity 与结果引用仅观察，不注册为 child 或分配容量。stdout 文本只作非结构化 activity，不视为协议终态。工具失败、原生 turn 终态、`worker_failure_evidence`、宿主 checks、review/human 分别建关联，不相互替换。

**拟议事件。** 工具公开契约 `tool_lifecycle_v1` 唯一映射到共享 `events.kind=native_tool_observation` 且 `detail.version=1`；原生子活动记录 `kind=native_activity,version=1`，共享 envelope，不拆 event store。示例 `{version:1,task_id:"…",run_id:"r7",attempt:1,generation:3,epoch:5,adapter:"codex",protocol_ref:"…",object_ref:"hmac:…",parent_ref:null,seq:11,phase:"result_reported",category:"mcp",outcome:"tool_error",certainty:"protocol",observed_at:123}`，缺明确稳定 ID 时能力 unsupported。用每次 owner 进程内随机 HMAC 密钥，对低熵原生 ID 按 domain/主体/run/attempt 作用域映射和脱敏。密钥及原值不落盘，不用普通 SHA256，重启不能重建同一映射时发新 source incarnation 和 gap。禁止存完整 prompt、思考、args、输出、环境、路径、终端或凭据，应用 allowlist/字节上限。建议初始上限为队列 64 条、每记录 2 KiB、每 run 合计 256 条可选明细（跨 attempt 累计，另保留一个有界覆盖标记）、每页 20 条且 64 KiB 更早生效。配额用尽只停止可选采样，不结束执行；阈值待隔离验收实测调整。

**并发、持久化与优先级。** producer 先校验协议/身份、脱敏后非阻塞入队，满了丢可选样本；独立短预算批量 sink 在同一 SQLite 事务复核 producer 的 run/attempt/owner/epoch、查重、配额并追加原 events，必要时用限定 kind 唯一索引。重复相同返回原引用，冲突保留首证并记有界 conflict；先结果再 started 不倒退展示，旧 run 只可在原历史见证下读取，无法核对的迟到事件丢弃。记录 `gap` 或 dropped 计数；writer 崩溃丢计数则 completeness unknown。可选队列不要求 drain 完毕，禁止在控制路径同步写入或重试这些可选观测；既有 STOP、原生输入及终态控制回执仍按原同步事务提交。独立连接、短事务/锁预算，STOP、原生控制回执和 terminal 保留原优先级，禁在锁内写外部 I/O。宿主真实终态既有链照常完成。PG 仅带版本化摘要/能力/引用，节点同表保存明细，无全序复制。可选明细默认沿用任务历史的保留生命周期，以每 run 配额控制增量，不新增独立 TTL 或自动清理。未来若确有存储需求，再明确可选明细的保留策略、引用 tombstone/gap 与迁移；控制、验收、未决和 dedupe 见证继续保留。

**入口、门槛与回退。** CLI/REST/MCP 经 UP-02 trace 和 UP-01 progress 读取，按主体 scope 过滤；缺字段、老节点、无法解析协议分层降级。使用 `tests/fixtures/codex_native_rpc.py` 等先做 version/hash、合成启动 profile、帧序、故障点、期望 receipts 的可重复向量。覆盖 MCP 排除及 socket opt-in，认证/429、错误 turn、重复/乱序、批式退出与 STOP。writer 默认关闭，只按已验证节点/adapter/协议显式启用。先验证旧 reader 不把新 kind 当控制或泄漏，然后才上写入；必要索引显式迁移。撤回先关采集，历史同样可读。

### UP-07 · P1 验收来源与适用性；P2 闭合输入复用试点

**来源与价值。** LobeHub `evidence.md`/F-003/004/006，prime-agent `contracts.md`/F-002/004，Tianshu-harness §C/F-003/004，QwenPaw §4、Trae Agent P2、CowAgent P2b、PentAGI §4。UP-01/02 提供引用，UP-03 提供冻结输入/dispatch，复用试点另需 UP-11 执行边界见证。收益是逐项说明证据为何可用，受限减少重复调用；风险是误认旧 passed、命令集合读范围不闭合和审阅授权错配。

**A · 基线读视图与 shadow 全检。** 保留一个 ATO evaluator，现有 `evidence.criterion_evidence` 对应 criterion，`joint_review.approval_blocker` 原规则和 `Store._require_host_evidence` / `workflows.backend.LocalBackend` 的校验等既有 gate 共享判定与来源。抽取纯函数接收已授权的绑定事实，诊断按原 gate 和更严格候选策略分别返回适用性，避免维护平行 evaluator；host、review、human 的事实及权限保持独立。读 `verification_plan` 基于现有证据，无 provider/Git 改写/执行探针。缺见证返回 unknown。旧 checks-only 可用的审阅绑定按原判定保持，新增字段缺失不撤销历史合法结论。review 配置/产品或 tripwire 失败按原门；人工 accept 原样绑定产品/代次，禁止用 reviewer approve、waiver、模型或工具结果满足自动检查。

**生产与拟议字段。** `executor._check_product/recheck`、`product.run_checks/build_product` 与 `Store.save_checks` 复用现有运行路径。在 `runtime_failure.verification_dispatch` 现有 open/resolved detail 上加 `check_binding.version=1`，含角色/dispatch event ID、task/run/attempt/generation/epoch/node、spec/criteria、argv 顺序和 cwd/config hash、repo/base/tree、前后 product、输入 revision/digest/覆盖、依赖 manifest、宿主/沙箱/工具链/OS/环境见证与 profile。禁止存环境和 secret；无法证明时 unknown。原 checks receipt 同事务关联 `checks_finished` 里的基线来源，源主键采用 `(task_id,run_id,attempt,criterion_id)` 加实际 evidence 行 ID，receipt_id 保持业务摘要。示例 `{criterion_id:"docs.links",eligibility:"reference_only",reason:"missing_closed_inputs",source:{run_id:"r7",attempt:1,check_row_id:19,receipt_id:"…"},mode:"shadow",planned:"execute"}`。相同 batch 重放核对 payload，异内容或旧 owner 拒绝；open 后崩溃待核销，不生成 check receipt。shadow 计算拟议结论，继续实际运行全部冻结 criterion 的原检查链（含原项内失败短路），输出真实收据与比较记录，不启用实际跳过。

**B · 显式启用本机单项试点。** 仅当已授权、可确定复现、无外部副作用，有宿主强制的受限只读可见域或宿主纯数据判定完整枚举输入的闭合 profile，才能选择单项复用。profile 随策略/宿主版本冻结，明确可读文件、排序路径/模式/类型/hash、glob 集合和新增/删除、symlink 目标、生成物/依赖及可见环境、相关 argv/cwd/工具链/OS/sandbox。开放网络、隐式依赖、工作树路径逃逸、时间/随机性、未解析 profile 或不可核对子模块/忽略文件均不闭合；声明 closed_scope、同 HEAD、同命令或 diff 路径过滤不足。仅同任务/代次且当前输入前缀、冻结定义、可靠来源、权限、policy 和闭合范围等价的已完成宿主 passed 可用，一个真实源直接引用，无来源串接。新失败/冲突、环境/输入/依赖变化或来源不可读时按现有授权全检或保留 pending。用三项夹具验证 shadow 三项均真跑，只有启用且证得文档闭合后才让 API/package 两项继续运行。

**宿主发布证据。** 从 `Store.finalize_host_git/_settle_host_git`、`host_git.receipt/publish` 和 `NodeService._finalize_git` 引用原有候选、树、预期父提交、实际提交、checks 绑定与 PG 输入 seal。读接口分开核实「对象已准备」「ref 已发布」「ATO 已结算」。掉线或崩溃后在原任务、worktree/branch、候选和校验见证下对账，引用原 host finalization 收据；不从“commit 已存在”推断验收有效，不重放完整 worker。保留原 PG 权威锁先于节点 SQLite writer 的顺序及 ref compare-and-swap。scope、输入或产品已变化时走原阻塞/重新验收路径，保留旧证据。

**收口与兼容。** 复用模式在现有检查结算增加显式 v2 verification manifest，区分 executed 与 carried evidence，绑定当前候选和源行，绝不编造 stdout/退出码或旧 passed 行。宿主在结算事务校验当前 owner、STOP、输入发布 seal/fence、产品/工作树与所有必要项，既有 Git 发布、`Engine._reconcile_execution/_plan_accept` 和 `_require_host_evidence` 同一规则，及时阻断 TOCTOU。互操作前不开放集群跨节点结果复用。阶段 A 首选同 SQLite 事务的版本化 detail；新版本 B 如需可空列/索引显式迁移，PG 仅同步已获证的摘要，缺能力的节点/reader 拒绝 v2 gate。CLI/REST/MCP 新只读 section 及 execution 的来源摘要同一鉴权，`ato project recheck --checks-only` 保留全检和原授权，禁止从读接口触发。关闭复用后未发布候选重新全检，旧证据保留，用兼容版读取 v2，不把它降为旧版通过。

### UP-08 · P1 跨节点能力、绑定与授权见证

**来源与价值。** LobeHub `runtime.md/control.md`/F-005，prime-agent `delivery.md` 包 C/F-003，QwenPaw §5，Persona P1，Raven P0，Trae Agent P0 夹具及 PentAGI §3。依赖 UP-01 的语义；为 UP-06/09/11 出能力契约。收益为明确安装、可认证协议、可读/写操作与现场不可确认的差别。风险是能力陈旧或误作授权、新版本跨 node 替代未知运行。

**接入、字段与例子。** 复用 `adapters.base.doctor_all`、`cluster.node.capabilities/require_node_adapter`、`NodeService.heartbeat`、`ClusterStore.heartbeat`、`runtime_control.identity/local_report` 及 workflow 冻结 placement。静态 adapter descriptor 提供 `declared`；已安装/本机诊断只作 `diagnosed`；匹配执行或明确获授权的协议验收提供 `verified_for_binding`。旧 `installed=true/provider_verified=null` 映射为已发现可执行文件、provider 未知。示例 `capability_witness={version:1,node_id:"n1",site_incarnation:"…",adapter:"codex",profile_sha256:"…",installation_ref:"…",protocol:"…",state:"diagnosed",ops:{trace_page:"supported",steer:"unknown",tool_lifecycle_v1:"unsupported"},observed_at:123}`。见证绑软件、模型配置、节点身份、sandbox/network policy、role 与协议，不能继承旧组合；请求级动作仍绑实际 repo、task/run/generation、lease/epoch、pid/birth、spec、grant 和原生 thread/turn。相同会话续读只在见证和权限可核查时成立，续跑默认 fresh run。运行时选择仍在 admission 冻结，adapter/provider 内部 fallback 只如实记录有证事实。

**事务、读写与回退。** 心跳随既有节点身份绑定通过单 PG 更新，以 incarnation/revision 拒旧版本覆盖，用短事务读已记录的数据；节点 SQLite 保存相应执行见证，不复制凭据和原始诊断。离线只切观测过期、撤掉不具可信度的写提示，原 owner 和占用保持；写路径在 `NodeService.apply`、`workflow_node.call/FencedBackend` 验证权威、`NodeJournal.reserve/finish` 幂等对账，失联不产生替代执行，旧 grant/epoch 不能写镜像。CLI `ato agent doctor`、`ato system runtime-status` 及 cluster nodes/status；REST runtime/nodes/status、MCP 对应 `ato_runtime_status/ato_nodes/ato_status`，按 maintain/read 和 node/repo scopes 复用。常规读取只读记录，无 provider/api auth 探测；诊断操作保留现有显式选项。先用心跳可选 JSON 字段兼容 PG，旧 protocol-1 reader/runtimes 保留基线布尔 fallback，新能力协商失败即降级且不发送新写指令。关闭新投影或禁用新能力时保留真实执行见证。

**连接取舍。** 优先使用当前直连、独立节点凭据、已有 TLS 或回环分路及 `NodeClient.call`。确证入站网络阻塞且直连无法解决时另拆受限反向传输，沿用原签发身份、fence/journal、manifest、容量及超时语义，封闭操作白名单、专用短期凭据、绑定单节点实例/连接 epoch、有界队列和对账后回切 direct。严禁用它接管调度、通用代理或透传控制凭据。自动模型切换、热加载插件和新的决策模型默认不采用。仅当有量化需求、独立评估收益和适用权限再考虑只读 advisor；插件还需正式的签名/pin 与隔离、授权配置、并存两版本直到 unresolved 对账完成。

### UP-09 · P1 授权待办聚合与失联读模型

**来源与价值。** Persona P0/P1/F-003/004、LobeHub `control.md`、CowAgent 断线场景。依赖 UP-01/02/05/08，UP-04 投递摘要按权限可选合入。解决逐任务查找问题、人工验收与 recovery 的重复工作。风险为分页先后泄漏、跨权威状态误合并、丢水位制造遗漏。

**接入与契约。** 在 `projections.inbox_row/inbox_page`、`inbox.list_inbox`、`Service.call`、`ClusterService.call` 和 `cluster.workflow_service.list_tasks/call` 复用现有任务、发生实例和 DAG/current product 查询。拟增只读 `action_items` operation 对应 CLI `ato inbox --aggregate`、REST `GET /api/v1/action-items`、MCP `ato_action_items`，既有 task inbox 不变。拟议项 `{item_type:"question",item_id:"q7",occurrence_version:2,task_id:"…",run_id:"r7",generation:3,source:"node-a",source_seq:41,observed_at:123,freshness:"last_known",allowed_actions:["inspect"]}`；manual_acceptance 绑定产品/输入摘要，reconciliation 绑定原 run 和 recovery 证据，敏感 token 只从原有权限入口读。列表按允许 repo/node/parent 后再排序、计数、分页；仅受权目标的不可用标记可见。保留本机 operator 单用户模式；远程受限 principal 不获全局视图，父级遵守既有 owner/人类例外及全 placement grants。提示项无权限即不呈写动作，旧观测可见但不能据此行动。

**存储、分页与崩溃。** 首交本地 SQLite 短只读快照从权威行投影。集群沿现有权威 checkpoint/节点同步新增版本化 PG 派生索引，只存必要字段、source site/incarnation、源序号、观测水位/时间和当前绑定；无新的状态权威。每源同事务按身份和递增序号 upsert/失效，乱序/重复无副作用，断档向原节点重读已授权快照后分源 CAS 替换，跨源禁止按时间假定因果顺序。离线保留最后见证、显式 missing sources，不能凭索引消失推断已答、释放或取消。索引每次消费用当前权限重验，源过期/不可证明连续或授权版本变更，cursor 失效重读。有界稳定页使用 UP-02 的签名 scope 机制与该索引自己的 per-source 水位，PG 对短页按冻结视图版本查询。首版若无法继续稳定视图，主动 resync，不静默漂移。重复请求零读副作用；无自动呈现、推送、扫码、授权或 resume。迁移先本地和 cluster 兼容 reader，再显式增加可重建 PG 表/索引；混合期无能力节点降级 task inbox/known sources，回滚关聚合/同步，保留 checkpoint，原 task 直接读正常。

### UP-10 · P2 经验、skill 候选与外部所有权

**来源与价值。** CowAgent 路径三/F-005、Raven P2/F-001、LobeHub `control.md` 经验提案、QwenPaw §6、prime-agent P2、Persona P2、Tianshu-harness §D/F-008、Trae Agent P2、PentAGI §4。依赖 UP-02/03/07 的证据引用及现有任务/制品接口。价值是可追溯地复用经验；风险是写错范围、评估被候选控制、跨库副作用不明。

**A · 只读候选。** 现有 `review_package.collect`、`runtime_failure.latest_failure`、`evidence.criterion_evidence` 与 task artifact 提供固定输入。有权人显式生成候选，附在已有 task evidence/制品，CLI/REST/MCP 经拟议 `evidence(section=improvement_proposals)` 按源任务及目标 scope 读取。示例 `{version:1,candidate_id:"…",state:"candidate",scope:"project",target_kind:"skill",target_ref:"…",source:{task_id:"…",run_id:"…",product_id:"…",evidence_refs:["…"]},base_checksum:"…",patch_sha256:"…",applicability:"…",supersedes:null}`。按 authority/源绑定/目标/base/patch 的规范化输入去重；同键异义冲突，引用独立鉴权。评估可交给现有另一个获准任务，用事先冻结的基线/夹具、评估权限/角色与预期，准备者不能修改评价器或拿凭据。已有 reviewer=null 的任务无隐含自动模型。草案只影响新任务选择，保留旧条目的 supersedes 与适用版本，task receipt、候选评价和实际目标授权独立。

**B · 有需求才试点应用。** Basic Memory 条目由其 owner 管理，skills 始终走现有安装/仓库维护者和隔离 Git。ATO worker 默认接受主控固定材料，无需启动 Basic Memory 或 bm。授予目标 owner 的独立决定绑定候选、目标、期望 base/after checksum 与一次 action key。只有明确需求及目标可 CAS 和回读时才接应用；首版由现有获权外部入口操作，不加 ATO 通用写接口。拟议 `candidate → evaluated/rejected → authorized → applying → applied/conflict/unknown`；在现有权威 SQLite events 或 PG 所有者 task 文档短事务落 intent/版本和授权引用，外部以 expected_checksum CAS 或 repo 版本门写入，随后回读及 CAS 结算 action receipt。同目标其他写者由外部 CAS 作最终裁决。写成后丢响应保持 unknown，按 provider 操作回执核对；同内容哈希只可说明目标一致，不能认领效果。撤回另行授权，只有当前等于 after checksum 才用保留 preimage 做逆 CAS，冲突留待处置。保留审计、授权、digest 及独立的撤回 receipt。

**兼容与回退。** 首期只读扩展用现有 events/制品和 PG 可选镜像，不复写原记录或迁移知识库。无 schema 或 CAS 能力的 provider 走人工，读取降级为有权限的外部引用或 unavailable。禁止自动安装 hooks、prompt、skills、全局知识改写或跨 repo 提升授权。关闭生成/写入不影响原任务，已落外部更改用前述独立撤回。全量原生转录、外部 embedding/向量仓库、梦境蒸馏、Graphiti/Wiki/知识图和生产自动晋升不采纳。

### UP-11 · P2 执行环境与按需资源回执

**来源与价值。** PentAGI `contracts.md` §3/F-005、LobeHub 能力见证，Trae Agent 夹具。依赖 UP-08 能力视图，按需引用 UP-02/03。执行边界事实供 UP-07B 作输入。收益是知道实际使用的 sandbox 和清理效果。风险是误认证容器/代理、错误清理和新增有副作用的资源管理面。

**接入与契约。** 先从 `adapters/sandbox.py:run_sandboxed`、`adapters/codex_network.worker_network`、`runtime_control.run_identity`、`executor` dispatch/STOP、`process.stop_owned_group` 与 `NodeJournal` 投影已有进程证据。按 required、node policy 和 adapter 可强制能力的交集核定真实执行边界；缺必要项沿原准入拒绝。CLI/REST/MCP `evidence(section=execution)` 拟增 `execution_environment={version:1,policy_sha256:"…",sandbox:"workspace-write",observed_scope:"process",process_identity_ref:"…",cleanup:"unknown"}`，区分 declared 与实际见证，按 repo/node/principal 脱敏，无原始 PID/路径/daemon 连接详情的跨域披露。既有 sandbox 默认和网络限制保留。

**按需增量。** 只在某既有受权 adapter 实际管理外部资源且能证明对象创建、归属和终态时，扩展版本化 `resource_receipt={resource_id:"…",kind:"managed_resource",attempt:1,generation:3,control_epoch:5,state:"cleanup_requested",policy_sha256:"…",evidence_ref:"…"}`。同一 dispatch/owner/资源类型及 ordinal 派生稳定 ID。节点 SQLite 同一权威事件事务先记录 `prepared` 意图，外部创建后对证为 active，再 `cleanup_requested → released`。证实未启动才标 denied。动作对相位/ID/owner/epoch CAS，短边界内在事务外执行，仅可信回执核销；失联或创建/清理丢回执留 unknown，禁止用旧身份重删或擅自释放容量。PG 只同步当前绑定的可读摘要，原 STOP/PID 验证先于操作，外部清理缺证按原对账。进程回执即默认交付；不引入容器状态机、容器 socket 或新资源服务。可选资源 writer 先按 profile/版本在支持节点启用，旧 reader 读现有进程字段，关闭后保留未决、回执和对账能力；新索引如必要显式迁移。

### UP-12 · P2 可选周期触发

**来源与价值。** CowAgent `design.md` P2 路径、`acceptance.md` A11，QwenPaw `source-trace.md` Q3 与实施延期项。依赖 UP-04/08 和既有 submit 权威。只有真实的限期重复场景才启用；收益是可核销调用一次现有准入，风险为授权滞留、DST、重复或未知提交。无通用 cron 服务、Observer 闲时续跑或自动补跑。

**方案与字段。** 首选由已有受信外部 controller 触发 CLI `ato run --repo REPO --spec SPEC --request-id KEY` / REST task submit / MCP `ato_submit` 的同一请求契约，冻结模板/仓库/角色/资源配额（若有）/允许窗口、时区及到期、撤销和 overlap 策略，预设过期跳过、同一模板同一 occurrence 不重叠，DST 重复时刻按预先约定的一次 UTC occurrence 处理。授权主体由入口注入。示例 `{schedule_id:"s1",version:2,template_sha256:"…",occurrence_at_utc:"…",expires_at:"…",occurrence_id:"…",submit_request_id:"…",state:"intent",receipt_ref:null}`。操作人、模板 scope 和计划 UTC 派生稳定 occurrence key，人工触发用独立键。首选外部 owner 持触发意图、到期和审计，不新增 ATO 表；ATO 权威通过现有 `local_application.submit/Journal.perform` 或 `ClusterStore.admit/PgWorkflowStore.create` 在 SQLite/PG 做原幂等与冻结。三端复用同一 submit/status 业务入口，scope 与普通提交一致。计划有效期和允许窗口仅限制新提交；已准入任务继续按 observer_only 执行，不因窗口结束或累计时长停止。

**恢复与条件。** 语义 `due → intent → submitted`，或 `skipped_expired/revoked/overlap`，跨外部边界丢结果置 unknown；以原 request 和 task 回执核销，只有明确证明未生效且仍有授权才使用原键，旧时段不补投。若外部既有控制器确实无法满足需求，单独批准在原请求层附版本化 occurrence 凭证，同一权威加唯一键和 CAS、循环调度仍在外部。旧端继续观察原 submit/state，版本不足禁额外字段。要回退就撤销触发授权/停发，已准入任务和未决回执保留。

## 3. 取舍记录

| 冲突或选择 | 推荐结论与约束 |
| --- | --- |
| Raven timeline、CowAgent trace、Trae 超窗取证 | UP-02 扩展既有 trace；run filter、精确点查和页水位满足关联。父 receipts/ACK 已有独立权威和游标。拒绝全局流顺序、SSE 重放与第二日志 |
| LobeHub runtime_events 与 Raven/PentAGI 新 sink | 同一 events 表及 versioned detail；复用 `runtime_event`，保留无参 `on_activity`。新观测有专用非阻塞队列，控制回执原事务。写入、重读和保留的权限随事实来源 |
| 工具生命周期命名与瘦身 | 外部 `tool_lifecycle_v1` 一对一映射 `native_tool_observation/version=1`；可减明细、协议范围和保留期，仍须进程内随机 HMAC、上限、背压丢样和 STOP/terminal 隔离 |
| 状态推导与依赖边 | `task_status.explain` 唯一 phase/reason，纯 gate 给解释和预览，执行时重判；`blocked_by` 保留字符串，新增 detail；旧 progressing 继续综合解释。取消、STOP 或未知前置不放行产品边 |
| 任务材料与交接 | 原冻结合同引用 + 完整角色投影；revision 0 也有派发证据。initial 不合成 handoff，resume/turn2 用现有 handoff。prepared、原生 ACK、已覆盖分三层，先支持 fresh run，保留原生 thread 仅供受验读取 |
| 投递围栏、业务回执和 Journal | 普通通知扩同一 begin，择可空列保存 attempt/target CAS；原业务 question 回执同权威事务，transport Journal 另存请求重放。投递/呈现/拉取 ACK 均不充当人类决定，无可信回执保持 unknown |
| 评估、验收和审阅 | 一个 evidence evaluator。shadow 全量宿主检查；受限复用基于闭合输入证明与真实来源，保留独立 reviewer/人工 gate。候选评价有独立冻结基线。模型 task_done、外部 waiver、审阅批准无宿主 check 权威 |
| 扩展面 | 本地/节点能力沿用 doctor/heartbeat，优先直连；外部资源、周期触发、外部知识写需要真实需求和相应授权。禁止自动静默结束、按工具次数杀进程、无证据的 trace replay、自动改模型/全局 skill 或第二调度器 |

## 4. 实施 DAG、分工与退出条件

P0 优先修复基线的正确性缺口，并交付最小共用接口。P1 指依赖 P0 证据与兼容约定的扩展。P2 指有条件的小范围试点。实施依赖按以下阶段和工作包中的细分任务执行。

| 阶段 | 可派发任务和产物 | 前置及并行边界 | 退出条件 |
| --- | --- | --- | --- |
| S0 · 契约 | 冻结拟议字段/错误表、事件 kind/version、证据引用、ACL、DB/协议版本表；建立合成夹具模板与旧 reader 快照 | 当前基线。共用入口 owner 与各写 owner 一次定接缝。可并行准备 SQLite/PG、CLI/REST/MCP、adapter 样本 | 同一 task/run/attempt/代次示例可跨三入口解析；旧字段、冻结 spec/hash、旧请求 replay 列为基准；adapter fixtures 明确 MCP 排除与 socket 变更 |
| S1 · P0 | UP-01 只读状态/gate；UP-02 trace 页/点查；UP-03A 完整合同及 dispatch 绑定；UP-04 通知迁移与单一 sender | S0。UP-02 存储、UP-03 写、UP-04 通知实现可并行准备；reader 按 UP-01→02/03/04 接入。UP-04 先原子写 question 打开和入队，UP-05 再提交答复业务回执；共同冻结事务接缝 | A01–A10、A22 针对 P0 范围通过。250+ 证据可读，参数有明义；真实回执之前无 sent，三种普通通知与原两种均受 begin；首轮和返工完整合同/输入证明能查 |
| S2 · P1 本地及节点 | UP-03B 装配/来源；UP-05 occurrence/业务回执；UP-07A 证据视图、binding 与 shadow；UP-08 capability/授权；UP-06A 合成协议夹具、UP-06B 可选异步写入；UP-09A 本地合并读 | S1。UP-06B 等 UP-08 能力和 06A 夹具；UP-07A 等 03A；UP-09A 等 UP-05。UP-05、07A、08 与 06A 可并行，写 owner 顺序集成 | A11–A16、A18、A22/A24 通过；无可选观测阻塞控制；shadow 全检且证据可定位；人类决定和运输重放可分别核实；新旧能力矩阵成立 |
| S3 · P1 集群 | UP-09B PG 派生索引/水位；UP-01 依赖预览接集群；UP-03/05/06/07A/08 联调 | S2；索引仅依赖冻结契约、节点同步和 principal，开发可早于可选活动 writer。所有状态写仍走原 authority | A15–A18/A22 的混合节点通过；A19 的实际复用试点留到 S4。无授权分页泄漏，分区时可读最后水位且序号不前推，恢复无重投副作用，同一 task/reference 验证准确 |
| S4 · P2 按需 | UP-11A 已有进程/边界回执；UP-07B 本机闭合 profile 试点；UP-10A 候选，之后才考虑外部 CAS 应用；UP-11B 外部资源；UP-12 单场景触发 | 各按本包依赖，业务/部署选择见 §6。UP-07B 需要 UP-11A 的执行见证并补严格范围证明，UP-10A 需要 03B/07A。默认先只读，可分别停止 | 每个启用的试点有 A19–A23 对应门槛与回退负控；至少一个检查有计数证明确实省去一次执行，未经闭合的全跑。后置项可留待需求，无权顺带打开 |

```mermaid
flowchart LR
    S0["S0 共用契约"] --> U1["UP-01 状态 / 依赖"]
    S0 --> U2["UP-02 trace"]
    S0 --> U3["UP-03 合同 / 交接"]
    S0 --> U4["UP-04 通知"]
    U1 --> U2
    U1 --> U8["UP-08 跨节点能力"]
    U2 --> U3
    U4 --> U5["UP-05 业务回执"]
    U2 --> U6["UP-06 观测"]
    U8 --> U6
    U2 --> U9["UP-09 聚合"]
    U5 --> U9
    U8 --> U9
    U3 --> U7A["UP-07A 验收来源 / shadow"]
    U8 --> U11["UP-11 边界 / 资源"]
    U7A --> U7B["UP-07B 闭合试点"]
    U11 --> U7B
    U3 --> U10["UP-10 候选"]
    U7A --> U10
    U4 --> U12["UP-12 周期触发"]
    U8 --> U12
```

图中的包间边约束集成，包内仍按上表分读写阶段。UP-06 的协议夹具可以先准备，writer 依赖能力见证。UP-09A 本地索引无需等待节点写入，集群阶段才要求源水位同步。UP-11A 进程/边界见证可作为 UP-07B 的前置单独交付。

**集成责任。** 以下 owner 指后续派发时需明确指定的集成角色。其他包交内部纯函数、fixture、字段描述及合入顺序给相应 owner，避免同时编辑同一核心入口。

| 集成 owner | 核心文件与合入顺序 |
| --- | --- |
| 共享任务接口 owner（UP-01） | `task_arguments.py`、`workflows/interfaces.py`、`task_status.py`、`projections.py`、CLI/HTTP/MCP 接线，按状态→trace→execution→verification_plan→action_items/候选合并。状态判定与序列化统一，只有这一组负责对外 schema |
| 调度与集群 owner（UP-08） | `workflows/engine.py`、`cluster/{service,node,workflow_node,workflow_service,workflow_store,store}.py`。先与 UP-01 抽纯 gate，然后读路由和 capability，再输入/答复 fencing、最后 UP-09 PG 读索引。只由现有命令/调度推进状态 |
| SQLite 持久化 owner（UP-04） | `store.py`、本地迁移和事件一致性。按读适配→通知列与 sender fence→问答事务→观测索引→check 附属/试点，若不需迁移只追加 detail。统一 schema 版本，保留原写围栏 |
| 执行与验收 owner（UP-03） | `executor.py`、`runtime_failure.py`、`task_material.py`、`runtime_handoff.py`、`runtime_live.py`；先合同/dispatch，再 UP-07 check binding 与 UP-06 callback 分支，最后 UP-11 执行见证。UP-07 负责 `product/evidence/joint_review` 语义和 evaluator |
| 观测协议 owner（UP-06） | `adapters/base.py`、`codex_app_server.py`、watchdog 可选读取和 fixture。能力声明提交给 UP-08，合成兼容通过后才接异步观测。不会要求 STOP 等待观测落盘 |
| 用户交互 owner（UP-05） | `inbox.py`、`local_application.py` 的业务回执；与 UP-04 协议交接 question 出现和策略守卫，`observer.py/codex_notify.py` 的实际发送权由 UP-04 持有。UP-10/12 维持独立外部 owner |

首轮集成顺序先合成旧库/新 reader 与源码版本检查，再本地只读，随后本地 writer 和常见故障，最后集群兼容联调；实际部署按获权环境验证。新增 SQLite/PG migration 单独审核和演练，不将试点开关与 DB schema 绑定。验收计数和耗时由未来夹具实测，不预估工期或实际负载。

## 5. 后续隔离验收矩阵

下表是可拆给后续实现任务的行为验收。使用临时 ATO_HOME/CODEX_HOME、synthetic SQLite/PG、合成进程/节点/协议与 queue，禁止读取真实用户状态或调用真实 provider。后续实现任务在其明确授权的测试范围内，按仓库要求运行 `python3.12 scripts/run_tests.py`；本地交互式改造仍先完成实现，等待用户通知测试，并分别留测试夹具版本、提交 SHA、失效原因、动作和证据引用。部署实证另行授权，本次未运行这些用例或测试。

| ID / 包 | 输入与故障注入点 | 预期结果与取证字段 |
| --- | --- | --- |
| A01 · 01 | 同快照构造安静只读、工作树摘要变化、失败 check、review/人工待决，随后刷新为离线 | status/execution 的 phase/reason/actions 同源，旧 progressing 保持语义。activity、work_change、里程碑分别带 source/time/ref；失败不是通过，离线不改任务结算。断开 Observer 后时间推进，运行无 deadline |
| A02 · 01 | A→B→final，注入旧产品、STOP、canceled、awaiting_acceptance、容量满和并发代次变化 | preview/执行共用 gate，`blocked_by` 仍 string[]，详情有 edge/current_generation/product_ref。preview 不 reserve/写库/探针，授权后执行按新事实重判 |
| A03 · 02 | 同 task/两 run 写 251 个事件，首屏后追加 20，普通服务重启后逐页并点查第 1 条 | 旧调用仍取最后 200；显式 limit 生效，数字 cursor 有明义；固定页集无缺无重，新事件只进下一窗口，记录 source_instance、高/低水位、checkpoint_cursor、run/event_ref；点查可定位任一旧行 |
| A04 · 02/09 | 他任务、他主体、其他 node 重用 cursor 或探测 event ID；同主体恢复旧库、超前 cursor、过期及撤权 | 越权拒绝且无行、计数、来源泄露；恢复轮换实例或 token 失效；仍有授权的陈旧 cursor 给 resync_reason，重读 status/input 后恢复。父收据旧 cursor/ack 不受影响 |
| A05 · 04 | 五种 notice，杀在 claim 前、claim 后 begin 前、begin 后 send 前 | 首两类可按原政策重新 claim；begin 后即 unknown，无第二次发送。核对 dedupe_key、attempt_id、intent_at、state、send 计数。并发两个 Observer 仅一方取得发送绑定 |
| A06 · 04 | 假 queue 确已接收，杀在 receipt 前或 DB 结算前；注入退出 0 无 ID/错 target/多条/异常 | 均无 sent 或自动重发，attempt/binding 原样，错误和 unknown 可观测。匹配合法 receipt 的正常路径才 sent，记录 queue receipt witness 与 row CAS |
| A07 · 04/05 | 同/异 attempt 的迟回，重绑定、repo mute、question 已答、g1 被替代、旧 Observer 重启或旧 pending 来源不明 | 同绑定可核销原历史；其他迟回不能覆盖，失效/静默/不支持不发送。用 kind、target_revision、state、conflict/reason 和计数对证，旧 unknown 永不 claim |
| A08 · 03 | initial revision 0、resume attempt 1、同 run turn2；criterion 描述省略 argv，模拟强制合同超预算 | 首轮完整 checks 和 dispatch_ref，handoff not_applicable。resume/turn2 带 facts.binding.attempt 与正确快照，超限时无派发，留诊断。旧 read/history/hash 可读 |
| A09 · 03 | 冻结 rev3 时两个输入并发，同 actor/key 丢响应重放；rev4 在 check/发布边界进入；batch 与原生拒绝/迟回 ACK | revision 连续，每键一回执且异内容冲突。prepared、dispatch、offered、runtime_ack、covered 分开；产品仍覆盖 rev3，INPUT_PENDING 或原阻塞，旧 epoch/turn 不写新 run。核对 input_id、digest、dispatch_ref、authority_epoch、covered_revision |
| A10 · 03/08 | prepared 后立即崩溃、open 后未知、副作用失联、PID 复用，显式 STOP 和 grant 变动 | prepared 无送达事实；open 后 unknown 保留占用；原 PID/birth 不匹配不杀错，STOP 记录及清理收据可见。对账绑定原 run/token，单独 resume 获准后才能开新轮 |
| A11 · 05 | 两个有权 human 对同 occurrence 竞答；业务写成功后 Journal 丢响应；迟到旧卡、worker 凭据或仅 read 用户 | 单业务决定，重复返回原 receipt/principal/time，异内容冲突、旧卡拒绝，越权无写；PG queued 不冒充节点 recorded。无自动 resume 或 accept，保留原 payload digest 和 occurrence |
| A12 · 06 | 注入错 thread/turn、重复、结果先于 start、同键冲突、低熵 ID、含机密的合成 payload、模型伪造 terminal | 合法观测按绑定去重，终态不倒退，缺 ID 则 unsupported；序列异常有 gap/conflict。库、日志与返回无原 ID/机密。模型文本、工具失败不写真实控制终态或 failure fence |
| A13 · 06 | 队列满、SQLite 写锁争用、sink 卡住及崩溃；并发送 STOP、合法原生终态和控制 ACK | 非阻塞采集可丢，端到端观察触发与收口路径无等待可选队列的依赖，记录 dropped/gap 或 completeness unknown。控制写原语义，确认不额外受可选 writer 拖延；保留 PID/birth 和原 receipt |
| A14 · 07A | 三个冻结 checks，两个 run 可产生同 receipt_id，插入旧证据、失败、旧审阅或人工/模型 waiver | shadow 仍真实运行三项，按 check_row_id/task/run/attempt/criterion 区分来源；eligibility/既有 gate/核对原因明确。预览零命令；review tripwire 仍拦写，人工条件独立 |
| A15 · 08 | 有诊断安装，替换 CLI/runtime/model、变沙箱或临时 socket profile；无新协议样本 | declared/diagnosed/verified 及 ops 不复用旧 witness。查 nodes/status 零 provider 调用。合成 CODEX_HOME 只排除明确配置且已注册的 MCP，macOS 短路径及显式网络优先受 fixture 核对 |
| A16 · 03/08 | 两个冻结节点输入 prefix 缺链/被篡改；控制面重启；过 lease 领取，原进程仍活，STOP 先登记 | 原绑定、lease/epoch 和 NodeJournal intent 可对；新节点不能靠过期接管。grant/摘要/版本错拒绝不发布，保留 unknown 占用和 STOP，重连只核对原执行 |
| A17 · 09 | 不同 repo/node grants 的 principals、各类待办、新数据插页或反序事件、父任务 owner 不匹配 | 授权先于计数与分页，行含 source_seq/绑定，错授权无旁路；同 key 不写呈现，旧水位显式 resync 或继续固定窗口。待办可见动作仅提示 |
| A18 · 03/09 | 冻结节点离线，PG 有最后缓存，重连后 g1 ACK/receipt 迟到且人已明确 rebuild g2 | 带 observed_at/site/incarnation/missing sources，旧 cursor 不推进。g1 只入已授权历史无控制；g2 当前有效产品才放行。父收据 ack 独立、无排程效果 |
| A19 · 07B/11 | 同任务 g3 的 docs/API/package，先 shadow 后开启本机单项试点；逐项改输入、命令、glob、新文件、symlink、依赖、工具链、非闭合网络或环境不明 | 全量 shadow 计数 3；同闭合文档域时受限模式只执行 API/package，v2 manifest 有当前绑定和真实历史 source 行。任何相关完整输入不可证就全检或保留 pending，无伪收据；并发输入/产品变更、STOP 后无发布 |
| A20 · 10 | 两候选同 base h1，未授权先试写，外部 CAS 后丢结果，目标又被人改到 h3 再尝试撤回 | 未授权无写，intent 唯一；只按可信外部 receipt 核销，第二候选冲突，撤回不覆盖 h3；保存 approval/evaluation/base/after/CAS/rollback_ref。读候选不启动模型 |
| A21 · 11/12 | 无外部资源；另用合成明确归属的资源在创建后丢回执、STOP 后对象身份变化；一个限期 schedule 触发在丢响应、撤权、DST fold 和过期时重试 | 无资源只有进程证据。有资源则按原对象/PID 见证清理，不猜测释放；记录 resource_id/owner/phase。occurrence key 唯一，未知不追加提交，过期/撤权跳过，正常提交回执可核销 |
| A22 · 全包 | 旧 spec/strict reader、旧节点对新 reader、旧 owner 仍在执行；尝试旧版直发或接收新 v2 gate | 无新参数的旧形状和原 hash/replay 保持；明确 unsupported 或历史字段降级，未知占用保留。旧 writer 无权处理新 outbox、严格 occurrence 和 v2 产品；保存迁移版本、实际运行身份、回滚测试记录 |
| A23 · 03/10 | 同名不同 repo 材料，跨 ACL 或 symlink 引用，必选引用缺失，外部 note 新版本与旧快照冲突 | 拒绝越范围，不泄漏目标存在性；旧 checksum/快照/材料来源 保留。无见证标 unavailable/stale，被省略的必选项不增加覆盖，worker 无外部知识库凭据 |
| A24 · 03/07A/08 | 获准的 host Git finalization 在准备后、ref CAS 后各丢一次响应；另构造同名 ref 指向异树或在结算前更新输入 | 回读原候选、expected ref、tree/commit、run/attempt、host checks 及 PG seal；已匹配发布能对账而不重跑 worker，异绑定留冲突/待覆盖。旧检查不能替新产品，未获权不得发布 |

## 6. 产品与部署决定

| 需决定的事项 | 推荐默认及启用条件 |
| --- | --- |
| 通知迁移和已有活跃 owner | 选择已批准的单 owner/drain 窗口。无法证明旧 pending 未发送时保留不确定并关补发。拿实际 PID/birth、客户端协议和版本验收后灰度；方案本身不改变现场 |
| 原生工具观测与保留 | 默认关闭；有排障需求、锁定一个节点/协议、通过 A12/A13 及版本指纹检查才开。默认沿用任务历史生命周期和每 run 配额；独立明细清理只在另有需求时设计，保留访问控制、gap 与关键回执 |
| 跨节点待办与连接 | 先本机/现有直连；按节点授权和数据保留部署派生 PG 索引。反向传输仅在有明确网络需求且验证隔离、fence 和回切后单独决策 |
| 宿主证据复用 | 默认 shadow 全检；真实需求和已证明闭合的本机单项检查通过 A19 才开启受限试点，任一前提失效回退全检 |
| 经验、资源和周期触发 | 默认人工候选、仅进程回执、不配置周期。可核对的 CAS 目标、真实受管资源或限期任务需求分别授权和验收。三项可以独立保持关闭 |

暂无证据支持直接引入外部应用的模型循环、渠道接入、自动代码模式、插件宿主、全量遥测、容器管理面、独立知识库或额外任务调度权。引用上游只用于设计对照；实施采用 ATO 自身契约。部署、协议合规、性能和实际运行版本留给相应后续验收。

## 附录 A · 52 条修订裁定映射

复合键为「项目 + 原 F 编号」。撤回项旁的 UP 表示原设计仍由该包覆盖，计为原方案采纳或接口细化。已撤回的发现不计作漏洞、故障复现或改造必要性。修订来源见附录 C。

| 项目 | 原编号 | 修订裁定 | 去向 | 理由 |
| --- | --- | --- | --- | --- |
| CowAgent | F-001 | 确认现有参数语义缺口 | UP-02 | evidence trace 接收 cursor/limit 后丢弃，循环得到同一默认 200 窗口 |
| CowAgent | F-002 | 确认现有通知缺口，撤回设计错误 | UP-04 | 原路径二已提出覆盖直发 kind，依现有目标逐 kind 推进 |
| CowAgent | F-003 | 撤回双围栏归因，保留存储取舍 | UP-04 | 原方案依同事务 intent 保存证据，整合选可空列、一次 begin 和结果 CAS |
| CowAgent | F-004 | 撤回父回执分页未披露 | 撤回，UP-02 兼容 | 原设计保留父 capture/read_receipts/acknowledge，现有实现已有 |
| CowAgent | F-005 | 撤回首包全链实施归因 | 撤回，UP-10 分期 | 原验收先候选/人工，应用另行试点；reviewer=null 不删掉后续评估门 |
| LobeHub | F-001 | 撤回高等级缺陷，保留字段细化 | UP-01 | 原复用 explain/纯 gate，旧 blocked_by 维持字符串 |
| LobeHub | F-002 | 撤回重复建设，保留映射细化 | UP-06 | 原明确共享 events/限定索引，开关名不代表新表 |
| LobeHub | F-003 | 撤回阶段混淆，拒绝弱化证明 | UP-07 | 原 shadow 三项全查，受限试点才跳过有闭合证明的检查 |
| LobeHub | F-004 | 撤回来源绑定遗漏 | 撤回，UP-07 保留原设计 | 原有 checks 行的 task/run/attempt/criterion 与 evidence_id；receipt 摘要不全局唯一 |
| LobeHub | F-005 | 撤回另建能力系统归因 | UP-08 | 原明确复用 doctor_all/node.capabilities；补 declared/diagnosed/verified 映射 |
| LobeHub | F-006 | 撤回遗漏共享入口，保留接线清单 | UP-01/07 | 原已指既有共享入口，verification_plan 属拟议 section |
| PentAGI | F-001 | 低风险分析时点措辞 | 仅文档 | 分析基线与文档提交 HEAD 独立，两者差异正常 |
| PentAGI | F-002 | 低风险回调兼容细化 | UP-06 | 已有 runtime_event 与无参 on_activity，增量是类型化非阻塞观测 |
| PentAGI | F-003 | 撤回协议前置遗漏 | 撤回，UP-06 保留门槛 | 原已要求稳定 item ID、版本与单独协议验收 |
| PentAGI | F-004 | 撤回读写分层遗漏 | 撤回，UP-06 保留分期 | acceptance A/B 先只读和夹具，后显式上 writer、核对旧 reader |
| PentAGI | F-005 | 撤回立即建容器状态机归因 | 撤回，UP-11 按需 | 原默认进程回执，实际有受管资源时再讨论 |
| Persona | F-001 | 确认现有通知缺口，撤回设计错误 | UP-04 | 普通 question 仍直发，原设计已明确现状与扩展 |
| Persona | F-002 | 撤回历史资料不存在判断，保留证据限制 | 仅文档 | 历史主控已核对，worker 本轮无运行复现或公开证据，不与当前故障合并 |
| Persona | F-003 | 撤回声称聚合已实现归因 | 撤回，UP-09 保留原设计 | 原清楚提出版本化 PG 索引，当前按任务查询 |
| Persona | F-004 | 撤回未证越权，保留威胁模型 | UP-05/09 | 单用户 operator 和远程 principal 有各自范围，远程页前鉴权 |
| Persona | F-005 | 低风险存储细化 | UP-05 | 原已区分业务事务和传输 Journal，跨库丢响应从业务恢复 |
| Persona | F-006 | 低风险字段映射 | UP-03 | 已有 actor/source/request/revision/hash，仅补来源版本或见证，未知不伪造 |
| prime-agent | F-001 | 低风险首轮边界澄清 | UP-03 | initial 1 无既有 handoff；resume/turn2 单列 |
| prime-agent | F-002 | 撤回双 evaluator，保留分期 | UP-07 | 原共用 criterion_evidence/approval_blocker，缺环境见证不探测 |
| prime-agent | F-003 | 撤回重做输入管线 | UP-03/08 | 原提复用 synchronize，仍须验证节点 grant/epoch/映射 |
| prime-agent | F-004 | 低风险导航核对 | 仅文档 | 精确定位 approval_blocker 与 Engine._settle，结论不变 |
| prime-agent | F-005 | 撤回冒充现存 API，细化接线 | UP-03 | handoff 本为建议，整合选 execution 下可选字段 |
| prime-agent | F-006 | 撤回 attempt 身份缺失，保留集成提醒 | UP-03 | facts.binding.attempt 已持久化；旁支同名异义按 producer/subtype |
| QwenPaw | F-001 | 确认普通通知缺口，原方案已覆盖 | UP-04 | 只有 parent completion/watchdog 走 claim/begin，普通种类同源合并 |
| QwenPaw | F-002 | 确认无 receipt 可误报 sent | UP-04 | exit 0 无合法 ID 的 True/None 必须作为明确负控 |
| QwenPaw | F-003 | 撤回从零重建状态层，低风险映射 | UP-01 | status/explain 已有事实，projections 负责组装 |
| QwenPaw | F-004 | 确认结果 CAS 缺口，撤回未证并发故障 | UP-04 | id-only 更新需改绑定 CAS；现有常规 claim 不取 unknown |
| QwenPaw | F-005 | 低风险导航核对 | 仅文档 | _reconcile 调用和 _reconcile_execution 定义区别 |
| QwenPaw | F-006 | 版本说明 | 仅文档 | 核对目标 SHA 与 adapter/入口差异，静态 diff 无现场意义 |
| Raven | F-001 | 撤回能力缺失，澄清外部工具范围 | UP-10 | 原列外部 owner/Basic Memory/CAS，源码无客户端不证明工具不存在 |
| Raven | F-002 | 低风险契约澄清 | UP-02 | legacy trace 有界，timeline 建议归入带 run 过滤的 trace |
| Raven | F-003 | 撤回回调缺失，保留隔离细化 | UP-06 | runtime_event 已注入 Delivery.event 并事务持久回执，新观测需隔离 |
| Raven | F-004 | 低风险首轮语义 | UP-03 | 原为跨轮交接，initial 首轮有完整合同和派发，handoff 不适用 |
| Raven | F-005 | 低风险接线细化 | UP-03 | 使用现有 execution 区段，兼容共享 schema 与旧节点 |
| Tianshu-harness | F-001 | 确认 checks 传递缺口，原设计已覆盖 | UP-03 | prompt 未传 argv，按角色给完整冻结结构和派发绑定 |
| Tianshu-harness | F-002 | 撤回双权威，保留材料/派发关联 | UP-03 | task_input_offer 只是非零版准备，保留 revision 0 dispatch 覆盖 |
| Tianshu-harness | F-003 | 低风险字段定位 | UP-03/07 | 明确事件 ID 作为 dispatch 引用；worker 与 check 及合法重试区分 |
| Tianshu-harness | F-004 | 撤回平行围栏归因 | 撤回，UP-07 保留原设计 | 原只扩 verification_dispatch detail，原 receipt 仍为权威 |
| Tianshu-harness | F-005 | 合并 F-001 | UP-03，文档细化 | 冻结能力存在，完整传递仍待实现，共享同一证据 |
| Tianshu-harness | F-006 | 撤回共享投影遗漏 | 撤回，UP-01/07 保留原设计 | 原指定同一纯视图，实施抽共享入口 |
| Tianshu-harness | F-007 | 不采纳 progressing 改义 | UP-01，保留旧语义 | 原分项且保留公共字段，文件变化不足以表示只读或验收 |
| Tianshu-harness | F-008 | 外部资料取证限制 | 仅文档，UP-10 保留 owner | 不可访问不证明不存在，历史按来源、日期、可见性引用 |
| trae-agent | F-001 | 低风险接口不变量 | UP-01 | progress.phase/reason 从 explain 派生，日志不自产动作 |
| trae-agent | F-002 | 撤回窗口遗漏 | 撤回，UP-02 保留原设计 | 原有授权 run/event 精确点查和固定水位，超 200 不等于被删除 |
| trae-agent | F-003 | 暂不采纳简化替代 | UP-06 | 普通 SHA256 无低熵保密性证明，inline SQLite 可阻塞 STOP/terminal |
| trae-agent | F-004 | 低风险命名映射 | UP-06 | tool_lifecycle_v1 映射 native_tool_observation/detail.version=1 |
| trae-agent | F-005 | 撤回版本前置遗漏 | 撤回，UP-06 保留门槛 | 原已经要求更新夹具覆盖 MCP 排除，本基线补 socket 变更 |

## 附录 B · 九份原设计建议覆盖

这里将原设计和分期/验收提出的能力逐项归位。采纳表示方案选择，合并表示多个来源归一个包，后置表示存在明确启用条件。原设计的阶段号保留作定位，实施优先级以本文为准。

| 项目 / 原文定位 | 主要建议 | 处置与依据 |
| --- | --- | --- |
| CowAgent `design.md` 路径一、`acceptance.md` A1–4/A10/A12 | 断线续读，分开输入快照、ACK 和覆盖，保留父回执/DAG 与观察策略 | 采纳 UP-01/02/03/08；失联只读原水位，现有父 ACK 独立，不采纳 SSE 新日志 |
| CowAgent 路径二 / A5–6 | 原会话通知持久围栏、目标和结果 | 合并 UP-04；外部 channel 重试无下游幂等证据，未知不重发 |
| CowAgent 路径三/四 / A7–9 | 引用 Basic Memory、候选评估/CAS 与原生子活动 | 合并 UP-03/06/10；先记可审计材料、候选、单协议活动，不增子调度对象 |
| CowAgent P2 / A11 | 单个周期触发和单项证据复用 | 后置 UP-12、UP-07B；须有需求、授权和完整闭合证明。通用 cron/深度蒸馏/插件不采纳 |
| LobeHub `evidence.md`、`delivery.md` A1–4 | 每项宿主证据、shadow、闭合后按项验证 | 采纳 UP-07A，后置 UP-07B；拒绝 waiver 和无闭合跨产品通过 |
| LobeHub `runtime.md`、B1–4/M1–2 | 同 events 运行事实、装配、能力与缺口 | 合并 UP-02/03/06/08；先只读与显示，类型化非阻塞写入按协议 |
| LobeHub `control.md`、C1–4/D1–2/I1–2 | 依赖和纯预览、统一接口、可选反向传输、经验提案与应用 | 采纳 UP-01/08，合并 UP-10；反向传输/外部写后置，有必要性和绑定证据才启用 |
| PentAGI `contracts.md` §1–2、`acceptance.md` A–C | 证据关联、类型化观测、纯监督提示和装配 | 合并 UP-01/02/03/06；工具计数和静默不自动中止或 steer |
| PentAGI §3/包 D；§4 | sandbox/PID/清理，按需外部资源，证据适用性和知识候选 | 采纳进程见证、后置受管资源 UP-11，合并 UP-07/10；模型循环、容器管理、Graphiti、外部遥测不采纳 |
| Persona `ato-design.md` P0、`delivery.md` A/B | 统一待办、发生实例、真人业务回执、原会话对账 | 采纳 UP-05/09，合并 UP-04；presented 后置，不采纳渠道回传或把呈现/ACK 当决定 |
| Persona P1/包 C | 跨端同会话能力、按操作授权、PG 派生索引与离线解释 | 合并 UP-08/09；继续已有凭据与网络路径，未见证的原生控制不启用 |
| Persona P2/包 D | 输入来源、知识候选与审核 | 合并 UP-03/10；移动/桌面外部连接器和自动写全局不采纳 |
| prime-agent `contracts.md` P0、`delivery.md` A–C | 固定材料、交接、现有可用性 evaluator、同步与节点绑定 | 合并 UP-03/07/08；保留 checks-only 与现有附着授权，不迁 REPL、进程快照或压缩引擎 |
| prime-agent P1/P2、场景 B/D | 原生内部子会话投影，独立评估/发布候选 | 合并 UP-06/10；独立应用后置，生产 refine 和候选自动晋升不采纳 |
| QwenPaw `ato-design.md` §3、`rollout.md` S1–3 | 现有状态视图、native delivery 和通知未知 | 合并 UP-01/03/04；原 P0 不新增游标的局部范围由 CowAgent 的分页 UP-02 承接 |
| QwenPaw §4/§5 | 交接索引、材料见证、静态 adapter 能力、模型决策边界 | 合并 UP-03/07/08；仅有实证需求再考虑只读 advisor/隔离插件，不采纳 Code Mode 或自动模型切换 |
| QwenPaw §6、`source-trace.md` Q3、S4 | 人审经验，外部 Basic Memory/skills，计划和心跳对照 | 合并 UP-10，周期由 UP-12 后置；不采纳 Channel Manager、自动恢复调度或 ReMe 蒸馏 |
| Raven `ato-design.md` P0、`rollout-and-acceptance.md` A/B | 分 run timeline、活动 lineage、未知与缺口 | 合并 UP-02/06/08；不迁 tracing 服务或 native 子 agent 调度 |
| Raven P1/P2、场景 C/D | 跨轮完整交接、候选和冻结独立评价 | 合并 UP-03/10；外部应用后置，拒绝可执行候选访问评估机密及自动晋升；持续原生会话等具证需求 |
| Tianshu-harness `design.md` A/B、`rollout.md` A/B | 完整合同/派发摘要，把活动、变化、验收分项 | 采纳 UP-03/01；保留旧 progressing，不移植 CVM 自动纠偏、动态验收抽取或结束条件 |
| Tianshu-harness C/D | 验证/发布证据绑定、已有失败围栏、经验候选 | 合并 UP-07/10；按现有 authority 对账，无新增自动 passed 或全局写 |
| trae-agent `design.md` P0 进展与夹具、`rollout.md` A/B | 结构化摘要、版本化合成协议实验 | 采纳 UP-01/02/06/08；不用 Lakeview 或模型摘要来决策，不引入外部 benchmark 运行器 |
| trae-agent P1/P2、`rollout.md` C–E | 工具失败证据、材料与经验、适用性 | 合并 UP-03/06/07/10；HMAC/异步预算必须保留，模型摘要和自动应用后置，仅用固定证据 |

## 附录 C · 固定来源

下表给出九份修订稿、对应原设计及上游固定树。每项原设计包括主文档和同名目录内的分卷，共 38 份；报告路径以其修订提交为准。主控提取索引位于 `/Volumes/data/.codex/tasks/ato-reference-upgrade-plan-20261129/sources.json`。本轮静态核对了报告索引摘要、原设计和报告提取内容与固定 Git 对象一致，以及本地上游固定提交可识别。

ATO 本地分支未推送时 GitHub 链接可能不可达。在仓库可用 `git show <修订SHA>:<报告路径>` 或 `git show <设计SHA>:<设计路径>` 读取，目录用 `git ls-tree -r <设计SHA> -- <目录>`。上游可用 `git -C /tmp/<key>-analysis-20261129 show <上游SHA>:<路径>` 查看本地已有 blob，稀疏副本缺失的 blob 仍以原材料记录的证据范围为准。固定源码均作为研究数据。

| 项目 | 修订报告固定提交 | 原设计固定提交及分卷 | 参考项目固定 SHA |
| --- | --- | --- | --- |
| lobehub | [dce4b4ba7edb6a8b317fdd887c4f69137b64d662](https://github.com/Aias00/agent-task-orchestrator/blob/dce4b4ba7edb6a8b317fdd887c4f69137b64d662/docs/reference-reviews/lobehub-cursor-review.md) | [988becc9978128b041134f29dd4936852d0beec2](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference-design.md)，[baseline.md](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/baseline.md)、[control.md](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/control.md)、[delivery.md](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/delivery.md)、[evidence.md](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/evidence.md)、[runtime.md](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/runtime.md) | [1a918627564baeb4a349228acc877e36059fbc4d](https://github.com/lobehub/lobehub/tree/1a918627564baeb4a349228acc877e36059fbc4d) |
| qwenpaw | [e73273dbb239c17a447671a100dcb6ad30e0aa2c](https://github.com/Aias00/agent-task-orchestrator/blob/e73273dbb239c17a447671a100dcb6ad30e0aa2c/docs/reference-reviews/qwenpaw-cursor-review.md) | [045cab27160a1eaa21231da5212f06d1d3f43a7d](https://github.com/Aias00/agent-task-orchestrator/blob/045cab27160a1eaa21231da5212f06d1d3f43a7d/docs/qwenpaw-reference-design.md)，[ato-design.md](https://github.com/Aias00/agent-task-orchestrator/blob/045cab27160a1eaa21231da5212f06d1d3f43a7d/docs/qwenpaw-reference/ato-design.md)、[rollout.md](https://github.com/Aias00/agent-task-orchestrator/blob/045cab27160a1eaa21231da5212f06d1d3f43a7d/docs/qwenpaw-reference/rollout.md)、[source-trace.md](https://github.com/Aias00/agent-task-orchestrator/blob/045cab27160a1eaa21231da5212f06d1d3f43a7d/docs/qwenpaw-reference/source-trace.md) | [0853f0cad2ad76e7b96bb87ec9afe4e2a77e727b](https://github.com/agentscope-ai/QwenPaw/tree/0853f0cad2ad76e7b96bb87ec9afe4e2a77e727b) |
| raven | [1865a7eb5d9d49663a827bd70c610f9e10296407](https://github.com/Aias00/agent-task-orchestrator/blob/1865a7eb5d9d49663a827bd70c610f9e10296407/docs/reference-reviews/raven-cursor-review.md) | [06cd326d6d812597689a616a31a8cb80d07f5d73](https://github.com/Aias00/agent-task-orchestrator/blob/06cd326d6d812597689a616a31a8cb80d07f5d73/docs/raven-reference-design.md)，[ato-design.md](https://github.com/Aias00/agent-task-orchestrator/blob/06cd326d6d812597689a616a31a8cb80d07f5d73/docs/raven-reference/ato-design.md)、[raven-source.md](https://github.com/Aias00/agent-task-orchestrator/blob/06cd326d6d812597689a616a31a8cb80d07f5d73/docs/raven-reference/raven-source.md)、[rollout-and-acceptance.md](https://github.com/Aias00/agent-task-orchestrator/blob/06cd326d6d812597689a616a31a8cb80d07f5d73/docs/raven-reference/rollout-and-acceptance.md) | [8a8c36db19b56fc4bfb2f77f90d50736db5e6148](https://github.com/EverMind-AI/Raven/tree/8a8c36db19b56fc4bfb2f77f90d50736db5e6148) |
| tianshu-harness | [f29658824520a7b7ff15ff6cf56c6e1f687b94f5](https://github.com/Aias00/agent-task-orchestrator/blob/f29658824520a7b7ff15ff6cf56c6e1f687b94f5/docs/reference-reviews/tianshu-harness-cursor-review.md) | [2ed441536306e95d07f3e2d074a4d7a9a646d1e5](https://github.com/Aias00/agent-task-orchestrator/blob/2ed441536306e95d07f3e2d074a4d7a9a646d1e5/docs/tianshu-harness-reference-design.md)，[design.md](https://github.com/Aias00/agent-task-orchestrator/blob/2ed441536306e95d07f3e2d074a4d7a9a646d1e5/docs/tianshu-harness-reference/design.md)、[rollout.md](https://github.com/Aias00/agent-task-orchestrator/blob/2ed441536306e95d07f3e2d074a4d7a9a646d1e5/docs/tianshu-harness-reference/rollout.md)、[source-analysis.md](https://github.com/Aias00/agent-task-orchestrator/blob/2ed441536306e95d07f3e2d074a4d7a9a646d1e5/docs/tianshu-harness-reference/source-analysis.md) | [2d0b22e0b3554686e1e4131f8bdc568ef768e060](https://github.com/huiliyi37/Tianshu-harness/tree/2d0b22e0b3554686e1e4131f8bdc568ef768e060) |
| persona | [692690923dc6b48b589383d69c6b68b059078d63](https://github.com/Aias00/agent-task-orchestrator/blob/692690923dc6b48b589383d69c6b68b059078d63/docs/reference-reviews/persona-cursor-review.md) | [55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f](https://github.com/Aias00/agent-task-orchestrator/blob/55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f/docs/persona-reference-design.md)，[ato-design.md](https://github.com/Aias00/agent-task-orchestrator/blob/55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f/docs/persona-reference/ato-design.md)、[delivery.md](https://github.com/Aias00/agent-task-orchestrator/blob/55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f/docs/persona-reference/delivery.md)、[source-analysis.md](https://github.com/Aias00/agent-task-orchestrator/blob/55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f/docs/persona-reference/source-analysis.md) | [76a2a9c10f11a2c81771babd1d43e143b570ab50](https://github.com/nwverse/persona/tree/76a2a9c10f11a2c81771babd1d43e143b570ab50) |
| prime-agent | [bc57b99d1218a8a55e409636f151d4ed7a49f682](https://github.com/Aias00/agent-task-orchestrator/blob/bc57b99d1218a8a55e409636f151d4ed7a49f682/docs/reference-reviews/prime-agent-cursor-review.md) | [f936da788b06b212df85851ebfd4ed9ae836922e](https://github.com/Aias00/agent-task-orchestrator/blob/f936da788b06b212df85851ebfd4ed9ae836922e/docs/prime-agent-reference-design.md)，[contracts.md](https://github.com/Aias00/agent-task-orchestrator/blob/f936da788b06b212df85851ebfd4ed9ae836922e/docs/prime-agent-reference/contracts.md)、[delivery.md](https://github.com/Aias00/agent-task-orchestrator/blob/f936da788b06b212df85851ebfd4ed9ae836922e/docs/prime-agent-reference/delivery.md)、[source.md](https://github.com/Aias00/agent-task-orchestrator/blob/f936da788b06b212df85851ebfd4ed9ae836922e/docs/prime-agent-reference/source.md) | [546aacfa3ed50e89bea6bd535909b74f2eb2d189](https://github.com/PrimeIntellect-ai/prime-agent/tree/546aacfa3ed50e89bea6bd535909b74f2eb2d189) |
| trae-agent | [d319fae4bf935225dfa477cb6bedd80f37a74246](https://github.com/Aias00/agent-task-orchestrator/blob/d319fae4bf935225dfa477cb6bedd80f37a74246/docs/reference-reviews/trae-agent-cursor-review.md) | [c8cb173ae9eb4ccf4553a5777baefe995a39393c](https://github.com/Aias00/agent-task-orchestrator/blob/c8cb173ae9eb4ccf4553a5777baefe995a39393c/docs/trae-agent-reference-design.md)，[design.md](https://github.com/Aias00/agent-task-orchestrator/blob/c8cb173ae9eb4ccf4553a5777baefe995a39393c/docs/trae-agent-reference/design.md)、[rollout.md](https://github.com/Aias00/agent-task-orchestrator/blob/c8cb173ae9eb4ccf4553a5777baefe995a39393c/docs/trae-agent-reference/rollout.md)、[source-analysis.md](https://github.com/Aias00/agent-task-orchestrator/blob/c8cb173ae9eb4ccf4553a5777baefe995a39393c/docs/trae-agent-reference/source-analysis.md) | [e839e559ac61bdd0e057c375dd1dee391fee797d](https://github.com/bytedance/trae-agent/tree/e839e559ac61bdd0e057c375dd1dee391fee797d) |
| cowagent | [6b94a6b5c5b562049ef8ab8a444d7038038e306b](https://github.com/Aias00/agent-task-orchestrator/blob/6b94a6b5c5b562049ef8ab8a444d7038038e306b/docs/reference-reviews/cowagent-cursor-review.md) | [c4f055eadd6bde3ed2a97dc716798c053aeb3275](https://github.com/Aias00/agent-task-orchestrator/blob/c4f055eadd6bde3ed2a97dc716798c053aeb3275/docs/cowagent-reference-design.md)，[acceptance.md](https://github.com/Aias00/agent-task-orchestrator/blob/c4f055eadd6bde3ed2a97dc716798c053aeb3275/docs/cowagent-reference/acceptance.md)、[design.md](https://github.com/Aias00/agent-task-orchestrator/blob/c4f055eadd6bde3ed2a97dc716798c053aeb3275/docs/cowagent-reference/design.md)、[source-analysis.md](https://github.com/Aias00/agent-task-orchestrator/blob/c4f055eadd6bde3ed2a97dc716798c053aeb3275/docs/cowagent-reference/source-analysis.md) | [817e6dc4701f12dae85c22e2929a7e7026faed1f](https://github.com/zhayujie/CowAgent/tree/817e6dc4701f12dae85c22e2929a7e7026faed1f) |
| pentagi | [4f5db816da0d6a0764cffc50b0eccbf5d2977f44](https://github.com/Aias00/agent-task-orchestrator/blob/4f5db816da0d6a0764cffc50b0eccbf5d2977f44/docs/reference-reviews/pentagi-cursor-review.md) | [bb75b94776f854eaebedea49878176ce30f974c7](https://github.com/Aias00/agent-task-orchestrator/blob/bb75b94776f854eaebedea49878176ce30f974c7/docs/pentagi-reference-design.md)，[acceptance.md](https://github.com/Aias00/agent-task-orchestrator/blob/bb75b94776f854eaebedea49878176ce30f974c7/docs/pentagi-reference/acceptance.md)、[contracts.md](https://github.com/Aias00/agent-task-orchestrator/blob/bb75b94776f854eaebedea49878176ce30f974c7/docs/pentagi-reference/contracts.md)、[source.md](https://github.com/Aias00/agent-task-orchestrator/blob/bb75b94776f854eaebedea49878176ce30f974c7/docs/pentagi-reference/source.md) | [cffed9485aa1cca70762cd08a57ac62a80406258](https://github.com/vxcontrol/pentagi/tree/cffed9485aa1cca70762cd08a57ac62a80406258) |

历史补充仅供查阅。Persona 修订稿记录了主控核对的 2026-11-26 跨版本通知历史，来源 `memory://shared/projects/agent-task-orchestrator/observer-cross-release-notification-loss-20261126`，为非公开外部知识条目。该记录的 runtime_seal 早退及历史修复仅适用于当时版本，本轮未重新读取该历史、复现故障或查验实际部署。部署、供应商、许可证和依赖的深入确认沿用各固定原材料的证据范围。
