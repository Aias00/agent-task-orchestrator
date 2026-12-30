# ATO v2.13.0

## 统一管理本机与集群任务

- 常用命令默认访问本机。配置 `ATO_SOURCES_FILE` 后，可以按来源查看任务和待办，用带来源的任务 ID 在所属服务上操作。工作台提供任务来源、执行节点和介入入口。
- 只有一台控制主机时，可以用 SQLite 管理远程节点。多台控制主机共享同一集群时继续使用 PostgreSQL。升级不会自动迁移现有数据库或合并任务历史。
- 工作台支持逐项审阅、查看整改证据、跨设备接管和验收交接。提交时可以看到阻塞通知的去向。原会话无法接收通知时，可从工作台或 `ato inbox --aggregate` 查看待办。

## 整改与恢复

- 首轮评审记录验收项和检查场景。复审逐项核对原有阻塞项。Worker 提交的整改证据缺失、重复或无效时，退回执行阶段，不消耗复审轮次。执行失败和连续无进展都有上限，停止再恢复也会保留计数。
- 父任务遇到暂时无法读取的产物时，会有限重试并保留历史验收记录。对已经失效的本地子任务，可通过父任务用 `project recheck` 核对保留产物，或用 `project resume-worktree` 从原工作树继续已停止且尚无产物的执行。
- 兼容的本地执行进程可以在升级期间继续运行。预检会核对进程身份和交接条件，空闲的未完成父任务不再单独阻止升级。

## 仓库选择与访问控制

- 本地提交使用 `--repo` 选定的仓库，服务请求使用已授权的仓库映射。规格中的 `repo` 字段仍需填写，旧路径或别名不会改变执行目标。冻结任务时一次读取提交和目录树，实际 Git 操作仍需可用的仓库和版本。
- 工作台改进了会话撤销后的访问控制，增加了浏览器登录和 Webhook 入口的限流保护。使用反向代理时，请核对可信代理配置。

## 安装与升级

提供 macOS arm64、Linux amd64 和 Linux arm64 安装包及 SHA-256 校验清单。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.13.0/install.sh \
  | sh -s -- --version 2.13.0
```

[任务来源](https://github.com/Aias00/agent-task-orchestrator/blob/v2.13.0/docs/unified-sources.md) · [SQLite 控制端](https://github.com/Aias00/agent-task-orchestrator/blob/v2.13.0/docs/sqlite-controller.md) · [升级与回滚](https://github.com/Aias00/agent-task-orchestrator/blob/v2.13.0/docs/zh/go/operator/go-release.md) · [完整变更](https://github.com/Aias00/agent-task-orchestrator/compare/v2.12.1...v2.13.0)
