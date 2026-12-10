# 已确认缺口的实现与升级

本次实现以 `2686d3e75c91754a36e385a2a0ff4306954dc3ea` 为基线，范围对应整合方案固定提交 `93a36e81ee8e6eb1692c700afb8345eae1bdaf3e` 的 UP-02、UP-03 和 UP-04。交付状态为实现完成、回归待授权运行。

## Trace 分页

`evidence_operation` 以前在选择 trace 时将 `cursor` 和 `limit` 丢弃，独立 trace 入口也直接读取默认窗口。现在本地 CLI、Service、集群控制端和 NodeService，以及父任务下的子任务和 final acceptance，共用 `evidence.trace` 与 `Store.list_events`。公开入口沿用各自的任务授权，成员读取仍核对归属、仓库和冻结 placement。SQLite 查询始终带 `task_id = ?`，沿用 `(task_id, id)` 索引。

- 无分页参数时，返回最近 200 条事件，窗口内按事件 ID 升序。既有响应字段、成员标识和事件对象形状保留。
- 给出 `cursor` 或 `limit` 就按 ID 正向分页。`cursor` 是独占下界，取值为 0 到 `2^63 - 1`，省略时为 0。`limit` 取值为 1 到 20，省略时为 20。查询多读一条以确认还有下一页。有下一页时 `next_cursor` 为当前页最后一个 ID，否则为 `null`，包括空页和恰好满的末页。
- 使用 `ato project trace TASK --cursor 0 --limit 20` 或 `ato project evidence TASK --section trace --cursor 0 --limit 20`。集群 CLI 对应 `ato cluster trace` 和 `ato cluster evidence`。REST 使用任务 `/trace` 或 `/evidence?section=trace`，MCP 使用 `ato_trace` 或 `ato_evidence`。读取父任务 ID 的 trace 默认选 final acceptance，也可显式选择同父的子任务。越界、非整数和 trace 的不适用参数产生 `USAGE`。

整数游标只对已授权任务的同一 SQLite 来源和 ID 空间有意义。事件可以在两次查询之间增加，来源改变后需要重新定位。父任务协作 receipts 和累计 ACK 继续使用独立游标。签名游标、稳定水位、跨来源时间线和按 run 或单事件点查留待后续。

## 通知 outbox

以前普通 completion、failure 和 question 直接发送。父任务完成和 watchdog 已有 claim、begin，但结算仍按通知 ID 覆盖。Queue 在退出码为 0 时也可能缺少有效回执。现在这五种通知都由 `Observer.dispatch_pending` 经同一 SQLite outbox 投递。Completion 和 failure 继续与原结算事务一起入队。交互式 question 的创建、`question_opened` 事件、适用的任务状态变更和出站记录在同一事务提交。发送前，begin 在事务内核对同任务的 question 仍开放且目标仍是原 Codex 绑定。已经答复或替换的问题会取消待发提醒。

- Claim 绑定通知 ID、任务、种类、dedupe key、目标、正文和本地任务的 origin 及仓库。并发 claim 由短 SQLite 写事务串行结算。未 begin 的过期 claim 可重新领取，确定未发的活跃 claim 可由当前持有者释放。通知策略继续检查全局开关、仓库静音和原会话。
- 父任务通知使用最终验收任务的现有 outbox。检查父任务冻结 origin、final 成员、当前产物和 STOP。DAG lease 保护产物检查，提交本地发送意图时对父任务 STOP 再做一次短检查。外部调用在两个围栏均释放之后执行。PostgreSQL、节点证据和父任务协作 receipts 的权威边界照旧。
- Begin 比较原 claim 和当前绑定，在外部 I/O 前提交 `unknown`、独立 attempt 和绑定摘要。即使 begin 后立即退出，重启也不会重新领取。开始后发生超时、异常、非零退出、缺回执、多个回执、无效 ID 或目标不符，均保留 `unknown`。Queue 成功必须提供唯一合法消息 UUID，并在同一行见证该请求的目标线程，消息 ID 规范化后写入。
- Finish 只结算同通知、同 attempt、同目标和同 payload。相同回执重复提交幂等，异回执、旧 attempt 或已改变的绑定无法覆盖。静音、取消和释放 claim 只适用于发送前状态。Watchdog 显示直接投影 outbox，过期采样无法覆盖投递事实。公开状态只暴露原有通知摘要字段、规范回执和有限错误码，原生会话、正文、claim、attempt 和绑定摘要留在内部。

Queue 的回执证明该次请求被队列接收。回执丢失时，外部效果仍需对账，系统没有足够证据自动补发。Question 的答复、父任务 STOP 或仓库静音若在相应的发送前检查之后发生，提醒仍可能进入原队列。操作者从提醒进入任务时应读取当前状态。父产物检查依赖现有工作区观测，工作区可在观测之后继续发生变化。

### SQLite v5 到 v6

新库直接创建 v6。已有 v5 库由新程序打开时返回 `LOCAL_SCHEMA_MISMATCH`，通过显式维护命令升级。v6 在 `notifications` 增加可空的内部 `delivery_json`。旧版 pending 和 claimed 无法证明未发，升级将其归为 `unknown` 并保留原状态、错误和更新时间，丢弃过期的临时 claim token。原有 sent 和 unknown 行及历史回执保留。v6 也会将旧 writer 迟到且缺少内部字段的可发送记录隔离为 unknown。旧版打开 v6 时由其现有版本检查拒绝。

以下步骤供另行批准的上线窗口使用。

1. 在旧版对每个受影响的本地任务库执行 `ato system drain --mode drain`，通过现有运行清单和进程身份确认切换窗口。集群节点使用各自的任务库和 ATO_HOME，集群的共享准入通过现有集群 drain 协调。备份 SQLite 状态并按维护流程退出旧 Observer、写入进程和控制服务。新旧发送器使用单一 owner 交接。
2. 使用新版执行 `ato system notification-schema --mode upgrade`。命令要求已有库启用 drain，并获取 SQLite 库维护锁及同一 ATO_HOME 的 Observer 锁。添加字段、隔离旧记录、安装旧写入隔离触发器和版本更新在同一 SQLite 事务提交。
3. 按现有运行流程启动同版本的写入进程、Observer 和服务，核对 schema、通知状态及节点读路径后重新开放准入。分页参数需要控制端和执行节点都包含本次修改。父任务及集群数据库沿用既有 schema。

### 回滚到 v5

先在 v6 进入同样的 drain 与单 owner 窗口，保全数据库及 WAL 一致性。使用 v6 执行 `ato system notification-schema --mode rollback`。回滚把 v6 尚可领取的记录转成 unknown，移除旧写入隔离触发器，并把 SQLite 版本降为 5。附加列保留已开始尝试的证据，v5 的显式列插入兼容该可空列。仍持有旧 v6 Store 的写入事务检查版本后会拒绝写入。回到旧代码后，继续关闭旧版通知发送，直到操作者完成对账并另行决定启用。回滚之前和之后的 sent 与 unknown 保留。避免仅恢复旧备份后重新启用通知，因为备份可能缺少随后提交的发送意图与回执。

## 冻结验收命令

`executor._build_worker_prompt` 原来只列出 criterion 的 ID、类型和说明。它现在将原冻结 `worker_contract.acceptance` 确定性序列化为 JSON，完整携带 `checks` 数组、argv 边界、顺序、空格和 Unicode。首轮、resume 和同 run 返工都使用从任务库读出的冻结 spec。原目标、范围、授权、guardrails、历史答案、材料和 handoff 仍通过现有入口装配。提示说明独立验收由 ATO 宿主执行。合同序列化属于提示装配，spec、SHA、输入覆盖、attempt 事实和 runtime event 回调仍由原权威生成及判定。argv 会占用 worker 上下文，也对接收该合同的 worker 可见。提示接收和实际检查结果继续使用各自已有的证据。

## 回归用例与后续验证

以下用例代码已交付，尚未运行。

- `tests/test_server_service.py`、`tests/test_workflows.py`、`tests/server/` 与 `tests/cluster/` 的 trace 用例覆盖超过 200 条事件、跨任务 ID 间隙、旧形状、分页边界、权限、CLI、REST、MCP、节点 RPC 及子任务和 final 的选择。
- `tests/test_notification_delivery.py` 和现有 Observer、协作及父任务用例覆盖五种通知的 claim 恢复、begin 后中断和重启、合法与不确定回执、旧 claim、并发不同回执、迟到和改变绑定的结果、question 回滚与结案、watchdog 投影、父产物和 STOP，以及历史升级、降级和迟到旧写入。
- `tests/test_execution_and_cli.py` 和 `tests/test_retry_tracks.py` 检查首轮、resume 和返工收到完全相同的 argv 数组、空格和 Unicode，并覆盖修改原提交文件后继续使用冻结合同及保留 handoff。

获得测试授权后，先运行 `python3.12 scripts/run_tests.py`，再按可用依赖运行 `python3.12 scripts/run_tests.py --server` 以及 `python3.12 scripts/run_cluster_tests.py`。各套件使用临时 ATO_HOME、CODEX_HOME 和合成夹具，集群脚本自行建立临时本地 PostgreSQL。生产迁移、实际 Queue 实证及部署属于后续授权范围。
