# 分阶段实施与验收

[返回主文档](../cowagent-reference-design.md) · [源码与差距](source-analysis.md) · [契约与迁移](design.md)

## 可独立派发的实施包

```mermaid
flowchart TD
    A["P0a 任务证据与重连"] --> C["P1a 有来源的任务材料"]
    A --> E["P1c 原生内部活动观测"]
    A --> B["P0b 原会话投递栅栏"]
    C --> D["P1b 候选评价、授权与回滚"]
    A -. "需求确认后" .-> G["P2b 证据可采信说明及单项复用"]
    B -. "需求确认后" .-> F["P2a 周期触发接现有准入"]
```

| 实施包 | 目标与范围 | 落点及依赖 | 产物、风险与退出条件 |
| --- | --- | --- | --- |
| P0a | CLI/REST/MCP 客户端可在断线后从同一任务证据续读，明确快照、运行时确认、覆盖、unknown。 | `task_arguments/task_status/task_material/runtime_live`、Store events、workflow interfaces、cluster read path。基于固定 main，父收据兼容。 | 产物为 paged trace/状态扩展和兼容说明。风险为 cursor 误跨库和缓存冒充新鲜证据。重连、旧游标、失联、迟到测试和旧状态回放全部符合约定才退出。 |
| P0b | 给现有通知补统一持久 send fence 和清晰投递状态。 | `observer`、Store notification CAS、终态/问题生产者、现有 Codex queue adapter。依赖 P0a 的统一读取说明；可平行检查发送契约。 | 产物为既有 kind 的共用处理与迁移说明。风险为旧 Observer 重复投递。杀在 claim 或发送边界、重复投递、原权威重启、静默策略、unknown 留存和降级均通过才退出。 |
| P1a | 一类项目笔记可在 task revision 中固定并安全抵达冻结执行节点。 | `task_material/runtime_handoff`、共享权限及同步路径。依赖 P0a。 | 产物为单一材料引用类型、实现侧兼容 gate。风险为 ACL 与快照重建错配。范围拒绝、版本不同、过期/截断及跨节点覆盖均可判读。 |
| P1b | 发布候选由评价、授权和 CAS 控制，能核对跨存储结果并回滚。 | P1a 的 source refs，现有证据事件、artifact、Basic Memory 写入口或 repo skill 的已有发布机制。 | 先交 candidate 只读投影及人工流程，再独立派发记忆应用试点。退出条件为重复、安全拒绝、应用结果丢失和回滚冲突可审计，历史 frozen spec/hash 与权限保持。 |
| P1c | 只在一个具备可信关联 ID 的 adapter 上展示原生活动。 | `adapters/base`、适配器协议和 `runtime_usage`、证据投影。依赖 P0a 与真实协议文档及合成样例，证据不足时延期。 | 产物为 capability/只读历史与错误分支。风险是误把运行内报告作调度或产品通行证。无新增任务、跨代次禁更新、不改 acceptance。 |
| P2a | 验证单个明确授权限期触发。 | 先使用已有受信外部控制器与提交 journal，P0b 后独立决策。 | 产物为单 scope 的触发配置和可核销 receipt。故障回放、过期、撤销、时区和 unknown 均通过后才考虑扩大范围。 |
| P2b | 给出可解释的证据失效；有需求才放行可复用单项命令。 | `product/evidence`、Store 检查结算，依赖 P0a。 | 产物为解释原因或 opt-in reuse binding。风险为测试环境、代码、输入变化时误继承 passed。只读说明可以独立结束，复用要在全量依赖可证和负控通过后另行启用。 |

每包在冻结 spec 中标注 owner、执行环境、工作树、授权与验收范围；独立产物提交，host/人工检查和可选 reviewer 由该包明确选择。P1 不改变 P0 成功门，P2 不阻塞交付。保留独立宿主检查与现有产品/发布门。实施时 `9ffb100` 只需核对 host validation handoff 的文字与接口假设；与其他参考设计共享术语可在集成时核对，当前各任务无需合分支。 [host handoff 另线](https://github.com/Aias00/agent-task-orchestrator/commit/9ffb100f1f9ed9a80b9b3b5e03991f70bedaeb8d) · [瘦身约束与已有复用点](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/business-slimming-implementation.md)

## 验收设计

以下是后续实施包的可观察验收。仅使用临时 ATO_HOME/CODEX_HOME、合成本地 git/SQLite 和可丢弃的 PostgreSQL、模拟 adapter/通知接收端及可控断点。当前交付提供步骤和预期，未编写或运行这些测试。

| 用例 | 输入与动作 | 可观察结果 |
| --- | --- | --- |
| A1 · P0a 正常与丢响应 | 有授权的 local CLI 推送 revision 1，REST 提交 revision 2 后断线，使用同一已认证 actor 与同一 REST key 重放，MCP 读状态和 trace。 | 原写回执稳定且只出现一条 revision 2，改摘要同 key 冲突。三端结果形状一致，CLI 的 actor namespace 仍独立。batch 只显示快照和已投递 prompt，model consumption unknown。 |
| A2 · P0a 分页、乱序与重启 | 页 1 固定上界后产生新事件，保存 cursor；重启控制服务，继续读，再模拟还原较旧快照、交错两个节点的 cursor。 | 正常重启继续原位置，新事件在下一窗口出现，读取本身无副作用。换库、超前、过期、绑定不符返回需 resync 或权限错误，状态/输入重读后继续，不重复应用命令。 |
| A3 · P0a 原生输入和 STOP | 运行于 node N 的合成 app-server 收到 revision 2 后延迟 ack，用户 STOP，随后旧线程和旧 epoch 返回 ack，再批准恢复到 Run B。 | 原 STOP、PID birth 与 cleanup 证据完整；旧 ack 不为 Run B 或原产品增加覆盖。短 RPC 到期与缺终态分别可见，unknown 占用未清，只有明确原 Run 核销及独立 resume 后才新开轮。 |
| A4 · P0a 网络隔离与 DAG | parent 旧 generation g1 有产品回执但控制面断线。node N 暂失联，再恢复连接并由人明确 rebuild 到 g2，g1 结果迟到；消费者断线后收到 g1 重复页。 | `node_unreachable/unknown` 带时间，节点回来可查询原记录。g1 receipt 存留并标 non-current，ack 去重且无排程含义，只有 g2 当前受验收产物可解锁后继。 |
| A5 · P0b claim 恢复与投递未知 | 同一终态在同一个 ATO_HOME 产生普通和告警重复源事件，在外部发送前杀 Observer 后恢复；再模拟已入原生队列但回执丢失和进程重启。 | 可安全重 claim 未越界的 intent。跨过去后的 notice 保留 unknown、本次不重发；同一业务完成摘要至多一次投递意图，重复源不造第二条。匹配 receipt 到达后历史 notice 可转 sent，human acceptance 仍独立。 |
| A6 · P0b 拒绝、静默和升级 | 冻结的 origin 缺路由证明、目标换绑/策略静默；停旧 Observer 后用新版检查既有 pending/sent/unknown，切回新开关关闭状态。 | 分别得 unsupported/cancelled/muted，无主动发送。旧 sent 投递证据与去重键原样保留，旧 pending 的不确定性不被升级抹除，无历史补发。 |
| A7 · P1a 来源、权限与过晚输入 | 两个 repo 的 note 标题相同；控制器只获其中一个权限。授权 repo note v1 已选入冻结快照后写出 v2。模拟 embedding 服务不可用，并在 batch 后附强制条目。 | 另一 repo lookup/append 拒绝并无内容泄出。v1 仍与原 Run 绑定，v2 需新 revision，索引命中不提高权限；材料缺失有明确来源状态，晚到未覆盖走现行 requires-resume 或 rebuild gate。 |
| A8 · P1b 评价、冲突、应用与撤回 | 两个候选都基于 note h1。未获应用授权的一项尝试写，随后人批准第一项写 h2，模拟外部写成功但 ATO 收据丢失，再由人更新到 h3 并请求撤回。 | 无授权写拒绝。第一次只创建一个 intent，缺回执时 unknown；比对收据/目标才核销，第二个基于 h1 的 CAS conflict，撤回遇 h3 不覆盖。历史保留 h1/h2 与审批链，材料的 scope 不能改变任务授权。 |
| A9 · P1c 内部委派不等于 DAG | 模拟原生两个角色活动，先交结果后交 started，重复同一事件并产生旧 turn 的伪后续。adapter B 无协议，随后让 ATO host check 失败。 | 只建立父 Run 的两个只读关联，重复无新 task，旧 turn 标历史/拒绝；B 显示无能力，活动显示 result_reported 时 ATO 仍因 host check 阻塞，联合 review 与人类条件保持有效。 |
| A10 · Observer 与执行政策 | 注入长时间无输出但身份未变的 worker、reviewer 和 host check，停止 Observer 或隔离 node，再恢复采样；另测显式 STOP。 | 活性为 quiet/unknown/unavailable 区别出现在状态，未新增 deadline、kill、自动重新运行或容量释放；explicit STOP 只对匹配身份执行有界清理。 |
| A11 · P2 若启用 | 同一计划 occurrence 双提交与控制面崩溃，尝试过期、跨 DST 或被撤权的计划。对同项检查分别只改 input、scope、product、check 指令、环境、依赖。 | 重复使用同一 submit key，已过期、撤权跳过且可查。未知提交不自动重放。每个证据变更都标不适用并重跑或留下 pending，旧快照的 passed 仍与当时绑定匹配。 |
| A12 · 渐进升级与只读审阅 | 新 controller/旧节点与反向组合；只更新源码，保持旧执行进程；升级观察者后读既有 run、spec、历史 digest，模拟 reviewer 修改文件。 | 新能力不提前宣布可用，旧契约可读且原 hash 保留，持有运行的进程版本从 witness 得出。review tripwire 依旧拦截，回环分流和读写鉴权行为一致。 |

## 端到端验收样例

### 场景一：借鉴 CowAgent steer 和 SSE 的“输入后断线”

| 次序 | 状态与主责 | 持久记录/回执 | 允许动作 |
| --- | --- | --- | --- |
| 1 | parent 的 named child C 在冻结 node N，DAG 已安排 generation 2 / Run R。用户发补充材料，control plane 按授权写 `stored`。 | input_id I19，revision 3，digest A3，同 request-id 的 journal 收据。 | 重放同 key、查子状态。 |
| 2 | 短 RPC 断开，N 对同一 turn 产生已记录的 offer，controller 读到 `node_unreachable`。 | 保留已有 cursor 与旧采样时间，node 的 offer 记录绑定 R/current epoch。 | 等重连或显式 STOP，不自动切节点。 |
| 3 | 重连后观察到 ACK，随后可信终态及宿主验收得到产品 P，但 P 仅覆盖 revision 2。 | 输入回执 `runtime_acknowledged`，product.covered_revision=2，DAG 收据标 input pending 或相应阻塞原因。 | 查询、按现行 gate 明确 resume/rebuild。不能用 ACK 授权下游。 |
| 4 | 新 generation g3 / Run R2 在相同冻结准入规则下读到 revision 3，独立验收通过后 DAG 结算。 | g3/R2/产品 Q 的新 receipt，g2/R 保持历史。消费者实际处理后 ack。 | 按现有 DAG 放行、若最终用户条件仍未验收则等待，不把 ack 当同意。 |

建议投影示例中两个来源各自有序，复用现有 Task ID 与父收据，不把查看游标用作执行 token。

```json
{
  "task_id": "child-C",
  "run_id": "run-R",
  "generation": 2,
  "input": {
    "latest_revision": 3,
    "snapshot_revision": 2,
    "runtime_acknowledged": 3,
    "covered_revision": 2
  },
  "coverage_evidence_ref": "product:P",
  "reason": "INPUT_PENDING",
  "trace": {
    "version": 1,
    "stream_source": "execution_node",
    "source_instance": "node-N:events-4",
    "next_cursor": "<opaque>",
    "resync_reason": null
  }
}
```

### 场景二：借鉴 CowAgent 计划任务回原渠道，验证故障恢复与重复来源

| 次序 | 状态与主责 | 持久记录/回执 | 允许动作 |
| --- | --- | --- | --- |
| 1 | 已有 ATO 总任务的最终产物 F 与所有有效验收完成，宿主或已授权权威同事务入队。 | notice N，dedupe key 绑定总任务、有效产品及当前 origin，独立 host/review/human 回执。 | 被授权的客户端读结果，已有原会话可接收一次。 |
| 2 | Observer `claimed → unknown`，Codex 队列可能已接收但进程在收到 transport receipt 前退出。 | 原 N 有 claim 与跨 send 栅栏记录。 | 重启后查询 N，保持产品及验收已完成。 |
| 3 | 重复生产者事件和旧 Observer 的待处理扫描到来。 | 唯一键仍指向原 N，`unknown` 保留，不生成新发送。 | 若 transport 提供证据，核销同一 N；否则查询结果并保留未知。 |
| 4 | 原绑定可验证 receipt 后到。 | N 补 `sent`，receipt 绑定时刻/来源。 | 展示历史，送达不改变旧问题、STOP 或验收。 |

### 场景三：借鉴 CowAgent Deep Dream 和 Self-Evolution，验证知识授权与撤回

| 次序 | 状态与主责 | 持久记录/回执 | 允许动作 |
| --- | --- | --- | --- |
| 1 | 已完成的仓库任务以宿主报告和修复产物生成项目经验候选，保留读取的 note base h1。 | task/run/product 绑定的 proposal ID、来源收据与 patch hash，`candidate`。 | 有权限的评估者回读及核验，不自动应用或追办。 |
| 2 | 人核实来源过期，要求调整后批准新候选。 | 原候选 rejected 原因，新候选独立 ID 和授权回执，仍不可更改冻结 spec。 | 目标保留 h1 时由授权 writer CAS 应用并回读 h2。 |
| 3 | 并发人工编辑到 h3，用户要求撤回。 | `rollback_requested → conflict`，保留 h1/h2/h3 hash 及核销线索。 | 人工核对 h3 后显式提新 patch，保留全部应用历史。 |
| 4 | 新任务选择有效的项目 note。 | input ref、revision、snapshot digest，标 scope project 与适用版本。 | worker 使用为任务资料，通过宿主独立验收；历史经验没有授权效力。 |

### 场景四：借鉴 CowAgent 团队委派的结果关联

| 次序 | 状态与主责 | 持久记录/回执 | 允许动作 |
| --- | --- | --- | --- |
| 1 | 有能力的 adapter 在 ATO worker Run W 内看到名为测试专家的原生子活动 A。 | `native_activity.v1` 带协议来源、关联 ID 和 role_hint；controller 读到 `observed`。 | 只查看事件，controller 操作目标仍为 W 的 ATO task。 |
| 2 | A 返回结果，B 报取消或无证据，worker 主轮结束。 | A 为 `result_reported`，B 可为 partial；worker 有独立可信原生终态。 | 宿主进行 frozen criteria 检查及配置的 review，等待人工验收。 |
| 3 | 用户要求真正独立复查和跨节点产物。 | 在额外明确授权后，现有 parent/child 规格和冻结 placement 建立独立 ATO task 与产物绑定。 | 既有 DAG 执行和核销。A 的活动观察记录不能自动升级成节点。 |

## 待核实与推荐默认

| 待核实事项 | 建议默认 |
| --- | --- |
| CowAgent 部署 artifact、运行吞吐、7×24 云端、跨端认证/回执、第三方 provider 质量 | 本轮以源码证明本地行为设计，稀疏缺失或云端不可见保留未知。许可清单和代码引用单独保留，可交付。 |
| ATO 当前服务、Observer、运行中的 owner 和节点版本 | 上线前授权运行环境核对 runtime-status、owner/startup identity、schema/协议/capability 与代理配置。基线源提交准确，运行状态保持未核实。 |
| 普通通知旧记录如何区分跨过栅栏 | 只有可信未发送证据时才纳入新发送；无证据保持 unknown/静默。方向参考共享知识库 `projects/agent-task-orchestrator/observer-cross-release-notification-loss-20261126.md` 的跨版本通知遗漏记录。该记录只说明当时的问题和来源，当前实现以固定 Git 源文件为准。 |
| Basic Memory provider 的回读、CAS、权威证明与远程 ACL | 固定单 repo/scope，先人审、做小范围导入，引用无法验证时显式标记 provider 和来源。 |
| app-server 是否提供稳定内部子活动 ID，各 adapter 如何表示 | cap 默认关闭，优先以正式协议及合成事件验证单 adapter。 |
| 周期任务与证据复用需求 | 均延期，先使用有授权的已有 controller 与现行 recheck；对属地时间、允许窗口、依赖证明和保留策略另行决策。 |

## 自审覆盖

| 用户要求 | 对应位置 |
| --- | --- |
| 固定双侧源码、宣传及限制、入口到通知调用链、能力差距 | [主文档基线](../cowagent-reference-design.md#固定基线与核验范围)和[源码链路与差距](source-analysis.md) |
| 真实场景、最小设计、备选、维持成本、字段和模块落点 | [P0、P1、P2 设计](design.md)与各验收场景 |
| CLI/REST/MCP、部署版本区分、schema、开关、回滚 | [接口、迁移与降级](design.md#接口迁移与降级)、用例 A12 |
| 授权、冻结、产物、STOP、lease/epoch、unknown | [权威与状态边界](design.md#权威与状态边界)、A3/A4/A8/A10 |
| 记忆、skills、输入快照、覆盖、失效 | [P1 材料与复盘](design.md#p1-路径三任务材料引用-basic-memory-与受控复盘)、P2、A7/A8/A11 |
| 分阶段与具体验收、失败/重复、团队场景 | 本页实施包、A1–A12 与四个场景 |
| MIT、第三方清单与独立设计 | [许可证与来源](source-analysis.md#许可证与来源) |

对 ATO 瘦身的约束是复用 task application、DAG、原 Store/事件/收据和既有 adapter；新增复杂度应集中在坏路径可判读的几个契约。Observer 侧维持 observer_only，复盘、计划、切换、自主恢复和证据采信都保留在其各自已有授权边界。当前交付为文档静态验收，后续实现、测试、部署与服务升级分别受具体任务授权。
