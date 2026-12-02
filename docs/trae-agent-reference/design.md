# ATO 增量设计

[返回结论与能力矩阵](../trae-agent-reference-design.md) · [迁移与验收](rollout.md)

本文中的 `progress`、`tool_lifecycle_v1`、`material_index_v1` 和夹具格式均为建议契约。状态写入、控制权限和验收沿用固定基线中的实现。

## P0 可追溯的阶段摘要

**场景。** 用户对一个执行半小时的修复查状态，需要判断它在实现、宿主验证、review、人工验收还是等待输入，或者只是静默运行。当前 stage、watchdog、incident、criteria、input progress、review 与 trace 分开读，交接时容易用最新一行日志代替当前状态。

**最小实现。** 在 `executor.task_status_view`、`task_status.explain` 与 `runtime_usage.read` 已有数据旁，用 `projections.py` 中的同一纯函数组装只读 `progress`。以 task/run 本身的 stage/phase、`evidence.criterion_evidence`、`runtime_failure.latest_failure`、`task_material`、`watchdog.public_status`、review 和 acceptance 为事实源。run/attempt 由执行记录或明确回执给出。旧记录缺失就是 null。先选择结构化事实再渲染固定短句，如“独立检查 build 失败（第 2 轮，退出码 1）”。模型正文、stderr 任意关键字和大段日志不得变成事实。优先显示权威阻塞原因，再显示最新运行阶段、最近观测和下一次允许动作。动作提示连接既有 explain，read 客户端仍须在真正控制时重新过 scope 和状态校验。

- 至少覆盖“已提交待运行 → 实现 → 独立验证 → 配置的 review → 等待人工验收/宿主发布 → 已完成”，并支持实现返工、输入待续、STOP 请求待清理、已核对停止和不确定执行。独立任务可显示 completed，同时人工验收 fact 为 pending。DAG 的 child/final 有人工标准时以现有 awaiting_acceptance 和产物回执约束依赖放行。原生 `turn/completed`、worker 结构化结果和宿主 `checks_finished` 各是其自身范围的事实。
- 返回 `schema_version`、`task_id`、`run_id`、`attempt`、`phase`、`reason_code`、`status_revision`、`as_of`、`freshness`、`facts[]`。事实项有 `kind/state/authority/observed_at/evidence_ref`，执行节点来源可另带 `node_id`。`freshness` 建议取 `current/stale/unavailable`，与执行 `active/unknown/settled`、观测 `quiet/node_unreachable/observer_unavailable` 分开。
- 证据引用用 `{kind,id,task_id,run_id,attempt?,node_id?,generation?,control_epoch?}`，保留原 ID。事件数据库行 ID 加执行节点和 run 作用域，check/review/acceptance 引用原收据 ID 并携带产物绑定，Watchdog 样本以 run/owner 启动身份及采样时间标明来源。公共引用用公共 task ID，启动身份只输出现有允许的 witness 状态。稳定事实键为规范化的引用元组，缺引用的旧资料可显示来源和时间，不能把记录升级为有回执事实。重读保持引用稳定，as_of 可以更新。
- 读取时优先在同一 SQLite 只读快照挑选状态、回执与游标。涉及工作树探测、Observer 文件或远端 RPC 时在事务外读，复核 task revision、run、代次、产品绑定，若变更只做一次有界重读，仍不一致即返回 stale/unavailable 和各分量时间。跨节点时间仅用于展示，事件按节点落盘序，父由 DAG 投影固定结点的当前代次。摘要无需新行、缓存、锁或通知，进程重启后从同一证据重算，重复请求无写入。
- 建议在现有 status 加可选 `progress`，通过现有证据操作/trace 查看相关收据。现有入口为 CLI `ato status`、REST `GET /api/v1/tasks/{task_id}` 和 MCP `ato_status`，以及相应的集群路由。新明细字段在共享 `evidence` 操作按 capability 提供。若引用超出原 trace 窗口，提供同一 scope 下按 `run_id/event_id` 精确读取，先校验 task/repo，禁止裸全局 ID 搜索。旧 status/trace 调用和旧 receipt 样式兼容。父 task 汇总子和 final 的当前事实，选定 child/final 查明细。CLI/REST/MCP 用同一个 projection。集群 controller 通过已有 node/evidence 路径和冻结绑定读取。可达但老节点无新段，投影能确定的宿主/DAG 字段可显示，工具字段标不可用。建议过滤后的新明细默认每页 20、上限 50 项，以 task/run/node/代次和本地事件 ID 作为游标绑定，分页钉住首次的最高事件 ID，避免迟到数据导致重复或错读。
- 小例子。运行 R2 attempt 2，工具报告测试退出码 0，宿主 `lint` receipt C2 返回失败。摘要 facts 为 `native_tool/result_reported` 与 `host_check/failed`，phase 取 executor 的验证或返工阶段，C2 可点查同一产品。陈旧 R1 的 completion 无法盖过 R2。控制端节点超时时，最近样本仍可带时间查看，freshness 变为 unavailable，原 run、容量与未知动作照旧。

备选是每个 token/步骤触发 LLM 摘要或保存摘要状态。前者引入隐私、误判、网络与延迟，后者给任务状态增加第二份一致性责任。P0 仅维护少量枚举与模板，读负载控制在固定事件样本和分页大小。以后若确有自由文本需求，也需单独授权，异步消费脱敏事实并引用证据，不得等待、触发控制或通知。本轮推荐延期。

## P1 受证据约束的失败与工具轨迹

**场景。** 跨节点 worker 消失前曾报告“已写入”或原生工具报错。用户需要区分 provider 429、工具自身非零、拒绝授权、结构化结果不合法和节点断线，判断下一步是检查配置、等待受控退避还是对账。

**宿主先复用。** `runtime_failure.Failure`、`delay_for`、`pending`、`runtime_recovery.record`、`runtime_usage.report` 与 executor 已给出诊断和控制状态。P0 在读侧按 task/run/attempt/操作把 dispatch fence、worker finish、failure、check/review 和 reconcile receipt 关联。只有存在明确键才归并。工具失败不能写成 `worker_failure_evidence`，否则会改动 `pending` 的含义。精确诊断要保留 source、phase、code、category、execution、side_effects、retry_at、证据引用。在阶段内发生不确定副作用时不得仅靠网络/限流类别重试。适配器无法确定就报告 `unknown`。

**原生观测。** 第一批只考虑已钉住协议的 Codex app-server。 `codex_app_server` 先验证消息所属 thread/turn 与 payload，再从有文档/夹具支持的 item 类型选工具类别和状态。新增可选观测回调沿 `WorkerRequest` 注入，和现有 `runtime_live.Delivery.event` 的 steering/terminal 回执分开。普通 batch 或老 adapter 只提供现有进程/结构化结果。原生子 agent 的 ID 若受支持，只作脱敏的观察关联键，既不分配 task ID，也不触发 DAG、仓库授予或生成新的 lease。已有原生终态判定继续由 adapter 收包和 executor 负责。

| 契约 | 建议做法 |
| --- | --- |
| 行与归属 | 在执行节点 SQLite `events` 中新增单一 kind `native_tool_observation`。 `detail` 有 `version:1`、`attempt`、`source:"codex_app_server"`、`source_protocol`、`tool_kind`、`operation_id`、`event_kind`、`outcome`、`native_event_at?`、`generation?/control_epoch?`、`safe_code?`、`exit_code?`。行现有 `task_id/run_id/id/created_at` 给持久 owner 和时间。源时间需有实际协议字段，`observed_at` 由节点采集，DB row id 表示落盘序。 |
| 稳定 ID | 从当前 task/run/attempt 与验证通过的 thread/turn/item ID 用版本化规范元组形成 `operation_id`。用本次采集者的进程内随机密钥做 HMAC，避免原生低熵 ID 可猜，外部不带原生原文。采集绑定 launcher/attempt，无接续重放。持久后的历史按已写 ID 查，重启不重算。不新增配置或凭据存储。无可靠原生 item ID 则省略事件。幂等键 `(run_id, attempt, operation_id, event_kind)`，两类事件 `started/result_reported`。 |
| 乱序与结果 | result 先到就先落 result，露出 `start_unobserved`，合法同操作 start 迟到可补时序，不将状态倒回。仅有 start 显示 `result_unobserved`。EOF、丢样本、unsupported 均不计为失败。同键同内容直接返回。同键异内容保留首份，适用时在同一配额登记一次 `observation_conflict`，视为有争议。旧 run/turn/generation 的写入不接受，历史已落盘事实仍可查。 |
| 接收与落盘时点 | 验证 thread/turn、凭据过滤与大小界限后非阻塞尝试入有界队列。每个 opt-in executor 至多一个辅助写入消费者，按小批短事务取锁并重核 run/attempt/owner birth 和节点 dispatch 的本地授权绑定。用已有 admission 事务序列化重复/写入，并核对 STOP 与本地代次。控制器在权威 epoch 未新鲜确认时只能将现存事实标历史。adapter 见可信 terminal 或 STOP 时关队列，后续不入队，未开始持久化的条目丢弃。与终态同时落盘的已接纳行最多作为该 attempt 的历史。结算或 STOP 已写入的 run 拒绝后续出队写入。采集禁止向 PostgreSQL 要新的运行授权。 |
| 丢样本与保留 | 建议起点每 run 队列 64 项、每项至多 1 KiB 安全字段、总量至多 256 条另加 1 个覆盖标记。队列满、锁竞争、存储失败或 run 结束会损失样本，`coverage:"best_effort"` 始终存在，有机会才落 `truncated`。观测行与任务一同归档或删除，普通 worktree cleanup/STOP/重启保留任务历史。P1 不单独增 TTL，依靠每 run 上限。未来需要缩短留存时，单独授权并设计 tombstone 与引用缺失行为。保留宿主 checks、review、STOP 与 recovery 历史。 |
| 内容与权限 | 首版只记录类型、状态和允许的错误码/退出码。工具参数、命令、路径、输入输出、推理文本、认证 header、环境和 provider 堆栈不进入新增轨迹。节点 public projection 与 controller 双侧 allowlist，授权范围沿用证据读取。模型输出按不可信输入处理，无法安全映射即舍弃。 |
| 失败隔离 | 接收进程在降级时继续协议、STOP 和终态处理。采集不等待队列、DB 或摘要写完，也不为采集延长 worker join。writer 使用短事务及有界 lock 等待。尝试崩溃后只读现存行，不重放队列或工具。 |

示例为 `operation_id=op-A` 先出现 `result_reported/outcome=nonzero,exit_code=2` 再出现 start，同一 R/attempt 中仍只是一条工具失败事实。原生终态尚未匹配，executor 保留 dispatch unknown 并继续独立 STOP/恢复。第三次收同样 result 不新增行为或重复警报。备选全量 JSON 会重复保存敏感输入，难以关联和限流。独立事件库引入跨库生命周期并削弱现有证据定位。采用同一事件表的代价是 SQLite 争用、有限短事务和版本化协议维护，P1 以锁争用和 STOP 不退化为退出条件。若已有读侧事实足够，P1 可继续关闭。

## P0 adapter 夹具与实验契约

**场景。** 升级 native CLI 或替换 adapter 后，想知道输入 ack、terminal、JSON 校验、usage、ERROR 等边界是否改变。Trae Agent 的 mock 装配与独立 benchmark 给出两个层次。迁移到 ATO 的是可控变量、输入/输出和独立期望值。

| 层级 | 落点和最小范围 | 期望验证 |
| --- | --- | --- |
| Adapter 协议 | 复用 `tests/fixtures/codex_native_rpc.cjs`、ACP/DSH 合成子进程和 `WorkerRequest/WorkerResult`。fake stdio 发送交错 RPC 回复、正确/错误 turn、丢包、无效结果。batch 以合成可执行文件覆盖 spawn、退出、stdout 与 STOP | 比较 typed failure 和 certainty、是否出现 dispatch/steer/interrupt、最终 payload 校验、只允许非秘密标识出现在 evidence |
| 执行编排 | 复用 executor 的 `worker_runner/reviewer_runner` 注入、本地临时 SQLite/worktree 与集群 node/controller 夹具。虚拟时钟控制 backoff/观测的新鲜度 | 验证相同产品下 checks/review/manual 的独立 gate、授权和 fencing，作为夹具失败注入次序的真值 |
| 可读投影 | 输入人工构造的版本化事件/receipt 快照，固定业务快照 + 允许的缺项，喂 CLI/REST/MCP 共享检查 | 离线重建相同 facts，避免依赖 provider 返回措辞、PID 数值、绝对路径或实际系统时间 |

夹具以受版本控制的合成 JSON/脚本记录 `fixture_id/version`、`adapter/transport/protocol_version`、`launch_profile_id`、`fixture_sha256`、`frames[]`（逻辑序号、方向、最小允许字段）、`fault_at`、`expected`（结构化结果、状态、收据数量/类型、允许动作、禁止调用）。测试维护者负责版本与预期，写入点是未来实施分支上的 fixture commit。fixture 同 ID/version 和 hash 的重跑在新临时目录产生相同预期，内容变化须更新版本。丢帧、重复、重排、迟到按逻辑序号构造，未识别版本显式缺能力。夹具数据只随源码留存，运行产物用临时目录清理，禁止将真实流、任务、凭据或环境复制进 fixture 或共享记忆。测试在临时 `ATO_HOME` / `CODEX_HOME`、无真实 provider 和外部服务环境运行。

有效配置仅为夹具或诊断报告中的 `adapter/transport`、CLI/协议版本、已审定 model 别名（可选）、sandbox 类别与 `source_type`，禁止 env dump、密钥片段、凭据哈希、带认证信息的 URL 和自由传入 base URL。任务 spec、服务配置和 adapter 选项继续由 `spec`、`config`、服务 principal 与节点权限解析，优先级只按 ATO 已有契约测试。复用 server 凭据过滤、worker guardrails、只读 reviewer 沙箱。备选接入在线 SWE harness 或保留完整录屏作回归成本高、依赖不可控且可能泄露真实环境。维护成本主要是协议升级时更新关键样本、钉住预期。实验比较不写产品的 acceptance evidence。

版本化夹具只用于消化协议和投影。若未来需要实时消费父任务 receipt，复用 `workflows.collaboration.read_receipts/acknowledge` 的已授权 consumer/cursor，从已持久 ack 位置重读。观测分页不发 ACK，不驱动任务，ACK 与 human accept 各有独立结果。 [父子任务回执][a-collab]

## P2 材料、上下文和经验

**场景。** 用户续办旧 run 时只有有限的上下文预算，期间有追加材料和旧检查。需要知道本次选择了哪些材料、哪些已投递、覆盖到第几版。经验一旦更新也要能解释适用版本或撤销。

**复用顺序。** `task_material.append/freeze/offer` 保持 ID、revision、sha256、actor/source、prepared 状态和 task 作用域。 `runtime_live.Delivery` 的 `offered/runtime_acknowledged` 表明传输行为，`task_material.require_fresh_completion`、`Store.settle_owned_run` 和产品绑定才给出受验证的 covered revision。任何输入迟到都按现有材料策略继续排队或原生 steer。队列修订号高于产品覆盖、或 ACK 不确定时，显示各自的事实并走既有恢复路径。 [材料和覆盖][a-material] · [原生交付][a-live] · [结算][a-settle]

- 默认先用现有 prompt/handoff。完整目标、授权、scope、guardrails、验收、冻结 hash 与本次必须交付的材料保持原文。对可选背景，仅在预算压力真实出现时加 `material_index_v1`，以 `scope/task_id,input_id,revision,source,owner,payload_sha256,ref(base/commit/path),required` 指向存档，按既有附件权限读取。索引只标 `selected/unavailable/reference_only`。内容无法取回或不匹配时显示范围缺口，不能宣称已覆盖。原生消息历史与 compaction 需运行时原生协议支持，ATO 无法观察或操纵未暴露的上下文。
- 索引仅为投影，稳定键 `(run_id, snapshot_sha256, renderer_version)`，归属 executor/task owner。需要审计时随已有 handoff 回执在 dispatch 前记录非秘密摘要和选择引用。不可变 snapshot 处理重复，更新另成新 revision。并发 append 走原有 authority/node 链路，读取旧 run 仍按旧快照。引用与输入历史同寿命，缺项显示不可读。
- 经验沉淀沿用 Basic Memory 和已安装 skills 的维护流程。共享记忆由主控按职责读取或维护，ATO worker 消费授权的 task material。人工或工具提出脱敏候选，包含 `candidate_id/version,scope,source_project,source_task/run/evidence_ref,base_checksum,applicable_versions,content_sha256,created_at,owner`。由维护者先用合成 fixture 或独立可核对证据评估，再显式授权应用范围。评估与授权回执绑定候选 hash、目标文件/条目、当前 expected checksum 和 actor，同候选/目标/版本同内容重投返回原回执，异内容报冲突。若 checksum 变更，重新读取、按 scope 和证据合并并重新确认。应用保留 preimage/父版本与撤销 diff，回滚也走授权与 CAS。状态 `candidate → evaluated → authorized → applied → rolled_back/superseded` 各附带一次版本沿革，来源归属维护者。写入失败保留现有版本。结果未知先按目标 checksum 对账再决定，禁止盲目重写。候选随项目记录保留，有敏感内容应按既有删除流程清理并留下允许保留的状态/来源标记。单次偏好和证据不能升级为全局规则。应用只影响经授权的新任务，新经验不得改运行中或历史的冻结标准。
- 备选做自主记忆写入或新向量库，会复制外部治理并给历史输出隐式授权。额外成本是维护材料可用性、版本标记和候选评估。默认只做读取指针，预算证明和维护授权出现后再实施写入与回滚协议。 [现有 handoff][a-handoff] · [项目维护约定][a-agents]

**证据复用默认仅作提示。** 保留基线中同产品、同有效 reviewer 配置的 checks-only 审批复用，以及 product/base 匹配的人工回执。新增的摘要可引用原回执。若 spec/输入 revision、产物或环境绑定变化，旧证据只作为历史。考虑后续优化时，先记录 `repo/base/tree + 完整 code scope + product/input hashes + 冻结 spec/criteria 与 check argv/order/cwd digest + effective sandbox/toolchain/OS/env identity + 锁文件/镜像/依赖/测试数据版本 + reviewer/config`。环境只允许可信非秘密版本或策略 ID，无法证明依赖、网络数据或影响项完整则必须独立重查。任何 code scope、对象指纹、输入 revision、命令/工作目录、环境/依赖、review 配置/授权、人工验收绑定变动均使对应旧 passed 失去当前资格。旧记录可以作为历史定位，不复制跨任意 commit 的通过结论，不以摘要相同推断产物等价。默认不新增跨 run 自动复用。 [`criterion_evidence`][a-evidence] · [宿主检查与产物][a-product]

[a-collab]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/collaboration.py#L97-L137
[a-material]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_material.py
[a-live]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_live.py
[a-settle]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/store.py#L689
[a-handoff]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_handoff.py
[a-agents]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/AGENTS.md
[a-evidence]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/evidence.py#L25-L58
[a-product]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/product.py#L356-L434
