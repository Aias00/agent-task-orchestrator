# ATO 增量参考设计

[返回总览](../qwenpaw-reference-design.md) · [QwenPaw 源码调用链](source-trace.md) · [实施与验收](rollout.md)

## 1. 固定基线和权威归属

ATO 以 `d5f8b8f21072a46405f7778ddc0be8b6d7431cb7` 为准。下表是该提交的静态源码结论。正在运行的控制器、节点、Observer 和 provider 版本需要现场单独确认。

| 环节 | 基线调用链与权威 |
| --- | --- |
| 准入和去重 | CLI 与 REST/MCP 共用本地 application、任务参数和 spec 规范化。服务做 principal/repository 授权，本地请求日志按 principal/key/参数摘要回放，未决返回 `REQUEST_UNRESOLVED`。父子选目标和调用复用 workflow interfaces，集群 authority 拥有请求和命令。已冻结的 spec、授权、base、验收和 placement 是控制依据。 [local_application.submit/control](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/local_application.py) · [Service.call](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/server/service.py#L62) · [normalize_spec_document](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/spec.py#L772) · [Journal.perform](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/request_journal.py#L62) |
| 派发、确认与隔离 | `Engine._reconcile_execution`、`_dispatch_pending`、`_settle` 驱动同一 DAG，固定子代次和产物授权后才推进依赖。execution node 的任务锁、命令 journal、PID + 启动身份、租约/epoch和 generation 拦住迟到效果。工作副本是独立 Git worktree，reviewer 以只读机制和 mutation tripwire 独立验证。cluster artifact bundle 的权限、摘要和导入仍由既有接口负责。 [Engine](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/engine.py#L118) · [cluster Authority.fence](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/cluster/store.py#L476) · [Node.reconcile](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/cluster/node.py#L331) · [Node journal](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/cluster/journal.py) · [reviewer](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/reviewer.py) · [cluster artifacts](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/cluster/artifacts.py) |
| 输入和回执 | `task_material.freeze` 固定每次 run 的输入 revision/digest。cluster authority 先存输入，执行节点同步，run grant 绑定当前 epoch/代次。`Delivery.event` 校验 owner 和 inputs 后先存 offer，再由原生适配器 steer。默认 batch，显式选择 app-server 时新建 ephemeral thread，匹配 thread/turn 的终态才是原生可信终态。运行时 ack 与 `covered_revision` 分开。父级 pull 回执随 DAG checkpoint 落盘，消费者单调 ack。未覆盖输入能挡住完成和子产物发布。 [task_material](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/task_material.py#L131) · [runtime_live.Delivery](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_live.py#L68) · [app-server work/steer/interrupt](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/adapters/codex_app_server.py#L244) · [collaboration.read_receipts/acknowledge](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/collaboration.py#L101) |
| 异常恢复与通知 | worker/check/review 在不可逆边界前留 durable intent。unknown 留原 run 和容量。人工按 run、token、证据 SHA-256 调和后才可以独立 resume。Observer 采样和投递在执行宿主侧。`dispatch_pending` 仅对父任务完成和 watchdog 进入 claim/begin durable 分支，普通通知仍用旧 sender/result 分支。发送目标绑定原生来源。AGY/无已知目标能显示 `unsupported`，父子 pull 路由独立。 [runtime_failure](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_failure.py#L92) · [runtime_recovery.record](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_recovery.py#L23) · [process.stop_owned_group](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/process.py#L197) · [observer.dispatch_pending](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/observer.py#L18) |
| 结算与验收 | `executor._execute_claimed_run` 把 worker result 接到宿主检查、产物、独立 review 和 manual acceptance。check 收据按 criterion/run/attempt/product/base 使用，review 的复用还要求产物及有效配置和完整收据。人工 accept 复核当前产物、人工项和附件。模型声称完成、DAG 节点完成和父任务最终验收各有记录。 [executor](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L365) · [criterion_evidence](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/evidence.py#L25) · [joint_review.approval_blocker](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/joint_review.py#L298) · [product.validate_acceptance](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/product.py#L337) |

现行约束及交叉核对可读 [可靠性五项](../runtime-reliability.md)、[observer_only](../observer-execution-policy.md)、[输入与回执](../task-collaboration.md)、[父子](../parent-child-tasks.md)、[集群](../distributed-control.md)、[审阅](../joint-review.md)、[证据](../architecture.md#verification-evidence) 和 [业务瘦身](../business-slimming-implementation.md)。瘦身历史里描述的旧 deadline 按 observer_only 的固定基线解释。宿主交接 [9ffb100](https://github.com/Aias00/agent-task-orchestrator/commit/9ffb100f1f9ed9a80b9b3b5e03991f70bedaeb8d) 是独立未合入分支，本设计没有用该分支的 recheck 产品参数或结算接口。共享记忆 `observer-execution-policy-20261129` 和 `host-validation-handoff-20261129` 用于核对合入和现场边界，上表行为以源码为准。

## 2. 共用契约

- 写入在既有 task service 做 actor、repo 和 scope 校验，再走 journal/CAS。CLI、REST、MCP 使用同一参数与错误语义。REST 写请求用现有 `Idempotency-Key`，MCP 用 `request_id`，CLI 有远程写权限时走同一 authority。key 重复且语义相同回旧 receipt，参数不同报冲突。缓存 receipt 查询须重新授权。读模型的数据携带来源、采样时间和绑定，旧快照保留历史含义。
- 身份绑定以 `task_id, spec_sha256, run_id, attempt, generation?, epoch?, execution_node_id?` 为最小集合。输入再带 `input_id, revision, input_sha256`。发布和验收再带 `product_id, base_commit`。通知另加 origin binding。节点短租约过期能阻挡新副作用。失联和过期不会证明旧进程终止，也不会释放 unknown 容量。STOP 先持久生效，旧 owner 结果可作诊断，不能授权开始或发布。清理按 PID 与启动身份等现有进程组 witness。
- task 状态、执行观测、输入存储/offer/运行时 ack、模型输出或工具事件、可信终态、宿主检查、review verdict、人工 accept、通知投递分别采用原来的权威与字段。建议 status/evidence 的投影每项提供 `source, observed_at, binding, state, reason_code, receipt_id?`，未知给 null/unknown。外部日志只作有界诊断，模型内部子 agent 仅为 adapter 范围观测。DAG 子任务只能经有授权的 task spec/准入、依赖和冻结 placement 创建。
- ATO 不设 worker、review、host check 或原生 turn 的执行 wall-clock。Observer 延用周期观察。静默、RPC 失败、PID 存活均不能证明进度或结果。握手/steer/锁/租约、STOP grace 和身份核验后的清理沿用短操作边界。P1/P2 任一开关禁用后，只停止新的可选写入或投影，不取消仍在跑的工作。

## 3. P0 共享状态视图，P1 补齐原生通知的投递不确定性

**场景。** 同一任务材料可从任务 API 写入，可在原生 turn 接收，也会产生问询或完成通知。断连时操作者需要从同一任务看见是未送达、已持久存储、runtime 已收到、运行仍未知、等待人工，还是完成后通知未知。基线已有绝大部分证据，具体缺口是普通通知仍有发送与记账之间的窗口，以及调用者需要跨视图复核证据。

**最小方案。** P0 静态定义公共只读字段，将 `executor.task_status_view`、`task_material.*progress`、`runtime_live.progress`、`workflows/interfaces.py` 和 `ato/projections.py` 的已有字段按来源投影。run owner/epoch 只取对应节点提供的当前观测。服务失联返回 `node_unreachable` 加最后见证。父级继续现有 `receipts/ack`。不新增 cursor、topic、channel ingress 或聊天队列。P1a 在 `observer.dispatch_pending`、`Store.claim_notification_delivery/begin_notification_delivery` 和 `codex_notify.send_queue_notice` 将既有安全协议扩至新建的普通原生通知。保留 repo mute、问询是否仍开启的判断和原有去重策略，完成只提示一次，普通进展默认静默。普通通知只展示必要信息，从 task ID 按权读取细节。

以下为 P0 的**建议状态投影**。现有查询入口是 `ato status`、`ato_status`、`GET /api/v1/tasks/{task_id}`。示例仅展示用于比较来源的字段，响应继续使用已有的授权、分页、run 和 task 绑定。

```json
{
  "input": {"source": "task_authority", "stored_revision": 3, "snapshot_revision": 2,
            "runtime_acknowledged_revision": 3, "covered_revision": 2},
  "execution": {"source": "execution_node", "run_id": "run-example", "state": "unknown",
                "reason_code": "NODE_UNREACHABLE", "observed_at": null},
  "delivery": {"source": "observer_outbox", "notice_id": "notice-example",
               "state": "unknown", "receipt_id": null}
}
```

当前 `begin_notification_delivery` 会移除临时 claim token，结果更新也无 state/attempt CAS。P1a 应在同一事务保存一个与 notice 绑定的 `attempt_id`（可取 claim token 的哈希），结算比较 `notice_id + attempt_id + origin_binding_sha256 + state=unknown`，重复结算同一回执按幂等处理。发送端现有严格 stdout 解析可证明返回的原生队列 ID/目标，但零退出无 ID 的分支仍缺回执。只有实际发送持有者可提交该次结果。若后续需要人工核实，由经授权的 operator 留 evidence locator/hash，队列侧没有 attempt 绑定时只加审计记录，不能构造 `sent`。local 与 cluster 执行宿主只在原有 outbox 及 origin owner 范围内投递。cluster controller 通过既有读取接口查询执行节点见证，父级继续按 DAG 回执推进。 [Store claim/begin/update](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/store.py#L1503) · [send_queue_notice](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/codex_notify.py#L76)

**建议字段与状态。** 在既有通知记录加可选 `delivery_protocol=2`、`origin_binding_sha256`、`binding_version`，结果使用既有 `receipt_id`，新增 receipt witness **仅在** sender 有可核对的目标与队列回执时保存。业务去重继续使用现有 notice id/dedupe_key。绑定摘要涵盖目标类型、规范化目标标识、task/repo scope 与已验证 origin 的身份来源。输出只给摘要。目标变更由授权方新建独立有审计的绑定。旧记录保留历史。业务事务落 notice `pending`，执行宿主领取 `claimed` 加 token/claim expiry。校验目标权限与 binding、当前问询/完成状态后 CAS 到 `unknown` 并记 `send_started_at`，事务提交后才出网。发送前确定未调用可记 `unsupported/muted/cancelled` 或按已有退避重新领取。验证同一 token、绑定与本次 receipt 后 `sent`。超过领取期限只允许重新领尚未过 send 边界的记录。超时、重启、回执缺失、回执不符继续 `unknown`。与该次 claim 匹配的迟来可信回执可补记历史，不能覆盖新目标的记录或任务结算。区分“队列接受”和人的已读/同意。重复读取或通知补记不触发再次送出，unknown 记录及其 dedupe 保留到任务审计清理，过期旧记录只读留存且不补投。没有可核实队列 receipt 的 origin 继续使用已有 pull/inbox 或报告 unsupported/unknown。

**取舍。** 直接用 Channel Manager 统一推送将新增身份映射、外部凭据、限流、发送状态与干扰面。广播重试会把未知变成双发。P0 是低成本只读投影。P1 是中等成本 outbox 版本兼容和故障演练，复用已有 store 与 observer，追加每条通知的一次事务和小量索引/摘要。若 sender 来源无法验证，保留现有读路径，首次版本不接外部频道。

## 4. P1 可复用的交接索引与材料来源

**场景。** 实施者在新 run 开始时要知道上一轮做了什么、哪些输入已经被哪件产物覆盖、哪些外部副作用待核实。长日志压缩可能丢目标、授权、验收或把旧修复建议误当事实。ATO 已有 `runtime_handoff.build` 及 `task_material`，改进重点是引用可验和适用性。

**最小方案。** 在 `task_material.validate_material/append/freeze` 的现有路径中，可选保存版本化来源描述。在 `runtime_handoff.build` 的现有 facts 内投影有界的 `refs`，原始材料按现有授权读取。在 `executor` 的启动、显式 resume、既有 repair 路径仍拼接完整冻结目标、范围、授权和每条冻结验收，然后拼接有界交接事实与选定输入。优先确定性摘录，空间不足时删低优先级事实预览并保留缺失/截断标记和定位指针。冻结契约仅按任务既有 admission 限额，完整传入是前提。超出 adapter 能力则留结构化诊断，等待已授权处置。上轮模型文本保留独立来源、摘要和 untrusted 标记，禁止从中推导已执行、已批准或已验收。provider 会话继续视为该 run 中的运行时材料。ATO app-server 继续 fresh ephemeral，保留 thread/turn 与 run 的绑定核对。

**建议契约。** 以下为建议的已有 `input-add` 请求扩展和状态投影，现有命令只有本任务基线载明的字段。

```json
{
  "request_id": "attach-design-17",
  "task_id": "task-example",
  "source": {
    "version": 1, "kind": "repository_document",
    "scope": "task", "locator": "docs/design.md",
    "source_revision": "<full commit>", "sha256": "<content SHA-256>"
  }
}
```

现有文本或路径材料仍必需按既有格式提供。`source` 仅描述其来历。owner 为原 task authority，从 actor 和该 task 的 repo binding 生成规范化 `input_id`、revision 和 digest。客户端来源声明先标 `declared`。只允许规范化仓库内相对路径/固定 commit，或本仓库 owner 明确授权的跨 source 引用。admission 只存 descriptor，不读/抓取。消费时通过既有只读仓库路径、以同一任务 scope 解析固定对象并校验 hash。可验证的宿主见证记录 `verified_source`，其余按 `unresolved_source` 或 `source_mismatch` 展示原因。模型输出的核验只记为声明，远程引用按原有授权由执行节点核对。建议可选 `supersedes_input_id` 须属于同 scope 及更早 revision，CAS 检查它仍为头版本，旧 revision 可查、标 `superseded`，绝不删除或重排。并发由原 append 权威序列化，跨节点只从 authority 同步，失序 snapshot 拒绝。迟来的 ack 只更新匹配 offer。

交接事实的 `handoff_version=1`，`handoff_id=sha256(canonical(binding, facts_sha256, version))`，绑定当前 spec/run/input、base、HEAD、必要的 worktree/product 摘要，在原有启动选材和 offered 边界记录小型 receipt，记录选中的引用 ID/hash 和是否截断。前一轮 scheduler model log 可指向但不复制。时间戳单列不影响内容 digest，实际 attempt 不共享同一发送 receipt。旧 run 没有此 receipt 显示 unknown。可丢临时预览缓存，保留既有选材记录、所引用证据的摘要定位和历史 hash。冻结 spec、任务材料与历史由既有 task/仓库留存规则负责。

**证据复用。** check、review 和人工验收继续由基线 oracle 判定。相同 product/base、冻结 criterion/spec、相同输入 digest、命令/容器或工具链/环境指纹、repo/scope、node policy 及有效 review 配置/独立审阅持有者，才值得提呈前次证据作**候选**。P1 完成条件仍按既有 receipt/程序重验。环境指纹缺失、代码/基准/任一适用输入或验收变动、产物丢失或恢复后歧义、权限撤回、节点 capability/工具版本改变或已 supersede 时，只能引用为历史。即使工作树内容相同，跨 commit/环境也不复制 `passed`。独立 check 或新的匹配证据仍有 owner。不得把新旧摘要悄悄相等化。

**失败和成本。** 引用损坏、摘要缺失、跨 scope 或缓存失效时，给原材料可见范围内的确定诊断，引导读取权威。有待核实外部操作时保持 unknown，恢复仍经 STOP/人工 evidence。拒绝自动 transcript 摘要和每轮 workspace checkpoint checkout，前者有推断和数据出境成本，后者与产物绑定、并行工作副本和 STOP 冲突。增量是事件 payload 和读取校验，P1 中等复杂度。默认不做外部抓取或二级索引。同一 repo 需要写 checkpoint 时目前继续用现有 Git worktree、产物和 bundle，回放历史读取固定提交或 diff。

## 5. P2 Adapter 能力声明与决策模型边界

**场景。** 同一任务 API 能接触不同 harness，安装凭据、是否可中断、能否给 runtime ack、provider 认证及是否支持可靠终态是不同事实。操作者要在冻结前获得适配建议并看清无法继续原因。ATO 已经支持原生 Codex opt-in 和多种 adapter。冷启动和授权一致性比切模型的表面可用率重要。

**最小方案。** 在 `ato/adapters/base.py` 为已有适配器补小型静态 descriptor，由 `cluster/node.capabilities`、本地 doctor 与现有 status projection 共用。由已授权 controller 预检，依据任务冻结 runtime/sandbox 与节点报告检查兼容。提交阶段决定 adapter/model，全过程记录配置摘要，低成本模型仅可在独立授权的建议流程评估输入索引、对比候选或写计划。P2 首版采用确定性匹配并显示 reason，provider 实测列 unknown。将来可增加只读 advisor，对应已有 reviewer 也由裁决契约独立配置。模型输出既不能批准工具副作用，也不能填 review verdict 或人工 accept。复杂计划用完整有权源输入重新执行。

建议字段为 `descriptor_version=1, adapter_id, adapter_release, build_sha256, wire_versions, transports, supports_interrupt, supports_live_input, terminal_witness, native_resume_scope, sandbox_profiles, dependency_manifest_sha256, install_state, protocol_state, provider_state, observed_at, boot_identity`。descriptor 的静态部分由随包 adapter owner 发布，执行节点用当前 boot identity 在原 heartbeat 上报告。`provider_state` 无授权探测默认为 unknown。freeze 保留原 spec/hash，无字段的老 spec 通过原模式解释。在新能力要求的调度 admission 持久化选中的 descriptor 摘要和既有 node/run 绑定，CAS 核对 instance、epoch、代次和配置，旧 heartbeat 只作历史。相同 digest 重复心跳更新 freshness，不产生新资源。降级重启后 descriptor 不匹配阻断新派发，已提交 run 保留原解释。节点滚动兼容期仅新要求走新判定。留历史见证，临时心跳继续用原保留周期。断连或已启动后的错误既不自动切模型也不启第二 adapter。只用既有 `safe_to_retry` 在确认未执行且无副作用时按原配置有限重试。

**权衡。** 暂缓把 QwenPaw advisor、Code Mode 合并入 ATO。它们贴近同次消息/工具循环。ATO tooling 和沙箱由 worker adapter 实际控制，拼接一个模型批处理层会增加执行面。维持当前显式 model/adapter 与 host review。若有实测需求，候选 advisor 只见 scope 允许的有界脱敏材料，输出 `proposal_id, spec_sha256, input_sha256, model/config version, candidate, reason, expiry`，仅作为建议，provider 失败时仍可人工决定，关开关不影响现有执行。建议先量化授权失败、能力不匹配和人工配置的实际频度。能力投影低到中等成本，模型引入另有授权、成本和模型输出验证负担，首版不需要调用。

**动态插件备选。** 静态 adapter registry 的增量维护远低于热加载运行时。仅在多团队独立发版且静态注册已成为可量化瓶颈时评估独立进程。包需 pin `plugin_id/version/artifact_sha256/dependency_lock_sha256/wire_range`，签名及 allowlist、最小 capability grant、私有只读安装目录与独立 venv/process、最小环境变量和本地 IPC，网络/仓库/凭据权限由 ATO 矩阵另行授权。启用经操作人先审核来源、依赖和升级兼容，再在一个隔离节点演练。每次运行冻结插件版本，双版本并存到旧 run 包括 unknown 全部对账。撤回从新派发 allowlist 下架，保留旧版本证据。需要 stop 按现有流程操作。共享 site-packages、主进程动态 import、从 manifest 采信权限、全局 hot reload/自动下载均使隔离或重启结算更难，当前延期。插件代码崩溃或握手失败能证明未派发才报告 preflight。跨越 dispatch boundary 后按现有 unknown 处理。

## 6. P3 可审查的经验候选，继续延用 Basic Memory 和 skills

**场景。** 希望下一次分析/修复主动提到已验证经验，但一次合理的 workaround 可能因版本、环境或授权变更而错误迁移到别的任务。QwenPaw 每 agent 工作区加 ReMe 的知识加工启发了采集与分层。ATO 已有用户的 Basic Memory 和 skills。

**最小方案。** 在明确获准管理的 Basic Memory 项目内建候选笔记，同一条目保存有界、脱敏的经验描述、出处和状态，由调用者/审阅者在冻结验收之外评估。有权操作者通过已有 `task_material` 将条目作为材料提供给可追加的新任务，原已验收 task 的权威记录供只读引用。schema v1 候选按 `candidate_id=sha256(project, source_task_id, product_id, sanitized_proposal_hash, scope)` 去重。附 `scope, source_project, source_spec_hash, source_run_id, product_id, base_commit, evidence_refs, observed_at, applicable_versions, environment_fingerprint, expected_note_checksum, owner, status`。初版由 Basic Memory 项目保存候选状态，后续如需 ATO 状态投影，可引用该候选 ID、版本/hash 和应用回执。评估 input/product 适用性时用现有宿主收据，模型日志只提供线索。生命周期为 `candidate → evaluated → approved → applied → reverted`，可另 `rejected|superseded|conflict|apply_unknown`。权威分别为提出者、审查者、授权 owner 和 Basic Memory 的目标 checksum。评估/应用/回滚都有相同候选 ID 与各自 receipt。

应用必须是显式动作。先重新读 `project/scope` 的 note 或已审查的 skill repo 文件及 checksum，持久化 intent 和期望 old/new 内容 hash，再用 Basic Memory MCP CAS 或同等 Git 内容 CAS，回读新 checksum 后确认。并发冲突要重读并重新评估，应用断连先按 target 和 digest 对账，未知不再写。回滚走相反 CAS，仅在当前版本等于该应用的输出版本时成立。若已有后继编辑则保留历史并提交合并候选。保留候选/应用/回滚的受限审计元数据，缓存可在失效后删，重复读取不改变状态。MCP 不可用或 scope 不明确时留在候选。跨项目或全局偏好需要其自己的明确授权，installed skills 也由单独发布流程变更。每次 qualifier 改动都不能改变历史任务的验收、授权或保存的比较口径。

**取舍和成本。** 首版可用既有材料加人工回读，不需要新 ATO 写接口、记忆数据库、自动索引、后台 dream 或技能自更新。成本主要是人工复核。如果大量实际重复，应先度量 CAS 冲突、误匹配和失效成本，再决定是否给现有 evidence/status 加只读投影。缺少证据和适用版本的候选最长只作为建议引用，证据环境变化按 §4 失效。
