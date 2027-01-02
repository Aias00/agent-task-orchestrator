# 通知模式与完成通知时效

在执行宿主的 `$ATO_HOME/v2/settings.json` 中配置通知。`ATO_HOME` 默认为
`~/.local/share/ato`。只有旧式任务库 `tasks.db` 时，发送宿主使用
`$ATO_HOME/settings.json`。编辑已有文件的 JSON 对象时，保留其他设置。
例如，将单机任务发往原 Codex 会话的完成通知有效期设为 48 小时。

```json
{
  "notification_mode": "quiet",
  "completion_notification_ttl_hours": 48
}
```

`completion_notification_ttl_hours` 接受正整数小时，缺省或无效时使用 24 小时。
Observer 在轮询和记录发送意图前读取配置，修改后无需重启。时效从完成通知的创建时间
起算，等待队列空位和重试期间继续计时。用 `ato system notification-policy` 查看
有效值，或加 `--repo PATH` 查看指定仓库的静音状态。

Observer 恢复或继续轮询时，会将过期且未发送的完成通知标记为
`cancelled`，原因为 `COMPLETION_NOTIFICATION_EXPIRED`。队列占用时也会处置。
同一仓库和原会话的过期批次合成一条简短摘要，列出数量和 UTC 时间范围。积压较多时，
每次轮询对同一仓库和会话最多处理 32 条，扫完后再发送摘要。记录发送意图前，摘要可
继续合并随后过期的通知，包括在领取摘要后、记录意图前中断并重启的情况。摘要仍遵循
通知开关、仓库静音、目的地核验和发送回执规则。

失败、阻塞、未答复的问题和仍待人工验收的完成通知沿用各自的投递规则。已发送、
发送结果不确定和已取消的记录保留原有状态。用 `ato system status` 查看
`expired_completion_notifications`，它统计仍在本机保存的过期记录。用
`ato list --repo PATH` 找回原任务，再用 `ato status TASK_ID` 查看结果、产物、
检查和投递历史。已归档的任务可在列表命令中加 `--archived` 查找。

## 怎样读阻塞通知

先看暂停的环节、影响和建议处理人，再看末尾的任务引用。同一父任务同一阶段的两次
`WORKER_BLOCKED` 可以有不同处理方式。

- Worker 报告安装器涉及受保护范围。主控先核对冻结范围和替代方案。若确需调整范围，由你决定是否授权。
- Worker 报告缺少 PostgreSQL 实测回执。主控可在已有授权内安排独立复验并保留回执。此时无需你决定。

通知使用绑定当前运行和问题实例的结构化事实。v1 Worker 回执提供类别，自由文本里没有
已绑定的缺口对象。缺少结构化对象时，通知会保留类别并标明对象待核实，由主控核对当前回执。
宿主检查通过需有绑定当前产物的回执。提交或推送重试时，可沿用该产物验证轮次的检查回执。
审阅反馈超限可能阻断向修复 Worker 的交接。

审阅轮次用完且有追加请求时，有答复权限的人需决定是否追加以及追加几轮。答复后还要显式恢复。
人工验收由有验收权限的人处理。发送前会依据最新待办和验收记录复核请求。
发送意图生效后，匹配该次投递的迟到回执仍可确认送达。建议本身不会扩大权限、接管任务或恢复执行。

工作台路由的可选 `summary` 也用于 Codex 和飞书摘要。飞书以发送前核对的投递意图为准，
兼容缺少摘要的旧列表。固定措辞省略原始问题、路径、日志和 Worker 建议。
证据缺失或绑定不匹配时，通知会说明哪些情况尚待核实。父任务的成员待办通过父任务处理。

## 原主控唤醒与断线补查

在发送宿主的 `$ATO_HOME/v2/settings.json` 中加入 `"controller_wakeup": true`。
如果存在 `$ATO_HOME/tasks.db` 且缺少 `$ATO_HOME/v2/ato.db`，旧式任务库读取
`$ATO_HOME/settings.json`。集群父任务使用父控制端的设置。设回 `false` 或移除该字段，
后续发送恢复默认文案。原有通知模式、静音、目标绑定、提醒间隔和重试预算继续生效。

- 发送宿主有本地桌面或旧式任务库时，运行 `ato system notification-policy`，
  查看 `data.controller_wakeup`、`notifications_enabled` 和 `notification_mode`。
- 独立集群控制端只有配置和控制端账本时，核对发送调度器使用的 `settings.json`。
  在其实际状态目录执行以下命令，确认默认值为 `false` 的格式开关。

  ```sh
  ato_state_dir="${ATO_HOME:-$HOME/.local/share/ato}/v2"
  if [ -f "$ato_state_dir/settings.json" ]; then
    jq '.controller_wakeup // false' "$ato_state_dir/settings.json"
  else
    printf '%s\n' false
  fi
  ```

  父任务推送由带 `--parent-notifications` 的调度器发送。关闭推送时，在原控制端使用原配置
  执行 `ato cluster inbox --config FILE --aggregate --controller`。本地桌面或旧式任务库使用
  `ato inbox --aggregate --controller`。

发送器确认原 Codex 会话和队列空位后，可将符合条件的失败、停滞、父任务异常或跟进提醒
改为版本 1 的 `controller.wakeup`。提示携带定位信息和
`payload.action_required=refresh_status`。原主控离线、目标无法验证或仅支持拉取时，
用下方步骤找回当前待办。原会话恢复后仍在原控制面核对。

用 `ato status TASK_ID --controller-wake` 主动探测原提交路径。独立集群控制端用
`ato cluster status --config FILE --task-id PARENT_ID --controller-wake`，填写该控制端的原生 ID。
顶层 `controller_wake` 给出依据 `source`、采样时间 `observed_at`、可达性
`reachability` 和能力 `capabilities`。分别查看队列读取和通知命令。可执行文件存在时，
实际队列接口仍可能不可用。`can_attempt` 表示当时具备尝试条件，Observer 发送前会重新
核验。此探测只读。跨机时先核对采样来自哪台宿主，执行节点在线、队列空都无法证明已读。
队列路径的 `capabilities.native_wake_ack` 和 `capabilities.read_ack` 均为
`unsupported`。核对会话是否显式读取时，以权威账本中的所有者回执为准。

平常查看 `status` 的 `notice_follow_through[].controller_wake`，或补查结果的
`items[].controller_wake`。结合该行的 `responsible`、`reason`、时间和
`next_step` 核对责任人、阻塞位置和下一步。

| 阶段或证据 | 含义与核查步骤 |
| --- | --- |
| `queue_occupied_before_send` | 仅当 `pending` 同时记录 `CODEX_QUEUE_OCCUPIED` 时，表示发送前队列被占用。用补查命令找回待办。 |
| `delivery_unknown` | 发送结果未知。核对原记录，保留已记录的发送意图，重启后也不重送。匹配的迟到回执仍可确认原投递。 |
| `queued_read_unconfirmed` | 已有入队回执，原生唤醒和阅读情况未知。刷新当前状态，在支持处置回执的权威上显式确认读取。 |
| `read_unclaimed` | 已有显式读回执，接手待确认。先核对当前责任及待决事项。 |
| `claimed_waiting_progress` | 已接手，尚无新进展回执。开始诊断时记录 `diagnose`。 |
| `diagnosing` | 已记录诊断，继续核对处置结果、验证回执和产品绑定。 |
| `resolved`、`superseded` 或历史记录 | 对照当前运行和 `resolution`，丢弃过期提示。 |

首次投递 `delivery` 与提醒 `reminder` 分别记录。提醒遇到队列占用时仍保留首次投递证据。
`native_wake_ack` 保持 `unknown`。显式 `read_at` 才会把 `read` 置为 `explicit`。
主控也可以独立接手。通知统计中的 `read` 和 `controller_takeover` 沿用原口径，仍为
`null`。`timing` 的秒数只取同一问题实例中顺序正确、时钟可比的两项证据。时间缺失、
零值、逆序、成员检查点与控制端时钟不可比时，相应字段为 `null`。补查时间、心跳、
后续提醒和替代运行均不能填补缺失时间。

## 主控接手与后续处理

原主控收到提示、重新连接或重启时，按以下顺序处理。没收到推送也能直接补查。

1. 在原控制面补查，逐项查看 `inspect`。指定消费方时同时检查父任务的回执位置。
   `partial`、`missing_sources`、`source_errors` 或 `needs_verification` 表示仍有事实待核实。
2. 用 `status` 核对独立任务或父任务。成员和 `__final__` 还要按实际子任务 ID 查成员状态。
   逐项匹配 `current=true`、`occurrence_id`、任务、父子关系、运行、代次及控制轮次。
3. 原权威支持处置回执且当前待办由你负责时，核对后登记 `read`，接手时登记 `claim`，
   接手后开始诊断时登记 `diagnose`。每个实例和动作使用独立请求键，同一动作重试复用原键。
4. 再查执行事实、产物、宿主检查、审阅与人工决定，核实当前实例的解决证据。权限不足、
   绑定已变或依据过期时，回到权威状态核查。将待决问题和人工验收交给有权限的人。

```sh
ato inbox --aggregate --controller
ato inbox --aggregate --controller --parent-task-id PARENT_ID --consumer coordinator --limit 50
ato status TASK_ID
ato status PARENT_ID --child-task-id CHILD_ID
```

- 旧式可信本地任务库中的独立任务，由本机操作者用任务 ID 确认。使用本地或已注册桌面
  父任务账本时，所有者以父任务 ID 确认，成员和 `__final__` 均发给父任务。

  ```sh
  ato receipt-ack TASK_OR_PARENT_ID --follow-through read --occurrence-id OCCURRENCE --request-id read-1
  ato receipt-ack TASK_OR_PARENT_ID --follow-through claim --occurrence-id OCCURRENCE --request-id claim-1
  ato receipt-ack TASK_OR_PARENT_ID --follow-through diagnose --occurrence-id OCCURRENCE --request-id diagnosis-1
  ```

- 显式配置的集群父任务使用原配置文件及具备所需权限的原提交主体。

  ```sh
  ato cluster inbox --config FILE --aggregate --controller --parent-task-id PARENT_ID --consumer coordinator
  ato cluster status --config FILE --task-id PARENT_ID --child-task-id CHILD_ID
  ato cluster receipt-ack --config FILE --task-id PARENT_ID --follow-through read --occurrence-id OCCURRENCE --request-id read-1
  ato cluster receipt-ack --config FILE --task-id PARENT_ID --follow-through claim --occurrence-id OCCURRENCE --request-id claim-1
  ato cluster receipt-ack --config FILE --task-id PARENT_ID --follow-through diagnose --occurrence-id OCCURRENCE --request-id diagnosis-1
  ```

- 已注册桌面或显式配置的集群上的独立任务，用状态和原控制端补查核对有权访问的执行、
  投递和当前待决证据。该控制端的处置回执支持父任务。独立任务经该入口的读取、接手和
  诊断回执能力仍为不支持，缺少处置证据时显示为未知。后续操作使用任务已有的授权入口。

补查会读完各页，`--limit` 设置每页大小。补查保留处置记录和消费游标，显式处理回执与消费游标各自独立。
`receipts.last_observed` 只标记补查读到的位置。用
`ato receipts PARENT_ID --consumer coordinator --limit 50` 从已确认位置读取实际回执。
若 `has_more=true`，下一页附加 `--cursor NEXT_CURSOR`。先按回执 ID 去重、保存处理结果，
再对已连续处理的最后一条回执单独执行
`ato receipt-ack PARENT_ID --consumer coordinator --cursor N --receipt-id RECEIPT_ID --request-id ack-1`。
集群父任务在相同的 `ato cluster receipts --config FILE --task-id PARENT_ID` 和
`ato cluster receipt-ack --config FILE --task-id PARENT_ID` 入口传入相同的分页或确认参数。
收到新旧提示均需复核当前合同、权限和实例。已读、接手和诊断仅记录处置阶段。
答复、验收、恢复、扩预算、发布都需各自有效授权。STOP 和执行结果不确定仍按原流程处理。

`pending_confirmation` 表示尚无接手证据，接手前请核对 `responsible`。集群成员的观察
过期时，仍可查看原投递回执，当前责任可能待核实。开放问题或人工验收显示
`waiting_user`。答复记录提交后，可由主控显式恢复任务。有效宿主检查租约、已授权的配额
等待和正在执行的冲突修复会显示当前处理方。成员进入新运行后，旧实例的迟到确认返回
`STALE_REQUEST`。旧消息的渠道回执仍可独立结算。单机任务的解决记录保留首次验证的
运行和产物绑定，供后续复查时核对。

父任务恢复派发可能在创建新运行前耗尽次数。状态会单独列出绑定原运行的 `LAUNCH_FAILED`
处置实例及已用派发次数。先前阻塞的回执仍归属原实例。

Observer 沿用 `stall_notification_minutes`，对尚未接手和接手后无新进展各提醒一次。
提醒遵循已有原会话绑定及投递策略，发送前会重新核对到期时间。初始通知迟到时，已经排队的
提醒可以顺延。重复接手保留首次时间。任务失败静音会消费未发送的失败催办，运行中的停滞催办
沿用停滞策略。执行宿主仅对有证据证明尚未执行、也没有副作用的临时故障使用原有退避和次数
上限，重试实际运行后仍由 Watchdog 识别停滞。父任务调度器可重试对已固定产物的只读复核。
状态显示重试回执和剩余次数，耗尽后由主控核实。停止、执行结果不确定、人工审批和追加轮次仍走各自原有入口。

## 默认进度和显式模式

未设置 `notification_mode` 时，`ato system notification-policy` 显示 `normal`，
来源仍为 `legacy_default`。默认只推送有实质变化的里程碑或风险，运行中的空闲提醒和
常规重试提醒保留在 status 和工作台。耗时、进程采样、测试计数或同一产物的审阅格式重试
不会单独触发进度通知。默认模式等本轮检查结算后再报告验证进展。发送前，Observer 核对
当前运行、阶段和任务版本。执行账本记录发送意图时再次核对已领取通知的检查点。
宿主检查和审阅阶段都能绑定当前成员运行及轮次时，父任务可汇总
检查已通过、审阅结论待定。新产物复验通过可再次汇总，即使成员数量相同。
旧父任务回执的时间仅表示父级阶段回执时间。

显式 `verbose` 保留周期诊断推送，显式 `normal` 保留里程碑及 Watchdog 提醒，
`quiet` 聚焦待决事项、确认的阻塞和最终结果。无效模式继续使用 `verbose` 回退并报告
`invalid_settings`。设置文件无需迁移，仓库静音、关闭、时效和投递前核验继续适用。
升级时，相同目的地和里程碑仍可匹配旧版摘要。匹配旧父级摘要时保存当前成员检查点，
后续成员运行变化即使不改变汇总数量，也可触发新摘要。宿主检查租约到期且没有回执时，
旧等待指引失效，当前通知提示先核对执行结果。未确认发送保留用于核对回执，问题重开或
绑定事实变化后可通知。
## 从运行结算跟踪到交付

结果通知分别说明本轮结算、当前产物、宿主检查和审阅。宿主用产物与验证运行的绑定核实
检查和审阅。仅重试 Git 收尾时，沿用该产物原验证轮次的回执，人工决定绑定当前发布运行和
同一产物。成员通过后，父任务的最终验收仍以父级检查点为准。父级结果读取最终阶段适用的
检查、审阅及人工批准回执。缺少依据的项目显示为待核实。

宿主重试发布期间或再次受阻时，状态仍显示原验证运行中适用于当前产物的检查。发布成功且
回执绑定一致后，才开放本轮人工验收。普通复查和已发布产物的仅检查复查都以新运行的决定
为准。当前回执缺少标识或未覆盖全部人工条件时，通知请主控核实，暂时无需用户决定。
待验收列表和简报会撤下这项操作。状态提示检查证据，执行看板显示阶段未知，交付提醒将人工
验收标为未知。核实期间保留工作树和未发送的结果，防止重复验收覆盖原回执。

用 `ato status TASK_ID` 查看产物、检查、审阅和验收。`completion_outcome` 提供已记录的本地
落地分支、提交和事件编号。用 `ato trace TASK_ID` 追溯回执。
宿主的 Git 收尾回执可确认任务提交和本地目标分支集成。绑定的推送回执可确认推送或远端
观察结果。已有的 `ato project land` 可以记录后续集成或推送。对通过
`ato project remote-delivery intent` 已登记的远端目标，核验回执可以证明远端是否包含
产物提交，也可以确证目标缺少该提交或目标不存在。首次确证和后续结论变化会更新通知，人工
验收仍可继续待定。连接异常保留先前确证结果，异常本身可在核验历史中查询。

通知跟踪冻结合同中的 Git 步骤和已经登记的交付操作。远端包含提交只证明提交已到达目标。
平台 PR 合并、推送和部署各自需要回执。ATO 任务合同没有部署步骤，部署回执从执行部署的系统查询。
通知更新不会发起交付动作。[远端核验说明](../go/remote-delivery.md)

改造前示例

> ATO 任务已完成。请查看产物和检查结果。

待人工验收时

> 本轮执行已结算。当前产物的宿主检查和审阅通过。还有 1 项待人工验收，交付待定。请有验收权限的人核对产物并决定是否接受。用 `ato status TASK_ID` 查看回执。

后续交付核验通过时

> 人工验收已确认。已确认 1/1 个登记的远端目标包含该提交。暂无需你决定。用 `ato status TASK_ID` 查看产物和交付历史。

同一路由反复轮询相同结果时只保留一次投递。同一 Codex 会话的原会话通知与订阅共享父级结果
和成员决定的投递覆盖。换运行、确认验收或交付回执更新后，未发出的旧提示可以失效。已经记录
发送意图的投递仍接受匹配的迟到回执。旧账本继续可读，保留已记录的投递状态。飞书轮询模式的
回执覆盖原完成通知，后续交付更新使用各自的发送意图。
同一目标订阅了待验收和完成时，即使验收期间已收到落地或远端更新，仍可收到一次验收通过
的结果。迟到的回执按原发送尝试核销。

## 查看本机通知统计

```sh
ato system notification-stats
ato system notification-stats --since 2027-01-01T00:00:00Z --until 2027-01-02T00:00:00Z
```

命令只读本机任务的 SQLite 通知出箱。按记录最后处置时间统计仍保留的行，每行只计一次。
窗口为 UTC 的 `[since, until)`，默认统计截至当前的七天。工作台路由、外部投递账本、集群
控制端和其他宿主不在本次范围内。`sent` 需要渠道回执，只反映渠道已确认。
本报表的 `read` 和 `controller_takeover` 为 `null`。

`categories` 分为待决定、异常、交付、进展和未分类。本地成员及最终阶段有已绑定当前运行的
开放追加轮次问题时，出箱提示归为待决定。缺少分类信息的旧完成通知列为未分类。
`confirmed_duplicate_suppressions` 统计出箱中明确记录为故障合并或已有同目的地投递的
取消行。窗口没有这类证据时返回 `null`。入箱前合并的进度等未留下处置回执的事件不在
口径内。过期和静音分别保留在原处置状态。

合成回放重复提交两次验收请求，并重复观测两次相同远端结果。待验收、验收通过和远端核验
各保留一条原会话出箱记录。验收后取消尚未发送的待验收提示。五次后续输入产生两条实质结果；
逐次转发会产生五条消息，其中一次核验缺少确证。该比较只覆盖合成场景，历史减少量需独立的投递证据。

建议 `reconcile_uncertain_delivery_receipts` 时，请在重试前查任务状态或授权路由的投递回执。
若已确认送达的进展通知达到其余类型送达量之和，命令会建议 `consider_milestone_or_quiet_mode`。
可先查 `ato system notification-policy`，再根据需要选择 `normal` 的里程碑摘要或 `quiet` 的
待决定与结果通知。统计命令不会修改设置。[通知模式英文说明](../notification-modes.md)
