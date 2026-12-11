# ATO v2.4.0

本版修复任务证据分页、通知投递和验收合同传递，并包含 v2.3.0 之后已进入 main 的任务输入、运行恢复与节点环境改进。

## 本次修复

- Trace 的 cursor/limit 在 CLI、REST、MCP、本地和集群父子任务入口生效；无参数保持最近 200 条，有参数按同任务事件 ID 正向分页。
- completion、failure、question、父任务完成和 watchdog 通知统一经过持久 claim/begin/finish。发送前记录 unknown，以 attempt、目标和内容绑定结算；缺失或不匹配回执不标记 sent，也不自动重发。
- 问题创建与通知入队同事务；历史通知保留，watchdog 从 outbox 投影投递事实。
- 首轮、恢复及返工的 worker 提示包含完整冻结验收结构和 argv；独立验收仍由宿主负责。

## 自 v2.3.0 以来的其他变化

- 任务追加材料、持久子任务回执和状态解释。
- 运行恢复、维护交接和原生 Codex 执行中的输入传递。
- 移除执行截止时间，由 Observer 定期观察任务；保留显式停止和失败处置。
- 同机服务的指定回环 HTTP 端口、本机 Codex MCP 排除配置，以及显式启用的 macOS socket / 虚拟机测试环境。
- ACP 孤儿进程清理与 Linux 节点能力测试修正。

## 升级与回滚

本版 SQLite schema 为 6。已有 v5 库不能仅替换程序后直接使用，需要显式迁移；共享 PostgreSQL schema 沿用现有版本。

1. 使用旧版本进入 drain，备份任务数据库及工作树，并停止旧 Observer、控制服务和其他写入进程，按单 owner 方式交接。
2. 切换新版，在各受影响节点的正确 ATO_HOME 下执行 `ato system notification-schema --mode upgrade`。命令要求 drain 和维护锁。
3. 用同版本重启对应服务，核对状态后开放准入；MCP 客户端重新连接刷新工具参数。

升级保留 sent/unknown；旧 pending/claimed 因无法证明未发送而转为 unknown，须对账，不能批量补发。

回滚需要同样的 drain 与停止写入窗口，再用新版执行 `ato system notification-schema --mode rollback`。保留发送证据和 unknown，回到旧代码后继续关闭通知发送直到完成对账。不要仅恢复旧备份后启用发送。

详见 [实现、迁移与回滚说明](https://github.com/Aias00/agent-task-orchestrator/blob/8d703524bbf2cb4491aca7dfeca7b351af710732/docs/history/records/confirmed-fixes-implementation.md)。本次 GitHub 发布不执行本地或远端服务部署，也不操作真实任务数据库。

## 验证状态

已完成代码差异检查、文件范围检查与 `git diff --check`。合并时保留了 main 新增的 macOS guest 提示，并接入完整验收 JSON。

新增和修改的回归用例尚未运行；本次未运行测试、构建或真实 Queue 验证。发布提交使用 `[skip ci]` 遵从先实现、测试待通知的约定。静态检查不等于行为验收通过，历史测试结果也不能代替本发布提交的验证。

[完整变更](https://github.com/Aias00/agent-task-orchestrator/compare/v2.3.0...v2.4.0)
