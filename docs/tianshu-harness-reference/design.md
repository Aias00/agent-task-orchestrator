# 契约、观测与验收证据

[返回设计总览](../tianshu-harness-reference-design.md) · [源码证据](source-analysis.md) · [实施与验收](rollout.md)

## 所有改造共用的权威边界

| 事实 | 主责写入者与绑定 | 可据此做的事 |
| --- | --- | --- |
| 冻结目标、scope、authorization、guardrails、验收 | 任务 admission 与 DAG，任务 ID、repo/base、规范化 spec SHA、节点/代次与 placement | 确定获准的工作、启动与验收范围。改变冻结条件走已授权的新任务/规格，保留原记录 |
| 当前运行、STOP、执行隔离 | 执行 host 的 run owner（PID、启动身份）、受 fenced 命令约束的执行节点；控制面持 lease/epoch/version/generation | 识别唯一有效 run、禁止新副作用或清理。旧响应只作为历史或丢弃 |
| 模型日志、工具输出、内部子 agent | adapter 与日志生产者，绑定已知 run/attempt；标明观测等级 | 解释活动或提出问题。无能力声明时显示 unknown。即使提供 typed event，也只证明其协议语义 |
| 原生执行终态 | 匹配的 adapter 协议结果，如 app-server 同一 thread/turn 的 terminal；batch 按自身正式结果合同 | 确定该次执行可进入宿主验证或失败分支。worker JSON 的 completed 仍是实现声明 |
| 产物、check、review | 宿主和现有 evaluator 写 product、criterion receipt、review verdict。DAG 验证 manifest、冻结依赖和 artifact binding | 判断指定快照上的独立证据和发布条件。reviewer=null 且无合法审阅覆盖时显示未配置 |
| 人工 accept | 具仓库授权的 actor，通过现有 accept 路径绑定 current product、run/代次、人工 criterion 和证据摘要 | 形成受限人工决定，无法替代命令检查、清理或 unknown 对账 |
| 投递或 ack | 原生输入回执、Observer outbox、控制器子任务消费者的各自权威 | 区分接收、队列、呈现、消费游标；各自独立于授权、覆盖和验收 |

永远先核对仓库与 actor 权限、现有 STOP/owner 和控制版本，再按该阶段执行副作用。RPC timeout、断连、日志静默或 PID 见活只反映各自采样事实。无可信终态时保留原 run 和未知副作用，按现有恢复输入登记 operator evidence hash，之后才可走独立 resume。lease 过期只使旧代次失权，需继续检查节点 journal、run 和进程证据。POSIX 进程与进程组清理沿用 PID 身份检查；新字段不能批准或扩大 sandbox、测试、Git、网络或凭据权限。 [STOP 与恢复](../runtime-reliability.md#failure-stop-and-recovery) · [执行策略](../observer-execution-policy.md) · [跨设备状态归属](../distributed-control.md#状态归属与一致性)

下文 JSON、字段和投影均为建议接口。优先扩展既有 `status`、`evidence` 和 `trace` 的共享投影。CLI、REST、MCP 先统一经过现有授权、任务/子任务选择和分页，再取 local store 或节点报告。父任务摘要引用子任务/最终验收真实 task ID、generation 和 run，保留远端错误、时间和证据来源。现有写入口、幂等键、old request replay 和人工动作语义继续使用。

## A．每次启动携带完整契约并留下版本证明（P0）

**场景。** 一个父任务子项在批处理修复后接到补充材料，可能数小时后续办。此前工具上下文或摘要难以证明执行器看到哪份授权、冻结验收、材料和问题答复。ATO 的 prompt 已包含主要合同，最小增量是生成稳定的完整合同视图、对动态材料标来源，再在启动前留引用。Tianshu 的 anchor 证明确定性投影的价值；ATO 取规范化 spec，保留完整字段，尤其包括作为结构化数据的全部 criterion 和 command 描述/参数所形成的冻结合同，以及禁止执行的边界。完整合同是否显式渲染命令参数按已有角色和权限决定，执行检查不能由 worker prompt 获得许可。 [基线 prompt](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L28-L65) · [现有材料回执](../task-collaboration.md#receipts-and-reconciliation)

- **落点。** `executor._build_worker_prompt` 从同一 canonical spec 构造序列化后的原文合同块，先完整放 objective/scope/authorization/guardrails/acceptance。共用固定顺序的字段渲染，编码时保持原文，不从摘要重建约束。外部引用是惰性的 repo-scoped 描述符，由现有沙箱和路径护栏约束读取。 `task_material.freeze/offer` 提供修订与材料 id，`runtime_handoff.build` 提供可信绑定、previous failure、未决问题/已答回执和 prior product。把可压缩的 handoff、既有 review feedback、材料和摘要放在合同后，引用未读取、过期或覆盖不明时显式标记。reviewer/final 使用自己的冻结工作范围与不可变候选证据；无实现 worker 的 final 不注入 worker 能力。
- **契约。** `contract_view` 为冻结 spec 的只读投影，`contract_schema:1`、`task_id`、`spec_sha256`、`repo_key`（对外可用现有授权身份或摘要）、`base_commit`、`role`、完整目标/范围/授权/guardrails、`criteria`（id/kind/description，敏感 argv 按现有读写权限处理）、可选 `parent_id, child_key, generation, node_id`。 `contract_sha256` 按版本化渲染器编号和冻结材料规范化计算，输入修订独立，不替换已有 spec hash。权威是原 spec 与 placement，读视图可重算。对低权限摘要接口只返回 hash 与已授权字段。
- **持久点。** 在现有 `worker_dispatch_open` 原子记录中附 `prompt_binding`，接入校验复用 `runtime_failure` 的 intent/close 边界。示例仅给摘要，完整内容按权限从已冻结任务查看。receipt key 由 `task_id, run_id, attempt, dispatch_kind, dispatch_seq` 规范化派生，已有事件序号可作定位符，格式修复或显式安全重试的不同 dispatch_seq 单独记。绑定 STOP、PID/birth、node assignment、epoch/generation（本地独立为 null/不适用），重试同一 intent/正文只读回历史，payload 不同记录冲突。事务提交在 adapter 调用前。储存 `prompt_sha256`、handoff hash、材料与答复 ID/修订和版本，避免保存 prompt 本文、凭据或 provider reasoning。既有未建扩展的历史 run 显示 `binding_unrecorded`，禁止从当前 spec 假补过去的发送。
- **内容、授权与覆盖。** 视图沿用 `input.snapshot → input.offered → native_input_offered → runtime_acknowledged` 等事实，snapshot 包含本次选取的 revision、input_ids、digest。批处理的 consumption 留 unknown。实时 steering 每次仅按绑定 grant/turn 交付一条，拒绝或未知分别按基线处理，ack 只证明运行端收到。 `covered_revision` 仍取产品证据绑定，迟到输入不能因内容“看起来已做”而提前推进；authoritative revision 竞态由 completion gate 挡下。父、子和 final 材料各按既有 scope。外部引用以输入存储中的 repo、path@commit 及可用 hash 精确说明；仅路径的引用是会变的，运行端可在权限内读本 run 的版本并标未固定。暂不加入自动解引用。用户答复由对应 question ID/authority 路径处理，收到材料无法替代答复。相互冲突的补充材料保留各自 rev 和 source，需澄清则用现有 inbox。后到材料不能覆盖冻结授权或验收，也不能解除已有 STOP 或未知分派。
- **容量与失败。** 对冻结合同使用现有准入大小上限，按能力可预知的 adapter 输入限制先提供可读失败诊断。完整合同装不下时，去掉可选的摘要并保留材料清单或使用支持的同权限引用；依旧超限且可证明未发出时记录准备阶段阻塞。已发出/结果未知则按同一 intent 对账。外部 CLI 可能自行压缩或降采样，ATO 只承诺向 adapter 提供的合同，不能证明每轮原生携带。运维成本低至中，关键是跨 adapter byte limits、模板版本与权限差异。按既有 run 及 event 保留规则保留摘要，派发未对账时不得清理绑定。无额外原始会话存储。

```json
{
  "contract_schema": 1,
  "task_id": "task-example-docs",
  "run_id": "run-example-b",
  "attempt": 1,
  "dispatch_seq": 1,
  "spec_sha256": "<frozen>",
  "contract_sha256": "<projection>",
  "prompt_sha256": "<bytes-provided-to-adapter>",
  "input": {"revision": 2, "sha256": "<selected>", "state": "prepared_for_adapter"},
  "handoff_sha256": "<facts>",
  "generation": 2,
  "control_epoch": 8
}
```

备选是在每轮造一个 CVM TaskContract 并由模型增补条件，或接管 CLI 的原生压缩和缓存。前者引入两个可解释授权的权威且无法重放旧 spec，后者需要 CLI 内部访问和改变供应商协议。首期保留启动快照、只读投影及足够的消费回执，缓存效果继续用 `runtime_usage` 已得字段诊断，缺值设 null。 [worker prompt](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L28-L65) · [task_material.py](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/task_material.py#L131-L187)

## B．解释活动、变更和验收进展（P0）

**场景。** 一个源码分析任务在多次只读定位中输出频繁，另一个已进入合法长命令却全无输出。现有 `watchdog.observation.progressing` 以综合 hash 判断，含活动戳、stage 与 diff 摘要，难以解释是日志变动还是验收推进。最小方案在 `watchdog.collect/reduce_sample/public_status` 形成小型只读投影，复用 Observer cadence 和已有监控子进程，保留公共旧字段。

| 投影字段（建议 `progress_detail.version=1`） | 来源、判定与边界 |
| --- | --- |
| 绑定 | `task_id, run_id, attempt`（未知可空）、`node_id, generation, control_epoch`（按角色）、`owner_witness`（现有受权 PID/birth 或摘要）、`source, sampled_at, sample_id, observed_revision`。无匹配观察则返回 `unknown` 加原错误码 |
| `activity` | `active/quiet/unknown` 来自有效同 run 采样与现有输出戳、匹配 native turn 的活动等。output 只标 typed/untyped 来源，忽略原文。保留现有 observation.state 的 Node/RPC/Exited 信息 |
| `work_change` | `changed/no_observable_change/unknown`：可比工作树 summary digest 变化只证明测得的摘要不同。如果变化触及内容但统计摘要等值，允许观测不到。明确标明 `worktree_summary` 来源，继续公开 diff incomplete/error。首期不增每轮全树 hash |
| `acceptance_milestones` | 有上限的 code+locator 列表，例如 `check_receipt_recorded`、`review_recorded`、`product_pinned`、`manual_decision_recorded`，引用 host/status/DAG 的原始记录和结果。失败 check 是收据事实，不能冒充验收前进。重复同 criterion/产品的同结果不计新推进 |
| `hint` | 默认 null。只有已有结构化重复失败或同一 typed blocker 在可比执行回合中出现，且当前目标/修订/阶段相同，才可返回 reason、来源与建议入口。quiet/time/sample count 只用于说明观测新鲜度。建议继续读取、检查版本或查看 inbox，保持无副作用 |

- **数据流与顺序。** Observer 只读收集同 task revision、run、owner、阶段下的测量 → reducer 用同一 observer 启动身份、run/attempt、控制 epoch 和阶段比较 → 在现有 watchdog state/metrics JSON 同事务写最新观察。 `sample_id` 使用采样器实例启动标识和单调序号再绑定 run/epoch，`sampled_at` 单独作展示。重启后的第一份是新基线，遇时钟回拨、采样超时、节点不可达或 revision 变化时保留最后观测时间，当前展示 unknown/不可比较。旧代次和重复 sample 无法替换当前，迟到历史在已绑定的有界 trace 中可追溯，或直接在无授权/无绑定时丢弃。写边界重新读 active_run、owner、revision，跨节点应用现有心跳与查询状态，不以控制机墙钟排序不同源的事件。现有 poll/lease 规则仍区分在线可见性和进程状态。
- **纠偏权限。** 首期仅可读，无额外 outbox 通知。现有结构化重复失败处理继续由 executor 控制，现有 Watchdog alerts 继续使用原政策。未来若需提示，取每 run 同 blocker 一条且用原通知去重；必要人问询、确认失败和完成按现行用户策略，通知未知不能自动重发。可执行行动只经现有 `status/evidence/trace/inbox/recover/stop/resume`，授权主体自行判断。没有模型调用、静默 N 分钟 kill、按活跃事件刷新执行租约、自动发送 native steer、自动更换模型或自动收尾。
- **内部子 agent。** 首期延后接入，adapter 日后若提供稳定 typed lifecycle，只将 `provider_entity_id` 哈希与 task/run/attempt/adapter 绑定成 `observed_agent_id`，版本 1，带 `parent_observed_id, source_event_id, at, observed_state`，同事件去重、老 run 截断，不从自由文本建立身份。只读有界观察与 run 同生命周期，连不上则 unknown。调度只接受现有获准并冻结的 `child_task_id` 和 generation，内部子 agent 无资源预留、依赖产物授权、恢复或人工验收动作。
- **备选与代价。** 全套 Sensorium 权重、固定无工具轮次和 hook 注入缺少外部 CLI 通用输入，误伤只读/安静任务；按秒判 stalled 更与 observer_only 冲突。采用二次投影无额外模型和文件服务，维护成本中等，主要是阶段判定、时间新鲜度和跨节点序。建议每 sample 最多 8 个 reason/locator、每 run 只保最新与一份比较基准，历史走现有 incident/trace；缺证据不额外扫描。 [基线抽样](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/watchdog.py#L107-L200) · [基线 reducer](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/watchdog.py#L249-L365)

## C．绑定交付证据与版本，公开缺口（P1）

**场景。** 宿主已写出某个候选提交，但操作者需要确认命令验收是不是针对这棵树、review 是否仍可用、人工验收是否记录在当前代次。另一个常见场景是 recheck 请求发出后断连，重复提交可能触发第二次执行。最小方案把已有收据集中为只读投影，为未来实际运行补充记录 producer 上下文。采用 Tianshu 将交付、验证和审阅分别陈述的做法，ATO 的冻结 mandatory gates 和显式测试授权继续决定可执行操作。

| `delivery_evidence` 建议字段 | 来源、绑定与状态 |
| --- | --- |
| `version, task_id, run_id, attempt, repo_binding, base_commit, spec_sha256, generation, product_id, covered_revision` | 取匹配 task authority 或历史 run，生成时带 `as_of` 和 source node。父/子产物取 DAG pinned manifest，集群远端不可核实时标 stale/unknown。对象一旦变更触发视图失效，保留旧证据 |
| `implementation` | worker 状态与 verified native terminal 分两个字段，未匹配 terminal 时 unknown。批处理由其正式终态证明，保留能力差异 |
| `product` | `candidate/pinned/current/changed/unknown` 按角色和适用规则选取，引用对应 product ID/manifest。独立任务的 host Git 独立列 `not_configured/pending/blocked/completed` 和真正 commit |
| `criteria[]` | 沿用原 criterion 和 receipt，区分 `not_run/pending/passed/failed/superseded/unknown/not_applicable`。binding 同时含 run/attempt/criterion/receipt ID、base、product 与覆盖 revision；未配置的检查由冻结合同决定。显示执行状态与当前适用性两个字段 |
| `review` | 报 configured、verdict、run/round、product_id、config_sha256、证据定位和 `usable`。沿用 `joint_review.approval_blocker` 与 panel 成员收据复核，`reviewer=null` 的展示值为 `not_configured` |
| `human_acceptance` | `not_required/pending/accepted/rejected/unknown`，由已记录决定及适用性映射，带 criterion ids、actor/receipt ID（有权读取时）、attachment SHA、run/代次、base、product。没有当前决定时保留历史指针 |

- **接线。** `product.run_checks` 仍只在现有独立检查入口执行冻结 argv。 `executor._check_product` 在检查组 dispatch 前登记 intent，复用前后产品验证，`store.save_checks` 保持正常结算事务；`evidence.criterion_evidence` 输出原因，`review_package` 和 `joint_review.approval_blocker` 提供审阅上下文与可用性；从 `executor.task_status_view` 和 `workflows.interfaces.task_evidence` 调同一纯投影。输入晚到、产品变化、索引/分支冲突或命令改动工作树时，保留原输出和 receipt，但当前 criterion 状态按原窄条件判定。安全提交的历史保留与“当前仍可发布”独立。 `host_git.prepare_commit/publish` 和 `store.finalize_host_git` 保持原 binding、先记候选再 CAS、冲突后留现场。DAG 仍经 `LocalBackend.require_pass` 与集群 bundle 校验。 [检查执行](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L117-L139) · [宿主收尾](../host-git-finalization.md)
- **producer 证据建议。** 只给新运行的 host check 追加 `check_binding.version=1`。检查组 intent 带 `dispatch_seq, spec_sha256, base, product_before, input_revision, input_sha256, generation, node_id, authority_epoch`，执行业务 receipt 落盘后关联 `product_after, criterion_id, receipt_id, argv_sha256, environment`。argv hash 按 spec 中有序数组和工作树相对 cwd 规范计算，控制器读回只显示授权的定位与摘要。环境仅采集已知允许的 OS/arch、runtime/runner 的已知版本和锁文件摘要、工作树形态与已批准依赖环境 ID。环境缺失、使用网络/服务、时间随机性或依赖不可完整辨认时标 `reproducibility=unknown`，不运行新的探测、安装或环境读命令。不收集原始环境、secret hash 或日志全文。首版将绑定放现有事件 detail JSON，用已有 criterion receipt 作权威结算，便于旧消费者忽略。 `receipt_id` 目前按 task/criterion/状态/调用事实生成，同版结果可能跨 run 同值，不能作为全局执行身份。新 `evidence_id` 以 `task/run/attempt/dispatch_seq/criterion/receipt` 组成，读时校验原始记录。事件和回执在同 store 事务关联提交，crash 若只有 intent 则 unknown，若只找到旧收据则 provenance unknown。没有资格核对的字段不使合法旧产品或新任务假失败。
- **授权与重放。** 本轮及未来未经明确授权的行为测试保持未执行。已经冻结且获授权的验收按现有入口执行。已有 journal 的变更入口保留 request key、参数摘要、actor、仓库、目标 run 与 admission 约束。直接本地 recheck 仍走自己的 run/owner/未决校验；若未来要扩写到其它 transport，须先确认现有操作清单，再在同一服务入口补事务与幂等语义；同 key 回历史结果，参数不符拒绝，同 key intent 仍 pending/unknown 时保留同一副作用，不以换 key 覆盖 unknown。对尚未确认的 remote report 不重跑、不释放 reservation、不写 passed。若用户只请求查阅或明确拒绝测试，返回已得 evidence 与待办，不插入 hidden checks、自动 reviewer 或自动验证续轮。已冻结的检查或审阅缺口继续阻止要求相应证据的完成或发布。
- **证据复用范围。** 首期仅引用历史、去重同请求和已授权的现有同产品审阅复核。独立 recheck 不是缓存命中，允许何时重跑由现有授权决定。即使以后试验 reuse，也只允许同 repo、task/冻结 spec/criterion、版本和快照、授权、输入修订、依赖与工具环境、易变性可证、当前代次和可用时窗完全匹配，并记录用到的原始证据 ID、原 run 和复用依据。外部服务、副作用、证据缺失、产品/输入/config/host/依赖变化、过期、STOP、旧代次和 unknown 均不得用来抬高通过状态。默认禁止跨 commit、task、环境或 node 复制 passed。现有宿主仅重试已核验候选 CAS 的路径，可核对原收据后完成同一发布，不把它转换成跨 run 验证缓存。
- **运维成本。** 纯读聚合为中，生产方新 provenance 为中，跨节点接受范围放开及复用正确性成本高。首版常态最多展示现有分页上限和摘要，不保留新增原始输出。随现有 task/run evidence 的留存策略清理，保留任何未决 intent 或有引用的记录。备选为新建测试运行器/独立 review queue、将缺检查降级成可完成，或自动移植 Tianshu 的 receipt fingerprint；它们会复制独立检查路径、改变冻结验收或把有限可见性当确定依赖，因此不采用。 [证据投影](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/evidence.py#L25-L59) · [审阅可用性](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/joint_review.py#L288-L322)

## D．用已有知识库评估复盘候选（P2）

**场景。** 多次真实案例显示调度者把 app-server ack 当产物已覆盖，或把旧树 review 当新树可接受。一个可检验的项目经验比自动改每个 worker 的提示更有价值。默认由人或获准的控制任务从已结算证据提取有限候选，沿用 Basic Memory 的项目路径与 skill 的版本化源文件。ATO 无常驻同步进程，也无需新的知识表或任务写入口。

1. **候选。** 从 A/C 的证据输出选择最少定位、脱敏归因与反例。候选写入已授权的项目 Basic Memory 文档或相应的评估任务材料。字段 `schema_version=1, candidate_id, scope, source_project, title, subject_key, evidence_refs, evidence_sha256, applicable_ato/version_range, conditions, counterexamples, target_kind, target_ref, expected_target_revision, proposed_sha256, status, author, updated_at`。 `candidate_id` 由项目、主题、拟议正文 hash 与证据集合确定，不依赖时间；同 ID 重试读同候选，新增证据在受保护的 CAS 下修改候选版本，保存旧结论历史。默认 scope=project。只持久化摘要与定位，拒收凭据、原始会话和未授权日志。候选留存按项目记忆规则，撤销以历史标记保留被引用 ID，过期未采纳草稿可按授权清理。
2. **评估。** 查重并核对来源、原证据当前可解释性、适用模块与版本、同类案例和反例。 `candidate → evaluated` 给独立评估人、证据引用、评估 hash 和 `accepted_for_application/rejected/deferred` 建议；假设保持 candidate。实际检查证明才标 verified，用户明示才标 user-confirmed。若需要额外测试，保持待明确授权。记录 pending/apply intent 与回执状态用已授权的维护任务或候选 note 元数据，正式的权限由执行入口校验。
3. **获授权应用。** `evaluated → authorized → applied` 需要目标 scope 的显式 actor、选定版本、授权来源与 apply request ID。项目经验常规更新走既有 Basic Memory 支持的写/edit、expected_checksum 与回读；冲突重新取 checksum 并显式合并。环境缺相应 CAS 时不静默覆盖，保留候选并走原有人工编辑。skill 先在受审变更中记录期望 Git blob/hash 及候选 diff，应用者在现有授权的仓库/安装发布流程复核版本并写回执；安装版另走对应授权。应用前对目标做 CAS，重复同 key 返回相同记录，旧评估/权限失效停在候选。对异步落盘的 unknown 先回读正文/hash 和 apply intent，确认后登记，不能二次覆盖。全局工作偏好、冻结验收、其他项目经验只在实际相应主体明确确认后更新。
4. **回退。** 基于已记录 `before_sha256 / after_sha256`、原正文版本/仓库 commit、当前目标校验和授权，走新回退 request，再回读确认记 `reverted` 与回执；若已有并发变更，保留现场，显式合并后再撤销。已导入的任务只读取它自己的冻结引用，回退不能改过去的历史。被撤回的证据对新任务失去适用性。
5. **备选与成本。** Tianshu 的自动 playbook 或在线更新权重存在自动跨任务推广、冲突及漂移风险，直接引入 ATO 会增加主进程状态和权限。默认保持手工审核、少量项目候选，只有目标/反例可验证时才推广。代码代价低，review/维护成本中，主要在确认来源、冲突合并和回退。依赖 Basic Memory 可用且有权限、skill 发布入口明确；任一不可用均可保留任务内建议与证据引用，等待合适的维护动作。 [Tianshu 沉淀证据](source-analysis.md#长会话恢复和多-agent)
