# 人工决定回执

从任务的 `inbox` 读取问题的 `occurrence.occurrence_id`，或从 `status` 读取产物的 `acceptance_occurrence.occurrence_id`。父任务的子任务和最终验收有各自的发生实例。提交 `answer` 或 `accept` 时带上该 ID。CLI 使用 `--occurrence-id`，REST 和 MCP 使用 `occurrence_id`。已有的任务选择规则、网络请求幂等键和验收证据要求继续适用。

- CLI 使用 `ato decision-receipt --task-id TASK --occurrence-id OCCURRENCE`。集群 CLI 使用对应的 `ato cluster decision-receipt`。
- REST 使用 `GET /api/v1/tasks/{task_id}/decisions/{occurrence_id}`。通过父任务地址选择子任务时传 `child_task_id`。
- MCP 使用 `ato_decision_receipt`，参数包括 `task_id`、`occurrence_id` 和可选的 `child_task_id`。

读取回执沿用 `human` 权限及相同的仓库和节点授权。回执记录第一次成功提交的来源、操作者、时间与业务绑定。相同发生实例和相同内容重放时返回原回执。不同内容返回 `DECISION_CONFLICT`。新 run、代次或输入对应的产物必须使用自己的发生实例。已有的历史验收可按旧发生实例回读。

本机答复和独立任务验收随 SQLite 业务事务落账。父任务对子任务和最终产物的验收由 DAG 权威保存。集群可能先返回 `prepared`，节点或 DAG 落账后才能读到 `recorded` 回执。若查不到回执，先按原请求键重试或再次读取。Codex 队列送达、DSH 拉取与父协作游标确认各自保留原有语义。旧问题行仍可按原问题 ID 答复，缺少历史操作者的记录保留原状。
