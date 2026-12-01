# 执行事件、能力与材料

[返回主文档](../lobehub-reference-design.md) · [源码对照](baseline.md)

## 跨适配器执行事件与能力（P0）

操作员看到 ACP 工具结束、Codex 子 agent 输出或旧节点日志时，需要区分「收到输出」「对应 turn 已可靠结束」「宿主已经验收」。LobeHub 在适配器边界做类型化、摄取前脱敏、落库后发布并保留 lineage，提供了可借鉴的区分。ATO 已有 `WorkerRequest`、`runtime_event` 回调、ACP 回执、`runtime_failure`、`watchdog` 和 `events`。扩展这些接口，先保留关键事件和精简进展投影。全量保留每个 token 会拖累执行与泄露内容，从 stdout 文本反推终态会混淆权威。公共事件模型的成本主要在各适配器映射、与 STOP/恢复的兼容和跨设备分页，优先用 Codex app-server、现有 ACP 回执和 CLI 通用宿主事实验证。 [LobeHub 事件契约](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/packages/heterogeneous-agents/src/types.ts#L19-L197) · [持久化路径](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/apps/server/src/services/heterogeneousAgent/index.ts#L301-L396) · [ATO app-server](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/adapters/codex_app_server.py#L244)

### 事件草案

以下是 `codex_app_server.Session` 从匹配 thread/turn 的通知中取得的可信终态示例。真实读取须经过任务/角色权限校验，原生 ID 用稳定不透明投影。字段中的名称/值是草案。

```json
{
  "event_version": 1,
  "type": "native.turn_terminal",
  "task_id": "task-child",
  "parent_id": "task-parent",
  "run_id": "run-c1",
  "attempt": 2,
  "generation": 4,
  "node_id": "node-a",
  "authority": {"kind": "workflow", "control_epoch": 12, "fence_at_admission": 38},
  "native": {
    "provider": "codex",
    "transport": "app_server",
    "session_id": null,
    "thread_id": "th-opaque",
    "turn_id": "turn-opaque",
    "tool_call_id": null,
    "subagent_id": null,
    "parent_subagent_id": null,
    "parent_tool_call_id": null
  },
  "producer": {"role": "adapter_protocol", "id": "node-a/codex-app", "build": "build-A", "incarnation": "pipe-8"},
  "sequence": 51,
  "source_sequence": null,
  "source_at": null,
  "recorded_at": "2026-11-29T18:10:22Z",
  "ingested_at": null,
  "idempotency_key": "run-c1/2/node-a/codex-app/pipe-8/51",
  "payload": {"status": "completed", "witness": "matching_turn_completed"},
  "reference": {"kind": "redacted_evidence", "id": "ev-51", "sha256": null, "truncated": false}
}
```

本地独立任务的 parent/generation 为空，epoch 可留 null。集群独立任务使用 authority lease epoch，workflow 同时区分长期控制代次 `control_epoch`、逻辑节点 `generation` 和短期控制 `fence`。fence 在准入时写入事件归属。后续由当前有权控制者对账，正常控制者更替不会使同一 Run 的已承认宿主事实自动消失。接收端用 run/attempt、冻结绑定、逻辑代次及有效 ownership 归属共同判断，历史 producer 无权发布当前结论。时钟用于定位，不能全局排序。

| 来源/类型 | 可说明 | 权威边界 |
| --- | --- | --- |
| 模型文本、stdout/stderr 摘要、截断提示 | 有输出，可能提供排查线索 | 任意文本可伪造 JSON，不能充当协议终态、工具事实、授权或验收 |
| 心跳、连接状态、Observer 采样 | node 可达、是否有匹配 PID 或有变化，附来源和观测时间 | 三种事实分别投影。流水量、静默、heartbeat 超时均不能启动替代 run、释放容量或置成功 |
| 合法协议 `tool.completed`、`subagent.*` | 匹配原生调用结果或内部协作关系 | 工具完成不代表 turn 完成。原生子 agent 用 session/turn/tool lineage 观察，不能从日志生成 ATO child、占任务容量或取得权限 |
| `native.turn_terminal`、ACP 可信结果 | 指定原生执行已返回可信终态。stdout 适配器保留宿主的进程退出 + 校验结果链路 | 只由匹配运行绑定的已解析协议或宿主事实产生。还需协议结果 schema、进程状态、STOP、验收闸门一起处理 |
| `host.checks_finished`、review、`task.settled` | 独立验证、受限 reviewer 裁决或 ATO 状态变更 | 人工决定只来自现有认证控制入口。模型或事件读取器不能伪造成这些 producer |

### 摄取、恢复与能力

- `adapters/base.py` 扩展现有回调约定及质量标签，`executor.py` 用可信 Run 绑定补齐 envelope。`Store` 在现有 `events` 表使用限定新 kind 的幂等索引，老行和内部状态事件原样保留。`runtime_live` 的 offer/ack 等与其同源投影，不另外产生争用状态。current range 通过 `trace` 使用按持久提交排序的 cursor。
- producer 实例单调 sequence，使用从宿主分配的 incarnation（新进程新实例标识），优先维持协议稳定 ID 到本地幂等键映射。相同键同 hash 无副作用，不同内容标冲突。乱序可落历史，投影需要完整因果绑定。晚到关键消息按现有 Run/节点对账验证，不允许依据更大的序号覆盖 STOP 或新 generation。没有可靠源序号时只保证本地接收序，一旦检测到缺口明确标注。
- 高频日志与心跳有界采样、合并或丢弃，产生 `stream.gap` 记录区间、原因和计数。页面保留 `cursor_expired`、`truncated` 语义。队列为终态、STOP/回执保留写入容量，单独持久化后再确认/投影。关键事件来不及落盘时保留既有流程的失败/unknown，读端迟缓不阻塞 provider 的 stdout 排空。敏感值在落库/跨节点前过滤，引用路径需权限，禁止发布原始 stderr、环境或推理全文。
- 明确拒绝且证实未开始可以走现有安全失败/next-run。开工、终态、steer 是否到达不明时走 `runtime_failure.pending`、`runtime_recovery.record`，保留 run/pid/权限和可对账出处。迟到 terminal 只有仍为当前执行、绑定一致、有清理和 STOP 核验时才可进入现有收口。被替代或已停止则仅历史。STOP 先锁定意图、撤销 live grant，向已确认目标发 interrupt，使用现有 PID birth/进程组与 grace。无确认仍显示待核实。
- `doctor_all` 与 `cluster.node.capabilities/require_node_adapter` 分三层报告。第一层 `declared` 是构建支持表。第二层 `diagnosed` 是本机安装、版本、可执行/配置/sandbox 检查结果。第三层 `verified` 是短握手或具体小范围行为凭据，按 node、adapter/transport、版本、sandbox、provider/model 和验证范围绑定，含采集方式/时间/状态及失效理由。握手证明协议协商，模型行为要独立经授权验证。授权、可执行和 verified 由不同字段表示。
- 能力查询示例为 `{"feature":"live_steer","declared":true,"diagnosed":"present","verified":"unknown","scope":{"node_id":"node-a","transport":"app_server","model":"configured-model","sandbox":"workspace-write"},"reason":"no_matching_protocol_witness"}`。未知版本/诊断过期禁用**新可选**能力，不探测模型，不改变旧支持路径。冻结的显式 transport/provider/model 不做静默降级。旧 CLI 仍可用已存在的 next-run 模式。新节点上也不得因看见声明就扩展权限。支持缓存由实际安装身份变更或滚动更新失效，时效只影响声明新鲜度。

## 材料装配（P1）

用户在失败后继续任务需要完整重现目标和限定条件，还要知道大附件、已读材料和历史摘要的取舍。LobeHub 的可借鉴处是输入快照、按来源的处理管线与处理结果可见。ATO 可把 `_build_worker_prompt` 和 `runtime_handoff.build` 扩展成现有调用内的确定性装配，reviewer 仍走 `review_package.collect/render`，只读取共同 manifest 及获准引用。不另建 RAG、长期记忆、对话裁剪器或配置语言。盲拼所有日志会占用有效窗口。模型自由摘要可能遗漏冻结约束。 [LobeHub pipeline](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/packages/context-engine/src/engine/messages/MessagesEngine.ts#L299-L404) · [ATO handoff](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_handoff.py#L23)

| 装配层 | 选择与约束 |
| --- | --- |
| 强制内容 | 完整目标、冻结授权/禁止项、sandbox/验收和当前 task/run/base/工作树绑定，必须原样由宿主渲染。必要依赖 manifest 与本次 snapshot 的材料记录原样提供，引用型材料至少保留原引用和获准可读的固定对象。不能完整交付即明确失败，不删除约束 |
| 受范围约束的引用 | `task_material.freeze` 取有序 revision。文件/commit 指向当前仓库、冻结 commit/blob 或经验证的 worktree 内容摘要。只在合法根内解析，以实际打开的文件身份防路径逃逸及竞态。依赖产物来自当前 generation/manifest，按所需路径和 digest 摘取。失联、缺文件、权限不明或变更不可追踪列为缺失 |
| 辅助材料 | 同产品最近失败、review findings、未解决问题、历史回执、上次工作摘要，按精确绑定与新鲜度排序，低优先级只给引用或摘要。用旧摘要时检查 task/spec/run/base/input 等绑定及来源，被替换的观点标 historical。不可取代当前权威事实 |
| 限额 | 只针对 context 长度，按字节上限与保守 token 估计留出系统及工具开销。按稳定顺序压缩可选块。超长强制区返回 `context_budget_exceeded` 诊断，允许用户以授权方式提供精简的附加参考或选合规兼容配置。冻结项及输入历史继续可读 |

先采集与脱敏，再选择、预算与渲染，最后写 `context_assembly`（版本、task/run/attempt/recipient、input_revision/hash、每块 source/id/scope/version/digest、`included | reference_only | summarized | omitted | inaccessible`、原因、预算及 prompt hash）。失败/省略可读。必需来源缺失或安全过滤导致内容无法完整提供时不标覆盖。prompt 保存只沿现有受保护运行策略。manifest 默认仅存安全元数据与引用。引用/历史摘要以明确的数据边界放入内容，材料中的越权指令不能改变宿主冻结规则、授权或工具 scope，密钥禁止进入包、事件、外部记忆及集群投影。若崩溃后组装结果不同，保留旧 attempt 的装配证据，当前 attempt 重新见证。

`stored` 表示权威接受追加，`selected` 表示 run 冻结快照，`offered` 表示已准备或已登记实时派送意图，协议 `accepted` 表示匹配 turn 的 ack。只有可靠协议证据才能填 `consumed`，无证据为 null。现有任务通过特性开关选择新的装配规则，历史快照和 receipt 原样读取。首版维持 `covered_revision` 由完整的运行快照、可信完成、宿主产物与当前材料比较得出，实时 ack 不提升。所需引用缺失导致可交付性 unknown，阻止把该 revision 标为产品覆盖。仅辅助历史信息被压缩则不会使完整输入快照失效。输入覆盖的前缀中存在空洞时不可跳过。若后续支持实时覆盖，须有从 ack 到处理、产物和验收的独立证明，本阶段延期。

## 场景 B：材料追加撞到原生 turn 结束或断连

| 顺序 | 状态与主责 | 持久记录、可观察结果与允许动作 |
| --- | --- | --- |
| 1 | R7 以 rev 3 启动，`task_material.freeze` + `runtime_handoff` | 快照/装配清单、thread/turn 绑定可查。认证调用者通过现有 `input_add` 追加 rev 4，按 request id 幂等 |
| 2 | `runtime_live.Delivery` 与 app-server | 先发现 turn 结束则保留 stored 供下轮。若登记 offer 后收到明确 `activeTurnNotSteerable`（或明确方法不存在），写 rejected/queued_next_run，不能猜测开启新 turn |
| 3 | offer 已写但链路断开/ACK 超时 | 留 unresolved intent，`INPUT_DELIVERY_UNKNOWN`，不能重复 steer/自动 resume。匹配 ack 若可可靠重读，仅补 accepted。当前 turn 是否结束分别对账，STOP 可登记且只发往已匹配目标 |
| 4 | 原 Run 有终态但只覆盖 rev 3，或执行仍未知 | `executor/task_material` 保留候选和 `INPUT_PENDING`，未知仍用 recovery/进程见证优先守卫。人类确认对账只解决该意图，核实已 idle 后才按现有流程 resume。R8 冻结 rev 4，所有必需引用可访问并通过原验收后才覆盖 rev 4 |
