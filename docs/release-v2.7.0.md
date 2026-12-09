# ATO v2.7.0

## 运行跟踪与交付

- 可以对比同一任务的两次运行，查看派工输入与交付差异。任务时间线支持按事件类型筛选，只读等待可用于脚本跟踪任务状态。
- 工作区和单轮尝试的 diff 会标明文件审阅覆盖情况。DAG 交接子任务产物时会重新核对运行、代次、Git 提交和文件树。
- Codex 会话队列被占用时，Observer 会延后通知并退避探测，减少重复排队和任务事件堆积。
- 工作台增加父子任务双向依赖视图，已结束列可自动折叠，编辑遇到冲突时会保留草稿。

## 集群升级须知

集群中已认证的主体可以查看全局运行状态，也可以暂停或重新开放新任务接入。原有的 read、control、maintain 分级不再限制这些集群操作。升级前请核对有权访问集群的主体。仓库和节点授权继续适用，单机 REST 和 MCP 的维护操作仍要求 maintain 权限。

## 安装与升级

提供 Apple Silicon macOS、Linux amd64 和 Linux arm64 发行包，附归档及 MANIFEST 的 SHA-256 校验清单。使用源码安装器可固定本版标签。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.7.0/install.sh \
  | ATO_INSTALL_REF=refs/tags/v2.7.0 sh
```

[升级与回滚手册](https://github.com/Aias00/agent-task-orchestrator/blob/v2.7.0/docs/go/operator/go-release.md)
