# ATO v2.6.1

- 在执行工作台的「显示」中切换列表或看板，选择分组、卡片字段和子任务的显示方式。浏览器会记住各任务集合的显示偏好。
- 任务可按创建时间或更新时间从新到旧、从旧到新排列。服务先对根任务排序再分页，子任务在组内排序。缺少可信时间的历史任务排在末尾。
- 「洞察」按执行阶段和责任方展示堆叠柱状图、图例和数量表，汇总当前筛选条件下的全部可见任务。点击阶段可以筛选任务。
- 工作台支持中英文切换，并提供 GitHub 仓库入口。仓库首页、工作台和浏览器标签页使用 ATO 标志。

## 安装与升级

GitHub Release 提供 Apple Silicon macOS、Linux amd64 和 Linux arm64 发行包，以及归档和 MANIFEST 的 SHA-256 校验清单。以下命令将安装器与源码都固定到本版标签。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.6.1/install.sh \
  | ATO_INSTALL_REF=refs/tags/v2.6.1 sh
```

从 v2.6.0 升级时，本地 SQLite 任务库继续使用 schema 8。使用 PostgreSQL 的集群需按维护手册将 schema 7 显式迁移至 8。已有任务保留创建时间；历史更新时间在首次可确认的任务变更前显示为未知。[服务升级与回滚](https://github.com/Aias00/agent-task-orchestrator/blob/v2.6.1/docs/go/operator/go-release.md)
