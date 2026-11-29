# 兼容、实施与验收设计

[返回设计总览](../pentagi-reference-design.md) · [固定源码](source.md) · [拟议契约](contracts.md)。

本页是后续独立实施任务的候选 scope 和验收条件。本轮完成文档和静态检查。所有行为、混合版本、跨节点与真实运行环境的验收都待用户另行授权。

## 1. 迁移与回滚

1. **存量语义。** 现有 spec、规范化摘要、请求键回放、Run、历史检查、输入、产物和验收收据原样保留。P0 从旧历史投影可证明的部分，缺身份/版本记 unknown。新增活动和来源均是侧挂证据，不进入旧 spec hash。新增任务参数若未来必须冻结，采用显式版本且旧请求继续用原 canonical hash。上线前确认 `trace` 或 SQLite 公共查询对新增事件 kind 的处理，避免新记录挤掉旧视图有界窗口中的证据。
2. **迁移分层。** 先发只读投影，保持原存储结构和 Node RPC 1。需要活动唯一索引、清理标记或新字段时，提交该包的明确历史到目标 schema 迁移，给老事件留空，迁移前后比对既有 row count 和 spec/receipt hashes。任何本地 schema 变化使用既有明确升级入口。若集群 authority 以后确需新表，沿用显式离线 PostgreSQL migrate，先 drain、核对执行进程和保留容量、确认未决命令和资源清理；当前 HEAD 的迁移源码明确接受 PostgreSQL 旧 schema 1–4 和当前 5，迁移会核对策略 hash、lease 和未决命令，旧服务停止需要操作者先行确认。源码接受旧版本也需要在获授权后核对现场的实际数据及排空条件。本设计不更改 authority 或引入隐式启动迁移。
3. **发现与分发。** 建议用部署级只读活动 section 可用性和独立的 writer 开关控制，不塞进旧 task spec。真实服务报告当前二进制、schema、wire、adapter 版本及实际运行的 PID/birth 与有效执行策略。控制器经真实执行节点声明或已认证的成功只读响应判定 section capability。发现未知时，读取已有 status/trace，并显示新证据不可用。混合部署无法证明 schema、adapter 和运行过程能兼容时，维护窗口升级。[维护与接力][runtime] · [UDS 角色][ports]
4. **回滚顺序。** 停新写入及可选建议/来源投递，保留新历史和 unresolved 标记，关闭新 section 路由时仍能读原有 evidence。可直接回滚到能安全忽略新增记录和字段的版本。若旧二进制对当前 schema fail-closed，保留兼容读取的新二进制或用经批准且能保全切换后历史的迁移方案。备份验证与写边界需先确认，单纯恢复旧备份可能倒退 epoch、掩盖未知效果或丢历史。通过既有 drain/reconcile/STOP 路径处理活跃工作，保留 reservation 和节点 fence，明确恢复的版本与观测后再 reopen。不开启新功能也能继续使用已有 batch、app_server、端口分流和通知。回滚技能/记忆使用各自 CAS 与回读回执。

| 控制器/节点或 adapter 组合 | 可观察结果和允许动作 |
| --- | --- |
| 旧控制器 + 旧节点 | 旧接口原行为和 version gates |
| 新控制器 + 旧节点，同 schema/wire 且确认允许混用 | 用旧 status/trace；新活动不可用或旧投影。禁止推断原生子活动，旧 control 规则照常 |
| 旧控制器 + 新节点，同 schema/wire 且确认允许混用 | 新 writer 默认关闭。兼容旧 RPC 与响应，显式验证未知 kind 的旧读路径。不能兼容则按离线切换 |
| 新控制器 + 新节点，batch 或未适配原生协议 | host/process/dispatch 投影可用，原生明细 `unsupported` 或 `unknown`。没有观察能力的 adapter 仍用原执行 |
| 新控制器 + 新节点，已验证的 native 协议 | 先只读，再单节点或单部署开白名单事件。兼容失败不回退为额外执行、不改变活跃 Run |
| 任一角色 schema、权限策略或 wire 不兼容 | 现有拒绝与维护流程，活动降级限只读，不放开写命令或跨站派发 |

2026-11-29 的历史部署笔记和源码中的版本不同。本轮没有在真实 service/launchagent、数据库、M4 或 provider 上核验、迁移或启动。后续授权的现场升级需在同一时间点拿到本机进程启动版本、控制与节点角色、实际 DB schema、wire、健康/可达性及旧活跃 Run 的 owner 证据。可用时从 `runtime-status` 读取，旧服务缺该入口就标未知并由操作者核对安装清单。 `9ffb100f1f9ed9a80b9b3b5e03991f70bedaeb8d` 为另有分支的宿主交接设计，基线的 merge-base 为 `f32345a`。若后来合入，P1 材料及 P2 recheck 应在 `executor.py`、`store.py`、`reviewer.py` 和 node settlement 对齐，避免重复添加单机 host-validation 信号；其范围也不能自动推广到 cluster/DAG。其他参考任务独立推进。 [宿主交接分支](https://github.com/Aias00/agent-task-orchestrator/commit/9ffb100f1f9ed9a80b9b3b5e03991f70bedaeb8d) · [执行可靠性][runtime]

## 2. 后续实施包

```mermaid
flowchart LR
  A["A 只读活动投影"] --> B["B 原生活动验证"]
  A --> C["C 监督建议与材料来源"]
  A --> D["D 现有执行环境回执"]
  C --> E["E 证据适用性与经验引用"]
  D --> E
  B -. "可补充观察证据" .-> C
```

| 包 | 目标、范围和落点 | 可交付产物 | 风险与退出条件 |
| --- | --- | --- | --- |
| A / P0 | `workflows.interfaces`、evidence、server、CLI 与 cluster node route 对旧事件做同契约页。先本地再带受权跨站读取。零写入扩张、零 schema 变化 | 版本化字段、既有 status/trace 兼容、site/coverage/cursor 说明和示例 | 确认同一绑定跨传输一致，权限拒绝不泄露身份，旧节点返回 capability，断联区分未知和空；无需新增队列或全局排序 |
| B / P0 | A 之后。给 `WorkerRequest` 增加可选 sink，验证支持的 Codex 协议项，`Store` 提供短事务去重，页面返回缺口 | 已验证 item 版本表、封禁原始参数与凭据的记录白名单、写入上限、静态旧 spec/历史保留核对和需要的显式迁移 | 假 peer 证明重复/乱序、崩溃及限额故障不改变状态；接口缺稳定子 Agent identity 时只上支持项，对缺项明确 unsupported。真实协议采用单独授权验收 |
| C / P1 | A 之后，B 可补充信号。 `watchdog.Sampler`/status 规则建议与 `task_material`/handoff 来源证明 | 现有建议状态和 material 引用，示例 CAS，明示 covered、ack 与 spec 冻结 | 无自动模型、派发、扩权或中断。旧快照和换代建议清楚过期，原 Observer 长任务策略和 STOP 行为保留 |
| D / P1 | A 之后按实际需要。扩展 `runtime_control`、`sandbox`、executor 和 node journal 既有环境/身份/清理证据 | 作用域与能力检查、进程回执；独立后续包才评估资源管理者 | 对权限拒绝、PID 复用、创建响应丢失、STOP 并发、跨站失联均只做原授权动作。不增加默认启动服务 |
| E / P2 | 依赖 C 的 input provenance 及 D 的环境身份。 `evidence`、`product.run_checks`、`joint_review` 增加适用性诊断。已有 Basic Memory/skills 引用候选 | 以现有 receipt 为中心的 binding 和候选决策/回退记录。默认重跑检查 | 失效路径完备，历史 passed 不被复制。评估或批准失败不改记忆。若不能证明封闭检查或确切收益，结束于诊断和引用 |

未来每包可以单独派发设计明确的 ATO 任务，测试授权与实际切换另行指定。实现时用 synthetic fixtures、临时 `ATO_HOME` 和 `CODEX_HOME`，cluster 使用隔离 PostgreSQL 和本机假节点。无 provider、生产数据、第三方工具容器依赖。

## 3. 端到端场景

### 场景一 角色委派与工具回执，宿主照常独立验收

父任务 generation 3 的文档子任务在节点 B 执行，带冻结输入 revision 4。匹配的原生 tool/item 事件先完成，再报告该子活动开始，且完成事件重复到达。Adapter 校验身份，执行节点的 activity 回执以稳定事件 ID 折叠，并保留乱序开始的历史。此时状态仍是 running，控制器可查活动和请求 STOP，依赖不能启动。收到匹配的 turn terminal 后进入 host checks。宿主写同产物 ID 的 check；若配置 review 和 manual criteria，则分别等 review 和人工 accept。 `Engine` 只在满足冻结条件后写 pinned artifact/child receipt 并释放依赖。原生观察对象一路没有调度身份。对应参考的主链、角色委派和 tool log，但由 ATO 的验收链定责。

### 场景二 执行节点失联、重复命令与 STOP 清理

父任务固定在节点 B 的实现 Run 已写 worker dispatch intent 和声明，结束前控制器失联；原生请求可能触发有副作用的已授权外部操作。authority 保留该 run 的 unknown/占用。调度器新 lease 或重复命令按同一 command_id 使用已持久 node journal，在可达时核对对应 run、PID 出生身份和原活动回执。旧 epoch 的结果作为历史，不能解除现 owner 的栅栏。停机时先持久 STOP，仅当前工作节点按匹配进程/资源认领并尝试短时清理。PID 被复用时不发送信号给新进程。清理失败或外部副作用不清楚时保留未决证据，禁止自动换节点重跑。授权人取得外部证据后，以该 run 的 token 和证据 hash 走既有 recover，明确对账；随后另发 resume。对应参考的持久化续载、消息链缺口与容器回收，但保留可证的效果边界。

### 场景三 监督建议与迟到材料

原生工具有大量合法重复读，watchdog 有新数据却没有结算失败。它仅更新观察。随后发生两次已结算的相同失败，规则建议绑定 run、revision、product 与 generation，控制者有材料可看。新输入通过现有 `input_add` 落 revision 5，旧建议视为 stale。若处于 app_server 已匹配的活跃 turn，节点可以记录 offer 与 runtime ack，当前产品仍只覆盖 revision 4。原 Run 完成后由既有验收门槛给 `INPUT_PENDING`，恢复后用完整冻结合同加新快照。旧建议不能重排 DAG 或写 acceptance。对应参考的 Monitor/Planner 和消息链压缩，控制路径保留用户授权。

### 场景四 慢消费者、证据失效与记忆回滚

用户从断开的慢客户端重开 run activity 页面。节点保留源游标、上限标记和检查/审阅回执。读页没有发送效果，重复页返回同 ID。过期游标有 gap，可从可用边界重读，业务通知仍按原 outbox。稍后新 generation 改了依赖锁文件，上一轮通过的 check 在诊断中为 stale。该用户可以建议把解决过程加入项目经验，再由有权评估者批准。并发有其他编辑时 CAS 冲突，先对齐来源和版本后重审；应用成功以回读作为证据，回滚同样记录审批、目标 hash 和回读。对应参考的订阅、检索和结果持久化，避免把拉取成功或相似性当成授权。

## 4. 验收矩阵

| 输入 | 动作 | 必须可观察的结果 | 包 |
| --- | --- | --- | --- |
| 冻结旧任务、旧 request journal、不同类型 receipts | 升级后以相同请求 key 和规范化参数回放，再以不同参数重放 | 原收据与 hash 一致，参数冲突仍拒绝。旧任务 activity 缺失字段标 unknown，旧检查、回执和产物可读 | A |
| 同一已授权 standalone 和固定节点 child 的 trace | 从 CLI、REST、MCP 读等价 section 和页面 | 证据 ID、source、run/generation、数量和游标界限一致，parent 摘要定位真实 child。不同绑定不可复用游标 | A |
| 不拥有 repo 的 principal、无对应 scope 的 token、只持有 proxy 入口 | 请求 evidence、材料应用或 node RPC | 原权限语义拒绝，无正文、receipt 或节点信息泄露。共用回环不放宽各角色授权 | A/C |
| 匹配原生 turn 的相同完成通知两次，然后迟到 start、冲突完成、旧 turn、未知 item | 交给已匹配会话并查询 | 一次 canonical completion，late start 仅作历史，冲突为单条有限异常，错误身份拒绝，未知能力有明确状态。无自动 child 或验收 | B |
| 事件流超过上限，带伪造 token、prompt 和命令参数，消费者停在旧 cursor | 慢速读、断开、记录保留期过后重连 | 有大小与数量界限，不返回敏感值，出现缺口边界且能恢复分页。短写入预算不拖住 native terminal/STOP，旧业务通知历史保留 | A/B |
| 已写启动 intent，无可信终态，准备回执或发送结果中断 | 模拟执行者崩溃，以同一节点/命令重启 reconcile、再重发 | 已有命令同 key 回放。效果证据不足保持 unknown 和 occupancy。只有证明确未开始且无效果才走原有有界安全重试 | B/D |
| 活跃无输出的 worker、长间隔合法读、后续两个实际重复失败 | 让 Observer 多周期采样 | 持续记录观察和时间，无 wall-clock/静默终止。失败有有界建议去重，重复模型建议不能修改状态 | C |
| input revision 4 快照，revision 5 晚到 ack，过期建议 | 记录新增材料，再完成原 Run 并补旧 ack | 输入 ack 只覆盖投递；原产品 covered 维持 4，INPUT_PENDING 可见。旧建议 stale，旧 spec/acceptance hash 不变，显式恢复才能覆盖新快照 | C |
| 节点 adapter 不具任务必要的沙箱能力，或有 STOP 的 run 收到重复创建请求 | 请求预检和创建 | 权限或能力缺失有拒绝和无启动 witness。无 sandbox 降级、daemon 暴露或凭据放宽。无新资源 | D |
| PID 被复用、旧 epoch 的 release 迟到、远程节点不可达 | STOP 两次，再让新节点发旧资源释放结果 | STOP 先落盘，无误杀或跨站清理，旧回执不改变当前资源。无可信空闲/效果证据时 unknown 持续占用，recover 核对原 run 后也不自动启动 | D |
| current product 等于旧、另一产品变更 code scope/材料/check/env/依赖中任一维度 | 查看适用性、请求用旧 check/review | 同一确切绑定可展示来源，按既有批准条件使用 checks-only。变更时 stale/unknown，缺信息须重查。human accept 不能继承 | E |
| Basic Memory 候选、未获授权、并发 CAS 变更、已批准后的回滚 | 依次评估、拒绝未授权应用、模拟冲突、回读并回滚 | 原版本条款和来源持久，未授权无写，冲突可核对，应用/回滚均有匹配回执，无全局静默更新 | E |
| 一个新旧混合的本地/cluster 布置与三角色单端口 | 关闭新开关，逐角色核对兼容，再退回旧版 | 旧 worker 和历史可查，未知新声明不扩大权限或迁移，路由隔离继续。无法兼容的 schema 拒绝旧写入，reservation 保留 | A—E |

## 5. 自审与待决策

| 本任务要求 | 覆盖位置 | 核对状态 |
| --- | --- | --- |
| 固定双侧证据、从入口到执行、落盘、恢复、通知和验收 | [源码调用链](source.md) 与[差距矩阵](../pentagi-reference-design.md#能力差距) | 静态源码。第三方公告与运行效果分别标注 |
| 工具/模型边界、权限、observability、namespace、许可和 Enterprise 范围 | [源码 §§3–5](source.md#3-执行隔离和分布式边界) | 社区固定 tree 和依赖版本已核对；商业二进制及依赖报告待核 |
| 目标与 spec/acceptance、活动和证据契约、幂等、资源和 STOP/unknown | [契约](contracts.md) 和本页场景一至三 | 保留确定性状态与产物链；仅设计 |
| 输入与 covered、知识候选/CAS/回滚、检查证据失效 | [契约 §§2、4](contracts.md#2-p1-监督建议上下文与材料证据) 及场景三、四 | 无未经许可写入；仅设计 |
| 新旧服务、adapter、local/cluster、迁移回滚、阶段与异常验收 | 本页 §1–4 | 已列边界，历史部署与源码分开；行为验证待授权 |
| ATO 瘦身及 observer_only | [设计总览](../pentagi-reference-design.md) 和[执行策略][policy] | 复用现有入口、存储和收据，无第二套调度、记忆或异步消息中间件。Observer 周期采样，运行不设 wall-clock kill，STOP 针对匹配身份执行短时清理 |

待决策的推荐默认是 **先 A，再 B，控制作用继续由现有入口负责**。哪些 app_server item/子 Agent 事件有跨 CLI 版本稳定的语义，需用固定协议 schema 与隔离假 peer 核验，未知时保持有限 host/adapter 视图。原生吞吐、分区实况、混合升级、Langfuse 全路径背压、PentAGI graph/vector 的权限组合和容器边界仅凭本轮证据尚不能保证。跨代次的 check 复用、Docker 管理者、自动模型监督、外部遥测和额外记忆库均无 P0 依赖。30 天与页上限为设计默认，之后可按本机负载和留存需要调整。在用户明确提供实际部署和验证授权前，沿用本文的静态分析边界。

[runtime]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/runtime-reliability.md
[policy]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/observer-execution-policy.md
[ports]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/colocated-http.md
