# <picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg"><img src="docs/assets/logo.svg" width="40" height="40" alt=""></picture> agent-task-orchestrator

[English](README.md) · [安装](#安装) · [快速开始](#快速开始) · [本机与远程任务](#本机与远程任务) · [执行工作台](#执行工作台) · [CLI 与任务规范](docs/cli-and-spec.md) · [中文文档](docs/zh/README.md)

**ATO 是可自托管的编程智能体任务管理工具。** 指定目标、修改范围和验收条件后，你可以把任务交给本机或远程节点上的 Codex、Claude Code、Cursor、Pi 或 DeepSeek Harness。处理 Git 任务时，Worker 在独立工作树中修改代码，执行宿主负责运行检查。用同一个任务 ID 就能查看每轮执行、代码差异、审阅意见和验收结果。

**[v2.13.0](https://github.com/Aias00/agent-task-orchestrator/releases/tag/v2.13.0)** 支持统一查看本机与集群任务，单台控制主机可选用 SQLite，整改复审会沿用首次退修时确定的检查计划。[发行说明](docs/releases/README.md)

![ATO 执行看板，展示搜索与 CSV 导出示例任务在五个阶段的进度](docs/assets/ato-board-zh.png)

*工作台示例。导出任务在等待你确认默认格式，新版搜索界面已进入人工验收。*

## 适用场景

- **修复缺陷**。让 Worker 修改代码，由执行宿主独立运行回归测试。还可以安排另一个 Agent 进行[只读审阅](docs/workers.md)。
- **保护已有测试**。在本地 Git 任务规范的顶层加入 `"check_files": ["tests/acceptance.test.js"]`。即使测试命令通过，只要选中的文件与基线提交不一致，宿主就会拒绝验收。[文件选择与 npm、Go 自动推导规则](docs/verification-integrity.md)
- **拆分大型任务**。让互不依赖的[子任务](docs/parent-child-tasks.md)并行执行，把产物交给下游任务，最后按父任务的目标验收集成结果。
- **跟进整改复审**。首次退修时确定检查计划，Worker 按项提交修复证据。证据缺失或重复会退回执行阶段，受执行次数和连续无进展次数限制，不消耗复审轮次。[逐项核对审阅证据](docs/cli-and-spec.md#reading-review-coverage)
- **接手长任务**。用 `ato brief --repo .` 找出待答复、受阻和待验收的任务。在本地工作台打开「目标与简报」，可以从后续任务追溯原始验收条件。
- **联动 GitHub 仓库**。绑定已授权仓库后，可在工作台内直接查看 PR、Issue、Projects v2 和年度活动热力图，或通过 `ato-webhook` 响应 GitHub 事件派发任务并回写状态。[GitHub 集成](docs/zh/github-integration.md)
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

在同一目录先预览，再提交。本机 Git 任务由 `--repo` 选择仓库。规范中的 `repo` 仍需填写，换机器后旧路径不会改变执行目标。预览会在选定仓库中解析 `base_ref`，只有第二条命令会启动 Worker。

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

## 本机与远程任务

在本机执行任务，用内置的 SQLite 即可。需要把任务派到其他机器时，再配置控制端。

| 部署方式 | 存储选择 |
| --- | --- |
| 一台机器执行本机任务 | 内置 SQLite 任务库 |
| 一台控制主机管理远程节点 | [控制主机上的 SQLite](docs/sqlite-controller.md) 或 PostgreSQL |
| 多台控制主机共同管理同一个集群 | [共享 PostgreSQL 数据库](docs/go/operator/README.md#cluster-controller) |

**任务来源**决定由哪个服务保存任务记录，**执行节点**决定在哪台机器上运行。将 `ATO_SOURCES_FILE` 设为[来源配置文件](docs/unified-sources.md)的绝对路径后，CLI 就能跨来源查询。各服务仍分别保存历史记录并管理访问权限。

例如，控制端 `team` 已登记节点 `east`，你也有仓库 `demo` 的访问权限。将 `base_ref` 设为该节点可用的分支或提交，先查看节点并预览任务。以下命令不会启动 Worker。

```sh
ato nodes --source team
ato project validate --node team:east --repo @demo --spec ./task.json
```

如果希望任务使用预览时的确切版本，提交前将返回的 `base_commit` 填入 `base_ref`。将 `SUBMIT_KEY` 设为本次提交的唯一请求 ID。只有重试同一次提交时才复用它。

```sh
ato run --node team:east --repo @demo --spec ./task.json --request-id "$SUBMIT_KEY"
```

省略 `--node` 和 `--source` 时，`ato run` 默认在本机执行。浏览远程任务不会改变这个默认值。查进度时，可用 `ato status team:TASK_ID` 指定任务来源。

## 执行工作台

在[服务配置](docs/zh/workbench-self-hosting.md)中将 `execution_board_enabled` 设为 `true`，再用 `ato serve` 或 `ato cluster serve` 启动服务。`ato web` 只负责打开浏览器。

**连接本机看板**。单机服务默认监听 `127.0.0.1:8787`。未配置看板地址时，`ato web` 会让浏览器访问 `8765` 端口。使用单机默认端口时，在另一个终端运行以下命令，再用个人凭据登录。

```sh
export ATO_WORKBENCH_URL=http://127.0.0.1:8787/workbench/board/
ato web
```

连接远程服务时，填写包含部署路径前缀的完整看板网址。要直接启用 HTTPS，启动 `ato serve` 时同时指定 `--tls-cert` 和 `--tls-key`，并将看板地址改为 `https://` 开头。[连接与部署](docs/zh/workbench-self-hosting.md#连接执行看板)

- **新建任务**。开启 `execution_board_actions` 且账号有提交权限时，可选择 Codex（默认）、Claude、Cursor、Pi 或 DSH，分别设置模型、验收命令和审阅方式。关闭再打开表单会保留草稿。单机用户可从「添加本地仓库」查看 [`ato repository add` 和授权步骤](docs/zh/workbench-self-hosting.md#添加本地仓库)。
- **浏览执行节点**。同一部署内，本机和已接入远程节点的授权任务及待办都在同一工作台。「全部节点」只筛选列表。新建表单独立选择执行节点，有本机执行节点的部署默认在本机执行。[执行工作台](docs/zh/go/execution-workbench.md)
- **处理阻塞**。打开「待我处理」查看需要你答复的问题和决策。遇到追加复审轮次的请求，先从父任务进入对应子任务，查看审阅意见。
- **核对执行结果**。在「执行结果」中对照 Worker 报告、宿主记录的文件变更、检查结果和审阅意见。通过「证据」和「交付」查看交接材料及验收情况。
- **快速浏览看板**。按 `/` 搜索、`r` 刷新、`Esc` 返回列表。框选多张卡片可以批量复制任务 ID。
- **查看 GitHub 活动**。切换到侧栏「GitHub」视图，可浏览授权仓库的年度热力图、每日动态、PR / Issue 与仓库同步状态。[GitHub 集成](docs/zh/github-integration.md)
- **直达任务**。用 `ato web --task-id TASK_ID` 打开任务。查看子任务时，传入父任务 ID 并加上 `--child-task-id CHILD_ID`。用 `--run-id RUN_ID` 指定运行，或在 SSH 终端加 `--print-url` 打印链接。[看板权限](docs/zh/go/execution-workbench.md)

## 父任务受阻时

先用 `ato status PARENT_ID --overview` 查看整体进度，再用 `ato inbox --aggregate --parent-task-id PARENT_ID` 查待办。子任务全部通过后，集成产物还需单独通过最终验收。

- **最终检查失败**。根据失败证据选定要返修的子任务，再用 `ato resume PARENT_ID --child-task-id CHILD_ID` 重建该子任务及其下游。[返修步骤](docs/parent-child-tasks.md#repair-after-final-acceptance-fails)
- **本机子任务验收失效**。若产物仍保留，通过父任务执行 `ato project recheck` 核对原有证据。若子任务已停止且尚无产物，可用 `ato project resume-worktree` 保留原工作树中的改动并继续执行。[所需 ID 与恢复条件](docs/cli-and-spec.md#check-receipts-and-recovery)

## 常用命令

| 想了解什么 | 操作 |
| --- | --- |
| 当前仓库有哪些待办？ | [`ato brief --repo .`](docs/task-brief.md) 优先列出需要关注的本地任务。 |
| 各个来源有哪些待处理事项？ | [`ato inbox --aggregate`](docs/unified-sources.md#reading-tasks-and-decisions) 汇总权限范围内的待办。核对数量时查看 `missing_sources`，跨来源查询时还应查看 `partial` 和 `source_errors`。 |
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
- [任务协作](docs/task-collaboration.md) · [GitHub 集成](docs/zh/github-integration.md) · [HTTP 与 MCP](docs/mcp-api.md) · [集群模式](docs/go/operator/README.md#cluster-controller)
- [配置热重载](docs/config-reload.md) · [可观测性](docs/observability.md) · [运行可靠性](docs/runtime-reliability.md)
- [开发与测试](docs/development.md) · [English documentation](docs/README.md)
