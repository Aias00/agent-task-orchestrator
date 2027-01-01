# Worker 活动证据

用任务现有的读取权限查看某次 run 的 Worker 工具活动。恢复后的新 run 有独立的活动记录。以下命令使用同一个任务和 run。

```sh
ato status TASK_ID
ato trace TASK_ID --run-id RUN_ID --event-kind worker_protocol_activity --limit 50
ato trace TASK_ID --run-id RUN_ID --event-kind worker_protocol_activity --page-cursor CURSOR
```

继续分页时保持任务、run 和筛选条件一致。还有当前页窗口内的记录时使用 `next_cursor`。读完窗口后，可用 `checkpoint_cursor` 读取随后追加的活动。若响应要求重新同步，从新的 trace 窗口开始。事件 ID 是现有账本的游标，任务之间共享编号空间，所以单看 ID 跳号无法确认本任务丢失了事件。[生命周期 trace](go/operator/lifecycle-trace.md)

CLI 和工作台使用同一权限下的状态与 trace 结果。状态摘要位于 `watchdog.observation.worker_activity`，附着在同一任务和 run 的当前 observer 采样或已结算采样上。结构化 trace 提供 `events[].worker_activity`，旧版 trace 提供同一份白名单字段作为 `detail`。完整生命周期视图可在事件的 `facts.worker_activity` 查看相同事实。未采样、旧节点和旧运行可能缺少这些字段。

## 如何读状态

| 状态 | 依据与处置 |
| --- | --- |
| `active` | Worker 进程存活，近期记录到工具事件或输出，可以继续观察。 |
| `live_quiet` | Worker 进程存活，当前采样未发现近期活动，可以继续观察。 |
| `waiting_tool` | 当前 Worker 仍存活，最近有可关联的打开调用。用 `waiting.event_id` 和 `waiting.fact.call` 在 trace 中定位工具。 |
| `waiting_human` | ATO 已将本次运行结算为等人工输入。查看并答复任务问题，然后按现有流程恢复。 |
| `blocked` | ATO 已结算并记录阻塞。看 `reason` 和 `next_step`，例如查看 Worker 阻塞回执。 |
| `exited` | 有运行结算或进程退出证据。查看任务状态确认结果。 |
| `unknown` | 进程、流边界、结束或其他证据不足。用 `basis` 和 `recent` 找到最后一项已记录证据。 |

`coverage=open` 表示当前采样看到了从流开始或可信空闲边界起的连续活动。待结束数量只在这一情况下提供。`complete` 表示在窗口内看到了流边界及已知调用的结束。`partial` 表示连接、观测或账本窗口可能缺失事件，或者已有调用缺少结束证据。`unavailable` 表示该轮未保留协议活动。若打开的调用超过两个采样周期且至少 30 秒仍缺少新证据，当前等待状态转为未知，并保留最近活动。

## 脱敏示例

某次运行的第 2 轮在 Codex app-server 中发出等待原生子 Agent 的调用。以下是 trace 活动字段的合成样例。

```json
{
  "attempt": 2,
  "dispatch_id": 41,
  "sequence": 3,
  "transport": "app_server",
  "stream": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "phase": "waiting",
  "tool": "native_agent",
  "call": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
  "native_children": ["cccccccccccccccccccccccccccccccc"]
}
```

工具类型和阶段来自白名单。流、调用和原生子 Agent 的标识由适配器在本次调用内用独立密钥生成，同一次调用的开始和结束可以关联。数据只保留脱敏标识，原生命令、路径、输出、提示、账户、凭据、工具名称和会话 ID 均不进入这些字段。读取时按原有权限校验任务和 run。子 Agent 标识来自所属线程发出的协作项，可用于关联接收方。它们是同一 Worker 运行内的协议证据。ATO 派单、DAG 依赖和成员状态由各自的账本提供。

## 能力边界

- Codex app-server 基于已绑定线程和 turn 的通知。协作项提供显式的接收方时可以观测原生子 Agent 关联。子线程内部工具、被适配器拒绝的原生交互请求，以及缺少归属的更新只保留现有协议行为。
- Codex batch 基于 `codex exec --json` 的线程和外层 turn 边界。该流缺少可用于区分后续 turn 和重放的 turn ID，遇到第二个边界时降低覆盖度。
- Codex 适配器滚动保留最近 128 个调用阶段键用于去重，超过 128 条仍记录活动和累计成功、失败次数。每条协作活动最多保留 8 个脱敏接收方。适配器序号只用于在派发内识别缺口和重放，翻页始终使用现有 trace 游标。观察摘要读取有界的近期账本窗口。
- 其他 provider 和旧版本只有现有的进程、输出与任务证据。进程静默、断连和缺失的结束事件都保持原有执行决定。
- 已有失败和监控摘要使用受控措辞说明已确认的原因和下一步。现有通知权限、路由和去重继续适用。[观察执行策略](observer-execution-policy.md)

## 单次执行内的进展

运行中的 `ato status` 用 `stage.convergence` 展示实现阶段的最近采样。执行器每分钟核对候选产物，工作树快照失败时显示 `unknown`。进程存活、输出和工具调用单独记录。工具事件中的 `tools_completed` 和 `tools_failed` 是单次派发的累计数。观察窗口缺少开头时，可在适配器确认没有未结束调用的 `idle_boundary` 处重新开始计算待结束调用。窗口内已观察到的协议缺口继续显示为 `partial`。

| 信号 | 含义 |
|---|---|
| `last_candidate_change` | 最近一次观察到候选内容变化的时间。代码变化本身不能证明某项验收通过 |
| `unchanged_seconds` | 已观察到候选保持不变且未取得新结果的时长 |
| `active_tests` | 工具事件或宿主进程采样识别到的测试。正在测试时延后收尾提醒 |
| `repeated_checks` | 同一采样产物内发现重复成功的测试命令次数。命令只在适配器内使用临时密钥标识。环境或依赖可能变化，计数只用于提醒 |
| `worker_checks_passed` 和 `worker_checks_failed` | 识别到的测试命令结果，正式验收以宿主回执为准 |

默认在 10 分钟请求说明剩余工作，20 分钟请求交付候选或报告具体阻塞，30 分钟请求人工接管。告警沿用现有停滞通知周期、权限、去重和父任务路由。Codex app-server 可接收回合内提醒。批处理 Worker 通过 `ATO_WORKER_GUIDANCE` 指向的 JSON 文件读取提示，读取依赖 Worker 配合。请求不代表已交付或已停止。接管前仍须核对执行退出并保留工作树。不会自动追加整改预算或强制终止进程。

30 分钟是执行器发出接管请求的阈值。实际送达还需要观察器确认停滞，通知策略允许发送，并且存在有效的接收会话。对运行中的子任务，父任务通过最新的子任务活动记录接收告警，按同一次停滞事件去重。发送前会重新核对父任务权限、子任务代次、运行和告警时效。静默模式不发送停滞提醒。提醒不改变子任务状态，也不计入受阻数量。

## 宿主预验收

同一候选变化后稳定至少两分钟，执行器可对声明 `precheck: true` 的命令条件在独立 Git 副本中执行一次预验收。只为可重复、无外部副作用、无需原仓库历史的检查启用。副本使用独立 Git 对象库，没有原仓库引用、忽略文件或额外沙箱。未声明的命令仍只参加正式验收。

```json
{
  "id": "unit",
  "kind": "command",
  "description": "检查本地单元测试",
  "precheck": true,
  "checks": [["go", "test", "./internal/core/task"]]
}
```

预验收要求当前宿主策略允许检查。使用共享环境链接、受保护的检查文件、符号链接、子模块或超过快照限制时跳过预验收。需要回环主机交接的条件不可同时声明预验收。预验收期间继续采样，观察到候选变动时取消旧检查。产物或输入变化会使结果失效。查看 `precheck` 和 `failed_criterion` 判断执行结果。预验收不会写入正式验收回执，不会批准发布。

包含 `ATO_INTEGRATION_POSTGRES=1` 的验收命令会得到 PostgreSQL 宿主检查提示。macOS 的 Codex Worker 可执行内置 `system check-worker-test-env darwin-pg-ipc` 探测。只有与探测命令、能力和退出码匹配的工具结果会记录探测证据。若仅缺少该项验证，结构化 Worker 可以按冻结条件标识请求宿主检查。原有产物变更、整改证据、宿主权限和保护路径校验保持生效。

## 评审格式错误后恢复

评审连续三次出现格式错误时，执行器保留本轮的候选、输入、规范、评审配置及整改证据。原任务恢复时，如果这些依据仍匹配，就跳过重复实现，在新运行中重新执行独立检查并继续评审。代码变化、新输入、其他类型的协议错误或旧版本缺少证据时不复用。正式退修仍按原预算处理。
