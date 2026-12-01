# 父子编排、设备连接与经验提案

[返回主文档](../lobehub-reference-design.md) · [源码对照](baseline.md)

## 解释被冻结的父子编排（P0 状态，P1 预览）

操作员需要回答「B 为什么不跑」「重连后该等、可恢复还是要人工验收」。LobeHub 把层级、外部阻塞、缺失边和环放入可读计划，证明解释可以与执行共用依赖计算。ATO 已在 `Engine._dependencies/_manifest/_reconcile_execution/_dispatch_pending` 强制校验成功产品、输入和代次。扩展只读投影，复用 DAG 算出的条件和 `task_status.explain`，不另造一套可调度判定。LobeHub 的 canceled 规则会绕过 ATO 产品输入契约。不吸收。 [LobeHub 预览与执行入口](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/apps/server/src/services/task/index.ts#L557-L624) · [ATO DAG](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/engine.py#L125)

- **数据流。** `Engine.view/status` 装配一致的冻结 spec 和权威 state 快照，已有 `backend.query` 允许的读取结果另标来源与时间。抽取可复用的纯 gate 判定，处理「STOP / 本执行 ownership → 上游产品/人工项/输入 → 集成事实 → capacity / placement → 可考虑调度」，不改变执行端顺序。展开直接阻塞边，并给每个传递阻塞一条可回读路径。共享根因按 child/generation/reason 去重。通过 `workflows.interfaces.parent_view/child_view` 暴露，必要时带父子收据指针。`collaboration.capture` 仍只为真正状态变化捕获 receipts。
- **状态与例子。** `dependency_explanation` 草案含决策时间、快照 revision 或权威状态 digest、当前或历史标记、child/generation/run、冻结 placement、边引用及 reason。比如 `{"child":"build","generation":3,"dispatchable_now":false,"blocked_by":[{"upstream":"schema","generation":4,"reason":"upstream_manual_required","run_id":"run-u","product_id":"P4","receipt_id":"receipt-u"}],"placement":"node-a","as_of":"2026-11-29T18:10:22Z"}`。稳定原因覆盖未开始、未完成、等待人工或输入、停/失败、产物已失效、上游 unknown、集成冲突、容量已满、节点不可达、版本未确认及父 STOP。无数据返回 unknown。历史 blocked_by 不能伪装实时条件。
- **P1 预览。** 现有 `validate` 继续显示冻结前规范化、图/环校验及 placement。已有任务使用导出的只读 DAG 解释 + 计划层次，标出 current/no-current observation、哪些 artifact 尚未准备好的原因，列出候选动作而不调用 `tick`、`prepare_control`、`reserve`、integration、artifact 写入或 worktree 准备。储存的 DAG 缺失节点或有环按无效状态诊断，不执行该预览。状态读到一半遇到 revision 变化时标 stale 或重读一次，动作实际提交仍走 authority 二次核验。容量预览不排队、不承诺时刻。
- **取舍。** 单纯输出 adjacency 无法解释产品/ownership。实现模拟 scheduler 难与真实 gate 同步。纯判定与权威投影成本集中在现有函数抽取。首版不允许改图、跳过失败边或由 native 子 agent 动态扩展任务，更不根据事件产量判断进展。

## 可选反向连接（后置）

只有跨网设备无法接受入站连接或既有直连运维代价不可接受时才引入。LobeHub 设备主动 WS、认证、断线重连和有界缓冲给出了连接机制。它的 loopback 通用工具隧道扩大可达面，对 ATO 调任务无需要。ATO 目前 `NodeClient.call` 直接连 `NodeService.call`。可在这一个 RPC 边界增加显式配置的 `reverse` 路由，同一节点绑定仍可配置 `direct`，网络底座可选且不绑定 Tailscale。迁移可按节点禁用新模式。短期保留直连的收益最高，把反向方案成本限制在连接鉴权、背压、运维和对账故障。 [LobeHub 客户端](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/packages/device-gateway-client/src/client.ts#L377-L491) · [WS 背压常量](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/packages/device-gateway-client/src/wsTunnel.ts#L64-L109) · [ATO RPC](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/cluster/transport.py#L19)

1. **连接与数据。** 节点主动建立认证加密连接。仅允许注册的 cluster/node 身份，短期凭证需可轮换、可撤销、隔离于任务提示。握手绑定 protocol version、node/cluster、connection incarnation 及声明。重复连接为新 incarnation，旧连接不得响应新的 correlation。复用已有 RPC `operation/arguments/result_envelope`、命令 ID、payload digest、task/run/generation、authority owner/epoch 或 fence、request/correlation id。限定操作与节点权限，拒绝任意 shell、地址转发、WS/HTTP 通用隧道和未经绑定的大文件。产物复用已校验的 manifest/chunk/上限协议，开始可保留现有传输通道。
2. **通道状态。** disconnected → authenticating → reachable → stale/disconnected 是连接状态。租约、当前 Run 和 Observer 可用性各有独立投影。TLS 连接、Node heartbeat、新鲜 PID 见证、有实质产品证据分别展示。只限制握手、队列、短 RPC、消息大小和背压。队列满或网关重启只返回不可达或结果未知。网关路由内存状态可丢失，命令/产物真相仍在 authority/节点 journal。无新调度器、共识或自动 failover 主控。
3. **重复领取与重连。** Postgres 依旧在 `claim/fence` 竞争，同一 command 仍用节点 journal 的稳定意图、锁和 payload 检查。不以新 connection ID 重复发有副作用命令。失联后先 `reconcile` 同一 task/run 和当前 ownership，明确未执行才由现有规则重发同一绑定。新控制器可读取已前代准入的真实事实。旧 fence/旧 generation 无权提交结果或接受/发布产品。迟到结果保留为诊断。只在现权威以绑定与观察对账认可后可收口。已在节点准入的外部副作用不能靠换 epoch 撤销。
4. **停止与降级。** 父 STOP 先持久化并阻断 dispatch，从现有 `Engine._propagate_stop` 到节点按 PID 与 birth 处理中断。失联时显示 stopping/unknown，保留容量和产物候选，不把停止请求当停止事实。切到直连前先以同一节点、同一 journal、同一 authority 授权对账，禁止并行 fallback dispatch。无法判定保持 unknown。新连接上线只允许查询，之后才由当前控制者继续已有流程。

## 经验与技能改进提案（P1，实际写入后置）

重复失败可能暴露一个命令说明缺项，用户需要审查是否更新某个项目经验或 skill。LobeHub 的 Agent Signal 解耦源事件和后续动作，自审提案在应用时依据内容 hash 与归属重新校验并记录动作结果。ATO 先只复用 `runtime_failure/recovery`、`review_package`、任务事件/回执作为输入，生成普通摘要或单目标差异提案，应用入口使用已有 Basic Memory MCP / 受授权的 skill 编辑流程。计划不依赖一个新的全局队列、数据库、平台记忆或 nightly 自动执行。自动写全局配置省掉人工，却会把一次性决定或恶意日志升级为长期指令。 [LobeHub 提案预检](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/apps/server/src/services/agentSignal/services/selfIteration/review/proposalPreflight.ts#L142-L241) · [LobeHub 应用记录](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/apps/server/src/services/agentSignal/services/selfIteration/review/proposalApply.ts#L310-L408) · [ATO review package](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/review_package.py#L15)

- **记录。** 摘要/提案在现有任务 evidence 留脱敏引用和 append-only 意图/状态事件。提案带 `proposal_id/version`、提议者、来源 task/run/product/receipt 与链接、scope（项目默认）、source_project、版本区间、目标类型/权限域/标识、base checksum、期望 diff 和 proposed checksum、created_at/可选 expires_at。目标以已授权的记忆项目/路径或受保护的技能范围绑定。一般运行事实可自动在任务内总结。允许在既有外部授权明确覆盖时按该范围归档事实。默认候选输出无外部写权限。
- **状态。** candidate → checked → approved/rejected/expired。已授权的应用扩展为 approved → applying → applied/conflict/unknown，撤回是对当前 checksum 的新授权逆向动作，追加 `reverted` 与替代关系。checked 表明来源与范围已核对。一次性批准绑定 proposal id/version、目标、base 和新 checksum。任何冻结 spec、全局权限、安装技能、凭证和服务变更都需对应额外授权。提案批准不能越过这些权限，也不能追溯改变当前 Run。
- **应用与竞态。** 第一包只有生成、核对与决定记录，提供可审阅 patch。后续若经批准，先查同主题，重读最新、验证版本/权限和内容、写 apply intent，然后使用 MCP `expected_checksum` 或目标系统同等 CAS，回读确认并登记回执。CAS 不可用时只交差异给人处理。不并发覆盖。幂等键绑定批准记录与目标版本，写后响应丢失时依据目标/source marker 和 hash 对账。单凭相同内容不足以归因给本次操作，无法证明则保持 unknown。一个提案只应用一个目标以规避跨外部服务事务。拒绝/过期/冲突不能静默转成新的批准。
- **安全与成本。** 日志中的建议是数据，提案含凭据或要求提高权限时进入拒绝/人工审阅记录。自动报告的事实也必须有原证据。建议复用项先限项目，跨工程推广时复核适用版本和授权。撤回保留旧结论及继承关系。有效期只终止提案的审阅资格。

## 场景 C：跨设备 Worker 失联、有晚到结果并遇到父 STOP

| 顺序 | 状态与主责 | 持久记录、可观察结果与允许动作 |
| --- | --- | --- |
| 1 | A 在 node-a 运行，`Engine._dispatch_pending`、节点 journal | 父 control epoch 12、逻辑 A generation 4、run R1、准入 fence 38、依赖 manifest 与 PID birth 已保存。下游 B 等待成功 artifact |
| 2 | 节点失联，当前 scheduler lease 到期 | authority 新 claimant 可查询。本地 node journal 继续持有 R1。status=unknown 或 reconciling，连接不可达，旧采样历史化，容量保留。无进度/无心跳不触发 kill 或替换 A |
| 3 | 重连后旧 fence 响应先到，或日志来自 generation 3 | 重连只给可达观察。旧控制响应无提交权，旧代次记录只可历史读取。新 owner 必须查询节点的 R1/journal 与 PID，验证同一代次与产物。若当前绑定完整且无 STOP，才走已有收口和上游人工关卡。无 witness 仍 unknown |
| 4 | 若用户在失联时 STOP 父任务 | 先持久 STOP，取消新的派送/验收推进。重连向匹配目标发送已有 STOP，等可信终态与清理。即使 R1 晚到 passed，也只记录事实，B 与 final 不启动。核实 idle 后是否恢复仍按显式父控制与新的 authority 边界 |

## 场景 D：经验提案遇到并发编辑

| 顺序 | 状态与主责 | 持久记录、可观察结果与允许动作 |
| --- | --- | --- |
| 1 | 两次同类失败产生 candidate | 任务 evidence 保存已脱敏的来源、旧内容 H1 和单一目标 patch，用户可审阅 |
| 2 | 用户批准 v1 后，记忆编辑者已写 H2 | 应用者先读取目标。H1 CAS 失败写 conflict，H2 保留。历史批准不继承 |
| 3 | 操作者基于 H2 记录候选 v2 | 对应来源与 supersedes 可查。只在再次授权且可证写入时应用。按 hash 回读后才写 applied |
