# Go 共享契约

源码基线为 v2.4.0 / `7e9e1f825365ee79eb2c8bdf34a3b4c389ea975e`，实施范围以 `d7b71a2` 的统一计划为准。[操作矩阵](operation-matrix.json) 逐项列出源码、入口、权限、状态效果、Go 目标和接线 owner。 `planned` 与 `not_run` 分别表示接线计划和未运行行为验证。transport 从一次目录定义生成路由、CLI 声明、工具发现和 OpenAPI。生产实现通过 `internal/ports` 组装，后续并行 lane 的接口变更请求写进各自报告，由 integration 统一处理。

## 应用、权限与错误

- `TaskCommands` 和 `TaskQueries` 覆盖独立、父、子和 final 任务。 `TaskTarget` 保留地址与可选 child selector。父任务状态、父 inbox、父 resume/STOP 可不选子任务。answer/recover 需要实际拥有 question/incident 的目标。父地址执行 accept/resolve 或读取 diff/reviews/trace 时按 `workflows/interfaces.target` 解析 final 或选定 child。直接 child ID 再带 selector 是 USAGE，child STOP 要求回到父任务。父 task 的资料和 final 验收资料按原入口归属。
- 本机 CLI 是可信 OS operator。cluster CLI 与 stdio 使用显式配置 principal。网络先做角色分区、精确 Host/Origin、敏感头重复检查、Bearer、严格 JSON、体积与短读时限检查。RPC 节点再对 wire、cluster/node、持久实例及 PG 映射。配置的 transport 凭据与同值副本从 worker/reviewer 子进程环境剔除。Tailscale 不提供业务授权。
- `Authorizer` 从已认证 `Caller` 核对 scope 与 repo。服务 principal 分别授予 control 或 human。显式标记为 `personal` 的个人 principal 可同时持有两项 scope；相应操作仍调用各自的授权校验。local 服务 parent control 绑定 owner，独立 human 许可仍需 repo；cluster parent 要验证所有冻结节点授权，外部 actor 依据 owner/human 策略，receipts 与 ACK 额外限 owner。节点 apply 核对原命令 actor 仍有对应 human/control grant。读证据、幂等命中和控制前都核当前绑定，写侧在持久围栏下复查。未经授权的 ID 不回显。节点镜像不取得父调度权。
- 外层保留 envelope v1 的四键 `schema_version`、`ok`、`data`、`error`，成功 error 为 null，失败 data 为 null。错误体总有 `code`、`message`、`task_id`，越权/不可见 task_id 为 null。core 从 `ato/spec.py::ERRORS` 迁完整列表，未知异常按 INTERNAL_ERROR。CLI 保留退出码 2/3/4/5、JSON stdout、stdio 错误走 stderr、guest-test 专用透传行为。REST 保留 401/403/404/405/413 和其余错误类别映射，submit/resume 或 POST 返回 `dispatch=pending` 用 202。通过应用服务已有 schema 的 MCP 错误同样给 structuredContent、文本和 isError；协议层由 SDK 负责。内部 DTO 字段名、time.Time 和 nil 表示不直接当公共 JSON 编码。
- REST 中 path ID、POST 的 Idempotency-Key、query/body 均有唯一来源。GET 拒绝重复 query，POST 拒绝 query 与 body 内 path ID/request_id 覆盖。cluster submit/validate 的 standalone 要显式 node 和固定 commit，parent 在冻结合同中填 execution/integration/final placement。read-only validate 允许检查 repo/Git 与诊断，启动权在 submit。
- Trace 无参仅给最近 200 条任务事件，按 ID 顺序展示。显式 cursor 或 limit 切换为同任务 `id > cursor`，缺省 0/20，limit 1–20；多取一条判断续页，最后一页 next_cursor 为 null。证据 section=trace 同一 reader，历史非分页外形省略 next_cursor。reviews 的 section/cursor、task list 的 task ID cursor、parent receipt consumer 的整数位置各自独立。parent receipt ACK 只推进该 principal/consumer 的位置，落后 ACK 不减水位。
- `OptionalJSON` 字段区分缺省、显式 null 与具体值，合法性由原合同决定。一般 DTO 的 nil 表示未提供或未见证，由对应 codec 决定 wire 上的 null/省略，0/false/空数组保留其明确含义。 `ObservationUnknown`、`ObservationUnavailable`、`ObservationUnsupported` 保留不同原因。 `EffectUnknown` 表示副作用可能已发生，只能对账。原状态字符串由行映射保留。事件类型和历史版本 detail 用经过验证的 `JSONDocument` 透传，有明确生产者和 redaction，防止通用 map 擅改数字及暴露内部路径。

## 持久权威

| 存储与版本 | 基线结构和键 | 写入与保持项 |
| --- | --- | --- |
| `$ATO_HOME/v2/ato.db` SQLite user_version 6。节点同布局 | `tasks` 以 task ID 和 revision 锁定 spec SHA、worktree、STOP、run 指针、阶段、product/acceptance/reviewer；`runs` 保存 run ID、PID/birth、child PID/birth、phase/outcome。 `checks` 保持行 ID、带 attempt 的条件唯一索引、product/base；`reviews`、`review_groups`、`review_members`、`review_responses`、`acpx_reviews` 保留 review/run/round/member、配置摘要、原生 session 与清理状态。 `questions`，`events`，`watchdog_state`，`watchdog_alerts`，`notifications`，`runtime_maintenance` | `ato/store.py`、`runtime_control.py`。先 admission/check owner，再短 `BEGIN IMMEDIATE`；admission 和通知使用 FULL，SQLite busy/locked 重试有界，保留外键及连接级约束。运行中每次 writer 重查版本。v5 显式 drain/升级，遗留 pending/claimed 隔离，已有 sent/unknown 与回执保留；v6 rollback 保留证据并用原维护锁。老版本其他兼容由维护入口明示。 |
| `ato-workflows.db` SQLite user_version 3，业务 state format_version 1 | `workflows` 以父 ID、owner/key 唯一、spec/state JSON、STOP、control_epoch、时间与状态；`workflow_tasks` 映射 child/final ID。输入 revision、dependency manifest、产物、收据及 consumer 位点随父 state | `ato/workflows/store.py`。WAL/FULL，schema/driver/task OS lease，图状态、receipt 捕获与位点在各自父事务内。镜像和旧 ID 保留可解释，不允许当新父权威。 |
| `transport-requests.db` SQLite，DDL 单表，无自定义 user_version | `requests` 以 (principal,key_hash) 唯一，带 operation、args_hash、task_id、state、原 envelope | `ato/request_journal.py`。WAL/FULL，先写 unresolved 后执行，最后写 complete。跨库恢复只读取既有效果或重走有自然键事务，永不把 unresolved 当可重复执行的 lease。 |
| `cluster-node/node-journal.db` SQLite user_version 1 | `identity` 钉住 instance、cluster、node；`commands` command digest+epoch+run 绑定；`fences` task epoch/version。 `cluster-node/service.lock` 和每 task flock | `ato/cluster/journal.py`、`node.py`。WAL/FULL、锁等候有界、reserve → prepared → finish 原凭证。重新绑定和命令异摘要失败，先证实没有本机效果才允许安全尝试。 |
| PostgreSQL `ato_cluster` schema 5 | `meta` policy digest/drain；`nodes` 绑定、容量、heartbeat、声明；`tasks` 权限/placement、snapshot、reserved、lease/epoch、desired/control_version 及 input_publish_run；`commands`；`requests`；`task_inputs`；`runtime_instances`；`workflows`、`workflow_tasks`、`workflow_slots`、`workflow_commands` | `ato/cluster/store.py`、`workflow_store.py`。PG 时间、policy CAS/shared advisory lock、capacity admission 的 node → task → command，节点先短本机 task lock 后权威任务锁。PG 事务独立于节点 SQLite 和 Git。timeout、节点不可见、lease 过期或未确认执行停止保留容量，以受围栏的确证释放。 |
| 文件与 Git | `settings.json`，`observer.lock`、`observer.json`、`observer.log`，`ato.db.maintenance.lock`，`worktree-locks/`，`ato-workflows-locks/`，`runtime/<task>/<run>/` 的 activity、沙箱/profile/协议收据及脱敏输出。 `worktrees/`、`refs/heads/ato/<task>`、任务集成 ref、node artifact/bundle 缓存与发布 ref | `config.py`、`runtime_control.py`、`worktree.py`、`host_git.py`、`workflows/products.py`、`cluster/artifacts.py`、`cluster/workflow_products.py`。保存原目录/权限及可靠原子替换、Git CAS、绑定检查与旧 owner 清理见证。只读快照不初始化实际库。 |

Wire protocol 1、envelope 1、runtime handover 1、parent 业务格式 1 与各 schema 独立。只读对照使用一致性快照和只读连接，SQLite 不放网络盘。PG/SQLite 不假设两阶段提交。混合运行需要先验证协议和独立 owner 迁移，不能因任何版本号相等推定可用。

## 事务和执行边界

| 端口 | 接线约束 |
| --- | --- |
| `ContractCodec`、`Authorizer`、`TaskCommands/Queries` | 应用先做 shallow argument 检查和授权，再依据作用域查历史请求，之后才验证新 spec/admission。旧 spec 规范化和当前运行政策分离。不同投影共用 seal 后的事实。 |
| `RequestJournal`、`LocalRunTx`、`LocalControlTx` | 一次调用表示命名原子边界，失败返回有界稳定错误或 commit 未知。先持久任务/意图再 spawn，落盘后请求取消只结束当前等待。问题、打开事件和通知一起提交。run 终态、产品、验收门槛和终态通知按源事务提交。保留 STOP/cleanup/recovery token 独立阶段。 |
| `RunLauncher/RunExecutor`、`Exec`、`ProcessInspector`、`Sandbox` | submit/resume 启动宿主独立进程。请求 context 供鉴权、短读写和等待；托管 context 供启动/执行并传 STOP 回调，保持 observer_only、deadline=null。握手、RPC、锁和清理分别有界。进程组信号前核对 leader birth 或已见证后代，丢锚报告 unknown。Darwin 用 libproc 的出生秒/微秒，Linux 用 boot_id/starttime。支持先探测退出而后 reap，检查全部残留。 |
| `TaskMaterialTx`、`LiveInputTx`、`NativeInput` | 以自然键幂等 append，并在同一个 run 冻结连续 revision（含 0）。stored、prepared/offered、native ack、consumed、covered 独立。运行中 grant 复验 task/run/epoch/generation 和 thread/turn。同步持久控制回执，活动、用量不授予状态变化。ACK 或超时不能写入覆盖或自动重发。 |
| `WorkerAdapter`、`ReviewAdapter`、`ACPJournal`、`HostChecks`、`VerificationTx` | worker 的结构化结果开启独立验收。冻结 argv 原序在 host worktree 执行，配置允许时才启动 reviewer。review 强制 mutation tripwire，panel 每个 member/phase 以同一 run、round、产物和 config 绑定。ACP 从 bridge launch 到 dispatch/ack/receipt/cleanup 分别有持久证据。核对 real run/product/attempt/config/input 后结算。 |
| `Worktrees`、`Products`、`GitFinalizationTx` | 读取原 Git 路径字节、模式、symlink、gitlink 与忽略规则；普通 fingerprint 与 host-git-v1 各用原算法。显式授权 standalone 才自动 host commit；持久 candidate 后以原 ref 旧 OID CAS，不自动 push。持有局部 owner/STOP/input 围栏的一小段本地 ref 更新是有界效果，按源顺序获取，外部未知通过原 candidate/ref 对账。 |
| `ParentAuthority`、`ChildBackend`、`ParentIntegration` | 冻结子任务 placement、授权与有序依赖；保留本机/PG 各自租约。DAG 决定 slot、generation、rebuild、集成树与 final verifier 授权。final 是共用 run 的 verification-only 路径。受用人证与原 snapshot 输入约束，不用 worker completed 代过验。 |
| `ClusterAuthorityTx`、`ClusterParentTx`、`NodeRPC`、`NodeJournal` | 查询/变更按逻辑 task、pinned instance 与 repo binding。命令由权威记录确定 payload；节点在授权 fence 下 reserve intent，重复读取原回执。STOP、同步输入、unknown 对账、artifact/bundle 发布分别受原围栏。node read 只接受适用的 wire v1 参数。 |
| `Outbox`、`NoticeSender`、`WatchdogTx` | 一次只有本机 Observer 发送。对 open question、parent 当前 product/final/无 STOP、静默及目标核对后才 begin。claim/attempt 分开，begin 在 SQLite 持久 unknown，随后事务外一次发往原 native session；finish 核同 attempt/target/payload 和合法 message ID，重复同 receipt 幂等。unknown 永不进入常规 claim。watchdog 镜像、shadow 与 PG pull 无发送权。 |

各端口中的原子方法由具体 owner 实现。数据库实现不在事务内等待 worker、review 或网络，短本机 ref CAS/协议 ACK 核对维持源码的必要 fence。request 或 wire context 失效不能证明已准入生产者停止。run owner、STOP 与 PID birth 证据独立于调度器/Observer 当前是否在线。

## Adapter 冻结边界

| 角色 | 来源与已有路径 | 能力与守卫 |
| --- | --- | --- |
| worker codex batch | `ato/adapters/codex.py::_run_batch` | exec JSONL + schema/output，runtime 环境和 MCP 排除，材料 next-run。 |
| worker codex app_server | `ato/adapters/codex_app_server.py`、`codex_network.py` | 显式 transport。受控 initialize/thread/turn、批准策略与 sandbox、可选 steer/interrupt、活动和 usage。当前 grant + thread/turn/attempt/revision 的运行时见证才可显示 ACK。 |
| worker claude | `ato/adapters/claude.py::run_worker` | stream-json 结构化输出、原权限及认证错误、next-run。 |
| worker cursor | `ato/adapters/cursor.py::run_worker` | headless stream-json，按真实退出/terminal/schema、sandbox 与环境脱敏，next-run。 |
| worker pi | `ato/adapters/pi.py`、`pi-path-guard.mjs` | JSON print 流，工具白名单和 path guard；缺 guard 阻塞。 |
| worker dsh | `ato/adapters/dsh.py` | 版本与环境 preflight，明确配置 provider、模式与模型；无自定义 writable roots、无禁网模式，隔离 .env 与凭据。真实 provider probe 是单独 opt-in。 |
| reviewer codex / claude | 对应模块 `run_review` | 明确 read-only、结构化 verdict 和冻结 session 模式。session 对不上阻塞，不能自动新增配置。 |
| reviewer agy | `ato/adapters/agy.py` | 宿主只读 sandbox、结构化 JSON/schema、受配置的 conversation/model/effort、单 argv prompt 上限。 |
| reviewer codex_acpx | `ato/adapters/acpx.py`、`acpx_bridge.mjs` | fresh_only、宿主 launcher 默认与协议 read-only、ACP ownership/dispatch/ack/cleanup。 |
| panel / cross-review | `ato/joint_review.py`、`ato/review_package.py` | all policy，cross review 要匹配既定 AGY/Codex 对，分别保留 initial/response/verdict 和只读守卫。 |

声明表示实现范围，诊断表示特定 host 可执行文件、模式和配置，见证绑定实际 run/node/instance/native identity 和证据引用。doctor、heartbeat 和旧 snapshot 允许表达 stale/unknown，并保留其来源与时刻。任何看似可用的诊断仍由真实执行路径复验。批准 reviewer 的原职责、AGY/CLI 默认给 Codex 的 workspace-write 执行设置及 reviewer read-only 闸门保持各自边界。

## 摘要与兼容向量

| 域 | 冻结的字节来源 |
| --- | --- |
| 合同、配置与策略 | `spec.normalize_spec_document` 的 canonical doc、`legacy_frozen_input` 兼容 worker 600s/reviewer 300s 默认，`workflows/spec.digest` 的父 spec/manifest，`joint_review.digest` 的生效 config、成员配置，`cluster/config` policy，review design doc bytes。读取原 bytes 优先。 |
| 请求、命令与运行材料 | local journal 以 SHA-256(key UTF-8) 作键，在 `{operation, arguments}` 中散列去 request_id 并保留原 repo binding 的参数。父 local submission 以 repo、repo_key、spec、spec_directory（含 null）散列。PG 请求与命令保留各自原 namespace、别名和规范对象，命令覆盖 task_id/kind/version/payload。 `task_material` 用 {text,materials} 与有序冻结记录集； `runtime_handoff` 用 facts； `runtime_recovery` 用原 incident intent。 |
| 验收、产物与投递 | `product.run_checks` 计算 task/criterion/state/有序 invocations，`build_product` 散列有序 receipt ID 数组。human acceptance 附件用原 bytes，receipt 用结构。父 receipt、input manifest、artifact/bundle manifests 与原 chunk bytes 各自域。worktree fingerprint 保留 HEAD、index bytes digest、entries；host-git-v1 用 base+有序 [路径 hex,mode,bytes digest] 与原 Git object identity。通知 payload/origin 有固定顺序，消息回执绑定实际 target。 |
| 平台与观测 | Linux/Darwin process birth、watchdog progress/diff、失败 blocker fingerprint 和 usage 保留生产方原格式。它们仅按原语义用于指纹或证据。 |

Python 规则为 sort_keys、紧凑分隔符、ensure_ascii=False、allow_nan=False。数字保留 int 与有限 binary64 float 类别，严格入口按 Python 对象顶层、UTF-8、重复键、16 MiB 和各合同范围拒绝。相同 Unicode 标量序列以 code point 排序，保留字面 U+2028/U+2029、<>&、组合字符与非 BMP。Python stdout JSON 或 Go 默认 encoding/json 不充当 canonical 编码。PG jsonb 已丢的词法或值（如负零）无法从摘要反推；重建结果与原 SHA 不同即保留历史并阻断该写入/重放路径，等待受验证兼容证据或后续版本设计。普通 Python worktree fingerprint 经 fsdecode 后可能对不可编码名字失败，host-git-v1 的路径 hex 支持原始字节。相关路径用合成夹具确认后才决定迁移行为，避免隐式转换后发布其他内容。

## 2026-11-29 主控接口修订 R1

来源：storage 子任务 task-14941d7f7ae755a98d6e0fa9b2f95ec6 的阻塞报告；主控核对 Python acpx bridge、adapter 与 Store 后修订。acpx 已提供原生 launchId，本次遗漏在 Go 端口，未据此修改 acpx。

- ACPJournal.RecordACPLaunch 接收 ACPLaunchWitness（LaunchID、Process）。原生启动标识在 process started 回调到达，不来自预启动 ACPIntent.Bridge。宿主独立核对 PID/birth/group 后持久化；派发、ACK、cleanup 和 receipt 必须与同一启动绑定。
- ACPDispatch 显式携带 LaunchID，同时保留原 Native 文档；两处标识不一致要拒绝。禁止自造 ID 或将 request ID 当 launch ID。UnsettledACP 要从 launch_json 恢复该字段。
- ACPJournal 增加已有存储实现的 WithACPAck 围栏入口。RecordACPAck 只记录证据，不能代替持久意图后在 STOP/owner 围栏下的短 ACK 写入。
- GroupFinish.Witness 携带宿主观测的 Product 与 ExpectedTaskRevision，交叉审阅成功结算在同一事务核验；无见证不得通过，AbortCode 中止路径不因此被阻止。
- TaskRecord 显式保留 legacy spec timeout 来源和 reviewer 来源（含原 JSON），仅用于历史展示；不恢复运行时限。CheckInvocation/Diagnostic 的历史 wire 键是 returncode，不是 exit_code。RawDiagnostic 保留原始诊断；缺历史调用明细不得伪造成功记录或重算旧 receipt。

存储子任务在自己的目录实现以上接线；runtime/providers/verification 必须使用共享端口而非依赖具体 SQLite 类型。新接口通过 bootstrap 的新 generation 交付，下游用保留的既有产物适配，不直接改冻结任务规范或把旧通过回执改成新通过。

本修订仅经源码审查与格式检查；编译和行为回归待用户通知。

## 2026-11-29 共享事务修订 R2

- `CheckSet.Binding.ProductID` 锚定 dispatch 的初始产品。单条 `CheckReceipt.Proof.Binding.ProductID` 可以为空，真实退出码、状态及原 receipt hash 继续留存。批次失败原因与逐条适用性在同一事务核验并持久化。由调用方传入已有 dispatch 时，`HostChecks` 只收集证据，由该调用方结算。
- `RunRequestLookup` 使用任务库中的请求准备证据对账。 `RunLaunchTx` 在外部效果前记录真实 launcher、token、run/owner/epoch 和请求绑定。已证实未启动、已认领、结果未知的持久事实各自保留。跨库按原意图对账。
- `VerificationExitTx` 仅核销原 owner 和 dispatch 上可确认退出或未发出的检查/审阅。成功证明和普通进度仍使用原 STOP 门槛。ACP unknown 继续由 ACP journal 保持。 `VerificationRecheckTx` 只接受新验证的原产品和适用审批，保留原 Git 收据。
- `WorktreeRemovalTx` 在同一工作树 lease 内提交删除见证、执行删除及 revision CAS，按原见证处理丢结算。 `LocalPublicationTx` 将预先提交候选后的短 ref CAS 与本地结算纳入同一 writer 围栏。观察到旧 OID 的已提交候选保留待对账状态。节点仍走原 lease 权威。
- 历史兼容、源码导入和 `not_run` 场景见 [R2 修复报告](reports/interface-r2.md)。

## 本轮增强和后续范围

- UP-01 的 `Explanation` 汇集任务、执行、依赖、动作及 evidence，CLI/REST/MCP 共用。UI action 是提示，应用控制路径重新授权。保留 progressing 的原语义。
- UP-03 交付角色化完整合同与派发维度 spec/criteria/contract view/prompt SHA，共用 input snapshot 和现存 handoff。首次派发 handoff 为 not_applicable，恢复或后续 attempt 只携已核事实和有界说明。UP-03 的外部材料引用由控制端提供，旧 digest 输入省略新字段。所需引用缺失时在派发前停留于明确原因，历史护栏仍在。
- UP-07A 在共用 evaluator 给 provenance、原行/run/snapshot、适用性及缺证原因。匹配或验收仍以原检查、审阅及 human 门槛为准。UP-08A 的声明、诊断、见证区分见 adapter 表。
- 本轮迁入 v2.4.0 UP-02 基本分页、UP-04 SQLite 五类通知、现存 human/usage/inbox 能力。签名游标/点查、验收证据复用、额外工具观测、新通知渠道、跨端业务回执、聚合待办、反向传输、知识写入、外部资源管理及 cron 留给后续授权和验收。历史参考记录的完整 argv 缺口，v2.4.0 的 worker prompt 已传完整 acceptance JSON，本轮保留并增加结构化派发绑定。
