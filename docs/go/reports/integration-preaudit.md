# Go 并行集成提前审查（Integration Pre-Audit）

| 字段 | 值 |
| --- | --- |
| 审查任务 | `task-b27f0df0a89944aa9cbae72e5b2a4827` (attempt 1) |
| 固定基线 | `d8856fe12844ffb71b958c79e284d3ae7a6660ff` |
| 基线性质 | 主控停止 integration worker 后保全的 WIP（13 项静态产物 + 59 文件未完成集成）；**非**验收通过版本 |
| 方法 | 只读源码/文档、`git diff` 静态对照；**未**编译、测试、构建、vet、真实 provider/DB |
| 对照 | Python v2.4.0 (`7e9e1f8`)、`docs/go/operation-matrix.json`（125 条）、lane 报告 manifest-admission / reliability / observer / interface-r2 / interface-r3 / surface / distributed |
| 交付范围 | 本文件 + `integration-preaudit-findings.json`；不修改 `internal/` 与其它路径 |

本审查**不替代** audit `task-0cf5195bd1cd55fea21d8490f6447408` 的最终独立 Cursor 审阅，**不作 accept/通过** 结论。

## 覆盖范围与限制

### 已静态覆盖

- **共享契约**：`internal/ports/*`、`docs/go/contracts.md`、`docs/go/operation-matrix.json` 字段与 owner 标注。
- **Surface / 装配**：`cmd/ato/main.go`、`internal/transport/host/bootstrap.go`、`gateway`、`cli`（local/cluster/node/system）、`http` 路由与 MCP 桥。
- **Runtime / 依赖准入**：`internal/runtime/dependency.go`、`material.go`、`evidence.go`；`internal/storage/sqlite/child_manifest.go`；`internal/parent/local.go`。
- **集群 / 节点**：`internal/cluster/{service,queries,scheduler,wiring,rpc}.go`；`internal/transport/node/*`；`host.BindNode`、`RuntimeHost.SyncLive`/`GrantLiveInput`。
- **Observer**：`internal/transport/host/observer.go`、`internal/observer/*` 与 `serve` 路径。
- **受理报告只读核对**：已知项是否在 WIP 中有对应实现或仍缺接线（见下表）。

### 未覆盖（故意或无权）

- 其它活动 integration 工作树中的进行中 diff。
- 全部 125 条 matrix 行与 Python 入口的逐行手工对读（仅抽检 + 装配路径追溯）。
- 行为时序、崩溃窗口、真实 PG/SQLite 文件、provider 可执行文件探测。
- 发行脚本、未执行用例、`go test` / `run_tests.py`（父任务/integration 职责）。

## 已知 lane 报告登记状态

| 报告 | 基线提交（报告内） | WIP 中是否可见实现 | 仍需最终 audit 重核 |
| --- | --- | --- | --- |
| manifest-admission | `b361732` 补丁描述 | **是**：`CreateChildTask` / `VerifyChildManifest` / `dependencyEvidence` 代次过滤 | **是**：事务原子性、cluster 多库装配、历史 unknown |
| reliability | `b361732` | **部分闭合**：`ReadExecutionEvidence` 已接入 `LocalQueries` status/trace/evidence；节点 grant 经 `RuntimeHost` | **是**：集群 status 合流、PG 父镜像路径 |
| observer | `84b9e9d5` | **是**：`ServeObserver` 装配；节点角色 `NodeAuthority` | **是**：队列 sender 门槛、revision CAS、历史迁移 |
| interface-r2 | R2 固定产物 | **是**：ports/sqlite 事务与 runtime 调用链在 WIP 共存 | **是**：集成装配与行为用例 |
| interface-r3 | R3 存储/父启动围栏 | **是**：`parent_launch`、PG 围栏、`BindNode` 签名 | **是**：wire v1 互通、scheduler 实机 |
| surface | `ec85d42` 描述 | **是**：`Bootstrap` 非空 `gateway.Backend`；与报告「空 gateway」**不一致**（WIP 已前进） | **是**：PG 控制面、父 CLI 子树完整性 |

## 对照结论摘要

### 已接线（相对 lane 报告的新进展）

1. **Local status/trace/evidence → `runtime.ReadExecutionEvidence`**：`internal/transport/host/local_queries.go` 在活跃 run 上投影 inputs/handoff（reliability 报告所列缺口在 **本机查询路径** 已闭合）。
2. **子任务 dependency manifest 准入**：`sqlite.child_manifest` 写入 `producer: parent_admission` + generation；`runtime.dependencyEvidence` 按当前代次选择；`parent.LocalBackend.prepare` 调用 `CreateChildTask`/`VerifyChildManifest`。
3. **节点 live grant**：`RuntimeHost.syncGrant` → `sqlite.Local.GrantLiveInput`（App Server + 节点 epoch/version）。
4. **父完成通知 outbox**：`bootstrap` 将 `store` 作为 `CompletionOutbox` 传入 `NewLocalEngine`。
5. **Node v2 RPC + 可选 v1**：`ato node serve` 默认挂载 `/node/v2/rpc`；`--node-v1` 时挂载 `/node/v1/rpc` 并注入 `BoundNodeCommand`。

### 仍缺或存在真实调用缺口（详见 JSON）

- **集群 `Status` 合流丢弃节点 execution 投影**（inputs/handoff/run），仅合并 checks/review（高优先级接线缺口）。
- **父成员 status 仅用 PG checkpoint 的 `ch.Input`**，未与节点 `ReadExecutionEvidence` 对齐。
- **`docs/go/operation-matrix.json` 全部 125 条仍为 `implementation: planned`**，与 WIP 实际接线状态脱节。
- **`Bootstrap` 在缺少 `ato.db` 时直接失败**，与 gateway 注释「保持 unimplemented」不一致。
- **Node wire v1/v2 混部**：Python 调度默认 v1；Go 默认 v2；`CheckNodeProtocol` 对 `protocol: 0` 仍放行。
- **Cluster `Service` 对 Recheck/Cleanup/Ask/SetReviewer 硬拒绝**（本机 `application.Local` 有 Recheck；集群路径未转发）。
- **Observer 父通知仅在 `LocalAuthority`**；执行节点上 by design 不发送父完成 witness（与 observer 报告一致，但混部需注意）。
- **无 `codex_queue_bin` 时无 `NoticeSender`**，completion 类通知保持 pending。

### 待验证猜测（非阻断，需编译/行为）

- 集群 `Evidence` 代理链在 section=execution 时是否与 Python 一样始终落到节点权威。
- v1 `legacyEvidence` 对父/子 selector 的限制是否在混合客户端下造成 silent 能力缩水。
- `presentation` 对集群父 status 的 UP-01 字段是否在缺 execution 投影时误报「可解释」。

## 操作矩阵（operation-matrix）抽检

- 文件共 **125** 条操作/效果行；静态检索 **0** 条 `implementation: wired`；**125** 条 `implementation: planned`；**125** 条 `validation: not_run`。
- Transport 层 `catalog.LocalOperations` 与 matrix 中 local+cluster task surface **名称对齐**；实际 DI 在 local 路径经 `host.Bootstrap` 注入，cluster 路径经 `cli/cluster.go` `NewController` 注入。
- **矩阵状态未随 integration WIP 更新**，最终 audit 需要求 integration/closure 批量刷新或自动化对账。

## 建议 integration 优先序（不含发行/测试）

1. 修复 `cluster.Service.Status` 对节点 `StatusView` 的 execution 字段合并（inputs/handoff/run/activity）。
2. 父成员 status：在 PG checkpoint 与节点 RPC 证据之间定义单一权威顺序（与 Python `workflow_service` 只读合成一致）。
3. 刷新 `operation-matrix.json` 的 implementation 字段（至少对已接线 op 标 `wired` 或 `partial`）。
4. 明确混部策略：v1 路由默认/协商、`CheckNodeProtocol` 对 legacy Python 节点的判定。
5. Cluster 维护类操作（recheck 等）与 Python 能力表对读后决定：拒绝 vs 节点 RPC 转发。

## 声明

本交付仅证明在固定 WIP 提交上的**静态只读**审查范围；**不能**证明编译通过、运行时正确或与 Python 行为等价。无发现问题亦不代表完整验收。