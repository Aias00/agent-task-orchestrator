# 实施包、兼容、验收与自审

[返回主文档](../lobehub-reference-design.md)

## 共享契约草案

ATO 已从共享操作定义产生 CLI 参数、REST/OpenAPI 与 MCP schema。新增读模型从 `task_arguments.OPERATIONS`、`workflows.interfaces` 和共享 task 投影进入，避免各 transport 单独推断。下表的**草案**均为建议名称，须在实施包内确定并测试。现有 CLI 的 project recheck 保留原命令路径。当前 REST/MCP 无通用 recheck 操作。 [操作定义](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/task_arguments.py#L20) · [CLI](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/cli.py#L115) · [REST 路由](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/server/http.py#L11) · [MCP 发现](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/server/mcp.py#L20)

| 请求/作用域 | CLI | REST | MCP | 本地与 cluster 契约 |
| --- | --- | --- | --- | --- |
| **修改** status / read | 现有 `ato status TASK`，可选 `--child-task-id`、`--check-history` | 现有 `GET /api/v1/tasks/{task_id}` | 现有 `ato_status` | 只加可选 `dependency_explanation`、逐项有效性摘要、capability provenance 与覆盖状态。旧字段保持语义。子节点权限继承现有父子选择规则 |
| **修改** trace / read | 现有 `ato project trace TASK`。分页 `--cursor/--limit` 为草案 | 现有 `GET /api/v1/tasks/{task_id}/trace`，分页参数草案 | 现有 `ato_trace`，可加参数 | 无 pagination 参数保持原 bounded 结果。新 cursor 绑定 task/run/node stream 或当前持久分区，分页含 schema/version、`next_cursor`、`gap` 及来源，陈旧 cursor 不返回另一 run 的当前事实 |
| **修改** evidence / read | 现有 `ato project evidence TASK` 可扩展草案参数 `--section verification_plan` | 现有 `GET /api/v1/tasks/{task_id}/evidence?section=verification_plan` 使用草案区段 | 现有 `ato_evidence`，草案参数 `section:"verification_plan"` | 借现有路由增 `verification_plan`（证据/判定）、`context_assembly`、`dependency_preview`、`improvement_proposals` 区段，按适用任务类型返回。旧节点没有 witness 时返回 unknown/unsupported，有权限也仅提供诊断 |
| **修改**能力诊断 / 原 read 或 maintain | 现有 `ato agent doctor`，扩展能力证据。运行版本沿用 `ato system runtime-status` | 复用现有 `GET /api/v1/nodes`（cluster）和 `GET /api/v1/runtime` | 现有 `ato_nodes`（cluster）及 `ato_runtime_status` | 鉴权范围维持现行。doctor 或心跳的数据仅陈述其见证范围，能力详情另绑 installed identity。status 读请求不能触发 provider 探测 |
| **不变** input、receipt、STOP、recover、accept、resume | 现有 `ato input-add`、`ato input-list`、`ato receipts`、`ato receipt-ack` 和对应任务控制 | 现有 inputs、receipts 与控制路由 | 现有 `ato_input_add`、`ato_input_list`、`ato_receipts`、`ato_receipt_ack`、原控制工具 | 写入仍用原角色、request_id、绑定及 journal。回执确认只前移 consumer cursor，无其他控制效果。recover 不能同时 resume。cluster 使用权威记录和节点对账 |
| **不变，扩展留待授权** 本地独立重检 / 既有准入 | 现有 `ato project recheck TASK [--checks-only]` 是全检回退。新复用仅用于符合策略的现行 worker 返工路径 | 现行无通用重检路由 | 现行无通用重检工具 | 集群进展和验收只能从原有合法启动/恢复/控制路径进入。不能通过计划操作执行测试 |
| **新增内部记录** 提案确认与应用 | 第一包 evidence 只读。经审阅的外部编辑沿用现有获授权入口 | 同一 evidence 读取。首版无需写入路由 | 同左。已授权外部写使用 Basic Memory 等既有工具 | 记录提案状态可通过获授权的人类操作或宿主附任务回执。若后续开放 decision/apply，须共享 schema、加入 human/专门目标 scope、同 request journal。首版无自动应用、无接受权限扩张 |

集群 CLI 继续经现有 `ato cluster status --config CONFIG --task-id TASK` 与 `ato cluster evidence --config CONFIG --task-id TASK`。扩展后的后者接受同一草案区段。现有位置参数形式留给本地 CLI。API 与 MCP 根据服务公开的 schema 发现能力。REST 上带 `child_task_id` 查询参数，MCP 用相同字段，共用 task 选择和权限。

现有 `validate` 同时提供 CLI/REST/MCP 的提交前预览，仍经现有 scope 与冻结校验。已提交任务的 `dependency_preview` 是 read 操作，不启动进程。读端缺失能力可选择继续读旧 status/trace。此降级只读。草案复用同一 envelope，如下是 `verification_plan` 返回的有效候选示意，ID 为占位符：

```json
{
  "schema_version": 1,
  "ok": true,
  "data": {
    "section": "verification_plan",
    "version": 1,
    "task_id": "task-example",
    "run_id": "run-example",
    "generation": null,
    "product_id": "product-example",
    "input_revision": 7,
    "as_of": "2026-11-29T18:10:22Z",
    "mode": "shadow",
    "requires_execution_authorization": true,
    "criteria": [
      {"criterion_id": "docs.links", "eligibility": "eligible", "reason": "same_closed_scope", "source_evidence_id": "ev-a"},
      {"criterion_id": "api.contract", "eligibility": "invalid", "reason": "scope_changed"},
      {"criterion_id": "host.integration", "eligibility": "unknown", "reason": "environment_unwitnessed"}
    ]
  },
  "error": null
}
```

错误沿用现有 `FORBIDDEN/NOT_FOUND/USAGE/BINDING_CHANGED/STALE_REQUEST/EXECUTION_UNKNOWN` 等范围。若旧端对新区段返回 USAGE 或未发现能力，调用者显示未提供。诊断 unknown 无法回答当前事实时，也可以是成功 envelope 内的只读状态。传输上不信任调用者提供的 producer、actor、PID 或 verified 状态。这些字段由宿主/权威投影。示例子任务来自 `status(parent, child_task_id=…)` 与同作用域 `evidence` 读取，不能把读取到的 receipt 作为验证授权。

## 兼容、迁移和回滚

| 范围 | 初次修改 | 升级与降级约束 |
| --- | --- | --- |
| 本地 SQLite | 优先给现有 `checks` 增可空 versioned binding，`events` 承载 manifest/判定、事件与装配摘要，对新 kind 加限定幂等索引。采用版本化本地 migration，写与读分阶段。保存旧行与历史执行状态 | 需要迁移的实现先 drain、盘点 unresolved，按现有 Store 升级门槛离线执行有备份的迁移。先上能读两种记录的版本，再开放写。旧二进制可能拒绝新 schema，不能把关功能开关当作 DB 降级。使用兼容读版，或经授权停机导出新增记录并执行经验证的逆迁移。回滚期间保留后续记录和审计索引 |
| 集群权威/节点 | P0 优先复用 node trace/status、现有 Postgres workflow JSON 与 node journal，不扩大 authority SQL schema。event/preview/capability 以版本可选协商，现有 handover 假设仍成立 | 先上能读旧数据的控制面，再按节点更新已确认 idle 的 host/Observer/适配器。本地 v2 检查 gating 禁止投射到旧集群节点。缺 witness 的新能力为 unknown。若将来需要修改全群严格版本检查的 SQL schema，则排独立 drain + migration 窗口，不能假设旧 PostgreSQL reader 可跨 schema 写入 |
| 冻结 spec / request / 产品 | 原版本、`spec_sha256`、请求规范 JSON、旧 receipt 及旧 `checks_sha256` 原样。新能力位、scope/profile 绑定在新增只读元数据或扩展验证 manifest。无旧证据的重新归因 | 老任务按原 normalization replay。新 receiver 回原回执。v2 真正 gated 候选不能降级解释为 v1 通过。若要重新交付走同一授权下的全量检查。保存 branch/artifact、证据历史及现有 guardrail |
| 开关（命名草案） | `runtime_events_v1`、`verification_binding_v1`、`dependency_explain_v1` 先按本机/节点 shadow 测试。`verification_reuse_v1` 默认关闭且须 profile 及作用域准入。`context_assembly_v1` 与预览分开、提案生成单独 opt-in。`reverse_transport_v1` 后置、按节点显式启用 | 开关只影响新的运行或只读投影，冻结绑定进当前批次。紧急禁用复用时，使未发布的 v2 批次退出并沿既有授权路径全检。仍保持 STOP/unknown。不把已经持久化的历史回执改回空。关反向通道必须先对账，再切到直连 |
| 真实服务 | 本次仅核对 `main` 源码含可靠性及 Observer 策略 | 上线前另行授权后核验生效 PID/版本/角色、监听/OpenAPI 和 MCP 重新发现、节点握手与 ATO home。老 owner 已持有的 deadline 只能等待其完成或授权 STOP 后恢复。本设计不主动改已在运行的 owner。不得以当前 Git HEAD 证明实际服务升级 |

## 派发路线

P0-A/B/C 可独立准备和验收。P0-D 依赖三个生产端契约。单 worker 开发时可按此顺序派发。同一模块有并发改动时按提交依赖整合，事件 schema、证据绑定与共享 reader 单独冻结。P1 需有 P0 合成证据，反向连接和外部写可以各自延期。

```mermaid
flowchart LR
  G["P0-A 证据绑定与影子判定"] --> R["P1-A 本地受限复用"]
  E["P0-B 事件与能力事实"] --> C["P1-B 材料装配"]
  D["P0-C 父子依赖解释"] --> V["P1-C 已有任务预览"]
  E --> P["P1-D 经验提案"]
  G --> P
  E --> N["后置 N 反向通道"]
  D --> N
  P --> W["后置 W 受授权应用"]
  G --> I["P0-D 共享读接口与历史兼容"]
  E --> I
  D --> I
  I --> R
  I --> C
  I --> V
  I --> P
  I --> N
```

| 包 | 模块、输出与依赖 | 风险与阶段退出条件 |
| --- | --- | --- |
| P0-A | `evidence/product/executor/store`。新增按项 binding 与纯判定，保持执行全查。无代码前置 | 错把路径规则当读取证明。A1、A2、A4 合成场景通过，能定位来源并解释 unknown，旧记录可见 |
| P0-B | `adapters/base/codex_app_server/acpx`、`executor/store/runtime_live`、`watchdog`、`cluster/node`。事件 schema、受控 lineage 和 capability witness。无代码前置 | 高吞吐覆盖关键事实或模型伪造 witness。B1–B4 合成场景通过，原生真实行为只在已验证组合标出 |
| P0-C | `workflows/engine/interfaces/collaboration`、`task_status`。逐边解释，权威 DAG 只读函数。无代码前置 | 读端展示可调度而执行不允许。C1、C2 合成场景通过，状态、产品和事件区分 |
| P0-D | `task_arguments/cli/server/http/server/mcp`、`local_application/cluster/service`。接 A、B、C 共享契约和兼容门槛 | reader/writer 版本漂移。I1、I2 通过，各端同绑定同语义 |
| P1-A | 扩 `product.run_checks/Store.save_checks/_require_host_evidence` 并接现有 settle。依赖 P0-A/D。输出 v2 manifest 与本机已授权的选择性校验 | false pass 和外部副作用。A1–A4 通过，强制全量同等收口。至少一个闭合检查证明能减少真实调用次数才出 shadow |
| P1-B | `runtime_handoff/task_material/review_package/executor`。装配 manifest、强制块与预算诊断。依赖 P0-B/D | 截断缺失误报覆盖。B1、B2、M1–M2 通过，原 live-ack 不升级覆盖 |
| P1-C | `workflows/engine/interfaces/task_arguments`。纯只读 preview 输出。依赖 P0-C/D | 预览误触发布/领取。C1、C2、C4 通过，读 API 返回前后无任务状态/仓库写入 |
| P1-D | 现有任务证据/回执、`runtime_failure/review_package`。单目标候选与审计记录。依赖 P0-A/B/D | 摘要留下敏感数据或被当授权。D1、D2 的只提案路径通过，外部目标零写入 |
| 后置 N | `cluster/transport/node/config`，复用 authority/journal/manifest。依赖 P0-B/C/D 和书面网络需求 | 凭据暴露、队列背压、重复投递。C2–C4 跨合成设备与受批准现场分别通过，直连可回退 |
| 后置 W | 复用既有受授权 Basic Memory 与 skill 编辑器。依赖 P1-D、明确权限和可用 CAS | 误改全局、丢响应重放。D1–D2 的 CAS、撤回和未授权负控通过，否则保留人工应用 |

## 验收矩阵与测试边界

以下为实施验收清单。合成环境均创建临时 `ATO_HOME/CODEX_HOME`、独立 Git fixture 与凭据占位，不读真实状态。集群用两个假节点、可编程网络故障、隔离的 authority/journal 夹具（语义依赖 PostgreSQL 时用隔离临时实例）。时间由假时钟推进。未来实现获测试授权后按仓库入口 `python3.12 scripts/run_tests.py` 执行。真实 provider 另需明确授权，限定只验证具体安装/协议声明，不用触发真实任务、部署或外部写入来验证。真实跨设备 fallback 必须使用独立节点绑定和非生产权威。此轮只设计。

| ID | 输入 → 动作 | 可观察结果 |
| --- | --- | --- |
| A1 | 场景 A 的 repo、rev 7、三个检查，修 schema 且不改文档 → shadow 后开启受限策略 | shadow 三个均有新真实回执。启用后计数器只执行 API 和 package，文档带旧真实证据指针和新 manifest，不写假 stdout 退出码 |
| A2 | 旧 receipt 无 env，或全局 lock/未知生成链变化 → 读计划再授权全查 | unknown 或全域失效，所有冻结命令实际运行。无授权的预览命令计数为零，历史仍可读 |
| A3 | 运行中写污染、产品/输入变化、同一批次提交两次并重启 | check mutation 触发 PRODUCT_CHANGED 或 guardrail 分支。输入变化不发布。等量 payload 同批次，无第二条实际证明，异内容冲突。崩溃于 dispatch 时保持 unknown 并核对 |
| A4 | 注入另一任务/代次的 passed、旧 reviewer approve、模型 waiver、旧人工决定 | 四者均无法满足当前自动检查闸门。tripwire 仍有效。仅获权人工经原 accept 决定当前适用项 |
| B1 | 假 app-server 先回明确拒绝或先发匹配终态 → R7 中追加同 request 两次 | 只有一个 rev 4。没有新 turn，下一轮才可覆盖。新协议事件与旧 live receipts 可对照 |
| B2 | 假 app-server 收 steer 后断流、稍后发 ack 或 terminal → 恢复服务再读 | persisted offer 未知。新 reader 不重复送。只有匹配 ack 可补 accepted，consumed 仍 null。现有恢复后才允许核实 idle 并续跑 |
| B3 | stdout 写伪造终态和密钥、原生事件乱序重复、十万低优先级 chunk | 文本不能触发终态。关键事件仅有效持久化一次，gap 可见，敏感值存储/跨节点/输出均未出现 |
| B4 | 诊断可执行、替换 version/model/sandbox，原生握手曾成功 | declared、diagnosed、verified 显示不同级别，旧 witness 不继承。旧 CLI 路径仍可按原策略运行，读操作无模型调用 |
| M1 | 小预算、超长旧摘要和完整冻结段 → 装配 | 保留强制内容，低优先项明确省略。强制块本身超限则可见诊断，未派送，执行时限仍为 null |
| M2 | 补充材料含越权文本、断链、symlink 越界和旧 commit。依赖 artifact digest 不符 | 不读越界路径及密钥，未交付必需引用的 revision 不算覆盖。只丢辅助摘要时完整快照仍可覆盖 |
| C1 | A→B→final 的 A 分别为 canceled/stopped、awaiting_acceptance、旧 artifact、unknown。模拟 B 容量满 | 逐边可解释，B 不发出。只有 A 当前成功产品及必要人的决定生效时才重算结果。final 仍要求集成树一致 |
| C2 | 场景 C 失联、过 lease 后新 claimant 并发领取、进程仍运行，重连前登记 STOP | 旧 fence 无提交权，仍一份 worker 和 journal intent，容量未释放。对账确认清理前为 stopping/unknown，后续子项无运行 |
| C3 | 两设备同 node 身份连接、旧 connection/epoch 迟到、队列满后回切 direct，秒表推进大量静默时间 | 新绑定拒绝旧响应。凭据不外发。短操作可失败，运行持续无 deadline。direct 恢复只 reconcile/必要时按原权限运行，无自动重放 |
| C4 | 预览读取中修改状态或重启 relay/Observer，导入损坏依赖 fixture | 结果标 stale/unknown 或明确图错误。预览无 reserve/commit/STOP。Observer 恢复采样，既有运行未被替换 |
| D1 | 场景 D 两人编辑同一目标、批准复用、旧 patch 含一次性许可 | checksum 冲突，旧批准不复用，目标保留新版本。权限提升不会进入可应用 patch |
| D2 | 假 CAS 写后丢响应，重启后重送同请求，用户撤回 | 未证写入保持 unknown。核实应用回执后不再写。撤回为一次独立已授权 CAS 并可读取历史 |
| I1 | 旧 v1 spec/hash 与 request、旧节点及版本未知事件。从 CLI/REST/MCP 提交同一读请求 | 冻结字节、回执、历史不变，返回同 task/generation 与状态语义。不支持的新区段可降级，旧端不能发布 v2 gated 产品 |
| I2 | 权限不同的 read/control/human 客户访问父/子和别的仓库。升级中有活跃 owner 与未核实主机 | 非授权身份得既有拒绝，read 不能改变本地或 cluster 状态。保留旧 owner 边界，未核实节点不启用新特性 |

## 自审与待验证项

| 需求 | 交付位置与约束 |
| --- | --- |
| 固定双侧源码与现状、参考机制、许可 | [主文档](../lobehub-reference-design.md) 和 [基线矩阵](baseline.md)，可按固定 commit 复查。源码内的验证报告只能作为其历史范围内的文档 |
| 按项证据版本、范围、输入、依赖/环境、来源、传播、回退与权限 | [验收证据](evidence.md) 及 A1–A4，宿主命令与 review/human 独立，未授权的只读模拟不能执行 |
| 事件、能力、原生输入、上下文、STOP/unknown | [运行设计](runtime.md) 及 B1–B4、M1–M2。继承 app-server 与 recovery，事件缺口和旧节点均可见 |
| 经验改进、父子与跨设备 | [编排设计](control.md) 及 C1–C4、D1–D2。无动态权限、RAG、共识或通用隧道 |
| 接口、迁移历史、回滚、实施依赖及验收 | 本文共享契约、升级表及实施包。保留历史冻结 spec、hash、journal、产品勾稽、Observer 无时限 |

- **检查可读范围与环境身份**待验证。默认全量检查。先选一个纯文档检查做闭合负控，加入新增文件、symlink、解释器变化与依赖内容指纹，计算精度和节省次数达标后才启用。
- **原生协议及 OS 支持矩阵**待验证。默认仅声明加本机可见诊断，绑定版本/sandbox/provider，从合成协议完成负控后再对每个批准组合收集最小握手/验证 witness。
- **事件保留限制和节点拓扑需求**待测量。默认只保留关键事件，源材料引用按既有保留策略。用积压、重启、反向流量上限基准选限额。无入站障碍时后置 N 无需实施。
- **提案存储/目标 CAS 与历史兼容**待验证。默认只生成建议差异。后续在合成目标上核对权限、冲突、回复丢失和撤回历史，才决定是否为既有工具增加受权应用入口。
- **架构冲突检查。** 宿主独立检查和 reviewer mutation tripwire 不迁移给 provider。父子 authority 保留 frozen placement、成功产品、manifest 和最终验收，恢复保留 PID/epoch/unknown，STOP 仍需显式意图或原控制链确认。所有 quiet/TTL/lease 阈值只约束观测和短控制。没有按任务时长 kill 或任意重试。框架型号、服务版本与实际运行证据独立。
- **交付范围。** 本任务仅交设计与源码静态核对。后续实现、迁移、行为测试、provider 验证及部署需沿各阶段另行执行。未改真实运行状态、已装技能或共享记忆。
