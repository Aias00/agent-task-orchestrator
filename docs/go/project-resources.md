# 项目资源与历史预览

项目资源保留 Git 输入快照，并提供历史预览的状态、回执及清理。本机和团队使用项目协作库 v5。初始化任务库后按当前配置显式迁移协作库。已有协作库沿用原控制端标识，本机可通过 `ATO_PROJECT_CONTROL_ID` 指定。

本机可用已注册的仓库初始化资源入口。返回的项目 ID 用于后续操作。

```sh
export ATO_REPO_ALIAS=demo ATO_REPO_ROOT=/abs/path/to/repo
ato project resources init
ato project resources nodes --args '{"project_id":"PROJECT_ID","repo":"demo"}'
ato project resources capture --args '{"project_id":"PROJECT_ID","repo":"demo","paths":["docs","README.md"],"nodes":["local"],"request_id":"capture-input"}'
```

资源固定仓库绑定、源 HEAD、所选路径、实际变更清单及 SHA-256。捕获包含所选路径当前可见的工作区版本。目录选择包含符合条件的后代，省略 `paths` 可固定纯基线。捕获应用 Git 忽略规则，并排除常见凭据文件名、可识别的凭据内容、链接和特殊文件。`list` 查询当前调用者有权访问的版本，`revoke` 撤销版本及快照载荷。团队快照从当前授权的一台节点捕获。

## 历史环境

使用原项目、资源、根任务及节点定位环境。父任务成员可附带 `child_task_id`。工作台可在关联资源下查看状态及执行清理。本机 CLI 使用 `node: "local"`，团队控制端经认证 RPC 使用任务绑定的执行节点。

```sh
ato project resources status --args '{"project_id":"PROJECT_ID","resource_id":"RESOURCE_ID","task_id":"TASK_ID","node":"local"}'
ato project resources stop --args '{"project_id":"PROJECT_ID","resource_id":"RESOURCE_ID","task_id":"TASK_ID","node":"local","request_id":"stop-existing-preview"}'
ato project resources cleanup --args '{"project_id":"PROJECT_ID","resource_id":"RESOURCE_ID","task_id":"TASK_ID","node":"local","request_id":"cleanup-existing-preview"}'
```

- `stop` 核验已登记进程组退出并保留原工作树。`cleanup` 还移除预览工作树，保留历史回执。出现 `recovery_required` 时用 `stop` 核对。进程身份无法证实时保留记录并返回 `CLEANUP_BLOCKED`。
- `revoke` 也会清理该版本的旧环境。节点失联时协作库仍撤销访问，待节点恢复后以同一请求键继续清理。
- 已登记的 `prepare` 或 `start` 请求可以用原请求键和正文查询留存回执。只有具备任务、仓库和项目权限的操作者可以核对。排空期间也可恢复已有回执并清理。非保留式关闭须等未结算请求核对完成。
- 新预览在外部托管。Agent 将链接或错误写入报告，授权调用方也可登记事项交付。 [外部调度、交付与历史记录](../trigger-vcs.md)

## REST 和 MCP

资源列表和捕获使用 `GET`、`POST /api/v1/projects/{project_id}/resources`。撤销使用 `POST /api/v1/projects/{project_id}/resources/{resource_id}/revoke`。环境状态和清理使用 `GET`、`POST /api/v1/projects/{project_id}/resources/{resource_id}/environments/{task_id}`，动作正文携带 `node` 和 `action`。写操作使用 `Idempotency-Key`。MCP 使用 `ato_project_resource_list`、`ato_project_resource_capture`、`ato_project_resource_revoke`、`ato_project_resource_status` 和 `ato_project_resource_action`。
