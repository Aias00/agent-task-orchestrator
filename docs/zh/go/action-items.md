# 跨任务待办

`ato inbox --aggregate` 读取当前部署授权范围内的本机和远程待办。独立配置的控制主机沿用同一份 `--config controller.json`。历史入口 `ato cluster inbox --aggregate --config controller.json` 和 `ato cluster action-items` 继续按原授权解析。REST 对应 `GET /api/v1/action-items`，MCP 工具名为 `ato_action_items`。

可按 `repo`、`parent_task_id` 和执行节点 `node` 筛选。CLI 对应 `--repo`、`--parent-task-id` 和 `--node`。响应包含 `items`、当前授权范围的 `count`、`next_cursor` 和 `missing_sources`。默认页大小为 50，最大 100。用相同筛选条件传回 `next_cursor` 即可读取后续页。待办集合、来源可用性或有效权限发生变化时，收到 `STALE_REQUEST` 后从第一页重读。

待办包括当前问题、等待人工验收的产品，以及需要对账的执行或输入交付。条目引用 task、run、适用的代次和已核实的来源。带 `occurrence` 的条目可将 `occurrence_id` 原样交给已有的 `answer` 或 `accept`。问题正文从原任务 inbox 读取。父成员验收可使用父任务与成员选择器。提交后按发生实例读取回执，再刷新聚合页核对当前待办和来源状态。[人工决定回执](decision-receipts.md)

聚合只需 `read`，条目提供 `inspect`。提交和读取决定回执均需 `human` 与同一目标的授权。旧检查点可以只有条目 ID，此时从原任务 inbox 或 status 重新核对发生实例。

控制端读取当前 SQLite 或 PostgreSQL 调度检查点，并通过已授权目标对应节点的健康接口判断是否在线。断连时保留可用的最后检查点和观测时间，来源恢复后由现有同步路径更新记录。超过 90 秒的检查点标为 `last_known` 并附带缺口。旧检查点缺少问题引用或观测时间时，页面显示已知范围与缺口。分页和健康读取均为只读。

`TestActionItems` 使用临时 SQLite 验证本机 CLI、REST 和 MCP 待办入口。`ATO_INTEGRATION_POSTGRES=1 go test -run '^TestPostgresActionItems$' ./internal/testkit/integrationtests` 使用临时 Unix socket 上的 PostgreSQL 验证集群权限、分页、节点断连恢复和由配置文件启动的集群 CLI。
