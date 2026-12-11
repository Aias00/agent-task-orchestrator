# 执行工作台通知接口

本地 SQLite 和集群 PostgreSQL 在 schema 7 增加 `notification_routes` 和 `notification_outbox`。升级使用现有 [维护入口](operator/go-release.md#维护入口与数据门槛)，保存既有通知、发送记录和任务历史。

凭据的 `notification_targets` 是发送目的地授权，例如：

```json
{
  "notification_targets": {
    "feishu": ["tenant_example/cli_example/oc_example"],
    "codex": ["01234567-0123-0123-0123-0123456789ab"]
  }
}
```

飞书地址由租户、应用和 `oc_` 群聊或 `ou_` 用户 ID 组成。Codex 地址使用当前执行宿主可核验的队列线程 UUID。个人工作台的 `workbench_inbox` 目标为当前个人凭据的主体名。凭据和目标授权可通过现有配置热加载更新。使用独立 Observer 配置的宿主也需要加载同一变更。

## 登记和读取

以下路径相对于 ATO 的服务挂载点。REST 使用现有 Bearer 凭据。登记、撤销、读取和飞书投递要求 `read`。登记还要求明确的目的地授权，撤销由原登记主体执行。普通问题需持有该任务的答复权限，人工验收通知需持有该任务的验收权限。

- `POST /api/v1/notification-routes`，携带 `Idempotency-Key`，提交 `task_id`、`channel`、`target` 和 `events`。成员任务同时提交 `root_task_id`。事件可选 `question`、`manual_acceptance`、`blocked`、`completed`、`stopped`、`failed` 和 `stalled`。同一个键及相同参数返回原路由。一个主体对同一任务及目的地可有一条活动路由。
- `POST /api/v1/notification-routes/{route_id}/revoke` 撤销订阅。当前路由所有者可撤销已失去目标权限的订阅。
- `GET /api/v1/notification-routes?channel=feishu` 读取当前可访问的路由。用响应的 `next_cursor` 继续分页。
- `GET /api/v1/notification-routes/{route_id}/outbox` 读取当前可领取的通知。API 服务周期性按权威状态补录 outbox，读取时也补录，包括父任务 `notifying` 阶段观察到的完成事件，此事件在父结算为 `completed` 后才可领取。任务状态变化、订阅撤销或目标权限收回会阻止发出过期通知。
- `GET /api/v1/notification-routes/{route_id}/outbox/{delivery_id}` 读取指定通知或发送回执。追加 `?state=uncertain` 或 `?state=sent` 到 outbox 列表路径可分页核对回执。工作台可使用同源的 `/workbench/api/v1/notification-routes` 读取接口。

事件默认只披露任务、运行、问题实例、原因码及产物引用等有界字段。通过通知记录的 `path` 打开工作台；消费端有挂载前缀时应加上该前缀。旧人工验收链接指向原 `/workbench` 入口。

## 飞书消费与确认

1. 用有权读取该路由的凭据读 outbox，在飞书侧重新检查配置、目标和可见范围。
2. 紧接外部发送前调用 `POST /api/v1/notification-routes/{route_id}/outbox/{delivery_id}/begin`。核心再次核对路由、任务和当前实例，并把发送意图保存为 `uncertain`。只有收到本次调用成功响应的消费者能开始发送。以 `delivery_id` 的前 32 个十六进制字符作为飞书消息 `uuid`，完整 ID 用于 ATO 回执。
3. 发送前用 `GET /api/v1/notification-routes/{route_id}/outbox/{delivery_id}?attempt_id=claim-…` 再次核验当前可投递的任务、发生实例、订阅与发送意图。
4. 取得明确消息 ID 后调用同一路径下的 `confirm`，正文为 `{"attempt_id":"claim-…","receipt_id":"om_…"}`。同一 attempt 和消息 ID 可安全重复确认。
5. 发送结果不明或 begin 响应丢失时，通过回执读取对账。只有经核实的外部消息 ID 才能确认。恢复轮询会跳过 `uncertain` 和 `sent`。

本机 Codex 由指定宿主的 Observer 消费。单机可用 `ato system observer-serve --config <服务配置>`，集群在现有启用 `--parent-notifications` 的控制器调度器上消费。Codex Observer 读取本机队列绑定和通知策略。飞书接收器通过 `feishu_operator` 核查有权处理问题和验收的本人主体，投递仍使用其服务凭据。[启用飞书授权通知](../feishu-webhook.md#切换到授权通知)

## 给任务绑定介入通知

提交回执的 `intervention_destination` 显示任务是否已有原会话回传目标。`NO_ORIGIN_DESTINATION` 常见于 AGY 和经 API 提交的任务。拿到任务 ID 后，用本人凭据在现有通知路由入口绑定已获授权的目的地。任务已经阻塞时登记，也会为尚未结束的当前阻塞补录事件。以下请求将当前阻塞、失败和后续停滞通知绑定到飞书。

```sh
curl -fsS "$ATO_URL/api/v1/notification-routes" \
  -H "Authorization: Bearer $ATO_PERSONAL_TOKEN" \
  -H 'Idempotency-Key: bind-intervention-001' \
  -H 'Content-Type: application/json' \
  --data '{
    "task_id": "task-00000000000000000000000000000001",
    "channel": "feishu",
    "target": "tenant_example/cli_example/oc_example",
    "events": ["blocked", "failed", "stalled"]
  }'
```

把 `ATO_URL` 设为服务地址及其挂载前缀。Codex 绑定使用 `channel: "codex"` 和投递宿主可核验的会话 UUID。原会话有有效投递路径时优先使用该路径。同一事件已有确认或结果未明的原会话发送时，绑定路由会跳过发送，并保留自己的状态。撤销路由、收回目的地授权、关闭通知或静音仓库都会在开始发送前重新核对。待我处理继续提供当前阻塞入口，适用于有答复或恢复权限的会话。

执行 `ato status <task-id>` 查看 `intervention_notice` 和对应 Watchdog 告警。单机的 `ato status <task-id> --config <服务配置>` 以该配置的 `stdio_principal` 查看本人路由的结果。集群使用 `ato cluster status --config <控制器配置> --task-id <task-id>`，同样按配置中的本人主体读取。工作台详情使用当前登录的本人主体。每个推送目的地有单独的状态与标识。原会话仅显示类型，路由显示通道和路由 ID。旧记录缺少时间或无法关联到当前运行及阻塞时，详情只显示已核实的字段。

- `sent` 表示队列或通道已提供投递回执。是否已读无记录。
- `unknown` 表示发送已经开始但通道回执未能确认。旧路由回执接口中的 `uncertain` 与此对应。
- `pending` 或 `claimed` 表示有可处理的发送队列记录。`not_queued` 表示尚未进入队列。
- `unsupported`、`muted`、`cancelled` 分别说明目的地不可用、通知策略静音、或该路由本次被跳过。以 `reason` 和任务状态里的下一步为准。

单机由执行宿主核验原会话和运行状态。集群的独立任务在节点按集群任务执行，显式订阅由控制器投递。执行节点通过带运行和代际绑定的心跳上报停滞，控制器只用当前节点实例的有效观察。父任务原有通知和人工验收入口继续可用。
