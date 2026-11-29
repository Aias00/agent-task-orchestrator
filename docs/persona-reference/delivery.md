# 实施、迁移与验收

[返回入口](../persona-reference-design.md) · [源码分析](source-analysis.md) · [ATO 契约](ato-design.md)

以下为后续实施包及验收设计。本轮检查文档内容和 Git 差异格式。测试、provider 交互和 rollout 均须另获授权。

## 实施依赖与工作包

~~~mermaid
flowchart LR
    A["A 本机待办读投影与身份合同"]
    B["B 真人答复回执与必要通知"]
    C["C 集群来源摘要与跨设备查询"]
    D["D 原生会话能力与解释"]
    E["E 材料来源与覆盖证据"]
    F["F 知识变更候选"]
    A --> B
    A --> C
    A --> D
    B --> C
    C --> E
    D --> E
    E --> F
~~~

| 包 | 目标、范围与落点 | 依赖、产物、风险与退出条件 |
| --- | --- | --- |
| A · P0 | 本机授权跨任务聚合。projector 从 questions 和 task/status/receipt 生成 v1，支持 standalone、parent、child、final。落点 projections、Store、task_arguments/contract、server/CLI。 | 无前置。产物为分页合同与本机实现。避免越权计数、不同日期顺序和重复父子条目。退出为正常、撤权、cursor reset、legacy 条目和格式检查通过。 |
| B · P0 | 真人答复发生实例、原子业务回执、统一必要通知状态。落点 inbox、store、local_application、request_journal、Observer 与 verified queue。 | A。产物为答复回执、安全重复响应、目标配置和 outbox 增量。留意跨 SQLite 提交/断线窗口。退出为竞答、崩溃点、muted、unknown、已关闭提醒、失效及 STOP 负控成立。 |
| C · P0/P1 | 集群权威汇总与主控同一条目两端查询。落点 ClusterService、DAG capture、node evidence/command journal、PG 显式迁移，复用原单回环代理路由和远程 HTTPS。 | A、B。产物为有覆盖状态的 PG 摘要、版本化 node 接口及 fence 后的答案 receipt。风险在 stale epoch、旧节点漏项和混部署。退出为跨节点角色隔离、两端竞答、重启对账、页断档和旧节点降级验收。 |
| D · P1 | 扩 status/explain、adapter/doctor、runtime_evidence 等现有视图。只纳入已拥有的 transport 能力，多端说明同 Task/Run/session/turn。 | A，可与 B/C 并行。产物为能力/身份/时间字段。风险在 origin 与 worker thread 混淆和把历史当活态。退出为 stale、unsupported、node unavailable、STOP 回执和 quiet 样例可辨。 |
| E · P2 | 增材料 provenance 和 handoff/coverage 字段，保留现有验收和 scope。落点 task_material、runtime_live、runtime_handoff、workflows/collaboration、evidence，沿扩展契约。 | C、D。产物为跨 authority 一致的材料引用及重检条件。风险在快照摘要不兼容、晚到覆盖。退出为素材范围、幂等、旧 hash、owner 调和和产品失效验收。 |
| F · P2 可选 | 用原 evidence 记录知识/skill 候选和评估，接已授权的现有工具，单独 human apply 和 CAS rollback。 | E 和明确实际需求。产物为候选与应用/回滚凭证。风险在全局用户数据和工具外部副作用。退出为冲突、撤权、结果未知及回读回滚验收。 |

A–D 可作为后续独立 ATO 任务提交。B 的本机材料不等待远程节点。C 的移动使用可先用同一可信 ATO endpoint 的已有 CLI/MCP/REST 客户端。P2 只有主控确有来源核对需求时启用。任何包均沿现有任务操作和产物协议交付，评审配置按后续用户授权。

## 迁移、混合版本、开关与回滚

1. **保护旧证据。** 禁止重写 canonical spec、base、原授权、acceptance、历史 product/hash/receipt 和 timeout metadata。老问题仅依据已有 request_id 展示 legacy occurrence，未知 actor/run 或时间保持未知。不补造成技术见证。老通知任由原凭证解释为历史，升级不重扫完成或重发未知。旧 input digest 保持原计算路径，provenance 可作为版本化旁证，若进入未来新契约只影响新 revision。一次调和要比对实际 server、scheduler、Observer 和正在运行 owner 的 witness。
2. **持久化升级。** A 可先做只读。B 需要 nullable 字段或小的 business receipt 表与索引，由显式、可重入 SQLite 迁移在相应服务 drain/停写后进行。C 新增 PG 摘要、水位和可选回执绑定独立迁移，遵循现有 cluster migrate、权限/registry 与 quiescence 检查。node journal 的追加字段也须声明版本。先静态审核迁移对新旧 schema 的 reader/writer 约束，持久试验只在隔离 fixture 数据。history 行不改，回填视图须从可验证来源，不合成过去的呈现。
3. **渐进启用。** 推荐 read projection、receipt v1、主动通知统一栅栏、native witness、provenance 可独立关闭。先启只读，对比现有 status/证据。再在少量 repo/consumer 启动 B。确认零跨角色和无重复后再启用 C 版本门槛。驱动还读旧合同，缺新能力时明确打印缺口。新写入只在整个 writer 路径升级且授权后启用，当前节点未知/不支持时拒绝 v1 写。
4. **回滚。** 首选关闭新投影/通知开关，保留新记录并读原 task/evidence。已发送、unknown 和 claimed 均保留，处理中使用当前 owner 对账。禁止启两个 Observer 发送同一 outbox。要回滚二进制，先 drain、确认 writer 兼容和有界未决控制，依正式维护计划切换。若旧 writer 不能保留新证据，则保留兼容的读/写版本直到完成对账，再进行离线前向兼容回滚。无计划不降数据库版本或丢历史。现有 HTTPS/UDS route、环境及权限独立，不借新 feature 代替原运行角色。
5. **交叉影响。** 协作文档曾引用 `9ffb100` handoff 并行分支。已核对 `9ffb100` 未成为当前 HEAD 的祖先。当前基线已有运行可靠性 merge `d5f8b8f` 和 `runtime_handoff`，设计直接沿用已合接口。未来若还有分支同时修改 executor/reviewer/store/node/CLI，按落盘和控制边界比对，不预设可合。LobeHub 等参考任务同样只产出分析，其建议将来可在编排边界共用，当前文档路径独立。 [协作文档](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/task-collaboration.md) · [运行交接](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/runtime-reliability.md#maintenance-and-controller-handover) · [单端口路由](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/colocated-http.md)

| 组合 | 读与写的建议行为 |
| --- | --- |
| 旧 client + 兼容新服务/节点 | 原 API/旧 task inbox 与现有状态。已有权威请求按原结果重放，旧客户端可忽略新字段。仅收到旧视图的写仍经原 scope、question、product 及节点 fence。 |
| 新 client + 旧服务 | 发现缺 v1 时回到原 task inbox/status/receipts，显示当前版本无聚合/扩展身份，不能伪装 view freshness 或自动试更新接口。 |
| 新控制端 + 旧节点 | 前提为现有 schema/协议和执行策略兼容。旧状态可用时显示，缺问题摘要的节点标记 partial，禁用 v1 节点动作。原能力和存活由旧 owner 证据决定。 |
| 全部支持 v1 + 非原生 adapter | 聚合与 ATO human 回执都可用。batch material 用下一 Run，原生动作报 unsupported 或 unknown。 |
| 全部支持 v1 + opt-in Codex app-server | 有同 binding 的握手与 Run 所有权时展示现有 steer/interrupt 窄动作，origin/sandbox 不能混用，真人原生权限代理仍未启用。 |
| 新控制端 + 运行中的老 executor | 区分控制端响应版本与 owner launch policy。旧 Run 可能仍按旧期限执行。按已授权 STOP/调和或自然结算收尾后，才可启动使用新策略的 Run。 |

## 与 Persona 特色关联的端到端场景

| 场景与步骤 | 状态、主责与持久证据 | 允许动作 |
| --- | --- | --- |
| **手机和桌面处理同一次提问。** 子任务 K 的 generation 2 需人决定。主控桌面收到必要提醒，手机从现有可信入口读取聚合页并回答，桌面用同一项刷新。 | 节点 Store 问题与 DAG receipt 显示 open，Observer 按 occurrence 写通知回执。PG queued 后节点在同一业务事务写 actor/decision receipt，列表变 answered，原 run 状态保留。旧通知打开后读当前版本。 | 手机 human principal 提交，桌面可看。保持用户显式 resume，重复同文只读已有凭证，旧 generation 或异文拒绝。receipt ack 无法回答问题或放行依赖。 |
| **同一任务的原生/历史视图。** 手机上看到可选 app-server Run R 的 thread A/turn T，节点离线，桌面稍后回到相同 ATO Task，还能看上次摘要。节点恢复后 T 已结束或 Run 变 R2。 | status/evidence 写已见证绑定和时刻。失联只标 node_unreachable/unknown，历史条目只读。新样本按 node/Run/epoch 更新，R2 可由 handoff 接续但 native_binding 不继承。 | 失联可看历史、读取命令与必要时请求现有 STOP，未知不重开 run、不把旧 A/T 作为 steer 目标。新可写动作必须匹配当前 Run/turn。 |
| **离线通知跨进程恢复。** Observer 启动队列投递后断电，任务问题仍未答，主控手机上线。随后同一次 push 或轮询响应重复到达。 | SQLite outbox 已写 unknown 和 attempt。新 Observer 按身份读原 receipt，不从 pending 新发。客户端 scope+cursor 重新取同 occurrence，按 item/version 去重。用户阅读/回答是独立记账。 | 可主动看并在权限内回答，无匹配传输回执时仅人工核对，不能补假 sent、重放或自动通过。 |
| **连接器式来源追加但不接入产品。** 用户手工将外部文档某固定版本引用添加到子 Task，追加时原 run 正在独立检查。 | task_material 记 actor/来源/revision/hash，DAG 现有输入 manifest 与产品 coverage 仍指旧 revision，晚到成为 INPUT_PENDING。最终验收由产品和手工 receipt 决定。 | 看引用、检查旧/新产品差异，按原合同显式 resume 或 rebuild。外部文本不能更改 frozen spec、提高权限或充当 human accept。 |

## 待授权验收矩阵

每行只规定将来应当观察的结果。先用临时 ATO_HOME/CODEX_HOME、隔离仓库、synthetic RPC/adapter、临时 PG 和假发送器。真实设备与 provider 要另行授权并单独报告。样例为设计预期。

| 包 | 输入与动作 | 可观察结果 |
| --- | --- | --- |
| A/C 正常聚合 | 两个 repo，含一个 parent、两个 child、final 和独立任务。以只对一个 repo 有 read grant 的主控分页。 | 仅可见授权 task，parent/child 定位及同一 occurrence 去重，另外 repo 计数、摘要和 cursor 不可见。CLI/REST/MCP item 意义相同。 |
| A/C 重复/乱序 | 第 1 页后新增、关闭任务并离线，重拉同 cursor，再提供旧 cursor 和较旧 node 样本。 | 快照页无跳读/重项，新页刷新可见新版本，旧样本不逆转已确认关闭，超限返回 reset_required，复查当前过滤权限。 |
| B 多设备竞答 | 同一个 question 同时接收两个有授权设备的相同/不同答案，以相同传输键更改目标。 | 一个决策及 actor 记录，同文复用原凭证，异文冲突，同键异参数拒绝，状态只到 answered，不创建新 run。 |
| B/C 权限拒绝 | worker/control bearer、撤销 human bearer、伪造 actor/device_ref 或从未授权 repo/node 复用 receipt key。 | 服务/节点授权拒绝在业务写入及回执吐出之前发生，actor 由可信上下文赋值，trace 无 secret，原 question 保持。 |
| B 崩溃/重启 | 在 question 提交后但 transport receipt 落盘前断开，在通知 claim 前、claim 后及写 unknown 后分别中止。 | 查询恢复已提交 decision，只取回未跨传输的 claim。unknown 保留，历史不补发，其他事件仍能送。 |
| B 通知/呈现 | 紧急 question、静默阶段、已呈现问题、同任务完成、明确无人处理的失败、旧完成、unsupported origin。 | 仅适用的逻辑通知一次，历史/阶段静默，unsupported 可主动查。sent/presented/answered/accepted 各有独立证据。 |
| C 代次/节点重连 | node N1 的答案命令入队，lease 更换、原 child rebuild 至 gen 3，旧 N1/N2 的消息乱序返回。 | 旧命令无法作用于 gen 3 或新 node，重连只纳入匹配 witness。PG 仍可见原关系、command/node receipts 与 stale reason。 |
| C/D unknown | 请求 node 超时、最后 heartbeat 过期、节点不上报匹配进程身份。 | 原 run/reservation 保留，状态显示未知和最后证据，不启动替代任务或释放容量。只有确定未执行且无副作用或独立调和才继续。 |
| D STOP | native turn 长时间 quiet，发 STOP 后返回 interrupt ACK，延迟/遗漏终态，并模拟 PID 重用。 | 未发 STOP 时安静继续。ACK 只记录已请求，旧 PID 身份不被 signal，缺终态保持原证据未知和现有 STOP 栅栏，确认清理后才可按授权恢复。 |
| D 会话查询 | 两个设备读同 Task，一次是真正活的 native binding，一次只有历史。 | 同 active binding 明确同宿主/Run/turn，切换旧来源只能读，不能 live steer。origin 通知 thread 不会出现在 worker 操作目标。 |
| E 输入/证据 | 连续 append A、重复 A、晚到 B，断掉 steer ACK，child 有固定产品，变更 check/env/依赖。 | 同键同 revision，乱序不提高覆盖，未知需调和，晚到输入阻挡完成，有 pinned 产品需显式 rebuild，改变绑定使旧证据不可用，旧 receipts/history 不变。 |
| F CAS | 有候选、过时 before_hash、授权被撤、变更提交后丢响应、回滚前外部已修改。 | 过时/撤权不写，未知以读回和 hash 对账，外部变化不覆盖，复用现有长期工具产生独立回执。 |
| A–D 混版本与回滚 | 带旧 spec/历史 timeout、旧 outbox、活 owner 的混合部署，用现有三路 UDS/回环代理，切换 feature。 | 旧 SHA/receipts 不变，缺能力明确呈现，跨路凭据拒绝。关闭开关后原 task 接口可用，旧 unknown 不重发，执行者版本与响应者分别可查。 |

## 交付自审与待决策

| 自审项 | 证据与落点 |
| --- | --- |
| 固定基线、调用链、能力分层、网络和许可证 | [主文档](../persona-reference-design.md) 与 [Persona 源码分析](source-analysis.md)，链接固定 SHA。 |
| 增量、字段与归属、权限、幂等、故障、迁移和回滚 | [ATO 契约](ato-design.md) 与本文迁移和分阶段矩阵。 |
| 冻结授权、STOP/unknown、PID/lease/epoch、DAG/产物、证据互斥 | [主文档约束](../persona-reference-design.md#设计约束)、[ATO 契约](ato-design.md) 与 STOP/unknown/证据验收。 |
| 与 ATO 瘦身兼容 | 使用既有 task 入口、投影、DAG、通知、SQLite/PG journal，无模型循环、连接器市场、常驻中间层或第三方强依赖。 [瘦身历史与当前结构](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/code-slimming.md) · [ATO 架构](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/architecture.md) |
| 与 observer_only 兼容 | 状态/通知独立于执行控制，无 wall-clock 或静默自动 kill，短 RPC/锁/STOP 有界，原样保留历史字段与活 owner 策略。 [Observer 策略](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/observer-execution-policy.md) |
| 与参考产品代码的边界 | 源码只读后独立设计。许可证与第三方 notice 已阅读，文档不移植代码和素材。 |

近期需决策的只是首批主控注册主体和通知单路由。推荐默认沿用经验证的原 Codex 会话或明确登记的主控会话，其他设备通过授权拉取。统一集群索引需要实际数据量和 freshness 预算，推荐以小页和原有 reconcile tick 起步，再依隔离验收调整。当前现场安装服务版本、真实移动链路、Cindy steer 模糊回执、Persona 各 runtime 的真实写能力和 ATO 各 adapter 的跨设备支持都待独立核验。这些未知分别约束可用能力和 rollout，不影响本文的设计交付。
