# 按任务 ID 查看和处理 ATO 任务

Go 本机服务和集群控制端提供下列入口。任务查询沿用现有仓库、节点、所有者和人工授权。

- `ato task-surface <task_id> --details` 以本机 operator 身份读取。集群 CLI 使用 `ato cluster task-surface --config … --task-id <task_id> --details`。
- REST 使用 `GET /api/v1/tasks/{task_id}/surface?details=true`。MCP 使用 `ato_task_surface`，参数为 `task_id` 和可选的 `details`、`child_task_id`、`cursor`。省略 `details` 返回摘要。传入 `details: true` 可读当前问题、输入修订和运行回执；按 `details.next_cursor` 翻页。
- 浏览器访问 `/tasks/{task_id}`。父任务页的子任务和最终验收链接使用各自的任务 ID。飞书通过相同路径定位到任务或问题。

需要项目、事项与个人待办时，启用[项目工作台](issue-workbench.md)。

## 浏览器登录和操作

在 `ato serve` 或 `ato cluster serve` 配置中，为用户的 ATO principal 设置 `"personal": true`，并授予所需仓库及 scope。读取需要 `read`，回答需要 `human`，恢复和补充需要 `control`。同一个个人 principal 可以配置 `read`、`human` 和 `control`。集群中的恢复仍须具备该任务的原有控制授权。飞书服务 principal 使用原有 scopes。

把浏览器地址的 host 和完整 origin 写入 `allowed_hosts`、`allowed_origins`。使用 HTTPS，或为本机启用 `http://127.0.0.1:<port>`。登录表单使用 personal principal 对应的令牌创建八小时服务器会话。会话只保留在服务进程内，浏览器收到 HttpOnly Cookie。服务重启后重新登录，退出会立即注销当前会话。

回答写入指定问题，恢复另行操作。恢复表单绑定打开时的 run、代次和控制 epoch。若任务已变更，刷新详情后使用新动作。浏览器请求与 REST、MCP 共用命令校验和幂等回执。集群返回已受理时，可刷新查看实际执行结果。

## 输入证据

每条已存储输入显示自己的修订号、写入方、时间和摘要。批处理的选取、适配器准备、已提供以及原生运行的已提议、已确认各有独立证据。选取、准备和批处理提供记录使用输入前缀修订号。原生投递和确认可附单条输入 ID。当前已覆盖修订绑定产物与 run；DAG 成员当前的产物覆盖取自权威 checkpoint。历史回执按原 run 显示，并保留已知的执行代次。

旧任务继续按 task ID 读取。缺少证据的时间、代次或覆盖显示未知。新增 `worker_input_provided` 和 `task_input_covered` 使用现有事件表、版本 1 事件载荷，与对应的派发结算或产物结算同事务写入。已有 schema 无需升级，历史行原样保留。
