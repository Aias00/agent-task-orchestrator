# Presentation 交付报告

任务 `task-fb2044c804855e8cb7c4c67e9639bd6c`，attempt 1，control_epoch 2。源码基线 `7e9e1f8`，计划基线 `d7b71a2`；presentation 源码自固定 commit `0e9d3daf` 经 `git archive` 导入并对当前 worktree 冻结 ports（`internal/task.Explain`、`ports.StatusView`/`DoctorReport`/`AgentBinding`）接线，未改 go.mod/ports 定义。

## 根因与范围

Python v2.4.0 将 `task_status.explain`、`projections.py` 与 `executor.task_status_view` 分散在 CLI/REST/MCP/节点读路径。统一实施计划要求 UP-01 单一 phase/reason/actions 派生、UP-07A 只读验收来源与 shadow 计划、UP-08A 能力 declared/diagnosed/verified 分层，且 trace/usage/incidents/reviews/inbox/parent/final 公有投影绑定同一权威。Go 侧 core 已提供 `internal/task.Explain` 与证据适用性；本 lane 交付 `internal/presentation` 共享装配，并在 transport gateway 查询路径上可选投影（`Backend.Projector`）。

## 实现证据

| 路径 | 职责 |
| --- | --- |
| `internal/presentation/projector.go` | 共享 Projector 与 ProgressMeta |
| `internal/presentation/progress.go` | UP-01 `progress` 文档（version/phase/reason_code/activity/work_change/next_actions/dependency_details） |
| `internal/presentation/status.go` | `StatusView` → 历史字段 + `progress` + `explanation` 兼容层 |
| `internal/presentation/verify.go` | UP-07A `criterion_evidence` 与 `verification_plan`（shadow 模式默认开启） |
| `internal/presentation/capability.go` | UP-08A `CapabilityBundle` / `NodeObservation` |
| `internal/presentation/surfaces.go` | list/inbox/trace/diff/input/reviews/evidence/binding 投影 |
| `internal/presentation/parent.go` | 父/子 `ParentSnapshot`、协作 `ReceiptsPage` |
| `internal/transport/gateway/present.go` | 查询操作统一 present* 分支 |
| `internal/transport/gateway/backend.go` | 注入 `*presentation.Projector` |
| `internal/transport/gateway/call.go` | list/status/trace/diff/reviews/evidence/inbox/receipts/input/nodes/binding 接线 |
| `internal/transport/catalog/catalog.go` | 补齐 `OpBinding` 元数据 |
| `cmd/ato/main.go` | 注明 integration 注入 Projector |
| `testdata/compat/presentation/` | A01/A11/A15 未运行用例与夹具 JSON |
| `internal/presentation/presentation_test.go` | 进度/验收/能力分层烟雾（未执行） |

## 接口需求（对其它 lane）

| 依赖 | 需求 |
| --- | --- |
| `runtime` / `distributed` | 实现 `ports.TaskQueries`，在 `StatusView.Execution` 与 `Document` 填入 observer 事实、`blocked_by`、认证见证与 work_change |
| `providers` | 经 `ports.DoctorReport` / `NodeObservation.Capabilities` 提供诊断与见证行，无读路径 provider 探测 |
| `surface` / `integration` | `gateway.Backend{Projector: presentation.New(), Queries: …}` 全量 DI；默认 nil 时仍返回 ports DTO |
| `reliability` | check binding 与 `verification_dispatch` detail 写入后由 Queries 喂给 `CriterionEvidence` |
| `observer` | usage/incidents 经 `EvidenceSection` 进入 `EvidenceView.Document`，presentation 只标记 `projection=sanitized` |

## 未运行用例

- `testdata/compat/presentation/cases.json`：A01 同源 progress、依赖 detail、A11 shadow 计划、A15 能力三层、inbox 行字段、父快照复用 status。
- `internal/presentation/presentation_test.go`：依赖等待、shadow 计划、能力 bundle。
- 行为矩阵 A01–A18 中 presentation owner 操作：待用户授权后与 Python v2.4.0 并排验收。
- 本次 worker **未**执行 go test/build/vet。

## 剩余项与风险

1. **DI 默认关闭投影**：`Projector` 为 nil 时 gateway 透传 ports 结构体，JSON 形态与 Python 仍有差异，需 integration 默认启用 `presentation.New()`。
2. **StatusFacts 完整性**：`factsFromView` 依赖上游填充 run/stage/review/criteria；未填充时 Explain 退化为保守 unknown/operator，与线上一致但不代表运行时数据已接通。
3. **work_change / usage / incidents**：仅保留占位与 evidence 路由；完整 worktree 摘要与 `runtime_usage` 夹具待 capabilities/observer lane 供数。
4. **UP-07B 闭合复用**：仅 shadow/read-only；无跳过执行路径。
5. **UP-09 action_items**：未在本 lane 实现聚合 operation。
6. **行为未验证**：静态交付不证明编译正确或可替换 v2.4.0。

## 静态交付说明

本轮仅交付所辖源码、夹具与本报告。测试、构建与真实 provider 验证待用户通知后按统一计划 C01–C18 执行。Git 集成由 ATO 宿主处理，worker 未提交。