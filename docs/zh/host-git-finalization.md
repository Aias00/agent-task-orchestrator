# 宿主 Git 提交收尾

独立任务需要交付任务分支时，在 `worker_contract` 中显式设置
`"commit_on_completion": true`。本地 CLI、REST、MCP 与集群独立任务使用同一契约。
省略或设置 `false` 时关闭。省略字段不进入冻结文档，已有规格摘要和请求重放保持兼容。
父任务、子任务及最终验收继续使用 DAG 产物协议，规格拒绝在这些角色上设置 `true`。

验证回显有效开关。开启后，worker 在原沙箱交付文件并真实返回 `completed`。
宿主独立运行冻结检查、执行 guardrails 和配置的审阅，然后核对执行清理、STOP、run
归属及产物绑定。人工验收继续通过原有人工入口记录。已有 worker 权限继承和
`approval_policy` 保持原样。

## 产物与提交

- 宿主读取冻结 base、绑定工作树、非忽略的新增文件和已跟踪文件。共享环境路径
  与 `.codex/tasks` 保留 base 中已有的条目，工作树中的本地变化不进入产物。
  新增的 Git 忽略文件不进入提交，包括被强制加入索引的新增忽略文件。
- 产物标识由 base、路径、Git 模式和实际文件字节摘要得到，并包含 Gitlink 条目。
  符号链接记录链接文本，安全读取不会穿过符号链接目录。二进制和可执行位原样映射
  到 Git。Git 的过滤器、换行转换和索引标志可能影响常规 diff，审阅需以列出的路径
  和原始字节为准。发布时再用同一产物计算核对完整 guardrails。
- 宿主由固定参数、独立的临时宿主索引和 Git plumbing 创建候选提交，以冻结 base
  为唯一父提交。空改动使用 base 并返回 `changed: false`。仅对已绑定的
  `refs/heads/ato/<task_id>` 执行 CAS，禁用 Git hooks、签名及外部过滤器。
  主 checkout、真实索引和工作树保留原样，因此 `git status` 可能显示相对新 HEAD
  的旧暂存状态。后续显式 cleanup 核对绑定产物后保留现有收尾提交。
- 集群 worker 只写本地待收尾状态。绑定执行节点的 reconcile 持共享任务行锁核对
  节点身份、控制版本、运行意图和租约，并在 ref 更新和本地结算边界复核。
  控制机只持久化命令及节点快照。待收尾状态保持节点容量预留，明确失败后释放，
  集群产物导出沿用相同的内容标识和 Git tree。

## 回执与恢复

| 收据状态 | 含义 |
| --- | --- |
| `pending` | 原 worker、检查和审阅的收据已持久化。Git 对象准备后，`candidate_commit` 和 `tree` 先于 ref 更新持久化 |
| `blocked` | 宿主收尾失败，记录稳定错误码，保留原证据、工作树和已有候选提交 |
| `completed` | ref 已核对为候选提交，可读到 `commit`、`branch`、`product_id`、`verified_run_id` 和本次收尾的 `run_id` |

用 status 查看 product 中的 `host_finalization`，用 trace 查看收尾事件。
本地 SQLite 使用既有 run、product JSON 和 event，无需迁移。ref 更新和收尾收据之间
存在跨存储崩溃窗口。恢复核对已持久化的候选、分支及原验收收据，识别已完成的 CAS。
STOP 后保留 intent，恢复需要显式 resume。CAS 遇到其他提交时保留现场，不重置分支。
内容漂移在发布前检测时拒绝更新 ref，在 CAS 后发现漂移时保留已发布的已验证提交并阻止
结算，恢复时须重新匹配已验证内容。

`HOST_GIT_CONFLICT` 表示绑定 ref 已移动，`HOST_GIT_FAILED` 表示 Git 对象准备或发布
失败。`PRODUCT_CHANGED`、`GUARDRAIL_VIOLATION`、`BINDING_CHANGED`、
`INVALID_EVIDENCE` 与清理错误指示相应的门禁。修复原因后，resume 创建宿主收尾 run，
保留原验证 run，不重投 worker、重跑检查或重跑审阅。宿主收尾 run 的历史 worker timeout
为 `not_applicable`。worker 真实失败仍走原 resume。
已发布的本地独立任务可在相同产物上 recheck。落盘失败时按现有请求日志处理不确定回执，
用 status 和 trace 核对结果。

## 验证状态

本次交付包含隔离回归源码，覆盖显式开关、内容与证据、CAS、STOP、owner 丢失、
崩溃恢复及节点边界。验证仅使用 Python AST、JSON/TOML 文本解析及 `git diff --check`。
行为测试待后续授权。可运行 `sh scripts/run_go_tests.sh` 验证本地路径，使用
`ATO_INTEGRATION_POSTGRES=1 sh scripts/run_go_tests.sh` 验证隔离 PostgreSQL 和节点路径。
