# ATO v2.6.2

- 修复工作台任务详情刷新时可能丢失运行记录的问题。调整排序或刷新后，子任务分配列表也会随之更新。
- 跨节点执行主机检查时，在命令启动前再次核对任务的停止状态、输入修订和已登记的领取记录。重试可识别同一份回执，节点版本或身份不匹配时会保留相应诊断。
- 减少停止与恢复父任务时对 SQLite 历史事件的重复读取。Git 工作树核验同时检查关联仓库，重跑 Go 检查时可识别仅耗时不同的同一错误。
- 修复 macOS 发行包的 SDK 选择。升级前会核对已加载的 LaunchAgent，即使 plist 已改名、使用别名或由 shell 启动，也会在无法确认归属时提示先处理对应服务。

## 安装与升级

GitHub Release 提供 Apple Silicon macOS、Linux amd64 和 Linux arm64 发行包，以及两份 SHA-256 校验清单。使用下列命令可将安装器和源码固定到 v2.6.2。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.6.2/install.sh \
  | ATO_INSTALL_REF=refs/tags/v2.6.2 sh
```

已有服务的排空、切换与回滚步骤见[运维手册](../zh/go/operator/go-release.md)。
