# 项目资源与任务预览

Go 本机和团队入口使用项目协作库 v5。初始化常规任务库后，用当前配置的仓库别名运行一次显式迁移。已有协作库须沿用原来的控制端标识，可通过 `ATO_PROJECT_CONTROL_ID` 指定。任务库和 Python 入口继续使用原状态版本。

```sh
export ATO_REPO_ALIAS=demo ATO_REPO_ROOT=/abs/path/to/repo
ato project resources init
```

返回的项目 ID 用于后续操作。预览绑定到事项主链接上的原生任务。已有主链接可以直接使用。本机操作者也可以用 `attach` 为已有任务新建议题及主链接。

```sh
ato project resources attach --args '{"project_id":"PROJECT_ID","task_id":"TASK_ID","request_id":"attach-preview"}'
ato project resources nodes --args '{"project_id":"PROJECT_ID","repo":"demo"}'
ato project resources capture --args '{"project_id":"PROJECT_ID","repo":"demo","paths":["docs","README.md"],"nodes":["local"],"preview":"docs","request_id":"capture-preview"}'
```

资源固定仓库绑定、源 HEAD、所选路径、实际变更清单及 SHA-256。捕获采用所选路径当前可见的工作区版本。目录选择包括符合条件的后代。省略 `paths` 可固定一个纯基线版本。捕获应用 Git 忽略规则，并排除常见凭据文件名、可识别的凭据内容、链接及特殊文件。已提交的基线按 Git 版本检出。准备环境时把冻结变更应用到独立预览工作树，源 checkout、索引和原生任务的工作树保持原样。

`list` 查询当前调用者有权限访问的资源版本。每个环境操作使用项目、资源、根任务和节点定位目标，父任务成员可附带 `child_task_id`。

```sh
ato project resources start --args '{"project_id":"PROJECT_ID","resource_id":"RESOURCE_ID","task_id":"TASK_ID","node":"local","request_id":"start-preview"}'
ato project resources status --args '{"project_id":"PROJECT_ID","resource_id":"RESOURCE_ID","task_id":"TASK_ID","node":"local"}'
ato project resources content --args '{"project_id":"PROJECT_ID","resource_id":"RESOURCE_ID","task_id":"TASK_ID","node":"local","path":"index.html"}'
```

宿主操作者在 `$ATO_HOME/v2/project-previews.json` 声明预览，并为运行中的工作台服务重新载入配置。声明文件应由操作者控制。命令从独立工作树执行，把可预览的静态内容写入 `ATO_PREVIEW_OUTPUT`，并在服务有效期内保持前台运行。资源捕获固定声明摘要，修改命令、输出目录或有效期后需要捕获新版本。

```json
[
  {
    "name": "docs",
    "repo": "demo",
    "argv": ["/bin/sh", "./scripts/prepare-docs-preview.sh"],
    "output": "site",
    "ttl_seconds": 300
  }
]
```

进程使用原生沙箱、私有输出目录及受限环境，网络关闭。内容通过鉴权后的 ATO 操作读取，响应中的 `data` 是 Base64。项目权限、仓库许可、任务绑定、资源节点和有效期共同决定访问。快照清单和访问记录保存在项目协作库，预览进程和清理回执保存在执行节点。本机运行器使用 `local`。团队控制端经认证 RPC 使用任务的冻结节点。团队快照从当前授权的一个节点捕获，节点需运行支持项目资源操作的 Go 服务。

- `prepare` 只创建或恢复隔离工作树。
- `stop` 立即关闭内容访问并核验进程组已经退出，保留工作树。
- `cleanup` 关闭访问、清理进程和预览工作树，同时保留历史回执。
- `revoke` 撤销资源版本和快照载荷，随后清理该版本的环境。同一个请求键可重试清理。节点失联时协作库仍撤销访问，恢复连接后可从项目页重试清理。
- `status` 报告最近状态。出现 `recovery_required` 时可用 `stop` 核对进程身份，然后用新请求键启动。身份无法证实时保留原记录并返回 `CLEANUP_BLOCKED`。
- `member` 让本机操作者授予或撤销已通过工作台服务配置认证的主体的项目资格。参数为 `project_id`、`principal`、`role`、`active` 和可选的 `request_id`。

工作台、CLI 和 MCP 共用应用命令。节点列表使用 `GET /api/v1/projects/{project_id}/resource-nodes?repo=<alias>`，团队 CLI 使用 `ato cluster project-resource-nodes --config team.json --args …`，MCP 使用 `ato_project_resource_nodes`。HTTP 写入使用 `Idempotency-Key`。资源列表和捕获分别使用 `GET`、`POST /api/v1/projects/{project_id}/resources`。撤销使用 `POST /api/v1/projects/{project_id}/resources/{resource_id}/revoke`。环境状态和动作分别使用 `GET`、`POST /api/v1/projects/{project_id}/resources/{resource_id}/environments/{task_id}`，动作正文携带 `node` 和 `action`。内容在同一路径下增加 `/content`，查询参数携带 `node` 和可选的 `path`。

预览写操作先保存请求键和冻结 placement，再检查当前授权并调用节点。协作写锁在节点调用之前释放。调用超时后用相同键和正文重试。排空期间可以继续原请求及清理。非保留式关闭须等预览请求结算。显式保留未结算请求的关闭保留其绑定和回执，重新启用后用原键恢复。节点按键保留原有启停与清理回执。要查看当前代次，用状态查询。节点收到资源撤销清理后，拒绝此后送达的启用请求，包括已从控制端发出但延迟送达的请求。
