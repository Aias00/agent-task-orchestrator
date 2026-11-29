# 实施路线与验收设计

[返回主文档](../raven-reference-design.md) · [ATO 增量契约](ato-design.md)

## 分包依赖

```mermaid
flowchart LR
    A["P0a 本地运行证据投影"] --> B["P0b 节点证据与混合版本"]
    A --> C["P1 本地材料与交接来源"]
    B --> D["P1 cluster 交接一致性"]
    C --> D
    A --> E["P2 工程范围经验或技能候选试点"]
    C -. "交接类候选需要" .-> E
```

每包以后可在独立 ATO 工作树实施。验收仅设计，后续在用户授权下使用独立临时 `ATO_HOME`、`CODEX_HOME`、本地合成仓库、假 adapter 或隔离 PostgreSQL。每包仍走共同任务接口、冻结权限和最终产品验收。

| 包 | 目标、模块与交付 | 依赖、退出条件及主要风险 |
| --- | --- | --- |
| P0a | 在 `adapters/*`、`executor.py`、`store.py`、`workflows/interfaces.py` 及本地入口增加只读 timeline、原生事件与已有事实的来源绑定。交付契约、分页、开关及脱敏规则。 | 固定基线。常规、重复/乱序、旧 adapter、restart、权限和 STOP 场景均能读取证据，不改变既有 task lifecycle。风险是 provider 事件格式漂移、只读游标漏页和 telemetry 热路径负担。 |
| P0b | `cluster/service.py`、`cluster/node.py`、`cluster/workflow_node.py` 接证据扩展。复用执行节点授权、capability、父/子选择、新鲜度与有界响应。 | 依赖 P0a。跨节点场景证明断连/旧节点有明确降级，STOP/unknown 容量语义不变。风险是混合版本误路由、泄露 sibling 或节点凭据。 |
| P1 local | `runtime_handoff.py`、`executor._build_worker_prompt`、`task_material`、`runtime_live` 增加 handoff envelope 和覆盖投影，复用原输入路径与 guard。 | 依赖 P0a 的身份和来源约定。已停止及新旧 run 的输入/产物归属可追溯，无法装入完整合同则显式阻塞。风险是段落截断、引用过期和把 ack 当 coverage。 |
| P1 cluster | `cluster/workflow_scheduler.py`、`cluster/workflow_node.py`、`workflows/interfaces.py` 对齐 local 显示，sync/grant/fence 不变。 | 依赖 P0b、P1 local。测试设计中的 STOP/epoch 过期、重复 ack 和后到材料不会改变现有输入覆盖和 DAG。风险是节点返回的 run 与公有身份映射错误、竞争下展示不一致。 |
| P2 | 利用 ATO 提交、product/check/review evidence、Basic Memory 或工程 skill 原有 owner 和 CAS，试点候选 manifest 与合成评估，再独立应用/回退。 | 依赖 P0a。交接类试点依赖 P1 local。需团队确认目标、阈值、评价隔离和应用责任。可观测退出为一份候选及基/候评价、拒绝/过期分支、回退审计。风险是评估泄漏、环境漂移和把历史 passed 当当前可执行授权。 |

## 端到端场景

### A 第三方 harness 的内部 agent 结束，宿主验收失败

| 顺序 | 状态和主责 | 持久记录、回执及允许动作 |
| --- | --- | --- |
| 1 | local worker 由 `executor` 认领并经原生 adapter 执行。内部诊断 agent 发送 start | Store 有 run/owner、dispatch、材料快照。timeline 用 adapter 标识关联子活动，操作者可读当前 task、发原有 STOP 或允许的材料输入。该 agent 不出现在 ATO task list。 |
| 2 | runtime turn 得到匹配的 terminal。期间一条重复或迟到的旧 item 更新 | 同 native key 去重，旧 run 仅历史。匹配终态单独留证，worker 结论随原路径保存。UI 可显示生成结束、宿主检查进行中。 |
| 3 | `product.run_checks` 对产品 P 写 failed receipt，runner 进入原有阻塞/重试分支 | actor 可查 check receipt、review 历史、对应 product/run，当前 criteria 未通过。人工验收入口仍需原有主体及状态，内部子活动没有独立继续/批准动作。 |

### B 主控和节点断连，重复投递保留原执行

| 顺序 | 状态和主责 | 持久记录、回执及允许动作 |
| --- | --- | --- |
| 1 | cluster 父任务的 child C 在 node A、generation 2 已 reserve。派发后 RPC 响应丢失 | PostgreSQL 现有命令/lease/epoch 和 node journal 都指向原命令、原 run。authority 视为 dispatch_unknown 或 reconciling，容量保留。timeline 返回最后观测时间或不可用。 |
| 2 | controller 重启，新的 lease/epoch，原命令恢复请求重复一次，旧 epoch payload 后到 | 调度器查询原命令和 node journal。旧 epoch 不准入，可补同一原回执，最多一个被确认的原派发。缺证据时保持 unknown。节点原 PID/birth 仍匹配的 quiet 不是失败，禁止换节点或补发 prompt。 |
| 3 | 操作者请求父任务 STOP，之后连通性恢复 | STOP 持久化 desired/version 先抬栅栏，节点按原身份清理。只有已证实 idle 和必要外部 reconcile 才可后续显式 resume，过期/缺身份仍阻塞。controller 读取/重复读取同一个子任务 receipt，按 receipt ID 去重并 ack。ack 只提交消费游标。 |

### C Raven 式 handover 用材料 revision 延续完整任务

| 顺序 | 状态和主责 | 持久记录、回执及允许动作 |
| --- | --- | --- |
| 1 | child 开始 run R，输入 snapshot 为 7，主控追加材料 8 | `task_material` 和 journal 保存 input ID、revision 及 actor，append 只回已存。native steer offer 绑定 thread/turn、attempt、epoch。 |
| 2 | runtime 确认收到 8，现有产品仍只覆盖 7 | offer/ack 可读，`covered_revision=7`，host 结算保持 `INPUT_PENDING`，Engine 不放行 join。若断连前无 ack，保留 offer unknown，先核对与清理。 |
| 3 | 已知空闲后显式 resume/rebuild，执行者收到完整规约和对 R 的 bounded handoff | 新 run 固化 revision 8。只有其产物经当前 checks/review 及所需 human accept，且 manifest/current generation 对应，才允许 Engine 派发 join/final。旧 receipt 仍可读。 |

### D Evolver 式候选过评估但发布前并发改变

| 顺序 | 状态和主责 | 持久记录、回执及允许动作 |
| --- | --- | --- |
| 1 | 工程两个有绑定的失败记录产生 skill 候选 C，评估 owner 启动冻结实验 | 隔离工作树保存 manifest、A/B hash、固定夹具/指标/环境，候选作者不可写评估与目标。验证结果引用独立 task 和 product。 |
| 2 | 评估通过并被批准，目标 owner 的另一操作先推进版本 | 外部 CAS 不匹配，approval stale，当前目标内容保持该操作的版本。原 candidate 和评价、批准资料留存，检查同 scope 后可重新走评估/批准。 |
| 3 | 新版本经授权应用，执行者在写后回执前退出 | 先查同一 intent 与权威写入来源，来源不可证明则保留 unknown。可核对时补同一 receipt。若要回退，以已应用 hash CAS 并核验前像和独立授权，后继版本存在时拒绝覆盖。 |

## 具体验收矩阵

| 场景输入 | 用户或系统动作 | 可观察通过证据 |
| --- | --- | --- |
| 本地原生合成 peer，task T/run R，有子活动和失败 host check | 从 CLI、REST、MCP 分页。检查未认证和越权主体 | 相同 task/run/source/ID/稳定顺序，reported、terminal、host failed 为独立记录。越权无子活动/内容泄露。 |
| 同 item stable key 重复、同键异内容、child update 先于 parent 来 | 注入乱序并刷新带高水位的分页 | 重复只有一条，冲突/gap 可见，原条保留，parent 绑定可在后续刷新补齐。无新 task 或重复回执。 |
| 两个 host，已准入 run，drop reply，观察者停止重启，控制器新 lease | 读连续状态，请求用原 key 查询/重试，送迟到旧 epoch | 原 run/命令不变，原 PID 身份/容量、遥测时间、snapshot 来源分开。节点不可达给 last known，过期 epoch 拒绝。无补发。 |
| 同节点 PID 被复用。低速静默任务持续。有原本机 PID 的已授权 STOP | 周期采样、断开 observer 后恢复，并发 STOP 与 prepare | quiet 多次不 kill。无出生身份或已复用不伤新进程，原执行不确知时保留 unknown。STOP 优先，无迟到 launch，只有已知清理才允许后续 resume。 |
| 原生 turn start 成功但断线，无 terminal。未知外部写 | 查 timeline，未经和经授权尝试 reconciliation | 先返回 unknown/相同 token，拒绝未授权、过期 token 或现役身份，权威核对后仅有同一 reconciliation receipt。恢复是单独动作。 |
| CLI worker 无 live steer，老节点无新 capability，旧 spec 含 legacy timeout | 读取新 evidence、按最初 request ID 重投、启用再停用开关 | 无法支持的新字段标明 unsupported，旧 hash/receipt/历史 TIMEOUT 不变，无新版运行 deadline。扩展关闭后仍可读历史，运行未受影响。 |
| revision 8 在 R 的输入快照 7 后追加，有重复和迟到 native ack | 提交同键材料，送错误的 run/epoch ack，读 handoff 和最终证据 | same key 回原 input ID。冲突或错误 binding 拒绝，不增加旧 run coverage。原规约在修复轮完整出现，join 等当前 product。 |
| 冻结目标大于 provider 可用窗口。包含高风险 secret 形状的日志输入 | 构造新 run，查看交接与 timeline | 完整合同传不出时明确阻塞原因，无静默剪裁。API 不返回原始 secret、native ID 或随机本机路径，超限显示 gap。 |
| 最终 verifier 已有 review 批准，树后来改变或 child generation 更新 | 尝试沿用旧批准和 accept，然后按新 manifest 建立独立证据 | 旧 review/human receipt 可查但不可授权当前产品，依赖与最终验收等待当前 product/run/generation/input digest。 |
| 候选尝试改 evaluator、替换夹具、拿他项目 passed 或越权发布 | 分别运行授权检查和独立对照、模拟 CAS 冲突/写后任务退出 | 评价配置 hash 拒绝变更。权限拒绝、证据 stale、未知不自动重放。应用/回退记录各有 actor/expected/actual hash。 |

## 待决策与推荐默认

- 先确定目标 Codex 协议版本是否有稳定内部活动标识。默认只开放已证实可绑定的结构化类型，合成 peer 对缺键、乱序、重复做检验。未知时保留 coverage gap。
- 节点证据是否需要跨重启缓存，默认按原节点读取和当前共享快照降级。只有排查确实需要且能核对 owner/版本时才设计额外缓存。
- 是否需要持久保存结构化 handoff 正文，默认只存可再查的有界字段、来源与摘要。维护者先核对原事件读路径和清理行为，再决定可接受的审计范围。
- P2 默认工程经验或仓库内 skill、小范围夹具与评估角色独立。真实环境隔离、外部 Basic Memory CAS 能否稳定回读及权限粒度在批准实现前用合成服务证实。通过测试不直接升级实际服务或迁移历史。
- `9ffb100` 合入顺序和兼容未知，默认用固定基线，后续分立检查重叠 executor/host recheck 的接口与持久记录。

## 交付自审

| 验收点 | 核对位置和范围 |
| --- | --- |
| 固定提交的源码调用链、双侧矩阵 | [主文档](../raven-reference-design.md) 与 [Raven 源码](raven-source.md)，明确静态源码、推断、作者声明及未知 |
| 实施条目与契约 | [增量契约](ato-design.md)，三个增量有取舍、模块落点、权威、状态、去重、失败及运维成本 |
| 保留既有 DAG/产物/授权 | frozen spec、Engine、原 action journal/receipt、原 product 证据与 reviewer/human 权限继续定责 |
| 瘦身及 observer_only | 功能默认关，增量复用既有入口和存储，首版无新守护进程、调度器、跨节点协议或全量日志存储。短控制操作有界，quiet/时间不触发 STOP |
| 模拟验证和版本 | 本页给出后续隔离验证设计，含 STOP、重启、unknown、权限、乱序、跨节点与回滚。当前交付只做文档范围、引用与 diff 静态检查 |
