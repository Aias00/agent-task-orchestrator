# 历史公开 DTO 与 Watchdog 指标补齐

以 integration WIP `a6a7342b30f30c9c1facc0438bf31ef6a02cac65` 为基线。仅做源码交付与静态范围、格式核对，用例标记为 `not_run`。

## 字段对照

| 公开面与 Python 出处 | Go 投影与数据来源 | 缺值和差异 |
| --- | --- | --- |
| status 身份、状态、原因、时间。 `ato/server/service.py::_read`、`ato/projections.py::task_summary` | 从授权后的 task binding 投影 `task_id/repo/role/backend/parent_task_id/execution_node_id/child_key/generation`。用任务 blocker 作为公开 `reason`。时间保留秒的小数部分。历史 advisory 在 StatusView 有标记时显示 blocked，并参与 explanation。 | 无 blocker 是 null。没有别名时当前 host 未注入 alias，见下文。TaskList 的 typed summary 无历史 advisory 标记，需上游先做状态兼容。 |
| status 运行解释。 `ato/task_status.py::explain`、`ato/executor.py::task_status_view` | 共享解释器提供状态、verified、STOP、阶段、原因分类、负责方、下一动作及 action task IDs。证据带来源、观察时间、记录时间和 run ID。绑定的 stage 使用公开字段，顶层执行摘要使用 observer-only，完成的开始/结束均有记录才输出时长。 | PG checkpoint 的非当前 execution 保持 unknown。无责任方、分类、下一动作或可靠时长使用 null。PID、启动身份、原生 session 和 runtime owner 私有数据实行脱敏。 |
| status 证据包。 `ato/executor.py::task_status_view`、`ato/evidence.py::criterion_evidence`、`ato/task_material.py::local_progress` | typed checks、criterion proof/eligibility、review receipt、运行输入 revision/handoff、stage、Watchdog 直接投影。另接收已授权且脱敏的 StatusView.Document 公共字段，包括 pending、delivery、runtime、recovery、product、acceptance、review panel、completion notification。 | 当前 host 文档只填 advisory 与 Watchdog。无法凭空得到日历 run history、完整 input snapshot/offer、review current、手工证据附件、完成通知见证等。缺项由 host 适配填充。现有 UP-01/03/07A 扩展继续提供只读证据。 |
| trace。 `ato/evidence.py::trace`、`ato/store.py::list_events`、`ato/server/service.py::_read` | 事件行使用 `id/run_id/kind/detail/created_at`，保留原顺序。分页请求总有 `next_cursor`，末页为 null，旧非分页请求省略。只保留任务级 task ID，支持空页显式绑定。 | 没有 run 是 null。输入交接、授权、依赖清单和原始 runtime incident 事件详情置 null。现有 run-bound execution evidence 是 Go 扩展。 |
| inbox。 `ato/projections.py::inbox_row/inbox_page`、`ato/server/service.py::_read`、`ato/workflows/interfaces.py::execution_evidence` | 行投影为 request/task ID、kind、question、reason、continuation 与 fractional created_at。保留 cluster 父页 `task_id/unavailable`。 | 无 continuation 和末页游标使用 null。历史 count 是授权集合在分页前的总数。现有 Page 只携带切片，通用入口中 count 为 null。新增 `InboxPageWithTotal` 接受可信总数。父成员的 parent/child 选择归属需要上游 binding，不能由 question ID 推断。答复、PurposeRef 不进入公开行。 |
| evidence。 `ato/server/service.py::_read`、`ato/workflows/interfaces.py::task_evidence/execution_evidence` | runtime/usage/incidents/trace/history/reviews/diff 的已授权结果折叠到历史顶层字段。identity 由 EvidenceView.Target 提供，不从 document 读取 task/parent ID。execution 现有只读 handoff 字段可直接投影。 | spec/manifest 保留现有载体，因为 host 读模型可以是内部规范或原始清单，缺少 Python 完整 status/manifest 组合。已有 usage/incident/history 文档保留显式末页 null。 |
| 父子状态和 runtime 汇总。 `ato/workflows/interfaces.py::parent_view/child_view`、`ato/runtime_usage.py::report/parent_report/totals` | typed ParentSnapshot 投影 children/final_acceptance，成员只在任务 ID/generation/run 一致时使用观察。PG checkpoint 的成员只使用已知 controller 字段。汇总使用已授权 member report，worker 子成员累加 token/cost，final 参与 incident 汇总。按 fingerprint 合并、首末时间及 occurrence 汇总、带 task ID/latest event 引用，按时间和 fingerprint 排序后限制 20 条。 | 每个 usage 指标遇到缺行或未知值独立保持 null，币种只用各 worker 明确的 USD。成员 incident 与 usage 可独立存在。空 incident/unobserved 集合为数组。缺失 runtime report 进入 unobserved_tasks。Go SQLite usage 汇总目前已经经 float64 读取 token 的值，超出精确整数范围的问题应在 runtime_evidence 存储源修复。 |

## Watchdog

Python 对照为 `ato/watchdog.py::public_status/collect/reduce_sample`、`ato/observer.py::observer_status`、`ato/store.py::public_notification_error`。Go 正常链路为 `Observer.sampleTask → collect → SaveWatchdog/ReadWatchdog → LocalQueries.status → presentation.Watchdog/Status`。SQLite 复用 watchdog_state 原有 sample/diff error 列与 metrics_json，同事务核对任务 revision、active run、本地已证明的 child generation 和累计读取的前一采样点，再按采样时间拒绝迟到写入。告警变更与样本事务一致，已有通知主账本可覆盖历史 ledger 的状态及错误。

- Python metrics_json 顶层指标及嵌套 observation、旧 Go 平铺记录和新 Go 带 `metric_version` 平铺记录都能读取。新 Go 的 `prior_sampled_at` 为内部比较值。legacy JSON 的 observation、diff hash、进程身份和通知内部错误不会整体复制到输出。
- wall 取 task created_at 到采样时间。已终止任务使用已记录的最终 settled_at 冻结，终止无可信结算时间返回 null。失败样本可以保留上一已测 wall，同一记录明确标注 sample error。无已记录 wall 的旧数据保持 null，后续正常采样才产生 wall。
- observed_active/wait 是持久化的已观测间隔，不是总 CPU 或总等待。迁移继承兼容的已有累计值。只在两端满足对应状态、同 run、同观察器启动、同采样频率、且间隔不大于两倍周期时累加。重启、空档、失败和已知 generation 更换不会跨界补算。缺少历史基线时保留 null。新观测基线的零只代表开始累计时尚未观测到区间。
- kernel 取匹配 run 的 stage elapsed，支持同 run/同 stage 的最后记录值。run/resume/recheck 取本地 task 的历史 run ledger。extra steps 使用历史 steps 的 attempts，或 Go stage progress 真正记录的标量 attempt。旧记录不存在对应来源时返回 null。旧 Python writer 对 null duration 的继续累加未验证，不能据此认定支持混合写入或直接回滚 writer。
- 公开 Watchdog 支持 not_observed、unavailable、awaiting_sample、settled、stale、observing。区分进程 heartbeat 与同实例 sample，保留 sampled_at、last_progress_at、evidence_complete、sample/diff error 和 last_sample。告警输出首次/最后时间、nullable resolved_at、安全证据片段和归一化 delivery error。原生 turn 只保留状态及确有记录时的时间，进程 witness 只保留 disposition。原 Python 告警可能含完整 owner、重复项内容或 guardrail 路径，Go 不通过通用 DTO 复制它们。
- duration 和状态解释没有发放权限。历史 unknown 的通知状态继续由原投递 ledger 约束。集群 PG/task authority、node instance、容量和 owner 决策均在现有模块。

## integration 接入

1. `internal/transport/host/local_queries.go::status` 从同一授权 task/run 快照填充 StatusView.Document 的公共扩展字段，并在返回前用现有 repo resolver 注入 alias。需要分别提供真实 pending、锁定的历史 run/检查/审阅、runtime summary、acceptance/product、worktree state、auth/通知等读取结果。本地直接 status 当前从 run phase 报 active，需要复用 RuntimeHost.Inspect 的 owner 身份核验，将见证后的 Activity 传给 presenter。异常分支补历史 `sample_error: MONITOR_RECORD_UNAVAILABLE`。本地父状态按已解析 child/final 的 generation 与 run 填充 member Observation；PG 状态只从持久 checkpoint 和已匹配的节点证据补字段。
2. `internal/application/reads.go::Inbox`、`LocalQueries.inbox` 与 cluster inbox 聚合在切页前已持有授权集合。对共享 `Page[Question]` 需要一个可选总数，或在 host/gateway 使用同等授权的专用读取载体，将其交给 `InboxPageWithTotal`。同次读取提供父成员 identity 和 run，PG 的 unavailable 保持显式。旧 Python 默认分页 100，Go 本地应用当前默认 20，属于调用入口参数适配。
3. `gateway.queryTrace/presentTrace`、node legacy 及 evidence trace 调用使用 `TraceForTask`，从已授权的 resolved binding 提供 public ID，尤其是空页和 parent selector。若 transport 在 presenter 前已经绑定/重写事件 ID，继续使用该绑定。manifest、spec 和 execution 如需旧协议组合输出，由 host 在同一授权 scope 内装配公开字段，不能原样转发内部 spec/manifest。
4. 父 runtime 汇总现已由 LocalQueries.Evidence 与 cluster aggregateEvidence 共享。父 status 若要与其严格同源，host 应将已核对过的成员 runtime report 传入 成员 ChildSnapshot.Observation 或提供已经聚合的公共 document，节点不可用按 unknown 处理。SQLite token 汇总的整数读取及 review authority source 需要独立存储适配，当前 scope 没有修改对应文件。

合成 JSON fixtures 位于 `testdata/compat/public-dto/`。用例覆盖 trace/inbox 末页与总数、顶层 runtime、旧 metrics_json 与重启、累积空档和 SQLite 时序 CAS。未运行测试、编译、构建、vet、发行脚本、数据库和真实 provider 操作。
