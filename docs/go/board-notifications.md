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

- `POST /api/v1/notification-routes`，携带 `Idempotency-Key`，提交 `task_id`、`channel`、`target` 和 `events`。成员任务同时提交 `root_task_id`。事件可选 `question`、`manual_acceptance`、`blocked`、`completed`、`stopped` 和 `failed`。同一个键及相同参数返回原路由。一个主体对同一任务及目的地可有一条活动路由。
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

本机 Codex 由指定宿主的 Observer 消费。单机可用 `ato system observer-serve --config <服务配置>`，集群在现有启用 `--parent-notices` 的控制器调度器上消费。Codex Observer 读取本机队列绑定和通知策略。现有基于提交来源的 Codex 通知保留，给相同来源另开订阅前应核对事件覆盖。飞书接收器通过 `feishu_operator` 核查有权处理问题和验收的本人主体，投递仍使用其服务凭据。[启用飞书授权通知](../feishu-webhook.md#切换到授权通知)
