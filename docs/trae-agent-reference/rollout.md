# 实施顺序、兼容性与验收

[返回结论与能力矩阵](../trae-agent-reference-design.md) · [契约设计](design.md)

## 实施包

```mermaid
flowchart LR
    A["A 事实投影和证据引用"] --> C["C 可选的原生工具观测"]
    B["B Adapter 契约夹具"] --> C
    A --> D["D 可选材料索引"]
    B --> D
    D --> E["E 有独立需求时评估经验变更"]
```

A 和 B 可以分别提交，先完成读侧和夹具再决定是否需要 C。D 和 E 不阻断 P0/P1，经验治理也不授权 D 改写输入契约。

| 实施包 | 目标、落点与产物 | 依赖、风险与退出条件 |
| --- | --- | --- |
| A · P0 | `task_status`、`projections`、`executor.task_status_view` 和 `runtime_usage` 复用已有事件与回执。用 `task_arguments`、`workflows.interfaces`、本地/cluster service 和 node evidence 接同一进度视图。产物为只读投影、字段说明与静态来源表 | 基线即可。风险是把陈旧观测、同名校验或模型摘要当当前事实。退出需 CLI/REST/MCP 一致、旧数据可读、节点不可达可解释、必需引用能定位同一 run、因 STOP/验收等状态变化不误导动作。读侧无控制与通知副作用 |
| B · P0 | `tests/fixtures`、现有 adapter 与 executor/runtime reliability 测试。交付受版本控制的合成协议向量与期望写入/调用矩阵，区分 adapter 测试和宿主/DAG 判定测试 | 基线即可。风险是真实 SDK 或真实用户状态被意外读取。退出需在隔离环境下可检验 bytes → outcome → receipts，稳定覆盖 preflight、未知 terminal、输入、STOP、权限和输出污染 |
| C · P1 | `adapters/codex_app_server`、`adapters/base.WorkerRequest`、executor/Store、同一 read projection。小范围 typed 工具观测、节点能力及上限文档 | A、B 与钉住协议的证据。风险是锁竞争、凭据泄露、将工具事件误升级为控制端事实。退出需确认 registry/sandbox 无新增权限，队列满和 DB 忙时普通终态、STOP、未知判定、验收仍成立。同键和旧代次无法污染当前视图 |
| D · P2 | `task_material`、`runtime_handoff` 和 task status 只加可选索引。产物为选择/覆盖对照和可验证的大小收益 | A、B 与实际上下文压力样例。风险是丢冻结内容、外部材料过期和输入 revision 串线。退出需能解释每项缺失、选中、交付、覆盖，未知依赖不把历史证据变成当前 passed |
| E · P2 延期 | 既有 Basic Memory/skills 与项目治理记录，交付候选、评估、授权应用、CAS/回滚契约 | D 或独立维护需求与明确授权。风险是将局部实验推广到全局。退出需 scoped 覆盖、冲突不丢改动、能回滚，并以复查 hash 判断应用是否确定。无需创建在线学习服务 |

## 迁移与回滚

**历史与传输。** A 只加读段，B 是夹具，C 用版本化可选事件沿用现有 SQLite 表，D 采用现有 handoff 的可选字段。现有设计无需改 Postgres/SQLite schema、node wire version、frozen spec/manifest、旧 canonical/hash、旧 request/acceptance receipt 或默认 sandbox。确需新增唯一索引或持久表时，应作为独立显式迁移，列出 DB 前置版本、历史行处理、兼容范围、备份与离线窗口，测试新旧读样本。禁止在服务启动、读状态或回滚时隐式迁移、删除未知写入或重算历史。既有 cluster 4 → 5 schema 升级和旧超时字段回放遵从基线流程。证据引用的 schema 版本与执行协议/DB 版本各自独立。 [可靠性维护][a-runtime] · [旧超时兼容][a-observer]

**开关。** A 建议任意入口默认可读，并允许服务端关闭新增投影，期间返回原 status/trace。先做本地验证再启用集群读取。C 默认关闭，只在可声明且通过 B 验证的 adapter/protocol/node 组合开启。开关置于宿主部署策略，endpoint、task 材料与模型内容不得改开关。D/E 默认关闭。新的公共字段依服务与节点 capability 显示，旧节点不认识可选参数时 controller 通过已有 status/trace 获取原信息或报告缺少能力，禁止额外发带不认识字段的控制请求。关闭后不追加采集记录，旧证据继续由能解析的读取版本查询。只读字段变更不发通知。

| 混合版本 | 行为与核验 |
| --- | --- |
| 新 CLI/API ↔ 旧本地控制/旧节点 | 只显示有证据的旧状态，`progress` 可缺省，细粒度轨迹 unavailable。不会据此降低 gate 或重派运行 |
| 新集群控制 ↔ 新节点但旧/batch adapter | 同样投影宿主事实，capability 显示 host-only。优先检测部署的 adapter 实际协议版本，而非仅包版本或模型名称 |
| 新集群控制 ↔ 已审计新节点与受支持 native adapter，采集开启 | 读取 version 1，按照固定放置、公共 task ID、run、child generation 与 epoch 授权。部分不可达时返回不可用分量与最近观测时间，容量保持 |
| 旧控制 ↔ 新节点 | 现有读写形状继续可用。需要给旧控制兼容的节点公共返回只使用旧能力，新增段/过滤仅协商后提供。未知新事件严格按安全字段存储，旧 trace 即使读到也不影响解释、状态或重复请求 |
| 新控制 ↔ 之前已启动的旧 executor | 记录 owner 的实际执行策略/version，混合升级不改变早先持有的超时与策略。由现有锁、进程身份、未决 dispatch 决定是否安全 handover |
| 节点和部署路由混合 | 现有 TCP/Unix socket 皆沿用已配置角色。共用端口的 standalone、/cluster、/node/v1/rpc 各自授权且可独立不可达，不能因一个角色健康就宣布其他角色就绪 |

**上线顺序与核验。** 已读 Git 源码，运行版本另行校验。获新授权后先在支持的本地隔离环境读老样本，跑 B 和 A 的契约矩阵。运营窗口按现有 `system runtime-status`、cluster runtime-status 与 drain 快照分别对照 controller、scheduler、node、Observer、每个 executor 的 PID/start identity、schema/handover protocol、live owner 声明、新节点 capability 和真实 endpoint。MCP 重新发现实际工具。另核对单回环 route/Host/scope 与 node token 隔离。新代码是否已部署只由实际运行 witness 或明确的可验证包/实例标识证明，健康回包和本地 `main` 均不够。打开 A 后检查只读一致性，再给一组已授权节点开启 C。现有授权校验、只读 reviewer、guardrails、STOP、owner PID、容量与 epoch 始终保留。

**回滚顺序。** 停 C 采集、降级读取字段，已有 event/receipt 保留。控制平面仍按实际 owner 策略核对并保有 unknown 的容量。若只想回退读段可关闭开关。回退执行组件须检查 in-flight 命令和 drain/lease/STOP/cleanup 状态，再按既有兼容规则 handover 或离线升级窗口处理。P1 无 schema 变更可先回到兼容前端，拒绝通过删 SQLite/PG 状态回退。其他参考方案的交叉影响集中在共享投影、事件命名、material/handoff 回执和运行时配置。实施前按同一公共字段和回执检查交叉影响。 [运行身份][a-control] · [节点 fence][a-node] · [单回环 HTTP][a-http]

**收尾版本交叉核对。** 本地 `main` 在分析期间前移到 `f1f74fc23e342d32caaa98496168ed8a508dcd76`。相较固定基线，只新增 Codex worker 启动时的宿主 MCP 排除列表，覆盖 batch 和 app-server，变更文件为两个 adapter 和 CLI 说明。P0 夹具更新到该版本后应覆盖“仅关闭已注册并被明确排除的 server，缺失配置不新增权限”，并以合成 `CODEX_HOME` 检查两种启动路径。P1 只读工具轨迹仍需验证 native 消息归属，不能从注册列表推导调用结果。经验方案仍由主控转交材料。本文保留原固定分析基线，未更换 worktree、合并分支或核对生产主机设置。 [源码差异][a-mcp-delta] · [新增 worker 选项][a-mcp-doc]

## 端到端场景

| 场景与状态序列 | 主责和持久证据 | 允许动作 |
| --- | --- | --- |
| **Lakeview 风格的“做了什么”，但宿主验证失败。** R5/attempt 1 报告工具写补丁、原生工具测试成功 → worker 结构化完成 → C1 宿主检查退出 1 → 进入返工。模型措辞和原生 `tool_lifecycle_v1` 可缺失 | adapter 负责匹配工具和 turn。executor/Store 负责 dispatch 与 `checks_finished`，C1 绑定 R5 和产品 P1。projection 给出“主机检查失败”并引用 C1，工具观察若在配额内有自己的 op/row ID | 查看输出允许的摘要、读取 C1。仅沿现有 repair 或人工选择 STOP。禁止把 worker 信号/工具成功显示为独立测试或人工验收 |
| **轨迹可读，执行断线后重投。** 跨节点 child G4/E7，原生 tool result 早于 start，结果重复。宿主死在已开 dispatch 且无可信终态时。下一次控制读为 unknown，节点重启并迟到旧消息 | 原节点 SQLite 只留已接纳观察和 open dispatch。controller 保留远端原因、node journal、lease 和 slot。STOP 完成进程清理核对后，人工向同 run/token 提交 reconciliation receipt。重复同请求键只取既有 receipt，变更 payload/代次则冲突或 STALE | 先核对外部效果和 STOP。需要时走人工记录对账。只有核对通过、合法 resume 才另起运行。旧产物引用是历史，禁止把旧消息变为新代次事实。调度器不重派未决副作用 |
| **可控变量与可重复验证。** 同一合成流程只改变 terminal 帧的 turnId，正常变体收到合法结果并进入宿主检查。错 turn 变体丢掉外来终态，EOF 后 unknown | B 的 fixture id/version/hash 记录变化和精确预期。adapter 验证 fresh thread/turn，executor 生成 dispatch/terminal 或失败证据。状态投影读取独立临时 SQLite | 比较契约和回执。仅临时夹具。这类实验输出不供生产收据、依赖放行或模型效果排行 |
| **交互输入与可靠交付。** 批处理选中 revision 3，运行中收到 revision 4 → late input 尚未覆盖。原生 opt-in 的另一个变体 ack 4 后运行结算前读取，仍显示 ack/covered 各自状态 | `task_material`、`runtime_live` 和 finalizer 分别记 snapshot、offer/ack/unknown、product binding。父任务子产物及最终验收由 DAG 核对权威输入版本 | 查询事实、继续读/STOP。待 verified idle 后授权 resume。ACK 缺失需对账。即使文本摘要已包含 revision 4，也不得发最终完成通知或放行依赖 |

## 验收矩阵（供后续实施）

用隔离 Git worktree、临时 `ATO_HOME` / `CODEX_HOME`、synthetic stdout/stdio/PG 测试环境、假的时钟和身份验证。下表没有运行。实测由后续单独授权的测试任务进行。

| 编号/包 | 输入与动作 | 可观察结果 |
| --- | --- | --- |
| V1 A/B | batch 合成 worker 返回 completed，宿主全部通过且 reviewer=null，有 manual criterion。用同权限 CLI/REST/MCP 读进度，接着人工 accept | 读侧同一 run、receipt、product/base。Standalone 的 completed 和人工 pending 可并存，accept 后只更新绑定产物的人工 fact。对子或 final 的等价夹具，DAG 保持 awaiting_acceptance 直到合法人工回执，父完成才入 outbox，原去重语义保持 |
| V2 A/B | worker 或工具声称“通过”。宿主命令失败。配置 reviewer 的另一变体即使通过检查也修改 worktree | 分别暴露失败 check receipt 和 `MUTATION_VIOLATION`。禁止放行任一失败产品。source、actor、命令诊断与 verdict 可定位，提示不覆盖权威结论 |
| V3 B/C | native fixture 重复 start、result 先到、同键异结果、旧 thread/turn 的 terminal 掺入 | 同键同内容不增加行。矛盾有争议。先显示 start 未观测，合法迟到补齐。外来终态不关闭当前 dispatch，合法终态加完整结构化返回才进入验证 |
| V4 B/C | 运行中注入 writer 锁、爆量拟采事件、模拟 worker/observer 崩溃与重启。丢最后 terminal | 有界队列及存储，观测标 best_effort。重启后无工具/通知盲重发。无 terminal 的 dispatch 留 unknown。采集关闭或失败不阻塞正常 executor、STOP、host 检查 |
| V5 A/B | 合成 EAGAIN、typed 429（pre_execution with no effects）、提交后同 429、真实 auth 拒绝及超过可接受 Retry-After | 仅确定未执行且无副作用的已分类瞬时故障在现有上限内按最小等待受控重试。提交后 429 保留 unknown，auth 显示来源，过长延迟保留诊断。对于证据不足的 batch 继续 unknown，不按字符串升级 |
| V6 B/C | 两次 STOP，其间 PID 已复用或原生 interrupt 回复迟到。并行提供旧 epoch 的结束帧 | 原请求幂等回执。PID birth 错误不信号。同 turn interrupt/短清理经过原 fence。旧事件无新权限。未经清理验证仍有 unknown/cleanup blocker，无容量释放或新 worker |
| V7 A/B | 节点 A 执行 G1，B 上 controller 读证据。令 A 心跳过期/RPC 断线。模拟授权用户重投同 reconciliation key 与无授权另一主体读引用 | 返回 `node_unreachable`、时间和绑定，G1 占用不变。恢复后新鲜引用仍指 A。未授权在读或 receipt 回放前拒绝。同 key 同 payload 回原结果，冲突不重复执行 |
| V8 A/B | 将已验证 child 的 base/tree、manifest/依赖或输入 revision 更换，再读当前 parent/final。重放历史请求 | 待核对产物与 final 不被旧 passed 放行，历史 hash/收据一致。旧结果仍能按旧代次查阅。是否重跑由冻结 DAG 与授权操作决定 |
| V9 A/B/C | 合成 60 分钟静默的匹配 owner，停止 Observer 一段虚拟时间再启动，同时测短 RPC/锁失败 | quiet/unavailable 有明确观测来源，执行 `execution_deadline:null`，无时限 kill、替换或 lease 释放。短 RPC/锁、STOP grace 和 cleanup 仍按原有边界返回 |
| V10 A/B/C | 原生请求扩权限，在 stdout/stderr、工具参数、URL 注入假密钥，再经独立 listener 和单回环代理查相同任务 | 申请被现有策略拒绝。公共摘要、轨迹和 API 不包含注入秘密。不加 provider token、网络或沙箱权限。无跨角色调用和仓库越权 |
| V11 A/B/D | 一次输入 append 重投相同键/不同正文，晚 ACK 与 STOP/新 revision 并发，handoff 缺一个材料 | 相同内容只一条 receipt，异内容冲突。late ack 不推进已核定 coverage，旧快照和冻结 hash 原样。缺项可读，目标授权与验收全文保留 |
| V12 B/E | 两候选同时基于 checksum X，先应用 A，再给 B 原 checksum，随后授权撤销 A | B CAS 拒绝并保留两条历史。撤销产生新版本且恢复已批准范围，下次授权任务才应用。旧任务/全局范围不被静默变更 |
| V13 A/B/C | 旧 DB 事件/旧 node/新服务混读，再关闭 C 与 A 回退读侧 | 原请求形状、run history、spec/product hash 和回执值可查。旧能力明确，关闭后无新观测。原生控制、验收与单回环既有路由仍正常 |

## 自审与待决策

| 要求 | 文档落点 |
| --- | --- |
| 固定双侧源码、入口 → 决策 → 执行 → 落盘/异常 → 通知/验收，宣传与事实分离 | [调用链与来源](source-analysis.md) · [差距矩阵](../trae-agent-reference-design.md#能力差距矩阵) |
| Lakeview 时延、失败、证据对齐。trajectory 记录、重放和隐私。完成与真实验收 | [Lakeview 和原始轨迹](source-analysis.md#lakeview-和原始轨迹的对齐程度) · [事实与工具轨迹](design.md) |
| 取舍、落点、契约、稳定 ID、并发/幂等、留存。CLI/REST/MCP 与 local/cluster 一致 | [增量设计](design.md) · 本页迁移、场景和 V1–V13 |
| 保留输入/授权与产品绑定，审查、人工验收、STOP、unknown、PID、lease、epoch | [ATO 权威链](source-analysis.md#ato-的权威执行链) · 本页场景、V1–V11 |
| 分阶段路线、退出、兼容回滚、许可和未执行边界 | 本页实施包、迁移与验收 · [许可](source-analysis.md#配置评估和许可) |

**待决策与推荐默认。** 实际 native CLI 构建、协议 item 字段与支持矩阵、混合部署版本、SQLite 热点和读取成本都待实施前验证，本轮不依赖这些信息。推荐 A/B 先行，确定性摘要默认，当前证据不足时显示不确定。无现场排障需求和已审计原生协议时保持 C 关闭。样本预算以隔离故障注入和观测写入负载决定。材料索引、模型自由文本摘要和经验自动应用保持延期。缺失的观测或通知 receipt 有各自 unknown，模型、文件和进程证据不会合成“已验收”。

**ATO 瘦身与 observer_only。** 沿用已有任务接口、少量结构化字段、事件表、共享投影、适配器和回执，不增 provider/调度器/事件总线/产品 UI。Observer 继续定期采样，新增读取和可选原生观测不进入执行、调度、发布、验收或通知判定。任务、宿主检查及 reviewer 无执行 wall-clock，静默从不触发 kill。短通信、锁、STOP 清理继续有界。 [业务瘦身][a-slim] · [Observer 执行策略][a-observer]

[a-runtime]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/runtime-reliability.md
[a-observer]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/observer-execution-policy.md
[a-control]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_control.py
[a-node]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/cluster/workflow_node.py#L109-L168
[a-http]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/colocated-http.md
[a-slim]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/business-slimming-implementation.md
[a-mcp-delta]: https://github.com/Aias00/agent-task-orchestrator/compare/a56573469b3941c542b9c48fa59f6cf5e97a74ec...f1f74fc23e342d32caaa98496168ed8a508dcd76
[a-mcp-doc]: https://github.com/Aias00/agent-task-orchestrator/blob/f1f74fc23e342d32caaa98496168ed8a508dcd76/docs/cli-and-spec.md#L96-L101
