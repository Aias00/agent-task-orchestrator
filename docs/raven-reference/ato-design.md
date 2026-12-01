# ATO 增量契约

[返回主文档](../raven-reference-design.md) · [实施与验收](rollout-and-acceptance.md)

以下新增字段、错误码和操作均为建议。运行事实继续归执行节点，工作流授权和产品门禁继续归 Engine，外部记忆内容归其存储 owner。统一通过任务 ID 与已有仓库/principal 检查进入，local 和 cluster 返回相同契约，cluster 读节点证据时另附节点与新鲜度。

## P0 运行轨迹关联

**场景。** 原生 Codex worker 内部启动诊断 agent，随后宿主检查失败。操作者需要回答哪个运行/轮次发生了什么、生成何时结束、为何还未完成。现有 trace、runtime、usage 和 checks 各有证据，缺少穿过这些视图的稳定引用，以及对子活动或流缺口的明确表示。

**最小实现。** 先读已持久的 run、事件、收据和观测，投影一个 `timeline` evidence section。CLI 建议 `ato project evidence TASK --section timeline --run-id RUN`，REST 用既有 `GET /api/v1/tasks/{task_id}/evidence`，MCP 用 `ato_evidence` 同一 section 与参数。cluster CLI 走通用 evidence operation。父级先给当前 child/final 的链接和 last observed。完整页必须指定一个 task/run。纯读取无需 request key 或消费 ack，已有父任务 `receipts` 和通知语义照旧。

- 在 `ato/adapters/codex_app_server.py` 的 `Session.receive` 和经身份绑定的事件回调取结构化通知，仅记录能稳定关联的 turn/item/子活动生命周期及流缺口。adapter 未有稳定 native 身份的模块只投影 ATO 已有事实，输出 `unsupported` 或 `partial`。`ato/adapters/base.py` 的 request callback 复用既有 run/attempt 绑定，由 `executor` 在 `Store.append_event` 的共用事件写入路径持久化。可选记录查重、配额检查和追加共用一个写事务，按 task/run 索引限制扫描。可选事件落盘失败报观测降级，不参与运行结果结算。dispatch intent、终态与 input receipt 仍按原来的持久路径写入。
- `workflows/interfaces.evidence_operation`、`server/service.py`、`cluster/service.py` 的证据分派与 node evidence 路由共用分页/授权。timeline 直接链接既有 product/check/review/accept evidence，并读取 `watchdog` 样本的时间与来源。服务端证据失败、节点不可达时显示可用既有共享快照的时间和远端错误，空轨迹不等同于没有活动。
- 复用现有本地 doctor、`cluster/node.capabilities` 和 adapter 声明，增添只读可选能力 `timeline_version=1`、`activity_observation=identity_bound|none`。声明代表协议支持。每次实际观测再注明 `declared`、`protocol_observed`、`unavailable` 或 `unknown`。安装路径及握手成功仍无法证实真实 provider 的账户、审批或运行权限。禁止为了补能力让执行器转交宿主凭据或换 adapter。

下例使用示意 ID。

```json
{
  "schema_version": 1,
  "task_id": "task-public",
  "run_id": "run-original",
  "generation": 2,
  "source": "node:worker-a",
  "observed_at": "2026-11-29T12:00:00Z",
  "coverage": "partial",
  "next_cursor": "opaque-run-cursor",
  "entries": [
    {"id": "evt-derived", "seq": 59, "attempt": 1, "kind": "runtime_activity",
     "source": "codex_app_server", "confidence": "reported",
     "span_id": "span-subagent", "parent_span_id": "span-turn",
     "state": "reported_finished", "occurred_at": null, "recorded_at": "2026-11-29T11:59:42Z"},
    {"id": "evt-ato-host", "seq": 60, "attempt": 1, "kind": "host_check",
     "source": "ato_host", "confidence": "receipt",
     "state": "failed", "ref": {"receipt_id": "check-one", "product_id": "product-a"}}
  ]
}
```

| 记录 | 所有者、稳定 ID、落盘及生命周期 |
| --- | --- |
| ATO 事实 | Store/Engine/节点在原事务保存，timeline 用现有事件 ID 或基于现有收据 ID 的确定引用。引用附历史 run、attempt、generation、product/input digest（存在时）、节点、来源、记录时间。能对应已有事件时复用该事件顺序，只有收据时从页头引用收据，不按墙钟时间插入历史页。受信 runtime terminal 还要验证 owner、thread/turn 和允许的消息类型。模型文本、人工验收和 review verdict 分别由对应原始记录表达。 |
| 附加 runtime 活动 v1 | adapter 只报告，当前 run 的 executor 持久化。稳定 ID 由 schema、执行节点的稳定绑定和本地 task/run、attempt、受控来源、native session/turn/item 局部身份及有明确定义的事件类型/序号规范化计算，native 标识以稳定本地伪名保存并且只公开伪名。cluster 依据已核验节点与任务映射返回公开 ID，不重写原事件身份。没有稳定键仅记录一次有限 coverage gap。同键同规范内容去重，冲突保留首条并标 `source_conflict`。匹配父活动可后到，缺失时保留引用。跨 run/generation 不拼接。 |
| 观测顺序 | 节点依现有事件顺序持久化 `seq`，分页游标绑定 task/run 与冻结的页面高水位。顺序按记录先后，发生时刻可空且附来源。重复读取结果相同。新观察在下一轮刷新读取。迟到的已结束旧 run 事件仅作历史且必须能证明原绑定，无法证明则落统计 gap，投影需要覆盖可信的终态与接收缺失两条事实。 |
| 资源界限 | 建议默认 50 条每页，最多 200 条且 64 KiB，单 run 可选活动最多 1,000 条和 256 KiB，单条元数据最多 1 KiB，超限以单条 gap + 计数表示。不给 prompt、工具参数正文、raw stdout、native ID、已认证连接或绝对路径。采用字段白名单和现有脱敏。首版按有界追加保留，回收随现有授权任务清理，不能因诊断轨迹清理删除执行、回执或验收证据。 |

实际 task lifecycle、PID/birth 与节点快照，模型/adapter 报告，受信 turn terminal，产物与独立检查，review verdict，人工 accept 和通知回执在契约中有各自的 kind/source/ref。内部子 agent 是 run 下的观测活动，给出的文本或结束只影响显示。它不能获得 task ID、独立凭据、调度槽、下游依赖资格或 STOP/accept 能力。其取消由原 adapter 对原 turn/进程发起，ATO task STOP 仍持久化并按照原进程身份清理。

**取舍和成本。** 只汇总文本日志会丢掉来源、关联和重启后顺序。独立追踪库、推送流或仿 Raven 全量 replay 引入长期存储、隐私审核以及不可安全复放的工具调用。先做当前 run 的有界投影，复杂度中等，主要成本是 native schema 兼容样本、不同节点读路径和诊断字段的长期演进。

## P1 可核对的交接与上下文覆盖

**场景。** 长任务已执行多轮，当前实现仍有效，但新输入在上一轮核查中途才到，或者上轮曾发起未知外部操作。新 worker 需要冻结目标、确切的材料 revision、上一轮产物证据和待核对事项并列呈现。

**最小实现。** `_build_worker_prompt` 保留 spec 的 objective、scope、authorization、验收和禁止项的完整原文及摘要，另附 `runtime_handoff.build` 已有机器交接，增加有界证据引用和材料覆盖声明。不提交新材料时复用现有 revision，已有 `task_material.freeze/offer` 与 `runtime_live.Delivery` 处理进程启动快照、补发资格和实时输入。建议先加只读 evidence section `handoff`，也可放在既有 `execution` 下，公开结构化来源和摘要。没有新的材料提交命令，继续使用 CLI `input-add`、REST inputs、MCP `ato_input_add`。表中字段沿用现有作用域。

| 字段或状态 | 契约 |
| --- | --- |
| `handoff_version`、`handoff_id` | executor owner，以 canonical 内容摘要绑定权威分配的 task/run 映射、attempt、node role、generation、当次准入 epoch、spec hash、snapshot revision/hash 和 layout version。单次 prepared offer 重用同账本里的 ID，合法的新 attempt 产生新记录。记录时间和 transient lease renewal 不改变同一 offer 的 ID。 |
| `contract_ref`、`facts[]`、`model_notes[]` | spec ref 指向完整冻结记录，facts 只引用允许的同任务/当前授权父子证据，含 owner、kind、source_id、scope、观测时间、版本、hash 或明确 unavailable。模型摘要或先前 reviewer 意见带来源和摘要，仅作阅读材料。未覆盖 revision、既有 reconciliation token 对应事项、待答 question ID 有显式位置，正文保持有界脱敏。 |
| `materials` | 保留 append 产生的 actor/origin、input_id、revision、sha256 与其任务/仓库 scope。历史 run 带 `selected_revision`、`offered_revision`、`runtime_acknowledged_revision`、`covered_revision`、`latest_at_projection`。区分未提供、无此能力、过时、断连未知。实时 ack 只认对应当前 thread/turn/revision/epoch。只有原结算和同 product 的独立证据可推进 covered。 |
| 落盘与读取 | 先保存快照，后在原 `input.offered`/dispatch 记录里保存 handoff envelope 的引用、摘要及覆盖信息，再开原 dispatch。读取当前或历史按 run/attempt，禁止从最新工作树内容倒填旧文档。崩溃窗口复用原 run、dispatch 对账和 STOP 入口，不能看到 offer 就认定 runtime 收到。 |
| 变化和清理 | 同 key 同材料同结果，同键异内容冲突。新 revision 按权威顺序，先检查 generation、身份、权限，迟到快照只可读历史。任务/材料清理由原有策略控制，诊断引用缺失时保留 digest 与原因。按当前 principal 重新判断引用的可见性，材料失效、路径消失或历史迁移缺证据就显示明确状态。 |

数据流 `冻结 spec + freeze(revision) + 可核对来源 → offer 前持久化 → 原 adapter → runtime 收据或 unknown → 原宿主检查/产品结算 → covered 或 INPUT_PENDING`。材料变更不修改冻结规范。parent 的 controller 材料仅供 parent read，child 材料仍属于该 child，final 只提供给其配置的 reviewer/人工条件。外部项目经验仅在验证项目、版本、授权来源后作为任务材料引用。资料过多时先压缩模型 notes 或丢非关键展示引用。完整冻结合同放不进底层限制时明确报 `CONTEXT_CONTRACT_UNAVAILABLE` 建议错误，保留原因和原目标，走既有阻塞或重试门禁。外部推送/提交状态不明时要求核对其权威记录，不能自动安排补写。

**取舍和成本。** 复用同一 provider thread 会把线程依赖、权限变化和可移植性引入恢复保证。完整原始轨迹会增加上下文成本和秘密暴露。默认以 fresh run 加可验证交接恢复。成本低至中等，集中在 prompt 预算、链接可达性及脱敏检查。只有明确证明持续会话跨 run 在特定 adapter 上带来收益，才单独讨论 opt-in，仍沿用冻结合同和 recovery gates。

## P2 经验或技能改进候选

**场景。** 多个同类任务在同一个材料交接或取证步骤失误，操作者希望修订工程内技能或经验，并可证明改动对相同场景有帮助。用一次模型自述或单次通过收据推动全局配置容易改变评价标准或掩盖退化。

**最小实现。** 首版用现有独立 ATO 任务、受限工作树、冻结 acceptance 与必要的只读独立 reviewer 组装。准备方只写候选说明、候选制品及固定输入清单。另一个已授权的评估任务比较固定基线与候选。对照与门槛由评估 owner 在读候选前冻结，准备方无写权限、无 evaluator 凭据、无晋升权限。首版由人工提交/批准评估和发布，候选 manifest 作为产品附属的版本化资料，结论引用原检查/产物/人工收据。已有任务接口只负责生成与验证。人工选择应用时，用 Basic Memory 现有编辑/CAS 或受版本控制的 skill 文件更新，由目标 owner 核对，初期不提供新的远端写入 API 或常驻服务。

```text
proposed -> evaluated -> approved -> applied -> reverted
                |           |
                +-> rejected/stale
```

| 记录 | 字段与所有权 |
| --- | --- |
| Candidate v1 | `candidate_id = SHA256(canonical(scope, target_ref, baseline_sha256, candidate_sha256, evidence_refs, applicability))`。包含 `schema_version`、project scope、目标类型/路径引用、目标 owner、候选任务 ID/run/product、适用 ATO/adapter/skill 版本及来源 incident/check refs。候选工作树通过 ATO 验证后保存 manifest 与内容 hash。proposed 不产生权限。 |
| Evaluation/approval | `evaluation_id` 摘要绑定 candidate ID、`evaluation_spec_sha256`、dataset/fixture hash、阈值/指标规则 hash、基线与候选环境指纹、结果产品/收据及评估版本。评估任务启动前持久化条件。同条件可比较，结果未知/部分完成/测量不完整保持 pending。批准记录 `approval_id`、human principal、evaluation ID、作用域和期望目标 hash，在应用前保存。actor 和凭据与修改者隔离，模型判分若使用则作为一个来源，无法代替独立门禁。 |
| Apply/Rollback | `operation_id` 绑定候选、批准、动作、目标、expected/current/desired hash 和 actor 权限。变更前持久化 intent。相同 ID 和内容重试返回原记录。Basic Memory 用 `expected_checksum` 且回读。skill 用受保护工作树与 Git/目标版本 CAS。对已批准版本读回相同内容且有同一次写入的权威记录才补齐已应用收据。内容一致但写入身份未知时保留待核对。后继版本变化使批准 stale，重新比较。回退须单独授权，expected 是本次已应用 hash，desired 是先前版本。并发冲突保留双方、禁止覆盖，乱序评估/批准只可查历史。 |

证据复用有明确适用键 `project/repo + frozen_spec/criterion + baseline/target tree/product + input manifest/revision + harness/adapter/environment + evaluator/fixture/policy version`。验证原 owner、run/generation、检查状态、快照、评估场景与 digest。当前任务验收继续用当前运行的原有门禁。代码、材料、权限、外部依赖、评估规则或目标版本变化使相关证据过期，按范围重新评估。环境缺证据时只能用作诊断线索。跨提交的既有 passed 不迁移。候选中涉及密钥、原始对话、个人数据、全局偏好、installed skills、冻结任务、评估标准修改均不进入首版可应用目标。

批准与外部 CAS 无法共事务，恢复先查原 intent 和目标版本，结果未知不重放。实验 run 仍受 STOP、授权、进程身份和 `observer_only` 约束。工作树清理按既有规则，未发布候选内容按显式保留期限从授权缓存清理，保留必要 hash、批准和回退审计。已应用版本的前像由其权威存储版本管理或受控快照保留到回退窗口结束。CLI/REST/MCP、local/cluster 对候选实验都用原任务接口和产品读取。目标外部写由有权限的操作人单独管理和留证，各入口均无隐式发布特权。后续若需求频率足够，再单独评估统一操作，不提前增加 API 和数据库。

**取舍和成本。** 把 Raven Evolver 的自动搜索、评分和晋升搬入 ATO 会引入 benchmark runner、数据集运营、策略隔离和生产回退面。直接由模型改 Basic Memory 或 skills 无法保留来源、对照和授权。先用小范围可复现比较加人工发布。实现和运维成本中等偏高，主要是维护评价夹具、角色隔离和版本前像。场景不足时保留现有人工做法。

## 延期项与迁移

- **任务分解和能力匹配。** 可在已授权读取中利用现有 node/adapter 能力、spec validate 和父任务 `input_add`，提交建议拓扑作为父级 controller material。控制者审查 placement、capabilities、依赖和验收后可用新请求键提交独立任务，附旧产品引用时按现有产品校验。首版无新 graph contract、调度状态或 UI。修改正在执行的冻结图会影响 generation、产物依赖、容量与权限，留待有明确用户场景并独立设计。模型日志内的 spawn 仍只作为观测。
- **兼容矩阵。** 新 spec 首版无需字段，旧 frozen spec、SHA-256、request/receipt、TIMEOUT 历史都按原样读取。老 adapter 或节点未声明证据扩展时不请求旧节点未知参数，标 `unsupported` 并保持现有运行。新版节点在授权后输出该扩展，节点断连显示 `unavailable` 与最后快照。现役 owner 继续用其声明的执行策略，部署须检查运行身份与能力，不能由源码推断。
- **渐进启用。** 建议 `runtime_timeline_v1` 和 `runtime_handoff_refs_v1` 为局部默认关的设置，先 local synthetic 后配对升级 cluster 服务/节点，外层仍用 wire v1，直到确实需要破坏性改动。开启功能只影响新观测/offer。停用可选写入后仍读取历史，已有 ATO 事实、运行推进与 notification 不受可选功能故障阻塞。P2 用显式操作人与现有存储授权启用。
- **迁移与回滚。** P0/P1 优先用现有 SQLite events 和节点源读取，避免新 PostgreSQL 表、在 DAG checkpoint 塞 raw stream 或引入独立 cursor 库。实现前核对旧 reader 对新 event kind 的容忍度与原 selector 返回契约，兼容性未知时保持开关关闭。如果需唯一约束、实体存储或权限升级，单独设计显式迁移，先 drain、核对操作与保留容量、停止不兼容实例，备份和演练。只追加版本，旧历史保留。回滚先停新写和发布，保持兼容读或回到有明确前像的版本，禁止倒灌旧写端覆盖新权威。保留 `9ffb100` 的接口差异待其有独立合入路径后做三方核对。
