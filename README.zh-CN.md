# <picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg"><img src="docs/assets/logo.svg" width="40" height="40" alt=""></picture> agent-task-orchestrator

[English](README.md) · [安装](#安装) · [快速开始](#快速开始) · [发行说明](docs/releases/README.md) · [CLI 与任务规范](docs/cli-and-spec.md) · [中文文档](docs/zh/README.md)

**ATO 把任务派给本地或远程 Agent，并记录每项验收条件是否通过。** 你指定目标、修改范围和检查方法，Agent 在独立的 Git 工作树中修改代码。通过同一个任务 ID，你可以查看每轮执行、代码差异、审阅意见和宿主检查结果。

![ATO 执行看板，展示搜索与 CSV 导出示例任务在五个阶段的进度](docs/assets/ato-board-zh.png)

*工作台示例。导出任务在等待你确认默认格式，新版搜索界面已进入人工验收。*

## 适用场景

- **修复缺陷**。让 Worker 修改代码，由执行宿主独立运行回归测试。还可以安排另一个 Agent 进行[只读审阅](docs/workers.md)。
- **拆分大型任务**。让互不依赖的[子任务](docs/parent-child-tasks.md)并行执行，把产物交给下游任务，最后按父任务的目标验收集成结果。
- **返修未通过验收的集成结果**。用 `ato status PARENT_ID --overview` 查看最终验收证据和候选子任务。选定后执行 `ato resume PARENT_ID --child-task-id CHILD_ID`，重建该子任务及其下游，再复验集成结果。[返修步骤](docs/parent-child-tasks.md#repair-after-final-acceptance-fails)
- **接手长任务**。用 `ato brief --repo .` 找出待答复、受阻和待验收的任务。在本地工作台打开「目标与简报」，可以从后续任务追溯原始验收条件。
- **整理文字材料**。撰写报告或摘要时，提交目标和材料即可。ATO 会创建[本机私有工作区](docs/zh/go/task-workspaces.md)，无需预先准备 Git 仓库。

## 安装

ATO 使用 Go 编写。安装器默认下载、校验并启用最新稳定版，支持 Apple Silicon Mac、Linux amd64 和 Linux arm64。安装预编译包无需 Go 工具链。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/main/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
ato --version
```

请单独安装并登录所选的 [Worker CLI](docs/workers.md)。下面的示例使用默认 Worker Codex。运行 `ato agent doctor` 可以检查 ATO 找到的可执行文件和沙箱环境。

<details>
<summary>复制这段话给你的 Agent</summary>

```text
请按 https://github.com/Aias00/agent-task-orchestrator 的说明，在本机安装 ATO 最新稳定版。
为我的 Agent 环境配置控制器模板，用 ato agent doctor 检查 Worker CLI，并告诉我 ato --version 的结果。
当我要求派发任务时，先校验任务规范，再用 ato run 提交，返回任务 ID 并用 ato status 报告验收结果。
```

</details>

### macOS 外置盘访问与本机签名

从 [v2.9.1](docs/releases/release-v2.9.1.md) 起，后台服务需要访问可移动宗卷时，可以选择启用本机签名。首次启用时，用安装 ATO 的账户登录 Mac 桌面，保持登录钥匙串解锁，运行以下命令。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/main/install.sh \
  | sh -s -- --macos-local-sign
```

安装器会在本机创建签名身份，无需付费 Apple 开发者账号，也无需修改系统信任设置。请让 LaunchAgent 使用安装目录下 `ato` 和 `ato-webhook` 的固定路径。以后在同一目录正常升级即可复用签名身份，升级时仍需能访问原钥匙串。macOS 仍可能提示授权访问可移动宗卷。[签名、备份与恢复](packaging/go/macos-local-sign.md#中文)

<details>
<summary>安装选项与回滚</summary>

再次运行安装器即可升级。在源码目录中可直接运行 `sh ./install.sh`。单机安装器可修复数据库文件权限、备份并迁移 schema 7 任务库，随后恢复服务和任务接单状态。

- `--version X.Y.Z` 指定发行版本，`X.Y.Z-rc.N` 指定候选版本。
- `--bin-dir PATH` 更改默认启动目录 `~/.local/bin`。
- `--skills-dir DIR` 安装发行包中的控制器模板和请求日志辅助脚本。
- `--from-source` 使用 Git 和 [go.mod](go.mod) 声明的 Go 工具链构建。用 `ATO_INSTALL_REF` 指定源码版本。
- `ATO_RELEASE_BASE_URL` 指定 HTTPS 镜像或本地 `file://` 测试目录。使用时请显式指定 `--version`。

服务识别与 `--no-services` 的适用条件见[发行与安装](packaging/go/README.md)。已有部署请参阅[升级与回滚手册](docs/zh/go/operator/go-release.md)。

</details>

## 快速开始

首次安装后，初始化本地任务库。

```sh
ato system initialize --target local --confirm
```

在一个已有至少一次提交的 Git 仓库根目录，将以下内容保存为 `task.json`。这个任务只允许 Worker 修改一个文件，由宿主检查文件内容。

```json
{
  "schema_version": 1,
  "repo": ".",
  "base_ref": "HEAD",
  "worker_contract": {
    "objective": "在 hello.txt 中单独写一行 Hello, world!",
    "scope": "仅修改 hello.txt",
    "authorization": "允许在任务工作树中创建或编辑 hello.txt。",
    "acceptance": [{
      "id": "greeting",
      "kind": "command",
      "description": "hello.txt 包含指定的问候语。",
      "checks": [["grep", "-Fxq", "Hello, world!", "hello.txt"]]
    }]
  }
}
```

在同一目录先校验任务规范，再提交。提交后会实际启动 Worker。

```sh
ato project validate --repo . --spec ./task.json
ato run --repo . --spec ./task.json
```

用返回的 `data.task_id` 替换下面的 `TASK_ID`。

```sh
ato watch TASK_ID
ato status TASK_ID
ato project diff TASK_ID --stat
```

验收成功时，`data.status` 为 `completed`，`data.criterion_evidence` 中的 `greeting` 项为 `passed`。改动保留在任务工作树中。若检查失败，可先查看失败证据，解决原因后[复验原任务](docs/cli-and-spec.md)。

## 执行工作台

[部署工作台服务](docs/zh/workbench-self-hosting.md)并将 `execution_board_enabled` 设为 `true` 后，运行 `ato web` 打开看板，使用个人凭据登录。该命令只打开已配置的地址。服务需另行提供配置并通过 `ato serve` 或 `ato cluster serve` 启动。

用 `ato web --task-id TASK_ID` 直接打开任务。查看子任务时，给 `--task-id` 传入父任务 ID，再加上 `--child-task-id CHILD_ID`。用 `--run-id RUN_ID` 可定位到某次运行。

通过 SSH 操作时，加上 `--print-url` 即可打印链接。默认看板地址为 `http://127.0.0.1:8765/workbench/board/`。使用远程工作台时，将 `ATO_WORKBENCH_URL` 设为看板首页的完整网址。[看板配置与权限](docs/zh/go/execution-workbench.md)

## 常用命令

| 想了解什么 | 操作 |
| --- | --- |
| 当前仓库有哪些待办？ | [`ato brief --repo .`](docs/task-brief.md) 优先列出需要关注的本地任务。 |
| 上次查看之后发生了什么？ | [`ato status TASK_ID --since 0`](docs/task-brief.md) 从头回放。下次把返回的 `next_cursor` 传给 `--since` 即可接着读。 |
| 原始目标还有哪些条件缺少证据？ | [`ato goal show TASK_ID`](docs/task-goals.md) 查看关联的本地任务和验收条件覆盖情况。 |
| 如何找回归档任务？ | [`ato list --archived`](docs/task-history.md) 查看已归档任务。`ato archive` 和 `ato restore` 调整列表可见性并保留工作树。停止执行请用 `ato stop`。 |
| 如何减少通知？ | [`ato system notification-policy`](docs/notification-modes.md) 查看生效策略。在 `$ATO_HOME/v2/settings.json` 设置 `notification_mode`。选 `quiet` 接收待处理事项和结果，选 `normal` 增加里程碑，选 `verbose` 再增加周期进度。 |
| 如何查看和升级 Worker？ | [`ato agent worker-versions`](docs/worker-version-management.md) 查看本机版本，`ato cluster worker-versions --config controller.json` 查看节点版本。支持升级的 Worker 可以先预览再执行。 |

默认设置文件为 `~/.local/share/ato/v2/settings.json`。未设置 `notification_mode` 时，沿用 `verbose` 模式。

ATO 不为单次运行设置固定时限。用 `ato system observer-start` 启动 [Observer](docs/observer-execution-policy.md)，采集任务活动并向已验证的 Codex 来源会话发送完成通知。用 `ato system status` 查看心跳。

## 系统架构

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/ato-architecture-dark.gif">
  <img alt="agent-task-orchestrator 系统架构" src="docs/assets/ato-architecture-light.gif">
</picture>

[交互式架构图](docs/diagrams/ato-animated.html#architecture) · [渲染说明](docs/diagrams/README.md)

## 更多文档

- [控制器](docs/mcp-controller.md) · [Worker 与审阅器](docs/workers.md) · [父子任务](docs/parent-child-tasks.md)
- [任务协作](docs/task-collaboration.md) · [HTTP 与 MCP](docs/mcp-api.md) · [集群模式](docs/go/operator/README.md#cluster-controller)
- [运行可靠性](docs/runtime-reliability.md) · [开发与测试](docs/development.md) · [English documentation](docs/README.md)
