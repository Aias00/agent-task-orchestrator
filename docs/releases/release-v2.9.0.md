# ATO v2.9.0

## 快速接手长任务

- 运行 `ato brief --repo .`，优先查看当前仓库里待回答的问题、待验收的产物和受阻任务。用 `ato status TASK_ID --since 0` 从头回放变更，之后用返回的 `next_cursor` 接着读。
- 用 `ato goal show TASK_ID` 追溯原始目标，查看关联任务覆盖了哪些验收条件、哪些证据已失效。接续任务时可用 `ato goal link` 明确关联和验收条件的对应关系。
- 本地执行工作台新增「目标与简报」面板，可从看板或任务详情查看目标、简报、变更和历史记录。

## 控制通知与整理历史

- 在 `$ATO_HOME/v2/settings.json` 中将 `notification_mode` 设为 `quiet`，只接收提问、人工验收、已确认的阻塞或失败及最终结果。`normal` 增加里程碑和监控提醒，`verbose` 还会定期报告进度。未设置时保留原有周期提醒，可用 `ato system notification-policy` 查看生效配置。
- 本地任务可用 `ato withdraw` 记录撤回，用 `ato supersede` 标记替代关系。用 `ato archive` 从默认列表隐藏历史任务，随时可用 `ato restore` 恢复。归档保留工作树和验收记录，停止执行仍需使用 `ato stop`。

## Worker 诊断与版本管理

- `ato status` 和工作台可显示 Worker 最近的工具活动和等待状态。修复了部分带活动记录的任务查询返回 `INVALID_JSON` 的问题。
- `ato agent doctor` 可查看 Worker 选择和预检结果。本机诊断能指出独立 Codex 安装包缺失的组件，远端报告继续隐藏本机路径和诊断详情。
- 用 `ato agent worker-versions` 或 `ato cluster worker-versions` 查看版本。对支持的 Worker，可先预览指定版本的升级，再确认执行并查看结果。版本探测成功不代表账号已登录或有可用额度。

## 安装与升级

提供 Apple Silicon macOS、Linux amd64 和 Linux arm64 安装包，附带归档和清单的 SHA-256 校验值。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.9.0/install.sh \
  | sh -s -- --version 2.9.0
```

[升级与回滚手册](https://github.com/Aias00/agent-task-orchestrator/blob/v2.9.0/docs/zh/go/operator/go-release.md) · [完整变更](https://github.com/Aias00/agent-task-orchestrator/compare/v2.8.0...v2.9.0)
