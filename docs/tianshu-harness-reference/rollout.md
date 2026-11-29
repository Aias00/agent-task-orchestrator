# 实施顺序、兼容性与验收

[返回设计总览](../tianshu-harness-reference-design.md) · [源码证据](source-analysis.md) · [详细设计](design.md)

## 可拆分的实施包

```mermaid
flowchart TD
    H["对照冻结基线与独立宿主交接分支"]
    A["A 启动契约投影与派发绑定"]
    B["B Observer 只读进展解释"]
    C1["C1 统一投影现有验收证据"]
    C2["C2 新检查写入生产方绑定"]
    D["D Basic Memory 与 skills 候选流程"]
    H --> A
    H --> B
    H --> C1
    A --> C2
    C1 --> C2
    B --> D
    C2 --> D
```

| 包 | 目标与范围 | 模块与依赖 | 交付和退出条件 | 主要风险 |
| --- | --- | --- | --- | --- |
| H，合入前核对 | 复核 `9ffb100` 与新基线实际合入状态、共享入口和能力字段，登记冲突 | `executor`、`store`、`reviewer`、`cluster/node`、`spec`、MCP | 记录基线矩阵和 merge-base，明确采用的宿主交接合同。若仍独立，按固定基线设计，未来合入时消歧 | 把另一个分支的本地 recheck 恢复接口错当跨节点现状 |
| A，P0 | 全量冻结合同、可选补充说明、派发绑定引用 | H；`spec`、`task_material`、`runtime_handoff`、`runtime_failure`、`executor`、共享 evidence | 老 spec/hash 和 request replay 稳定；文档规定 adapter 输入上限与未知分派；任一 transport 均可解释 selected 与 covered | 过长 prompt，角色权限泄露，重复派发 |
| B，P0 | Observer data attribution 与只读 hints | H；`watchdog`、`observer`、`runtime_control`、`workflows/interfaces` 和集群 status | 安静、活动、变化、验收收据和节点不可达语义可区分；无改变 STOP、容量或通知策略 | 代理指标失真，过期样本覆盖，采样负载 |
| C1，P1 | 一份只读交付证据投影 | H；`evidence`、`product`、`executor`、`joint_review`、`workflows/interfaces` | standalone、child、final、local/cluster 与 CLI/REST/MCP 同语义；展示与已有验收判定一致；不改变副作用数量 | 把缓存响应误作节点现态，旧 panel verdict 显示误导 |
| C2，P1 | 新检查记录 producer 环境与快照绑定，沿用 intent 和原检查 | A、C1；`executor._check_product`、`product.run_checks`、`runtime_failure`、`store.save_checks` | 同请求、崩溃、换节点均可追溯；没有新测试路径和自动缓存 passed。缺来源不误改旧验收 | 环境指纹误等价，写失败窗口，序列回放 |
| D，P2 | 项目经验候选、评估、应用、回退说明 | B/C2 提供事实依据；Basic Memory/skills 现有入口 | 至少一个脱敏反例可追踪，验证 CAS 冲突、明确授权、撤回和版本适用；无常驻服务 | 跨项目错误推广，异步写待确认，已消费历史被误改 |

A、B 和 C1 可以并行设计。实施提交若修改相同投影，应先确定共同 schema 和服务入口，避免两个分支分别扩充 CLI/REST/MCP。A、B 保持小模块边界，C1 只复用已有判断函数，不重写 DAG、审阅引擎、请求日志、沙箱或消息 outbox。

独立 `9ffb100` 的结构化宿主职责与 recovery recheck 需要结合实际合入后的 `executor`/spec/result schema 复核。固定基线的 `commit_on_completion`、`INPUT_PENDING` 和 recheck 继续用现有语义。无需引入新的 worker 完成状态以覆盖另一个分支。 [独立分支说明](https://github.com/Aias00/agent-task-orchestrator/blob/9ffb100f1f9ed9a80b9b3b5e03991f70bedaeb8d/docs/host-validation-handoff.md) · [项目记忆，仅作历史核对](memory://shared/projects/agent-task-orchestrator/host-validation-handoff-20261129)

## 兼容、启用与回滚

| 情形 | 建议处理 |
| --- | --- |
| 既有 frozen spec、sha256、旧 timeout 与历史事件 | 完全保留。A 只加派发 detail 和读投影。旧启动无绑定即 `binding_unrecorded`。旧 TIMEOUT 留历史，当前主动报告实际执行 owner 策略，保留旧进程可能持执行期限的事实 |
| 既有 node、observer、adapter | 以现有运行身份/能力声明为基础探测。建议能力 `contract_projection_v1`、`progress_detail_v1`、`delivery_evidence_v1` 仅给已支持端；capability 缺失时原接口可用，新增证据标 unavailable。批 CLI 不透出 native steer 或内部工具字段。新节点也不能凭同名软件推导 provider 或协议可用 |
| 新旧 CLI、REST、MCP | 保留原 endpoint 和错误/幂等语义，走已有共享参数与授权。字段用可选对象，未知版本忽略展示，read-after-write 仍看原 request 及 status。若现有消费者严格反序列化，则用显式投影选择/version negotiation，先验兼容再发布。例中的对象为设计，当前没有同名新命令 |
| local、cluster 与 DAG | Linux/桌面本地 store 先启用；随后只在 capability 可见的新节点提供新增来源信息。远端 read-only report 绑定 authority 新鲜度和代次，缺能力降级。执行、产物授权仍使用既有 lease/epoch、节点 journal 和 manifest。禁止让老节点解释新必需授权字段 |
| 状态与升级 | 首版优先复用 event/detail、watchdog metrics 与 checkpoint 的可选 JSON，预计无需数据库版本变化。若 C2 需列、索引、非可加约束或语义变更，单独设计显式 schema 迁移、旧读/写兼容审计和临时库 dry run。备份、drain、待议/未决 inventory、停不兼容进程、确认迁移后再启。基线已有集群 4→5 显式迁移，RPC wire 1 不因此自动改变 |
| 渐进与回滚 | 默认关闭新展示/producer，先只读本地 P0/C1，核对静态和隔离契约后按授权扩大到父子/cluster，再开新 producer。开关分读、写，关闭 producer 不擦除原收据、绑定摘要、历史或冻结 hash。已完成/进行中按其实际能力处理。若新结构旧版无法安全读取，安装回退前 drain 和只读核验；有破坏性 schema 时使用事先批准的迁移或快照恢复流程并保留升级后的历史记录，避免运行中直接用旧库覆盖 |
| 信号成本和数据留存 | 字段以稳定 code、ID、hash、脱敏摘要为主，复用分页和仓库授权。新增 producer 事件受单次 dispatch/criterion 上限约束，观察覆盖仅保当前及对照。已有 pending/unknown、证据链中仍受引用的索引和 ref 不清理。材料、incident 和审阅输出继续按现有范围留存 |

落地验收须分别核实运行身份对应的控制进程、worker adapter、Observer、scheduler、节点、REST/MCP 工具发现和行为；源码合入、tag、旧请求 replay 或配置文件更新都不足以声称服务已切换。长期运行仍 `observer_only`、`execution_deadline=null`，样本采集、短 RPC、锁、进程 cleanup 和中断等待保留期限。 [基线升级边界](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/docs/observer-execution-policy.md#L89-L111) · [drain/handover](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/docs/runtime-reliability.md#L55-L96)

## 端到端场景

### 1．压缩后的补充材料和目标保持

| 经过的状态 | 主责模块 | 持久记录与回执 | 允许动作 |
| --- | --- | --- | --- |
| 可执行子任务，spec/placement 冻结，材料 selected=1 | DAG、`task_material.freeze`、`executor` | generation、node、版本、rev 1 snapshot、dispatch intent 及合同 hash | 在已授权节点启动；worker 只按冻结原文和范围做事 |
| 原生 turn 中收到 revision 2，即使摘要遗漏原限制 | 控制面、节点 grant、app-server | input append、`native_input_offered` 和 matched steer ack；covered 待产品 | 展示 runtime_acknowledged，材料不得激活更高权限。batch 留到下一 run |
| 可信 terminal，原产品仅证实 rev 1 | 宿主、DAG completion gate | check/review/产物各自回执，`INPUT_PENDING`、covered=1 | 现有显式续办；child/final 依赖不把旧结果当已覆盖。不能以 ack 完成 |
| 已知 idle、权限仍在，明确续办之后 | DAG generation/现有重建路径、executor | 新 run snapshot=2、原合同 hash 与新 input hash、修复 handoff；当前 generation 的产品回执 | 再比对独立验收，现有 accept 按指定产品正常处理 |

### 2．区分只读调查、长检查与派生 agent 噪音

| 状态 | 主责模块 | 持久记录与回执 | 允许动作 |
| --- | --- | --- | --- |
| 只读检索持续输出，摘要无变化 | adapter/Observer | output marker，activity=active，work_change=no_observable_change，milestones 空 | 读 status。不能据输出假定任务已达验收，内部 agent 事件只作观测 |
| 用户授权的独立检查运行，连续样本 quiet | `product.run_checks`、Observer | dispatch intent、PID/birth、stage=verify、无终态收据 | 继续等待观察，操作员仍可 STOP。静默不会更改阶段或容量 |
| 检查 exit 0 且快照相同、宿主已持久化检查 | `executor._check_product`、store | criterion receipt 与 product_id，进展投影链接真实收据 | 按冻结规则走 review 或人工验收，安静时长不进完成谓词 |

### 3．跨节点检查/发布响应丢失且重复投递

| 状态 | 主责模块 | 持久记录与回执 | 允许动作 |
| --- | --- | --- | --- |
| 远程节点接受既有授权操作，journal 记 cmd K；响应超时 | scheduler、node journal、executor | authority lease/epoch/version、pending 检查 intent 或待收尾 ref/候选，状态 unknown | 读取原命令、保留 reservation。retry 同请求键只能查原状态；换 key 无法越过占用和 unknown |
| scheduler 重启取得新 epoch，旧节点响应迟到 | authority store、fenced backend | 原 run/intent 不变；旧 epoch 响应不提交权威状态 | 查询已分配节点，用现有对账入口读取实际 run、ref 和 receipt。不能把 lease 过期当旧进程退出 |
| 集群独立任务节点发现原 host Git CAS 已成功，或该操作的执行证据仍缺失 | `store.finalize_host_git` 或 `runtime_recovery` | 前者核对候选 commit/branch/current product 并提交完成回执；后者保留 unknown，控制者提供 exact run/token 和 evidence SHA | 已完成分支只结算同一候选。unknown 分支先查外部效果、必要时 STOP 完成清理并获授权对账，再单独决定 resume |
| 同类断连发生于 DAG 子任务，控制器重连后重复拉取 receipt | `workflows.collaboration`、Observer | 节点独立结算后由 DAG 依照当前 generation 记入 receipt；重复获得相同 receipt ID 与 cursor，未确认的 native 通知仍 unknown | 消费侧去重后明确 ack。禁止由收到通知放行子依赖、补发 unknown 或代作人工验收 |

### 4．提交已存在而证据范围变化

独立文档任务已写 scoped 产物且已得 host Git receipt。操作者录入新的手工验收意见时，`product.validate_acceptance` 重新核对保存产品和 current product；后者发生漂移会得到 `PRODUCT_CHANGED`，原提交/验收仍在历史。测试未获授权时，证据视图展示缺口，reviewer=null 显示未配置。父任务对应的“验收后依赖更新”走显式 child rebuild 和 generation 失效，重新绑定当前产物与冻结标准。操作者可查询、修正工作树或发起获准重跑，无法用旧的 passed 或 review verdict 证明新产品。

## 实施后待授权验收矩阵

以下仅是设计用例。行为测试、benchmark 和真实 provider 调用等待用户明确通知，优先使用临时 `ATO_HOME`/`CODEX_HOME`、合成 peer 和临时 PostgreSQL；本交付不添加或运行这些用例。分包交付时可先审接口和差异，满意后分开授权运行。

| 输入 | 动作 | 可观察证据和退出条件 |
| --- | --- | --- |
| 老 spec（带旧 timeout）、新 spec（省略）及同 key 请求 | 三入口各读取，并对原提交请求做重放 | frozen bytes/hash 与历史 receipt 一致；新 run 报 observer_only 和 null deadline，老 run 报实际 owner 策略 |
| 多段中文超长冻结目标、两项以上 criterion、恶意附录 | 构造建议投影，分别启动模拟 batch/native，构造超限变体 | 合同全量进入 adapter 输入或明确未发送，未截掉授权/验收；原文 hash 一致，附录未升级权威；没有凭据打印 |
| 修订 1 已启动、revision 2 有 duplicate/乱序 ack | 交付后将产物按 rev 1 结算 | 限定 thread/turn/attempt/epoch 的回执只记一次；late input 仍 pending，显式续办使用现有 generation gate |
| 节点未获 repo grant，或旧 generation 试加材料 | 同时从 CLI/REST/MCP 调同一子/父操作 | 同权限/目标判定，拒绝无材料或命令副作用；无分支写、检查、接收 ACK 或冻结合同变化 |
| 同一只读调查工具重复、正常长推理、阶段切换 | 依次采样多次，再送旧 sample 和进程复用的 PID | 不触发停机或升格；状态分清 quiet/activity、summary 与验收；旧样本和 PID witness 无法污染当前 |
| Observer 或节点服务重启，心跳/RPC 断开后恢复 | 重启 Observer、恢复网络后送迟到旧 epoch 结果 | 首样本新基线，node_unreachable/observer unavailable 保留旧样本时间；恢复采用同一 run；旧响应不占据当前 |
| 读实时核对时命令不输出，后按 STOP | 请求 STOP，伪造另一进程的重用 PID 并模拟迟到 terminal | 先持久 STOP，仅匹配身份可中断和清理；无自动 resume 或 evidence passed；短等待到期显示 uncertain/cleanup evidence |
| native turn 已发、退出未见正式 terminal | 断开 peer，发同 key 和不同 key 的续办请求 | 同 key 原回执，新执行被阻止；容量保持，exact run/token 对账与显式 resume 分开 |
| 检查前后树变化、锁或分支 CAS 被别人推进 | 探测后请求合法收尾 | 保存真实回执，当前 product mismatch 或 ref conflict；保留待处理 candidate 和现场，不覆写，不移植 passed |
| `reviewer:null`、无测试许可、已有冻结 manual | 查询证据并尝试越权获取通过 | 显示未配置审阅与仍待的人工验收；无隐藏测试；只有合法 actor 绑定同产品的 accept 才记录 |
| 不同输入 revision、runner 版本、host 或 merge commit | 查询旧 passed 或复用旧 review | 返回历史和失效来源；无移用到不同产品。现有同产品同配置 reviewer 复核按原谓词 |
| 本地授权 recheck 在检查进程启动或写回执之间崩溃 | 重启后尝试同 task recheck，查询 run 和验证 dispatch fence | 原 intent 不确定保留，真实执行次数不增；可核对的同回执只回读，可证从未运行才走现有安全重试 |
| 父子布局 A/B，节点失联、重建产品，消费者重复拉取 | 跨节点执行授权子项，按现有入口重构 generation，重复 poll/ack | 只有当前代次 manifest 能解锁依赖；receipt ID 对同结算稳定，游标确认不充当人工通过或白名单 |
| 候选知识已评估，伙伴同时改同一目标 | CAS 应用、读取、再以不同 checksum 尝试回退 | 记录冲突，不覆盖；授权、版本、before/after 和回退回执可追溯，无未确认的全局/skill 写入 |

## 未验证假设与默认决定

- **历史版本。** 当需要证明 v3.36.1 某个旧分支及 README/SVG 引入时间时，另行取得固定旧源码并检查与 v3.37.0 的 diff。当前设计已由固定源码和发布说明确定 `deliver_task` 的当前提交边界，旧实现细节不参与 ATO 决策。
- **adapter 可观察性。** 假设部分 provider 能传结构化活动。默认使用现有 output marker 与核对过的 native 事件，其余 unknown。获得授权后先用 fixture 验证重复、乱序、断连；真实 provider、上下文极限与缓存另单验。
- **静默与收敛。** 默认无自动纠偏/终止。未来若要增加可选提醒，先用获准的脱敏样本验证不同工作形态的误报，证明复用现有告警口径和无副作用，再决定是否启用。
- **缓存收益、review 精度、环境复用。** 作者样本的基准未复验。ATO 默认不算可执行复用缓存、不过度解释环境 digest、不更换审阅配置。保持既有同产品证据校验，缺少可证环境时留 unknown。
- **迁移、运维和知识门禁。** 默认先证明可选 JSON 与旧解析器兼容。需要 migration、真实升级或写 Basic Memory/skills 由各维护入口获得独立授权；本案的实现还未开始。没有 CAS 或备份来源时持续保留候选。
- **宿主交接。** 涉及 A/C 的落点在合并前对比固定基线、独立提交和届时实际基线，明确 `blocked/needs_input/completed` 的职责语义，避免重复为 settlement 增设分支。

## 交付自审

| 要求 | 文档位置与检查结果 |
| --- | --- |
| 固定源码与行为区分、README 版本冲突、来源与许可 | [证据与矩阵](source-analysis.md)，固定路径和行号对照源码。旧版发布证据、当前实现与未运行测试分别说明 |
| 目标/授权/材料冻结、完整 handoff、作用域和覆盖 | [设计 A](design.md#a每次启动携带完整契约并留下版本证明p0)、场景 1 和权限/迟到验收 |
| 进展解释、误判边界、外部 hook 和内部 agent | [设计 B](design.md#b解释活动变更和验收进展p0)、场景 2 和重启/STOP 验收 |
| 产物、执行证据、审阅、人验、版本失效 | [设计 C](design.md#c绑定交付证据与版本公开缺口p1)、场景 3/4 和快照/unknown 验收 |
| 经验复用、CAS、冲突、版本、回退 | [设计 D](design.md#d用已有知识库评估复盘候选p2)、候选过程和 CAS 负例 |
| 阶段依赖、兼容、切换与回滚 | 本文实施包与兼容表。保持原有 shared projection 与 DAG，遵循既有瘦身路径和 observer_only |
| 任务文件与静态格式 | 专属主文档加三个分文档，人工研读与文档范围/差异静态检查。运行、测试和人工接收均留给对应授权流程 |
