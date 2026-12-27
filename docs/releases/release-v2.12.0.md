# ATO v2.12.0

## 原生 GitHub 集成与工作台视图

- 本地 ATO 服务新增 GitHub 仓库绑定、同步与只读看板能力，工作台侧栏新增「GitHub」视图，支持查看授权仓库的年度活动热力图、每日动态、PR / Issue、Projects v2 项目以及仓库颜色标签与同步状态。
- `ato-webhook` 支持接收 GitHub Issue 标签、评论指令和 Pull Request 事件派发任务，并按状态回写评论与标签；修复多仓库活动 ID 隔离、空提交处理及配置热重载时的客户端与绑定同步。

## 执行工作台全面升级

- **详情分段与细粒度权限**：任务详情新增吸顶分段栏（全部 / 概览 / 活动 / 证据 / 交付），切换时保留实时活动流与草稿，停止 / 恢复 / 答复操作条跨分段常驻；前端接入 `control` / `answer` / `submit` 细粒度权限与 `GET board/capabilities` 刷新。
- **创建与预检增强**：新建任务支持可选模型覆盖与命令验收检查，新建任务和派发预检关闭后保留草稿；待选用输入撤回改为行内二次确认。
- **高频交互与性能**：支持 `/` 聚焦搜索、`r` 刷新、`Esc` 返回列表，看板框选底部新增一键复制任务 ID / 清空浮条；项目视图升级为带任务 / 进行中 / 阻塞计数的卡片网格；窄屏折叠次级筛选；深浅色主题持久化并补齐侧栏退出登录与登录页样式。
- **按需代码分割与轮询优化**：`GitHubView`、`GoalsBrief`、`InsightsPanel` 拆分为按需动态 chunk（首屏 JS 降至 486 KB），进入任务详情或 GitHub 视图时自动暂停主看板 15 秒后台轮询，移除 `zustand` 改用 React 19 `useSyncExternalStore`。

## 执行控制、预检与可靠性加固

- 新增统一派发前预检（Preflight）、Worker 上下文与跨轮次变更视图、只读远端交付提醒、原子父任务返修与目标对齐，以及双层审阅策略与路由工具隔离。
- 飞书 Webhook 签名 nonce 缓存防重放，缓存满时返回 503；修复多处并发竞态与宿主检查断言、放宽 `sampleDescendants` 锁粒度、优化 Worker 停止位轮询与 SQLite 事件索引。
- 梳理并分层重构整体源码目录：Go `internal/` 收敛为 `core` / `controlplane` / `infra` / `transport` / `webhook` / `testkit` 六大域，前端 `web/workbench/src/` 按 `data` / `model` / `i18n` / `hooks` / `components/{board,task,github,layout,ui}` 归类，单文件 `tests/` 归入 `testdata/`。

## 安装与升级

提供 macOS arm64、Linux amd64 和 Linux arm64 安装包及 SHA-256 校验清单。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.12.0/install.sh \
  | sh -s -- --version 2.12.0
```

[GitHub 集成](https://github.com/Aias00/agent-task-orchestrator/blob/v2.12.0/docs/zh/github-integration.md) · [执行工作台](https://github.com/Aias00/agent-task-orchestrator/blob/v2.12.0/docs/zh/go/execution-workbench.md) · [升级与回滚](https://github.com/Aias00/agent-task-orchestrator/blob/v2.12.0/docs/zh/go/operator/go-release.md) · [完整变更](https://github.com/Aias00/agent-task-orchestrator/compare/v2.11.0...v2.12.0)
