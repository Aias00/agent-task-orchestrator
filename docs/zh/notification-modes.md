# 通知模式与完成通知时效

在执行宿主的 `$ATO_HOME/v2/settings.json` 中配置通知。未设置
`ATO_HOME` 时，文件位于 `~/.local/share/ato/v2/settings.json`。编辑已有文件的
JSON 对象时，保留其他设置。例如，将单机任务发往原 Codex 会话的完成通知有效期设为
48 小时。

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

有关 `quiet`、`normal`、`verbose` 模式及其适用范围，参阅[通知模式英文说明](../notification-modes.md)。
