# 人工决定回执

从聚合待办或任务的 `inbox` 读取问题的 `occurrence.occurrence_id`。产物发生实例可从待办或 `status` 的 `acceptance_occurrence` 读取。父任务的成员和最终验收各绑定自己的发生实例。提交 `answer` 或 `accept` 时带上该 ID。CLI 使用 `--occurrence-id`，REST 和 MCP 使用 `occurrence_id`。已有的任务选择规则、网络请求幂等键和验收证据要求继续适用。

- CLI 使用 `ato decision-receipt --task-id TASK --occurrence-id OCCURRENCE`。集群 CLI 使用对应的 `ato cluster decision-receipt`。
- REST 使用 `GET /api/v1/tasks/{task_id}/decisions/{occurrence_id}`。通过父任务地址选择子任务时传 `child_task_id`。
- MCP 使用 `ato_decision_receipt`，参数包括 `task_id`、`occurrence_id` 和可选的 `child_task_id`。

读取回执沿用 `human` 权限及相同的仓库和节点授权。回执记录第一次成功提交的来源、操作者、时间与业务绑定。相同发生实例和相同内容重放时返回原回执。不同内容返回 `DECISION_CONFLICT`。新 run、代次或输入对应的产物必须使用自己的发生实例。已有的历史验收可按旧发生实例回读。

控制端接收本机和远程节点的决定命令。答复和独立任务验收由绑定节点核实业务效果，成员和最终产物验收由同一控制库的 DAG 检查点核对。入口可能先返回 `prepared`，核实后再读取 `recorded` 回执。遇到节点不可达或请求结果未知，按原请求键查询并等待权威对账，再刷新待办。收到 `PRODUCT_CHANGED` 或 `STALE_REQUEST` 时，从当前状态重读发生实例。旧问题行仍可按原问题 ID 答复，历史操作者缺失时保留原始记录。
