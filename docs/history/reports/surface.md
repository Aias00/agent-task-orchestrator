# 入口接线与操作文档交付

任务 `task-ab36907273265f0399a4f066a4fd29f9`，attempt 1。基线提交 `ec85d4231aac6400a73ced1d44c8c5f53c9e1e46`，计划依据 `docs/go-unified-implementation-plan.md`。

## 根因与本轮实现

原 `cmd/ato/main.go` 仅挂载空 `gateway.Backend`，transport 虽完整映射 `ports` 操作，但调用返回 `Backend … is not wired`。distributed/runtime 报告要求 surface 在 `host.Bootstrap` 中打开 `ATO_HOME`、注入 `application.Local`、`LocalQueries`、`presentation.Projector`，并在具备条件时装配 `cluster.BindNode` / `NewController` 与 `/node/v2/rpc`。

| 路径 | 职责 |
| --- | --- |
| `internal/transport/host/` | `ATO_HOME` 布局、`Bootstrap`、`LocalTrust` 授权、`LocalQueries` 读模型、`RuntimeHost`（`cluster.ExecutionHost` 适配）、子进程 `ServeInternalExecutor` |
| `cmd/ato/main.go` | 启动时 Bootstrap；内部 executor 早退；注入 `cli.Options{Gateway, Host}` |
| `internal/transport/cli/cluster.go` / `node.go` | `ato cluster *` / `ato node serve`；未满足 PG/绑定时显式 `CLUSTER_TASK_CONFIG_REQUIRED` |
| `internal/transport/http/server.go` | 可选挂载 `/node/v2/rpc`（与 Python v1 不互通） |
| `internal/presentation` | 既有 UP-01/07A/08A 投影；gateway 统一 `present*` |
| `docs/go/operator/` | CLI/MCP/集群/节点、human/recover/unknown、无时限说明 |

## 接线证据

- **命令与网关**：`application.Local` 实现 `TaskCommands`（含 journal 幂等 `perform`）；`LocalQueries` 补齐本地 `TaskQueries`/`ServiceHealth`；`gateway.Backend` 注入 `Authorizer`、`Journal`、`Projector`、`Codec`。
- **授权**：`LocalTrust` 按任务行核对 repo/task；网络 mutation 仍要求 `request_id`/`Idempotency-Key`（catalog.Mutations）。
- **解释透出**：`presentation.Projector` 在 status/list/evidence 路径统一输出 `progress`、`verification_plan`、`criterion_evidence`（UP-01/07A）；节点能力见证沿用 `capability.go`（UP-08A）。
- **分布式**：`RuntimeHost` 声明实现 `cluster.ExecutionHost` 供后续 `BindNode`；当前未自动 `BindNode`（缺 PG 镜像、bundle、`parent.LocalBackend` 全量组合）。

## 接口需求（integration / ports）

| 缺口 | 影响 |
| --- | --- |
| `internal/parent` 无 `ports.TaskCommands` 门面 | 父任务 spec 提交仍 `PARENT_TASK_CONTROL`；需 integration 注入 `Parent` 后端 |
| `cluster.NewController` + `ATO_PG_DSN` 打开 Store | `ato cluster serve` 与集群 REST/MCP 仍为配置门槛 |
| 完整 `BindNode` 依赖产物 | PG 父镜像、bundle、`CompletionOutbox`、`platform` 进程门、`runtime.Executor` |
| `ServeExecutor` 的 `RunExecutor` 注入 | 子进程可认领 run，但 worker/provider 链路由 runtime/integration 装配 |

## 未运行用例

- `testdata/compat/transport/surface_cases.json`：Bootstrap 缺失/存在、MCP principal、v2 节点路径、REST 幂等键。
- `testdata/compat/presentation/surface_wiring.json`：各面对齐 UP-01/07A/08A 字段。
- 既有 `transport/cases.json`、`presentation/cases.json`、cluster `distributed-cases.json` 仍待用户授权后执行。

## 剩余项

1. PostgreSQL cluster 控制面与 scheduler 驱动未在本 lane 闭合。
2. 父任务/full guest-test/observer CLI 子树仍待 integration 扩展 parser。
3. 未编译/未测试/未行为验收；缺陷风险累计至后续 C01–C18。

静态交付仅含源码、操作文档与用例清单。Git 集成由 ATO 宿主处理。