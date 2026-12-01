# ATO 增量设计与契约

[返回主文档](../prime-agent-reference-design.md) · [参考源码](source.md) · [路线与验收](delivery.md)

这里的字段、evidence section 和状态均为提议。示例的标识和哈希为示意值。可靠性、授权、数据保留、产品检查和执行所有权仍由现有 task/run 契约承担。

## 通用契约

| 边界 | 约束 |
| --- | --- |
| 权威与写入 | standalone 和本地 DAG 在现有 SQLite/task 或 workflow authority 下写，cluster task/graph 的 owner 和 material revision 在 PostgreSQL。执行节点产生 Run/attempt/宿主回执并经现有 node journal/fenced RPC 同步。镜像只能在持有效 node binding、Run、epoch、generation/lease 的路径上更新。未绑定的 observation 只作历史参考 |
| 标识与并发 | 附加对象带 `schema_version: 1` 和稳定 ID。hash 使用现有 canonical JSON + SHA-256，绑定类型和版本。回执键与 payload digest 独立，同键同内容返回原回执，同键异内容冲突。权威事务提交后才确认，客户端断开可用同一 key 重读。时间戳只供显示，状态归并使用权威 revision/ordinal、当前 owner/incarnation 和 receipt linkage |
| 授权 | 复用 repo binding、principal、actor、既有读/写 scope 及 human task action。读权限不会产生写授权。模型输出、repo Markdown、材料引用和原生 payload 均以数据处理。外部源身份、模型输出、batch stdout 与 receipt 的信任级明确。sandbox、env、凭据、Git 发布授权不变 |
| 传输 | 建议从已有 `evidence` 与 `status` 投影返回能力或字段，续办仍走 `resume`，实时输入仍走 `input_add`。候选应用如启用应走单个内部 operation，由 CLI、REST、MCP 使用同一参数/错误语义和 journal；清单可先复用外部人工入口。单 loopback 只复用监听，仍按 local/cluster/node 区分授权。响应有界、脱敏、游标分页 |
| 保留 | 按 task/run 的现有取证和清理策略保存结构化回执、spec/product/input digest，候选变更用受控引用；额外短 payload 默认 30 日（可配置、依现有授权），超期只清附属正文，保留游标和 digest/缺失原因。unknown、未结算写、人工待决、产物/acceptance 使用中的证据和冲突判定所需幂等键不得被 TTL 回收。越过保留游标明确 `expired`，不返回空列表冒充从未发生 |

### 权威动作与证据强度

`dispatch intent` 先于外部执行。模型结果、对应进程活着、node heartbeat、工具返回、原生可信终态、宿主 check receipt、只读 review 和 human accept 分层记录。完成需要现行流程的全部条件，必要时还需受信 Git 发布回执。模型声称完成或工具返回零均不可提升权威状态。缺终态的 active 代次为 `unknown`，保留占用。`STOP` 之后匹配 ATO Run/进程 startup identity，原生中断也须匹配 thread/turn；PID 复用、节点失联、旧 epoch 或清理无法确认继续 `unknown`。满足正面清理及副作用核对后，经现有 recovery token/receipt 和单独授权的 resume 才可重新运行。简单掉线或超时不触发副作用重放。Observer 仅定期观察、报警和发送既有通知，允许长时间安静执行，维持短 RPC/锁/停止清理有界。 [可靠性](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/runtime-reliability.md) · [执行策略](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/observer-execution-policy.md)

## P0 · 把仍需完成的工作交接给下一次执行

保持父级材料仅供 controller、子级材料仅供已授权子任务、final 材料仅供配置的 reviewer 或冻结的人工标准。final 无实施 worker。已固定产物的 child 仍须显式重建才能增加材料并使后继失效。跨代重投先读既有 child receipt，以 receipt ID 去重。消费者先落自身效果再 ACK 累计游标；断线从持久游标继续拉取。ACK 不推进 DAG。 [既有输入与收据](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/task-collaboration.md#receipts-and-reconciliation)

**场景。** 长任务在处理 20 多条材料和多阶段验收时遇到上下文紧张，controller 已打开问题或宿主 check 已执行一部分。用户希望下个 Run 延续同一目标，知道应重查的副作用和仍缺哪条回执。

**最小落点。** 扩展 `task_material.freeze/selected/offer/prompt_section` 及 `runtime_handoff.build`，由 `executor._execute_claimed_run` 在 run 起始和 attempt 开启时组装。状态从 `evidence.criterion_evidence`、问题、现有 product/review/dispatch/recovery rows 推导。DAG `WorkflowEngine._reconcile_execution` 与 node 现有同步送 input/lineage/manifest refs，并确认 snapshot digest。接口建议为已有 `evidence` 增加 `section=handoff`。不另存 goal 或复制整个 transcript。结构化交接优于模型摘要独自续办，因为它可由宿主重建与核对；全文注入适合小材料，保留现有默认作为降级，各原生运行时的上下文压缩仍归 adapter 之外的原生引擎。 [handoff](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_handoff.py#L23) · [material](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_material.py#L131) · [工作流输入/回执](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/collaboration.py) · [node 镜像](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/cluster/workflow_node.py#L41)

| 记录与稳定键 | 字段、归属、落盘 |
| --- | --- |
| 现有 input receipt，`(task_id, actor, request_id)` | 保留 `input_id/revision/source/sha256`。可选物化材料引用采用 `repo_id, scope=task/child/final, path, commit, blob_sha256`，来源为经权威验证的 frozen repo object。已经存在的路径/commit 引用维持历史意义，额外解析写在新 snapshot/projection；在工作树进行读取时以内容 hash 核对。无访问权、非预期 repo、路径越界、符号链接逃逸、凭据路径、对象缺失都返回带原因的 withheld/unavailable |
| 现有 snapshot + `worker_handoff` event，`(task_id,run_id,attempt,version)` | 增加 `handoff_id, spec_sha256, objective_ref, authorization_ref, criteria_digest, repo_id, base, HEAD, worktree_identity, generation, epoch, input_snapshot_id, revision, refs_digest, candidate_product_id, dependencies_digest`。同一 Run 的输入前缀只冻结一次。每次 attempt 补 `remaining_criterion_ids, question_ids, unresolved_dispatch_ids, prior_receipt_ids, unavailable_refs, at`，以及 bounded 脱敏提示。宿主在 dispatch intent 前保存，复用当前 Run event，重试根据持久记录重建 |
| 现有 offer / acknowledgement / settlement | 对当前批式 offer 保存 `snapshot_sha256, prompt_sha256, context_mode, selected/ref IDs, recipient`。对 live 类型仍保存 thread/turn/input/authority 绑定和 ACK，带当前 revision。昂贵材料可先保留小文本与受控引用，复用 task-scoped evidence/input_list 查看。普通 worker 可读已授权的工作树与 prompt；缺少安全读取能力时仍用现有有界全文路径，超过限制显式保留 pending 或请主控精简，不暗中开放 host storage |

**流程。** `stored` → `frozen selection` → `offered` → （live 可选 `runtime_ack`）→ `covered`。MVP 仍只用进程起始冻结前缀和通过独立结算的产物推进当前 `covered_revision`。引用能力启用后，新增强制材料的覆盖需可核对形状，例如已全文进入冻结 prompt 的 digest，或宿主验证的材料读取/分析回执且相应 criterion 在该 product 上通过。纯模型自报「读过」、索引提示和被脱敏截掉的内容不够。覆盖只推进连续的 revision 前缀；遗漏必需项或运行中新增 rev 时按现有 `INPUT_PENDING` 路径续办。附属参考项是否可省略由冻结 scope 与验收定义，worker 无权自行降级。历史 `covered_revision` 保留原判定方式，新版用 `coverage_source/version` 区分。 [覆盖现行语义](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/task-collaboration.md) · [实时 ACK](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_live.py#L68)

**异常与成本。** 新 Run 读取到过期/被替换材料时，标未知并重建同 revision 的证明或留待下一合法 revision，保留原快照。cluster 缺前缀、乱序同步、失联、迟到 ACK 或旧代次消息时不执行缺链动作，不移动覆盖；重新读权威 prefix，再从 frozen node 读取真实回执。同 key 重读不启动新 Run。结构化摘要始终排在完整冻结任务正文之后。剩余检查集合只提示行动，最终依据权威 receipts 重算，不能由摘要清掉。成本低至中等，主要是 prompt 预算、对象解析和回执兼容。避免引入数据库大对象、模型总结器和进程变量快照。

## P0 · 延续验收时复用证据引用

投影记录应同时显示当前版本新增关联证据和既有 gate 的实际判定。例如一条历史 review 满足现行 checks-only 的绑定时，不能因为缺新增字段撤回现行批准；如果尝试复用到一个新 Run 或新产品，则必须符合新增的完整绑定和该版本明示允许的范围。

**场景。** 同一产品的模型交接反复跑已经给出结果的检查，或另一分支以旧 commit 的 passed 结论满足当前验收。需要明确哪条证据只能阅读，哪条满足现有结算逻辑。

**最小落点。** `product.run_checks/build_product` 及 `executor._check_product/recheck` 现有写回路填充附属 evidence binding。由 `evidence.criterion_evidence`、`joint_review.approval_blocker`、`workflows.products`、`WorkflowEngine._reconcile_execution/_plan_accept` 复用相同绑定规则。已有 checks-only/review 匹配保留原条件。第一版只给结果视图、失效原因、现行 gate 的关联，新的跨 Run 检查跳过与跨节点验证重用均关闭。备选的全局测试缓存无法证明 Git/env/外部副作用相同，单靠 diff 相似或 commit 相同也不足。 [产品与检查](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/product.py#L331) · [可核对证据](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/evidence.py) · [独立重验](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/executor.py#L909) · [review 绑定](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/joint_review.py#L281)

| 记录 | 绑定/规则 |
| --- | --- |
| `evidence_binding@1` 附在现有 receipt，`receipt_id` 保持原 ID | `task_id, run_id, attempt, criterion_id, product_id, frozen_spec_sha256, input_snapshot_sha256, covered_revision, code_scope_sha256, repo/base/HEAD/tree, candidate_diff_digest, check_config_sha256, host_env_witness, dependency_manifest_ids/digest, node_id, runtime_id, generation, epoch, outcome, source, verified_at`。在宿主检查/review/accept 的权威写事务内记录。env witness 为 OS/arch、工具/依赖 lock digest、相关配置版本和可证明来源，不收集 secret 或全量 env |
| `eligibility` 派生，按目标产品和 criterion request 查询 | `current` 表示现有 gate 可使用的匹配凭证；`reference_only` 带失效原因（缺字段或变化）；`missing` 表示找不到可授权读取的证据。将相同产品、reviewer 配置、input coverage 与来源收束在同一个 evaluator 供接口查询，禁止生成伪造的新 passed rows |
| 对比同一证据多次 | evidence 引用点保留 `source_receipt_id`，同源同目标计算结果一致。旧节点迟到、epoch/evidence 不匹配、出现不同 hash 或 host evidence 不完整均转为不可用于当前验收，历史不覆盖；check 与 product 没有匹配的最终状态时不得提前公开 `current` |

任一 code scope/base/HEAD/tree/diff、product ID、input 或 coverage、criterion 命令/参数/cwd、可影响结果的工具、依赖、env、节点或 dependency manifest 改变或未知，默认重新宿主检查。首版连 code scope 外的 commit 变化也拒绝沿用。只有评估出可重现的冻结检查、无相关外部依赖、明确的等价证明、权限与 opt-in，才讨论扩大使用范围，并且 human accept 始终绑定当前 product。review tripwire、ACP 清理、STOP、release checks 均按原有条件。成本中等，新增证据绑定与对比；不新增运行器或共享构建缓存。

## P1 · 原生内部子活动投影

**场景。** 父 ATO Task 同时使用由 provider 启动的若干内部研究子会话和正式 DAG 子 Task。用户需要看哪个活动仍进行、哪些结果是文本，以及哪个正式产物待收集。

**最小落点。** 在 `adapters/base.py` 现有已限定的回调上加可选类型化事件，有上游明确协议、关联、重读和清理语义的 adapter 才广告 `native_activity_v1`。现有 app-server 的真实 turn/steer/interrupt 作为能力协商的参照，不预先宣称它提供通用 spawn 映射。使用 `executor` 的 events、`watchdog.collect/public_status`、`task_status.explain` 和 `evidence` 的有界投影。DAG handoff 和 worker 结果链保持自己现有动作。备选日志解析会混淆模型自述与 provider 事件，直接把 native child 注册为 ATO Task 会跳过冻结 spec、授权、容量和派发门槛，均拒绝。 [适配器](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/adapters/base.py) · [Codex 协议](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/adapters/codex_app_server.py) · [观察器](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/watchdog.py#L107) · [DAG 子调度](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/engine.py#L273)

- 记录 `native_activity@1`。稳定 ID 由 `task_id/run_id/attempt/adapter/owner_incarnation/native_object_id` 的作用域组合生成；外部 ID 如含敏感信息，仅存 scope hash。字段为 `activity_id, parent_activity_id, source_protocol, native_kind, thread/turn_hash, source_event_id/seq, observed_at, node_id, generation, epoch, observed_state, terminal_source, result_ref/digest, truncation, confidence`。事件在 adapter 验证来源和 Run 后写入 node/local events；投影只展示紧凑预览、可选已脱敏的结果引用。
- `observed → active → native_terminal` 是活动投影。失联或 gap 可标 `unknown`；已经有可信终态时晚来的 running 不倒退状态。重复事件按 `(activity_id, source_event_id)` 去重，同键异 payload 报冲突。乱序按 source sequence 缓冲有界窗口或触发同一运行身份的重读，旧 epoch 只有历史意义。没有序列或原生重读契约时不推断 gap 已收敛。
- 批式不支持时状态 `unsupported`，节点读失败给 `unknown/node_unreachable`。子标题、模型答复、工件引用和 `native_terminal` 不得触发 ATO result、容量释放、权限外消息或新任务。ATO STOP 走既有匹配 owner 的机制；只有未来明确原生作用域、清理与授权后才可能加入原生子操作。本版只读，用户需追加可独立调度工作时用现有显式 submit/parent spec。复杂度中等，按 adapter 协议逐个维护，能力降级可回到既有 status。

## P2 · 经授权的经验/技能候选

**场景。** 多次有效任务交付都显示同一检查前置条件容易遗漏，或某仓库 skill 的说明指向旧命令。可提供带证据的改进草案，后续任务经批准使用。

**最小落点。** 以现有 task evidence 作为提案依据，人或已授权 controller 明确提出。初期可用既有 evidence 附简短候选记录与外部 review 链接。应用由已有 Basic Memory MCP `bm_read`、CAS 写入和回读，或既有 skill 源仓库的显式变更流程承担。ATO 只记 receipt 和 hash，不维护第二份知识仓库。补充 prompt 建议作为未来任务允许的材料或人工认可的 skill 文档，子角色建议作为可读模板，真正 DAG placement/spec/授权由下一次显式提交冻结。项目 Markdown 仅供参考，永不自动安装、import、启用可执行 hook，已安装 skill 更改仍走原权限。初期纯人工候选成本低，适配 CAS 与异步回执为中等维护成本。照搬自动 refine 包含不可独立验证的效果、全局污染与跨真源提交风险。 [现行参考证据](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/evidence.py) · [本地请求回执](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/request_journal.py) · [参考 refine 写入](https://github.com/PrimeIntellect-ai/prime-agent/blob/546aacfa3ed50e89bea6bd535909b74f2eb2d189/crates/pa-core/src/session_engine/refine.rs#L684)

| 实体 | 字段、存续和冲突约束 |
| --- | --- |
| `improvement_candidate@1` | `candidate_id, source_task/run/product/receipts, scope, source_project, target_kind/target_ref, applicability_version, baseline_checksum, proposal_sha256, reason, expected_outcome, owner/principal, created_at, supersedes`。candidate 按 `target + baseline + proposal hash` 去重，authority 先落只是提案的事件。评估记录 `evaluation_receipt_id, evaluator, applicable_evidence_refs, regression_plan_ref, verdict`，核实证据已通过对应 gate、去除隐私凭据且不改变权限/验收。评估结果与候选版本绑定 |
| `improvement_change_receipt@1` | 键 `(target_ref,candidate_id, version, action, authorized_request)`；保存 `approval_ref, actor, state, before_ref/hash, after_ref/hash, store_receipt_id, rollback_of, observed_at`。先持久 intent，拥有目标 scope 写权限的人批准后用 CAS 比对 baseline，写入后回读输出 hash，再标 applied。对同目标的新候选使用该结果的 hash 作为预期基线，适用版本或 scope 改变须重新评估 |
| 回滚 | 新的授权请求和 reverse receipt，读取当前目标并要求其等于原 `after_hash` 才恢复 `before_ref`（删除也须 CAS 或有版本化审计）。并行编辑、旧批准、同名不同路径、远端不可用或服务未支持删除 CAS 时保留 conflict/unavailable。审计记录引用原始 receipt，保留被替代关系。受失效或回滚影响的后续任务通过新授权选用材料，历史冻结任务仍可核对当时内容和 hash |

状态为 `proposed → evaluated → approved → applying → applied`，旁路为 `rejected/conflict/unknown` 和独立 `rollback_requested → rolled_back`。跨服务无分布式事务，写入回执未知时优先对账。仅 hash 相同无法证明是哪次外部写，须核对服务操作标识或由人处置；绝不盲重试覆盖并行写。候选正文按外部真源保留时间和权限，ATO 的证据引用不得泄露全局偏好。默认 project scope、人工逐项确认、global 需要独立的明确授权，低权限 controller 只可读与提交候选。任意形式的写入均不静默改变冻结 objective、spec/标准或全局人设。
