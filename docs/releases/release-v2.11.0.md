# ATO v2.11.0

## 在工作台选择 Worker，查看执行结果

- 创建任务时可以选择 Codex、Claude、Cursor、Pi 或 DSH，默认使用 Codex。审阅方式单独设置。
- 任务详情的「执行结果」按运行展示智能体自述、宿主记录的文件变更和检查结果，以及审阅发现的遗留风险。智能体自述不代表验收通过。
- 清空搜索框会移除对应的筛选条件，也可以一键清除全部筛选。
- 用 `ato web --task-id "$TASK_ID"` 直接打开任务。追加 `--child-task-id "$CHILD_ID"` 或 `--run-id "$RUN_ID"` 可定位子任务或指定运行。在没有桌面的终端加 `--print-url` 即可复制链接。

单机工作台新增「添加本地仓库」引导。管理员可以在宿主的 Git 主检出目录中先预览、再保存仓库映射。`ATO_CONFIG` 应指向 `ato serve` 使用的配置文件绝对路径。

```sh
ato repository add --config "$ATO_CONFIG" --alias my-project --repo .
ato repository add --config "$ATO_CONFIG" --alias my-project --repo . --confirm
```

注册仓库不会自动授予访问权限。为相应账号授权并重启 `ato serve` 后，回到原草稿刷新并选择仓库。

## 扩展验收文件保护

本地 Git 任务启用 `check_files` 后，ATO 会把推导出的文件和显式指定的文件合并，按基线提交核验。省略该字段时沿用原有行为。

- 对 `npm test` 和 `npm run test`，ATO 会检查根目录 `package.json` 的 `pretest`、`test`、`posttest`，追踪受支持的静态测试路径、测试数据和配置。遇到动态导入、无法解析的路径或未知运行器时，任务规格校验会报错。
- 对直接调用的 `go test`，ATO 会选中基线根目录已有的 `go.mod`。使用 `-C`、`-modfile` 或 `-overlay` 改变构建输入时跳过推导。需要保护的 `go.sum`、工作区文件和 Go 测试文件仍需显式列出。

## 执行、交付与升级

- 改进 Cursor 完成结果的识别，减少因摘要中提及 Git 凭据字段而误判执行状态的情况。修复集群恢复任务时遗漏更新错误的问题。
- Codex app-server 在确认新一轮启动后重新计时，减少对端立即断开时过早投递追加输入的情况。
- 修复预览进程在清理检查期间被回收时，偶发误报 `CLEANUP_BLOCKED` 的问题。
- 改进 Git 发布中断后的恢复。宿主通过标准 HTTPS 端口向 `github.com` 推送或核对交付时，可使用已有的 GitHub CLI 登录或 macOS 钥匙串凭据。Worker 和验收命令无法通过此入口获取凭据。
- 升级预检会排除已结束任务的历史未决记录，仍检查存活进程和在途操作。从 v2.10.1 升级无需额外迁移数据库。
- 旧的 `ato system notification-schema` 命令已移除。本地任务库低于 schema 7 时，先用兼容版本迁至 7。普通单机安装器会处理 7 到 8 的迁移。手动迁移和回滚请按维护文档停写并保留一致性备份。

## 安装与升级

提供 macOS arm64、Linux amd64 和 Linux arm64 安装包及 SHA-256 校验清单。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.11.0/install.sh \
  | sh -s -- --version 2.11.0
```

[验收文件保护](https://github.com/Aias00/agent-task-orchestrator/blob/v2.11.0/docs/verification-integrity.md) · [远端交付回执](https://github.com/Aias00/agent-task-orchestrator/blob/v2.11.0/docs/go/remote-delivery.md) · [升级与回滚](https://github.com/Aias00/agent-task-orchestrator/blob/v2.11.0/docs/zh/go/operator/go-release.md) · [完整变更](https://github.com/Aias00/agent-task-orchestrator/compare/v2.10.1...v2.11.0)
