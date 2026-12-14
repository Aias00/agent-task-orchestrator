# ATO v2.8.0

## 主要变化

- 用 `ato watch TASK_ID` 跟踪执行活动、宿主检查和审阅轮次。加上 `--json` 可逐行读取事件。工作台刷新任务详情时也会重新加载输入材料。
- 用 `ato project land TASK_ID` 将已核验的独立任务产物合入本地 `main`。加上 `--push` 可推送至 `origin`。独立发布的主控可以通过 `ato project remote-delivery` 记录交付意图，核对远端分支是否包含目标提交。
- 集群管理员可以用 `ato cluster repository-provision` 在授权节点登记受管仓库。任务可通过返回的仓库别名执行校验和派发。
- 单机安装器支持在升级前检查运行状态、备份并迁移本地任务库，恢复服务和任务准入。安装包现包含 ATO 技能，可用 `--skills-dir` 指定安装位置。

## Git 交付注意事项

升级前请先核对旧版宿主上尚未结算的推送。存在未决推送时，先确认远端结果，再停止任务、追加输入或调整审阅配置。关联工作树正在变基时，请等变基结束后再执行自动合入。

如果手动合入中断，或落地记录异常，后续推送可能漏发目标提交或带入分支上的新提交。清理工作树或重试前，请对照原始提交 ID、目标分支和远端历史核实交付结果。

## 安装与升级

发行包支持 Apple Silicon macOS、Linux amd64 和 Linux arm64，附带归档和清单的 SHA-256 校验值。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.8.0/install.sh \
  | sh -s -- --version 2.8.0
```

[升级与回滚手册](https://github.com/Aias00/agent-task-orchestrator/blob/v2.8.0/docs/zh/go/operator/go-release.md) · [完整变更](https://github.com/Aias00/agent-task-orchestrator/compare/v2.7.1...v2.8.0)
