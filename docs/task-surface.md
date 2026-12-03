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

## 执行进度和阻塞回执

父任务页把已验收子任务数和当前执行活动一起显示。刷新会更新同一任务、run、代次和尝试的步骤行。活动仅有阶段证据时显示阶段。节点离线或采样过期时，页面将缺少的当前活动标为未知。首次启动失联且尚无 run ID 时，页面仍显示同一代次记录的最近已知状态和时间。同一代次的 run 已结算而父任务尚未记录结算时，执行进度显示「运行已结算」，验收按父任务的记录计数。拥有 trace 读取权限的用户可从该 run 打开原有时间线。时间线上的「当前授权绑定代次」对应打开页面时的访问绑定。

任务状态和运行时间线可以显示带 run 与事件 ID 的 `worker_blocker`。其中的缺口、仓库相对定位、影响范围和下一步由 worker 报告，用于诊断。控制端沿现有权限与验收流程核实、提案和修复。

集群控制端通过 `Ato-Node-Evidence` 请求步骤采样与时间线回执的扩展字段。基线 v2 请求仍可读取原有活动和时间线事件。来自基线节点的阶段缺少当前 run 的绑定时，当前步骤显示未知。会话过期后，重新登录会打开原时间线并重新检查读取权限。

## 输入证据

每条已存储输入显示自己的修订号、写入方、时间和摘要。批处理的选取、适配器准备、已提供以及原生运行的已提议、已确认各有独立证据。选取、准备和批处理提供记录使用输入前缀修订号。原生投递和确认可附单条输入 ID。当前已覆盖修订绑定产物与 run；DAG 成员当前的产物覆盖取自权威 checkpoint。历史回执按原 run 显示，并保留已知的执行代次。

旧任务继续按 task ID 读取。缺少证据的时间、代次或覆盖显示未知。新增 `worker_input_provided` 和 `task_input_covered` 使用现有事件表、版本 1 事件载荷，与对应的派发结算或产物结算同事务写入。已有 schema 无需升级，历史行原样保留。
