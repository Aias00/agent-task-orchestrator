# 增量契约与实现落点

[返回设计总览](../pentagi-reference-design.md)。以下是拟议契约。字段名、section 和开关须在实现包内冻结。源码证据及当前 ATO 基线见[固定源码调用链](source.md)。

## 1. P0 关联原生与宿主活动

**场景。** 父任务等一个异地子任务。现场有使用量和心跳，但操作员需要分辨「正在调用工具」「工具已经回应」「原生 turn 已终止」「宿主检查尚未运行」。批处理和不同 provider 的信号来源不同，节点失联时只能看到上次状态。

**最小实现。** 从 `WorkerRequest` 增加可选类型化活动回调，由 executor 持有写入权限。Codex opt-in 的 `Session.receive` 已校验 thread/turn，可以对本机确认的、具稳定 item ID 和状态语义的通知做 allowlist 转译。协议版本和能力列表须先核对，其中没有原生子 Agent 信号时返回 `unsupported`。batch 投影已有 `worker_dispatch_open`、`worker_finished` 等边界。进程身份、观测、输入投递、检查、review 和 accept 用已有记录联结。仅宿主拥有以其执行权限发起并可独立取证的操作。模型文字、通用 JSON 输出和日志模式匹配最多为 `model_claim`，不写原生证据。[adapter 契约][ato-base] · [原生会话][ato-native] · [executor][ato-exec] · [证据路由][ato-iface]

| 契约 | 字段及权威 |
| --- | --- |
| 活动事件 v1 | `event_id`、`event_version`、`task_id`、`run_id`、`attempt`、`parent_id?`、`generation?`、`control_epoch?`、`node_id?`、`source_family`、`adapter_version?`、`source_instance`、`source_seq?`、`observed_at`、`recorded_at`、`kind`、`phase`、`state`、`object_id?`、`parent_object_id?`、`receipt_ref?`、`reason_code?`、`redaction_version`、`truncated`。source 和身份由宿主/节点填充，在已有 task/repo/owner 绑定中查，不接受客户输入 |
| 稳定身份 | 原生对象 ID 为版本化摘要，按本 Run、attempt、adapter、thread/turn 和原生 item ID 取域；phase 的 `event_id` 再加相位和原生序号或固定终态标签。老事件用 `(execution_site, public_task_id, run_id, row_id)` 生成视图 ID，原历史不修改。重复 ID 相同规范内容归并，时间戳等接收元数据不参加内容比较 |
| 能力/页面 | `capability=declared/supported/unsupported/unknown`、`source_site`、`source_observed_at`、`completeness=bounded/gap/unknown`、`items`、`next_activity_cursor`、`has_more`、`scope`。断联显示 stale 和 `node_unavailable`，与空结果分开。游标锚定 task、generation 选择、执行位点及过滤器，使用该仓储的行序；接受游标前重查 principal/repo 和绑定 |

落盘使用 SQLite `events` 中的新版本 kind，控制器以现有 evidence RPC 读节点，同一事件只存于所属执行位点。控制器的事件保留在其现有账本。父视图先显示每个 child/final 及当前 run 的摘要，完整页面要求选定 task 或 node 来源，避免伪造跨站总顺序。跨传输页的原子边界是单 source 快照。新增类型化活动用限定 kind 的唯一索引与短事务写入；若 SQLite 兼容或旧消费路径允许读取旧格式，则只读投影可以先交付，写入扩展另启。路由继续用 `workflows.interfaces.evidence_operation`、local service 与 cluster service/node evidence 通道。拟议 CLI 为 `ato project evidence TASK --section activity`，REST 是现有 `GET /api/v1/tasks/{task_id}/evidence?section=activity` 的扩展，MCP 是 `ato_evidence` 的同字段扩展。cluster CLI 同 section，cluster API 保留已有服务前缀。拟议 CLI 分页参数使用 `--activity-cursor TOKEN`。REST/MCP 对应传 `activity_cursor`，现有其他 section 的整数 `cursor` 继续沿用。以首读时的 SQLite 行 ID 上界冻结分页，游标编码 `v, scope_digest, after_row_id, through_row_id`。scope digest 由已认证 principal 和 repo/task/source/generation/过滤器计算，变更后拒绝旧游标。游标只提供读取定位，每次仍独立鉴权。读完后省略游标开新页，按 event ID 去重；若以后需要增量轮询可复用同源水位。所有新行为均待实现。

**状态、重复与异常。** 活动对象可先收到 terminal 再收到 started，保存两条观察并按原生顺序或相位折叠，late start 不降级 terminal。重复相同事件返回原引用。相同 ID 不同内容记录有限 `evidence_conflict`，不覆盖证词。缺 start 可显示 `start_unknown`，只有模型输出或传输断开时终态仍 unknown。可信终态和 process cleanup 各有回执。代次不同的记录仅属于原 generation，同一 ID 不跨 run 复用。活动终态从不触发 `Store.settle_owned_run` 或 `Engine.tick` 的产品转换。只有已持久控制、拥有当前执行者与真终态的原有路径才结算。

**背压与维护。** v1 禁止保存或返回原始 prompt、思考、终端、环境/命令参数、路径与凭据。摘要字段用 allowlist、长度限制及既有脱敏；可以引用已授权的 product/check/receipt，而非复制其正文。建议每事件 2 KiB，每 attempt 最多 256 条明细且保留缺口标记，页面沿用 evidence 参数上限 20 条并设 64 KiB 上限，以先命中上限为准。事件写入用独立于控制结算的短预算，耗尽后降到计数/缺口。在落盘失败、进程突然丢失而无缺口时，把该源可证范围标 unknown。仅新增非权威明细建议默认保留 30 天且只清理已结算、无未决依赖的 run。到期由明确维护操作按 run 回收，留一条版本化边界记录 `retained_through_cursor`、已删除区间、数量、source 完整性和关闭标记。关闭后拒收该 attempt 的迟到细节，避免密集 tombstone，必要时保留有冲突的原证据。过期 cursor 返回 gap 与可用起点，不悄悄从空白继续。现有事件、判决和审计历史遵守原保留策略。原生事件丢失、超限或出口关闭不得阻塞 STOP、结算和通知。v1 只有 pull，不加订阅队列、OTLP exporter 或高基数统计标签。若未来需要指标，只用角色、adapter、reason 等低基数维度，并在落盘前脱敏、设队列上限、计数丢弃。成本集中在 adapter schema 演进、兼容页和证据完整性治理。

**例子。** 某 child 的 `tool/finished` 带 `run=r7, attempt=1, generation=3, object_id=sha256:…`，来源为已配对的原生通知。同页可返回 `completeness=bounded, source_site=node-b, has_more=false`。此时依赖子节点仍等待 `Engine` 判定上述 child 的 product、宿主 check、review 和手工项。独立的 `turn/completed`、`checks_finished` 和 acceptance event 为后续不同信号。

## 2. P1 监督建议、上下文与材料证据

**场景。** Worker 等待应用构建间歇地产生进展，原生运行时连续多次调用同名工具。控制者希望看到「建议验证上次产物是否变化」以及证据来源。另一位人刚补了接口约束，旧建议和旧计划需要过期，不能覆盖冻结验收。

**建议状态和权限。** 在 [Watchdog][ato-watchdog] 的观测结果和 [状态解释][ato-status] 上扩展一个只读建议视图。默认先用规则生成。可选模型建议由已授权的会话或用户提交，以现有有界材料记录或手工确认路径处理，不在 Observer 内启动模型。触发依据可包括数次已结算的重复失败指纹、明确缺失而必须由宿主提供的检查回执，或用户手动请求复核。原生工具计数只加提示，静默、长耗时、旧 snapshot 和失联单独不触发建议控制。充分间隔内的同一指纹只记录一次；真实新证据、generation 或输入变化才产生后续建议。

- v1 建议记录 `proposal_id`、`version`、`task_id`、`run_id`、`generation?`、`control_epoch?`、`task_revision`、`spec_sha256`、`input_revision`、`input_sha256`、`product_id?`、`source=rule/model/human`、`rule_or_model_version`、`evidence_refs[]`、枚举 `action_kind`、`observed_at`、`expires_at`、`author`。稳定主键取任务、Run、generation、观察绑定和规则指纹，模型/人工提议使用由已有 request journal 绑定的请求 ID。只允许 `inspect`、`clarify`、`propose_recheck`、`propose_child_rebuild` 等有限建议。
- 建议记录可由 `watchdog_alerts` 投影为 `proposed`，显式材料附上建议引用时落 `acknowledged` 收据；换代、输入或产物变化、过期计算为 `stale`，拒绝可存为带 actor 的 `dismissed`。任何控制效果须由现有 `input-add`、answer、recover、resume、recheck 或 child rebuild 入口单独获得授权。用户仅查看建议没有效果。若以后需要应用关联，同事务中对照建议快照后记录现有控制请求 ID，原重复请求回放原收据。未知节点与 STOP 下能读建议，不能以建议清理或恢复。模型提出新工作项、依赖变更或扩权时，走另行确认和新 spec。单个建议正文建议不超过 2 KiB，只给证据定位。过期后的建议明细可以用活动保留策略清理，已被引用的决定和回执保留。
- 备选是用统计阈值调用多模型 supervisor 并直接改计划。它依赖 SDK 工具明细、会给轮询带来误判、还引入隐式运行和授责。v1 选择只读建议与已有确定性重复失败和返工路径，禁用自动终止、自动切换 provider 和自动申请权限。已授权的用户澄清进入原 question/answer 路线。维护成本在于规则版本、去重和解释是否仍对齐当前视图。

**材料与上下文。** 利用 [task_material.freeze/offer][ato-material] 和 [runtime_handoff.build][ato-handoff]，保留完整目标、scope、授权、spec/acceptance/hash、依赖摘要与清晰的 host/worker 责任。只对可重取的历史日志或人工建议生成摘要。对新增来源信息可写对应材料事件与 handoff 附件，v1 字段为 `material_id/revision`、`schema_version`、`scope=task/child/parent_controller/final`、`owner_task`、`source_kind`、`source_ref`、`source_version`、`actor`、`content_sha256`、`summary_sha256?`、`source_refs[]`、`created_at`。沿用现有长度、路径和 commit 引用规则。引用由已授权者提交，投递时只解析该任务 repo/scope 可读的对象，版本或 hash 不匹配即留 pending 或 stale。parent material 仅控制者可见，不继承给跨节点 child；投递失败时不自动补材料正文或出站检索。

数据流是 `stored → frozen snapshot → offered → optional runtime_ack → covered by verified product`。ACK 或 prompt 哈希无法证明模型理解。原生实时输入继续使用现有 `Delivery` 的 run/thread/turn/revision/epoch 校验和不明投递人工调和，批处理下次 Run 才能带新输入。covered 只从选中快照加独立结算取得。晚到材料阻塞旧产品完成时走原 INPUT_PENDING。落盘与幂等仍使用 `input_add` 的 actor、请求键、ordered revision 和快照 digest。同 digest 的引用可在同次 handoff 折叠，旧输入历史仍保留。并发 append 串行分配 revision，过期 snapshot/offer 归原绑定。后续 Run 载入完整合同和更新的材料，旧 handoff 诊断只作参考。备选是直接压缩授权或自动把全部历史导入 prompt，前者会丢掉任务边界，后者不易过滤来源并可能暴露私密资料。维护成本为复用现有渲染、摘要引用和 payload 上限。

## 3. P1 可核验的执行环境与清理

**场景。** 同一工作在 macOS 宿主与 Linux 节点之间有不同 sandbox 后端，独立检查会需要临时目录。控制者应区分「节点声明支持」「本次实际使用的执行边界」「进程和附属对象是否已回收」。宿主检查允许范围来自冻结授权。

**落点。** v1 扩展 [adapters/sandbox.py][ato-sandbox] 的有效执行信息、[runtime_control][ato-control] 的身份见证和 [executor][ato-exec] 的 dispatch/STOP，定位 `process.stop_owned_group` 与现有 node journal。先支持 adapter 自己能证明的沙箱及 PID/启动身份。本地和 cluster 都在实际执行节点完成检查。用现有 policy 计算 `required ∩ node_allowed ∩ adapter_enforceable`，缺任一必要能力时在派发前给结构化拒绝，STOP 或 drain 后不可新建。只看 receipt 亦不能从 `deployment declared` 推为 `verified effective`。原生 tool 级授权只在有可信 runtime 强制接口时才能声明支持。batch 无此证明时仅有外层 sandbox 和 ATO 自己拥有的 tool/check 治理。

- v1 资源回执 `resource_id, receipt_version, task_id, run_id, attempt, generation?, control_epoch?, node_id, owner_pid_birth_ref, adapter_id/version, policy_sha256, cap_applied[], kind, state, observed_at, effect_evidence_ref?, disposition?`。 `resource_id` 按 owner、attempt、资源 kind/ordinal 和 dispatch intent 生成，宿主外部真实对象 ID 用受控引用关联。只公开枚举和已脱敏摘要。运行进程沿用原字段，短边界内用现有 event 持久 `prepared → active → cleanup_requested → released`，临界点缺对证时为 `unknown`，只有证明未启动可给 `denied`。准备与实际创建之间保留 durable intent，清理按相同身份做，回执以 resource ID 加相位及 owner version 去重。
- 若未来需要临时容器等受管资源，先把资源管理限制在已有执行位点的可信管理者，不提供 Docker socket 给 worker，也不让用户或工具参数传入任意 daemon/挂载。资源 owner 的稳定 ID 与节点能力声明分别留证。已授权策略可列出可写根、只读输入、网络模式、凭据类别及资源限额；凭据内容只在许可边界内获取。超出能力显式拒绝。未知所有权对象不由名字猜测，不借节点切换接管外部资源。后续实现若增加 broker、受管 image 或短租期资源，另行冻结配置并验证实际隔离。短通信/锁/清理时限依旧有界，资源 lease 或陈旧心跳不得变成任务 wall-clock kill。
- 当响应丢失，先读同 node journal 与 OS/可信管理者身份。在执行、效果或资源清理不可确认时，保持原占用。重复 STOP 只核对和清理匹配的最新身份。稳定的已释放收据可以重读，旧 epoch 的清理结果保留为历史且不可解除新资源的占用。最终 recover 必须用原操作者证据入口，记录不确定效果文件哈希和 actor，显式 resume 另发请求。未结回执与其证据保留至 reconciliation 后按原历史策略归档。
- 备选是统一引入 Docker 并在启动时向所有 worker 提供 daemon。它新增权限、异构节点交付与回收成本，还无法覆盖外部 CLI 的每个内部操作。推荐先把安全能力证明和生命周期回执做到已有隔离路径。v1 若无可持久标识的外部资源需求，保留进程回执即可。维护主要是 adapter 能力表、隔离声明可信度及收据校验。

## 4. P2 检查证据适用性与经验更新

**场景。** 同父任务一项检查在上一轮已过，重建时只有文档路径变化，控制者想知道是否还需执行。执行过的步骤可能可当经验召回，但另一 repo、不同依赖和新的材料都会改变结果。参考中向量命中和报告结果只支持检索线索。

**检查证据。** 先给现有 `evidence.criterion_evidence`、`product.run_checks` 和 `joint_review.approval_blocker` 扩展适用性字段，与现有 `checks-only` 复用完全相同的产物/有效 reviewer 绑定。通用 command/人工验收默认保持当前门禁，重跑是保守默认。v1 可记录 `applicability=exact/stale/unknown` 用于诊断，只有以后单独授权的、可证明封闭且确定的检查，才考虑现 Run 校验后写出**引用旧证据的当前收据**。

- v1 `check_binding` 以 criterion receipt ID 为主键，含 `version`、`spec_sha256`、`criterion_id`、`check_definition_sha256`、`code_scope_sha256`、`product_id`、`base_commit`、`input_revision/input_sha256`、`dependency_manifest_sha256`、`environment_sha256`、`execution_site/profile_sha256`、`run_id/attempt/generation`、`producer`、`evidence_sha256`。环境 hash 由可信执行端对 allowlist 中工具链/平台/镜像与配置版本产出，只记凭据版本/存在性等非秘密元数据，无法可靠证明则 unknown。检查前冻结以上快照，执行后在原 check round 事务核验产品未被改写再落盘。旧回执缺字段保留原判断，新增适用性 unknown。数据留在现有 receipt 或同事务事件。
- 默认任何 repo/path 基准、代码 tree 或未跟踪文件、product/base、spec/criterion 命令与 cwd、输入 revision/hash、环境/隔离 profile、依赖 (含锁文件、生成物、外部服务或数据)、执行站点变化，都不能沿用旧 passed。即使跨 commit tree 视觉相同也需现有绑定或新的可证明规则。只读诊断可展示近似相关性并写明哪些维度缺证。批准跨代次/站点复用前，还需完整绑定相等、检查无副作用、有确定性和覆盖证明、确认 source receipt 未失效，并由当前宿主在 STOP/owner/version 栅栏中按目标 run/criterion/revision 幂等写入。review/human accept 独立校验。artifact 和旧原始收据不改写；引用链存在时保留源记录，无法解析来源就重新检查。证据定义改版或产品变化使当前引用 stale，旧证据仍可审计。
- 简化选择是先只展示适用性和已有重复检查成本。自动 cache 需依赖封闭证明、平台一致性和保留机制，成本较高。无用户可观测收益时停在诊断，不把自动复用做成调度器必备能力。[证据][ato-evidence] · [检查和产物][ato-product] · [审阅有效性][ato-review]

**经验与 skills。** 复用已有 Basic Memory/skills，ATO 仅通过已有材料/回执保存引用。候选记录 `candidate_id,v,source_task/run/product/receipt_ids,project/scope,applicable_versions,content_sha256,expected_checksum,owner,created_at,evaluation_ref,approval_ref,rollback_ref`，候选 ID 绑定来源任务和内容哈希。候选测试或人工审查由后续有权任务完成，形成 `candidate → evaluated → approved → applied`。需要共享写入时先核对同主题最新正文/版本、评估证据、授权 scope、旧校验和、写入结果与回读，新旧不一致即 conflict，保留证据并由有权人合并评估。MCP 写或改用其 `expected_checksum`，错误或回执丢失先回读；一致才记 applied。技能文件通过明确的工程写权限和文件 hash CAS 管理，installed skills 属独立权限。回滚也查当前 hash，保留双向版本关系，用批准的旧内容生成新版本，`rolled_back` 带审批和回读证据。投递给新任务前查来源、范围和适用版本，以新的任务材料引用；默认不自动改全局偏好、不改变冻结标准、不按相似检索结果跨 scope 采纳。未采纳候选可标过期并按项目保留策略归档，已应用、拒绝及回滚记录保留，正文撤销遵守已有记忆授权。备选的 pgvector/Graphiti 会增加 storage 和同步治理，亦没有可信验收语义。这里的成本集中在评估人和 CAS 冲突处理。

[ato-base]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/adapters/base.py
[ato-native]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/adapters/codex_app_server.py#L108-L158
[ato-exec]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/executor.py
[ato-iface]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/interfaces.py
[ato-watchdog]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/watchdog.py#L429
[ato-status]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_status.py#L44
[ato-material]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_material.py
[ato-handoff]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_handoff.py
[ato-sandbox]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/adapters/sandbox.py
[ato-control]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_control.py
[ato-evidence]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/evidence.py
[ato-product]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/product.py
[ato-review]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/joint_review.py
