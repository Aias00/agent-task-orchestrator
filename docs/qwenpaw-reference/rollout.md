# 实施拆分、场景与验收设计

[返回总览](../qwenpaw-reference-design.md) · [源码调用链](source-trace.md) · [ATO 模块和契约](ato-design.md)

以下条目供独立实施任务使用，验收项是拟定 fixture 和观察点。本文交付仅静态核读。

## 1. 实施顺序

```mermaid
flowchart TD
    A["P0 共享状态投影与基线契约"] --> B["P1 普通原生通知的持久投递"]
    A --> C["P1 交接引用与材料来源"]
    A --> D["P2 现有 adapter 能力声明"]
    C --> E["P3 经验候选与人工应用试点"]
    D --> F["条件评估：独立插件进程或只读 advisor"]
```

| 包 | 目标、模块和依赖 | 交付与退出条件 | 风险及回滚边界 |
| --- | --- | --- | --- |
| P0 | 从 `task_material`、`runtime_live`、`executor.task_status_view`、`workflows/interfaces`、`projections`、node observation 消除三入口的证据解释差异 | 发布共享只读 serializer/契约文档和兼容映射。A1/A2/A3/A7 通过，旧字段、空值、旧历史和收据不改写 | 只有投影常量和可选字段，风险是把迟到镜像表述为实时状态。关闭新投影即可退回原视图 |
| P1a | P0 后，复用 `observer.dispatch_pending` 与 store claim/begin。涵盖普通原生通知，维持 parent pull 和业务守卫 | 新通知可 opt-in，历史不补投。A4/A5/A6 通过，send 前后 kill-point 和多次重启不增加未授权投递 | 重点是老 Observer 误读 pending，先升级并核实唯一实例。停新记录后须由匹配版本排空或保留 unknown 才能降级 |
| P1b | P0 后，`task_material`、`runtime_handoff` 和执行端启动时增加引用证明。可与 P1a 独立交付 | 证明只用既有 task/run/snapshot，与集群镜像条件一致。A1/A2/A7/A8 通过，任何提示的完整冻结约束可比对 | 旧 worker 忽略新声明可能丢语义。对必需字段按 capability 门控，回滚到原读视图及无新字段的任务，保留原摘要 |
| P2 | P0 后，`adapters/base`、`cluster/node.capabilities`、已有 doctor 与调度 preflight 共用 descriptor | A3/A6/A9 通过，无探测的节点只展示 unknown，默认运行行为维持。新版本无法处理旧协议或新任务能力缺失时可解释 | 状态误报为可用或误换 driver。可关闭 descriptor 驱动的新准入功能，再按 drain 和运行见证计划降级，保留旧 run 绑定 |
| P3 | P1b 后，用已有材料和 Basic Memory 做单项目人工试点 | A8/A10 通过，来源、评估、授权、回读和回滚证据齐全。人工路线能用即不扩大写接口 | 过期经验或 CAS 冲突。撤回候选、显式反向 CAS。原任务历史保留 |
| 条件评估 | P2 后才评估插件或 advisor，各自单独授权和验收 | 有实际 adapter 发版瓶颈或指导价值、完成隔离/版本/权限论证、具备回滚演练，才进入新的设计任务 | 版本并存和人工维护成本高，默认延期。固定版本基准与真实 provider 验证应另行授权 |

若以后确有定时触发需求，保留单一 authority。可从外部已有调度器传递 `authority_id/schedule_id/spec_sha256/scheduled_for` 的稳定 request key，经现有 submit 校验授权、drain 和容量。保留应触发时间/时区/过期策略与任务提交 receipt 的区别。旧轮次、未知提交不能补发，重复唤醒按 key 回放，missed 默认为只记诊断。暂不引入 ATO cron 表、heartbeat 执行器或“定时续启 unknown”。Observer 原样通过采样解释任务并支持已有告警。

## 2. 新旧混合与回退

1. 先锁定 freeze 和 canonicalization 的历史样本，旧 `spec_sha256`、旧 `timeout_seconds`、旧 request receipt、历史事件和校验记录逐字节保存。现有日志/evidence projection 的变动可选。新材料字段为空时维持旧字段和 hash 算法，明确需要新算法的材料用明示版本，历史按原算法。
2. P0 在 local/cluster 的三入口以同一核心投影渐进启用。P1b 首版可由既有事件格式承载新型可选记录，P2 首版用 heartbeat 可选 keys。若增列、建唯一约束或需要新节点数据落盘，按现有 schema 管理另订迁移号，先备份并演练幂等迁移，再 drain、核对 pending/unknown/reservations、停匹配进程升级。当前 ATO cluster 的可靠性前置迁移为 4→5，local SQLite 正常读历史。这份设计没有指定新的 schema 号。
3. P1a 首先使用现有通知 schema 可表达的 claim/unknown 和收据，再决定如何存新 binding 版本。只有已部署的 Observer 支持该版本的 claim 和旧记录识别时才允许产生新版 notice。durable 投递要考虑普通旧记录已可能过发送边界，历史 pending 如无法证明未发送，人工核实或隔离为 legacy-uncertain。不把它们默认为新记录。命中被老 Observer 识别的 pending 时，受版本锁/运维停机窗口约束。
4. 升级按 local fixture → isolated node fixture → 单节点/单任务自愿启用 → 已授权 repo 扩展。已提交 run 保留 adapter 版本、lease generation、observer policy 等旧 witness。wire/材料能力有缺口时仅限制相关新 dispatch。没有新能力的旧节点能继续用原兼容的任务，有未知原生 run 的节点不能凭新 boot 或 lease 过期夺取旧容量。
5. 回滚先停止新写入和新准入，再确认已在途的 offer、外部发送与产品发布可收敛，保留 unknown 及其占用和诊断。历史新事件可选不可解时给 unknown，禁止由老服务将新版 pending 视为普通可发。需要共存的记录保留只读归档或由匹配版本保管，禁止 destructive down migration。若之后整合独立的 `9ffb100`，在任务分支核对 executor、store、node 与 host recheck 的产品及结算契约后再安排验证。运行版本要用已安装二进制、服务和节点的实际见证核对。

## 3. 端到端场景

### S1 原生 turn 中收到补充材料

1. 操作者通过已有 `input-add` 追加 revision 3。task authority 校验 repo/principal 和 key，持久化 input 及 stored receipt。原 run 冻结 revision 2。此时操作者可查证、追加或 STOP。追加本身不启动新 run。
2. 集群节点在当前 fence 和 grant 内同步，`runtime_live.Delivery` 核对活跃 run 与 PID/start、thread/turn 和下一条 input，持久化 offer 后调用 steer。原生 peer 返回匹配 ack，节点记录 `runtime_acknowledged`，同 key 再交不会重复 steer。若迟到 epoch 或 turn 不匹配，仅能保留诊断，coverage 仍为 2。
3. app-server 留匹配终态，宿主对 revision 2 产物运行 checks 并结算。若 revision 3 未被新产物覆盖，`INPUT_PENDING`，DAG 不授权下游。STOP 已存在则继续 STOP。已确定 idle 时才允许显式 resume 且冻结 revision 3。新 run 带完整 spec + 交接引用，通过独立 checks/配置审阅和人工项后，产物才授权。原生 ack、check receipt 和人工 accept 各自可查。

### S2 发送原生完成通知时重启

1. 完成产物已经验收。业务宿主在既有事务中写入通知 `pending`，P1a Observer 校验 origin binding 领取并先写 `unknown`。原生队列可能成功，响应丢失且进程重启。
2. 新 Observer 看见 `unknown` 和 send witness，保持一条记录及 dedupe，不再发送。只有匹配的可信队列 receipt 可将该次投递标为 `sent`。缺证据时操作者仍可用现有 status/inbox 或父级 receipts。任务保持已验收，无人因通知 unknown 而撤销验收。
3. 对同一个父级 receipt，consumer 在存效果后、ack 前断连。它按原 cursor 再拉，用 receipt ID 去重。按已存 receipt/cursor 进行单调 ack。收据可以重复呈现且审计旧代次，ack 不改变 workflow 或人工状态。

### S3 跨节点失联与 STOP，保留旧代次

1. 子任务在节点 A 获得 generation 4/current lease。A 与 authority 失联，B 看见旧采样，调度层显示 `node_unreachable` 与保留原 execution/reservation，拒绝替代派发。进程安静或 RPC 超时不会推出失败。
2. 操作者下发 STOP。authority 落持久 STOP/epoch。旧 A 的成功事件或晚到 steer ack 不能授权产物或依赖。若节点恢复连接，execution node 先核对 PID/start 和当前 fence，再调适配器短 interrupt 和身份安全清理。拿不到可信 terminal/cleanup 时保留 unknown。
3. 恢复操作者核对外部效果和本地清理后，以原 run/token/evidence digest 记录人工对账。只有确证 idle 后显式 resume/rebuild 才进入新 generation，旧 node/产物/通知见证保留历史，现有 DAG 决定失效后继与产物重新验证。相同命令 key 回旧 receipt。

### S4 从旧对话提呈经验

1. 有权操作者从已验收 task 读取确定条件、product/base 和受限 receipt，在 Basic Memory 的授权项目记录候选。P1b 新 run 在 `runtime_handoff.build` 中看到来源-适用性索引，worker 可以请求原材料。新的工具链或 commit 变化时标 invalid historical。新任务继续独立检查。
2. 已授权项目 owner 在 Basic Memory CAS 前持久化 intent，另一个会话先更新同一条 note。旧 checksum 冲突登记，保留候选并重评，不覆盖笔记。若 MCP 超时，回读匹配目标及新旧 checksum 调和，证据不足留 `apply_unknown`。apply 不改变原任务历史或新任务的冻结 spec，任何全局应用另行授权。

## 4. 验收矩阵

| 编号 / 覆盖 | 输入与动作 | 可观察的退出证据 |
| --- | --- | --- |
| A1 正常/三入口 | 同 principal、同 repo、真实解析的本地 fixture。CLI/REST/MCP 追加同一材料，重复请求，再读 task、子任务或 final scope | 相同合法语义和摘要，权限检查先于 replay。一个 input ID/revision。CLI/REST/MCP 的状态可对照同一权威记录，父级材料不会渗到 child/final |
| A2 乱序与消费 | 通过合成 app-server peer 在 active turn 增两条输入，先给旧 turn/epoch 的 ack，再给当前匹配 ack，再给重复 ack，进程继续至可信终态 | 依序 offer，旧 ack 不能覆盖。相应 receipt 只有当前绑定更新，产品仍以冻结快照为准，未覆盖输入进 `INPUT_PENDING`，下一 run 显式选材 |
| A3 unknown/观测 | peer 已接受 turn 后断连且无匹配终态，node RPC 超时，直到多个 Observer 周期，另造同 PID/异 birth | unknown 和原容量保留，不能发布/重放/retry 或对异主进程发信号。只有匹配真实见证能解。仅有静默的模型 turn 跨多个采样周期继续运行 |
| A4 重启/重复发送 | 合成 sender 分别在 claim 前、claim 后未开始、begin durable 后、队列递交后回执前悬挂/退出，再启动 Observer | 未过 send 边界的 claim 能重新领取。后两种不重发并保留 unknown。同绑定可信回执只证明 native queue receipt。业务记录、notice 和投递含义各自可查 |
| A5 权限/绑错接收者 | 不同 principal 或 repo 查旧 key，替换绑定目标，模拟旧 question 已关、repo mute 或 AGY 无被动 transport | 读写权限拒绝或状态为 cancelled/muted/unsupported，外部 sender 调用计数为 0。明确来源失配，不暴露原目标或原文 |
| A6 STOP/跨节点 | A 失联后请求 STOP，A 迟回 generation/epoch，B 请求 lease 并试图接替，随后合法恢复者核查 cleanup | authority 保持旧容量并拒绝旧 release/publish，node journal 和当前 grant 拦住过期操作。持久 STOP、PID+birth witness 和人工 recovery 收据可读。显式 resume 后才可能合法新 generation |
| A7 兼容/重放 | 旧有 timeout 的 spec、旧 request key、旧通知 pending 与既有 review 历史，交给混合版本。分页拉两次父回执，将低 cursor 晚于高 cursor ack | 原 spec 与历史 digest 不变，旧 timeout 仍仅历史，新 policy 不复用 in-flight 旧进程。ACK 单调，旧 receipt 有历史标志。老 Observer 无法处理的新版通知不产生或主动隔离 |
| A8 产物/快照 | 给同树不同 commit、不同 material digest/node toolchain 或失效 locator，放入旧 passed/review 和一个候选引用 | 历史可查，新产物待独立验证。完整冻结目标/授权/验收在 prompt 可被比对。仅来源或产品证明失效，不导致工作副本 reset |
| A9 能力降级 | 报告支持 app-server 但 auth 未测，握手前缺本地二进制，再模拟已提交后失联。旧 boot report 迟回 | declared/installed/protocol/provider 各自可见。仅确定未派发走基线 preflight，提交后 unknown，自动切换次数为 0，旧 report 不能启新 run |
| A10 经验/应用 | 两个合成 writer 使用相同 checksum，插入一次超时和一次合法回滚。携带其他项目未经授权的候选 | 保存评价与授权 ID，应用一次且读回可验。冲突重新评估，未知不重放，跨 scope 拒绝，回滚仅能反转当前匹配版本，原任务验收保留 |

实施后若获测试授权，采用临时 `ATO_HOME`/`CODEX_HOME`、本地临时库、合成 app-server peer、人工可控的 clock/fault point。跨节点和原生真实行为需要单独授权的验收，不从这些用例定义或静态审查推导通过。

## 5. 自审和待决策

| 要求 | 本设计证据 |
| --- | --- |
| 入口、决策、执行、持久化、异常恢复及通知/验收 | [源码链路](source-trace.md) 与 [ATO 基线](ato-design.md#1-固定基线和权威归属)，总览矩阵列出差距 |
| 具体增量、接口与失败条件 | [ATO 契约](ato-design.md)，§3–6 各含场景、模块、落盘、取舍和成本 |
| 冻结目标/授权/验收、STOP、epoch、产品、unknown | [共用契约](ato-design.md#2-共用契约)、S1–S4、A2/A3/A6/A8 |
| 兼容原有瘦身和 observer_only | 共享 decision/projection/store 原路径，DAG 不移植，三入口不单独长分支。升级保护历史 hash 和旧进程现场，保持短控制时限，A3/A7 |
| 分期依赖、迁移回滚、隔离 | §1–2，A4/A5/A7/A9/A10 |
| 许可证、边界、未验证 | [源码链路](source-trace.md)，只在本文内提出独立实现。设计候选、实际运行和人工验收仍各有边界 |

待决策的默认选择是先做 P0，P1a 优先于增加新 origin，P1b 只持久化小型事实引用，P2 不探测 provider，P3 先做人审和显式 CAS。后续需确认用于 P1a 的原生队列回执具备同目标、同发送的可靠证明，以及新旧 Observer 对新版未决 notice 的治理方式。若缺其中任何一条，先交只读投影并用现有 pull/inbox。通知审计留存采用 task 政策，需配置保留时对尚有外部不确定性的记录保留最小去重摘要。QwenPaw 风险点以源码推断。本任务没有实际复现崩溃、热更新、模型效果、并发去重或部署版本。
