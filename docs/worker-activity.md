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

`coverage=open` 表示当前采样看到了连续的流前缀。待结束数量只在这一情况下提供。`complete` 表示在窗口内看到了流边界及已知调用的结束。`partial` 表示连接、观测或账本窗口可能缺失事件，或者已有调用缺少结束证据。`unavailable` 表示该轮未保留协议活动。若打开的调用超过两个采样周期且至少 30 秒仍缺少新证据，当前等待状态转为未知，并保留最近活动。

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
- 每次 Worker 派发最多记录 128 条活动，每条协作活动最多保留 8 个脱敏接收方。适配器序号只用于在派发内识别缺口和重放，翻页始终使用现有 trace 游标。观察摘要读取有界的近期账本窗口。
- 其他 provider 和旧版本只有现有的进程、输出与任务证据。进程静默、断连和缺失的结束事件都保持原有执行决定。
- 已有失败和监控摘要使用受控措辞说明已确认的原因和下一步。现有通知权限、路由和去重继续适用。[观察执行策略](observer-execution-policy.md)
