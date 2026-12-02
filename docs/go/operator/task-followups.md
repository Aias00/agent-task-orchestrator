# 任务进展、验收来源与配额恢复

## 运行中通知

同一个 Codex 会话的常规摘要沿用 `progress_notification_interval_minutes`，默认 10 分钟。在运行期间每个周期最多生成一条，同一窗口内重启复用 outbox 的去重记录。摘要包含 run、轮次、阶段、最近的宿主回执和是否需要操作。安静的运行仍可能有存活进程。观察中断、阶段未记录或宿主检查未登记时，相应事实显示为未知。

用 `ato status TASK` 的 `host_check_progress` 核对 `current` 和 `last_settled`。同一 run 的第 2 轮可能正在验证，同时第 1 轮回执仍是 `failed`。用 `ato project evidence TASK --section checks --check-id CHECK` 查询指定登记。结束通知指出仍待人工签收的项数，签收入口沿用 `ato accept`。

## 验收来源

`ato status` 和 API 的 `criterion_evidence`、工作台的验收详情显示 `provenance`。来源的标记方式如下。

- 提交时可在 criterion 填入 `"source": "task_contract"`。用 `ato project evidence TASK --section spec` 按摘要核对冻结合同中的授权和验收项。DAG 成员的引用带父定义摘要，指定该成员可定位相应合同。未记录来源的历史 criterion 显示 `unknown`。
- 对现有 criterion 补交材料时，`ato input-add TASK --request-id KEY --text TEXT --source-ref JSON` 接受下方的引用。同一接口支持 `--supersedes-input-id` 和 `--withdraw-input-id`。用 `ato input-list TASK` 按 `input_id` 和修订号定位原文。有权读取其依据的调用者可以区分有效、已替代、已撤回和过时的合同版本。权限不足时隐藏材料定位信息。
- Worker 的结构化结果可在 `acceptance_suggestions` 中列出现有 criterion ID。建议附录在对应的 worker 回执上。用 `ato project evidence TASK --section trace --run-id RUN --event-id EVENT` 定位该回执。验收结果仍来自既有宿主检查和人工签收。

例如为 `race` 补交用户材料时，使用实际任务 ID、可见冻结合同 SHA-256 和 `--text` 原始 UTF-8 字节的 SHA-256。

```json
{
  "version": 1,
  "system": "ato",
  "project": "<task_id>",
  "scope": "acceptance",
  "locator": "race",
  "checksum": "<spec_sha256>",
  "applicability": "criterion",
  "witness": "task_input",
  "excerpt_sha256": "<text_sha256>"
}
```

`covered_by_check` 表示该有效材料修订已纳入这项宿主证据绑定的输入前缀。验收详情同时保留检查事件、run 和产物的关联。材料修订、建议以及来源标记均不改变冻结命令或 DAG 验收门槛。

## 配额恢复

本机独立任务可以在冻结的 `worker_contract` 设置 `"quota_recovery": true`，并显式选择 Codex `app_server` 和 `agent.model`。支持的 app-server 在发出 turn 前返回用户、账户、模型和普通用量许可。结构化长配额耗尽才会产生 `quota.earliest_resume_at`。普通短限流继续使用现有重试；批处理诊断和执行结果未知的失败保留人工处置。

```sh
ato status TASK
ato system quota-grant TASK BLOCKED_RUN
ato system quota-revoke TASK BLOCKED_RUN
ato system parent-scheduler
```

`quota-grant` 由本机操作员授权该次配额事件。已有调度进程通常每 5 秒查询到期等待；同一 `ATO_HOME` 有调度进程时沿用该进程。Observer 继续只观察和投递。授权前和撤回后保持等待人工处置。授权生效时，`quota.authorization` 和 `quota.recovery` 显示授权及执行状态，`resumed_run_id` 指向自动准备的新 run。

准备新 run 前检查原 run 结算、未执行回执、冻结合同、输入、STOP 和授权。系统重启可接续持久等待或尚未发起的启动。已预留的启动通过原 launcher 对账。启动预留之前可撤权，之后使用 `ato stop` 控制任务。账户和模型再次核对、且服务端确认普通用量恢复后才发送 turn。旧版 app-server 如果缺少身份或普通用量许可读数，则保留人工处置。碰到未知结果时保留对账证据，避免再次自动发起。

## 合成本机编排基准

```sh
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -run '^TestOrchestrationComparison$' -v
```

2026-12-02 在 Darwin arm64、Go 1.27.4 上运行，测试输出含每个组合的 `ATO_COMPARISON` JSON。

| 场景 | 配置 | 成功/试验 | 墙钟 ms | 检查调用 | 重复调用 | 失败调用 | Reviewer 调用 | 人工介入 |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| 单次交付 | 单 worker | 1/1 | 1532 | 1 | 0 | 0 | 0 | 0 |
| 单次交付 | DAG | 1/1 | 4465 | 2 | 1 | 0 | 0 | 0 |
| 单次交付 | worker + reviewer | 1/1 | 1640 | 1 | 0 | 0 | 1 | 0 |
| 首验失败后修复 | 单 worker | 1/1 | 2326 | 2 | 1 | 1 | 0 | 0 |
| 首验失败后修复 | DAG | 1/1 | 6385 | 3 | 2 | 1 | 0 | 0 |
| 首验失败后修复 | worker + reviewer | 1/1 | 3199 | 2 | 1 | 1 | 1 | 0 |
| 两项汇总验收 | 单 worker | 1/1 | 1172 | 1 | 0 | 0 | 0 | 0 |
| 两项汇总验收 | DAG | 1/1 | 6441 | 3 | 0 | 0 | 0 | 0 |
| 两项汇总验收 | worker + reviewer | 1/1 | 1690 | 1 | 0 | 0 | 1 | 0 |

每个组合运行一次，同一场景的最终宿主命令和通过条件一致。墙钟从夹具准备完毕、开始执行到顶层状态结算，包含 Git 工作树、宿主验证和引擎开销。DAG 由夹具直接推进调度 tick，汇总场景允许两条子分支并发。重复调用按一次试验内完全相同的 argv 计数，跨轮次和子项与最终复验均计入。两项汇总的子项谓词与最终合取谓词 argv 不同。人工介入来自成员执行账本的输入、回答、签收、恢复、停止和对账事件。夹具启动和自动审查不计入。

两项汇总在单 worker 配置中由同一 worker 交付两项，故独立子产物和子项检查的作用无法横比。DAG 的一项场景仍会真实执行子项及最终验收。Worker 和 reviewer 行为为确定性模拟，未测付费模型质量、成本、生产队列和网络延迟。

## 定向复现

```sh
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race -run '^(TestProgressNotice.*|TestAcceptanceSourceProvenance|TestWorkflowAcceptanceDetailUsesBoundHostChecks|TestParentRequirementCoverage|TestParentSummaryAcrossStatusAndTaskSurface|TestQuotaRecoveryScheduler|TestAppServerQuotaEvidence|TestRetryLegacyAdvisoryRowsUpgradeWithoutGrantingCompletion|TestRunEnvironment)$' -v
```

通知测试走真实 SQLite outbox 和 observer 投递路径，队列收件端使用合成回执。配额测试用受控时钟、合成 app-server 和本机状态账本，可重放到点前、重启、竞争、撤权、STOP、材料变化和未知结果。配额字段还用本机 app-server 离线生成的 JSON Schema 核对。真实账号和真实配额服务未参与测试。该次 worker 沙箱允许 Unix socket 与回环网络，禁止 PostgreSQL 所需的 System V 共享内存。独立宿主负责全量静态检查与 race/Git 回归。
