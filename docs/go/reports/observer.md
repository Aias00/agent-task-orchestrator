# Go Observer 源码交付

Observer lane `task-9c8cd366bbca5d4b9659a36c7f9a5f8b` 从固定提交 `3b341ee9cf7afceae15b0e1f3c80f341930021d6` 导入源码、合成用例与报告。原产物来自 `task-72e129bdbb8941f6aa99c223d4850d65`，基于 R2 `cafe8d88157d8dd3e7e4bf61fe8b9457270ea0f7`，对照 Python v2.4.0。当前集成基线 `84b9e9d5a09feb9cac916db73bfe1c7fe1ae3a91` 中，Observer 所用端口和 SQLite 接口签名经源码核对仍一致。行为验证为 `not_run`。

## 实现与来源

| 文件 | Python 来源 | R2 接线 |
| --- | --- | --- |
| `internal/observer/observer.go` | `ato/observer.py::serve/start_daemon/stop_daemon/observer_status` | `New`、`StartObserver`、`StopObserver`、`Status` 和 `NotificationPolicy`。显式角色、宿主生命周期、进程身份和独占 `HostLocks`。发送、采样、心跳分别调度。停止会取消并等待观察循环，释放 Observer 租约。宿主重启可在同一 SQLite authority 上重新装配。 |
| `internal/observer/sample.go` | `ato/watchdog.py::collect/findings/reduce_sample/sync_alert_notifications`、`ato/runtime_failure.py::latest_failure` | 通过窄化的 `TaskRows`、`ProcessInspector.Inspect`、`Products.Diff` 方法形状、活动文件读取器和 `WatchdogTx` 读取并保存。采样包括 PID/birth、run/stage、原生 turn 生命周期、活动时间、差异完整性、guardrail、当前产品指纹和观察窗口指标。证据丢失时保留已有告警，跑次变化结算旧告警，连续的未验证执行才建立新告警。首次观察到的历史 terminal/blocked 告警作为 baseline 保存。 |
| `internal/observer/delivery.go` | `ato/observer.py::dispatch_pending/_begin_parent_notice`、`ato/store.py` 的通知事务 | 消费同一 `Outbox`。completion/failure 由 runtime 结算和 Git 发布生产，question 由 SQLite `OpenQuestion` 同事务生产，watchdog 由本包从当前告警生成，parent completion 由 DAG authority 发布后生产。普通路由绑定已认领行的任务来源，父路由使用当期 parent/final/epoch/commit 和父来源形成 witness。 |
| `internal/observer/queue.go` | `ato/codex_notify.py::session_path/send_queue_notice` | 适配 `NoticeSender`，显式程序、工作目录、CODEX_HOME、允许列表环境及会话验证器。校验本机原生目标后运行一次 `queue`，成功退出且 stdout 恰有一条匹配目标的合法 UUID 回执才允许 Finish。SDK 回执绑定 attempt、binding 与目标。发送错误只转为固定诊断，回执 stdout/stderr、目标、正文及凭据留在私有路由边界。 |

### 权威与历史

- R2 SQLite `Claim` 支持过期认领的安全接管。Observer 以已认领行做策略和目标核对。SQLite `Begin` 在同一事务复核 question 仍开放、任务归属和 STOP。父通知的预检排除 mirror、错误产品、非当前 final、错误来源和 STOP。SQLite `Begin` 持有本机父租约并复核父事务中的 product、epoch、STOP 和最终任务状态，然后提交 SQLite 投递意图。镜像和 PG 拉取的展示数据只能作为读模型。节点执行宿主只有自己本机 outbox 的发送权，节点 Observer 不接受本地父 completion witness。
- `Begin` 先持久化 `unknown`，队列调用在事务外进行。`Finish` 使用原 attempt 和 binding 做 CAS。超时、取消、无合法回执和丢失 Finish 均保留未知，下一轮和重启只处理 pending 或过期 claimed。合法回执仅证明队列接收。允许放弃尚未 Begin 的认领，交由下轮或过期恢复。
- 上线前保留 R2 显式迁移规则及历史 sent/unknown。Observer 使用 SQLite 已有 `NoticeHistory` 和 `watchdog:<alert-id>` 去重。已存在 failure 行的 run key 或 Python fingerprint key 抑制同一失败的补充 Watchdog 消息。这是通知入队去重。投递、读取和输入覆盖仍由各自的实际证据确定。缺少 Go 告警元数据的历史告警继续留存，已有对应通知以 outbox 行为准。历史告警首次补投需要旧通知状态的窄投影。
- 采样侧只持有读取接口、Watchdog 写事务和通知 outbox。失败与进度指纹不采用运行时长作为停止或重试条件。进程探测使用记录里的 PID/birth，复用 PID 或采样错误仅影响观察。对读模型不一致先放弃采样，存储提交再核对任务及 active run。每次采样和通知的操作有各自的 context 预算，单条读取或发送失败之后继续处理后续任务或通知。

## Surface 装配与接口边界

1. 在 execution host 建立一个拥有稳定服务 context 的 Observer。将同一个已核验 schema 的 SQLite `Local` 注入 `Rows`、`Outbox`、`Watchdog`、`History`，本机通过 `sqlite.OpenParents` 为同一任务 DB 路径打开对应父账本并将其注入 `Parents`。节点注入自身本机 SQLite，并选择 `NodeAuthority`。PG/mirror 只消费已授权的状态投影。
2. 用 `platform.Locks`、状态目录中的 `observer.lock`、经 `platform.Inspector` 核实的 Observer PID/birth、`gitops.Repository` 差异方法和绑定宿主状态根的 `runtime.ActivityAt` 装配探测。宿主接入私有设置的动态通知开关及静默仓库，显式配置周期和超时。建议以 Python 默认 2 秒投递、60 秒采样、120 秒采样预算、25 秒 send 预算作为兼容配置。适配器依其约定响应 context。观察服务由宿主调用 Start/Stop，宿主负责 CLI/REST/MCP 鉴权和服务进程管理。进程内 Status 提供当前心跳与本次实例的投递计数。跨进程命令的进程发现、原子 `observer.json` 兼容发布及 public Watchdog 状态投影留给 surface/integration。
3. 原生投递为显式 opt-in。传入 `NewQueueSender` 的验证器应像 Python 一样，用只读的 Codex thread 索引查找指定 session，并核对对应 rollout header 与指定 CODEX_HOME。R2 无此窄读取端口，仍需由宿主提供受信任实现。未装配 sender 的有效行留在 pending。宿主对能见性投影仅使用公开字段。节点镜像不得持有本机父发送 authority。
4. DAG lane 在其产品授权与结算点生产父通知，并把 local enqueue receipt 按原业务 dedupe key 持久到自己的账本。Observer 消费已准入行。生产点、父调度器的启动监督、完整 surface 和 integration 都归属后续 lane。
5. R2 `TaskRows` 隐藏 active run 指针。现阶段使用 SQLite 降序 run 历史和已知 generation reset 状态，依赖 `SaveWatchdog` 核对真正 active run。更精确的读接口应返回带 revision 的原子任务/run 快照。当前 Watchdog 写事务检查任务和 active run，完整的 revision CAS 仍需扩展存储事务。Watchdog 原先在会话验证前检查 revision 和告警，慢速验证会扩大读取过时状态的窗口。当前 lane 将复核移至目标验证后、`Begin` 前。采样和告警 gate 与 `Begin` 的原子校验仍需扩展存储事务。现有 question 和父 gate 已在 R2 Begin 中线性化。
6. R2 `WatchdogTx` 不返回 Python 历史告警的 `notification_state`，也未提供 ACP bridge 与 peer 的窄只读身份投影。此交付保留旧告警和投递历史，使用可获取的 executor 和 child 进程事实。Python public metrics/历史通知状态的全字段投影、较窄的 checks 和 ACP 采样读模型需要整合层后续提供。

## 静态交付与待验证用例

`internal/observer/observer_test.go` 的合成替身覆盖五类投递、错误目标、repo 静默、question 在 Begin 时关闭、父产品与 STOP、节点镜像、错绑回执、丢 Finish 后重启、合法队列回执、历史告警及生命周期的取消和租约。用例不依赖真实进程、数据库或外部 provider。 `testdata/compat/observer/cases.json` 列出后续要在隔离 SQLite 和合成宿主中验收的 fence、崩溃窗口、历史迁移、去重及故障隔离场景。

本次仅做源码阅读、格式化和静态差异检查。Go/Python 测试、构建、编译、vet、行为用例及真实 provider 验证均为 `not_run`。Observer 停止时，原实现通过会跳过已取消 context 的故障回调报告租约释放错误，导致该诊断无法发出。当前 lane 在释放失败时直接调用固定错误码的回调。ATO 宿主仍需为本 lane 独立执行静态验收并登记产物。
