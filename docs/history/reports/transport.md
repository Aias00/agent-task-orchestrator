# Transport 交付报告

任务 `task-70732cf6981e5b56940c3be1c87d8c47`，attempt 1。源码基线 `7e9e1f8`，计划基线 `d7b71a2`。

## Ports R1 重建（本次输入）

上游 ports R1 触发 transport 恢复：历史产物 `0af7fdecb9298d8ec14f60c3c501a376b3407898`；本轮按 input revision 2 从组合参考提交 `fb1de624152626d00358263c1da091bf1ab6bc94`（`ato/go-interface-r23-20261129`）经 `git archive` 导入所辖四路径，未从零重写、未改 `ports/`/`go.mod`/`go.sum`、无 Git 元数据写入。

静态对照当前 `internal/ports`（worktree HEAD `c3275df`）结果：

| 检查项 | 结论 |
| --- | --- |
| `TaskCommands` / `TaskQueries` / `ServiceHealth` / `Authorizer` / `ContractCodec` / `RequestJournal` / `NodeRPC` | gateway/backend、node.Handler 引用与现型一致 |
| `Operation` 常量与 `catalog.LocalOperations` | 28 个本地矩阵操作名匹配 |
| `Caller`/`Origin`/`Authority`/`Scope`/`ErrorCode`/`APIError`/`EnvelopeVersion` | envelope、auth、gateway 引用存在且无更名 |
| `SubmitRequest`/`DrainRequest`/`EvidenceRequest` 等 DTO | dispatch 分支字段与 application.go 定义一致 |

未发现需在本 lane 修改 transport 源码以适配 ports R1；`RequestJournal.Begin/Finish` 仍仅在 Backend 结构体占位，行为接线仍属 surface/integration。

## 根因与范围

Python v2.4.0 将 CLI/REST/MCP/节点 RPC 行为分布在 `ato/cli.py`、`ato/server/{http,mcp,service}.py`、`ato/cluster/{transport,node,entrypoints}.py` 与共享 `task_arguments.OPERATIONS`。Go 需在单一模块内保留同一操作目录、envelope v1、退出码 2/3/4/5、Bearer/Host/Origin 边界，以及 MCP 按 principal 固定身份（禁止会话串用）。transport 仅经 `internal/ports` 调用应用，不写 SQL。

## 实现证据（所辖目录）

| 路径 | 职责 |
| --- | --- |
| `internal/transport/catalog` | 本地+集群 HTTP 路由、125 操作子集的操作元数据、mutation 集 |
| `internal/transport/envelope` | envelope v1、HTTP 状态、CLI 退出类、默认错误文案（对齐 `ato/spec.py` ERRORS） |
| `internal/transport/validate` | 共享浅层参数校验、严格 JSON 对象解析（重复键拒绝、非有限数拒绝） |
| `internal/transport/auth` | 配置 principal、Bearer、Host/Origin、请求边界 |
| `internal/transport/gateway` | 操作 → `ports.TaskCommands` / `TaskQueries` / `ServiceHealth` / `Authorizer` 分发；未注入后端返回 `INTERNAL_ERROR` 而非空成功 |
| `internal/transport/http` | REST 路由解析、Idempotency-Key、GET query 唯一性、submit/resume 202、/health 与 /api/v1/openapi.json |
| `internal/transport/mcpbridge` | 官方 `github.com/modelcontextprotocol/go-sdk`：按 principal 独立 Server、Streamable HTTP stateless JSON、stdio；`tools/call` 输出结构化 envelope |
| `internal/transport/cli` | 主命令子集（run/list/status/…/project/system/serve/mcp）、JSON stdout、MCP 模式 stderr |
| `internal/transport/node` | 节点 wire v1 `POST /node/v1/rpc`、protocol/cluster/node 身份核对、客户端 Call |
| `cmd/ato/main.go` | 入口；`gateway.Backend` 待 integration 注入 |
| `testdata/compat/transport/` | C02/C03/C16/节点协议未运行用例与示例 server 配置 |

## 接口需求（对其它 lane）

| 依赖 | 需求 |
| --- | --- |
| `internal/ports.TaskCommands` / `TaskQueries` | runtime/distributed 实现全部矩阵操作；transport 已映射本地任务面 28 个核心操作 |
| `ports.Authorizer` | 在鉴权后按操作核对 scope/repo/task；transport 已调用，nil 时跳过授权（仅开发期） |
| `ports.RequestJournal` | 网络 mutation 幂等：transport 已预留 mutation 键检查，journal 接线在 surface/integration |
| `ports.ContractCodec` | validate/submit 内联 spec 规范化；validate 路径已调用 `TaskQueries.Validate` |
| `ports.NodeRPC` | node handler 已接线 health/validate；apply/reconcile/evidence 等待 distributed/runtime |
| `core` lane | 完整 JSON schema 与 MCP tools/list 细粒度 inputSchema（当前 MCP 使用 object + gateway 校验） |
| `surface` lane | 完整 cobra 级 CLI 树（cluster/node/guest-test/agent 全量）、配置加载与 OpenAPI 完整 schema 生成 |

## 未运行用例

- `testdata/compat/transport/cases.json`：REST 401/403、CLI USAGE、trace limit、MCP 会话/principal、节点 protocol/identity。
- `internal/transport/envelope/envelope_test.go`：HTTP/exit 映射烟雾（未执行）。
- 矩阵余下 cluster CLI、`ato cluster *`、`ato node serve`、完整 guest-test 透传、scheduler 入口：待在 surface/integration 补命令表后挂接同一 gateway。
- C02–C16 差分行为、Streamable HTTP 与 Python 并排、journal 重放：禁止在本次 worker 运行。

## 剩余项与风险

1. **DI 未接**：`cmd/ato` 默认空 `gateway.Backend`；真实调用返回 “Backend … is not wired”，符合禁止伪造成功要求。
2. **CLI 覆盖**：当前为可扩展骨架，未完整复刻 `build_parser()` 全树（cluster/node/guest-test/observer 等）；路由与 gateway 已固定，扩展为解析层工作。
3. **MCP schema**：发现层 inputSchema 为占位 object；历史 submit 重放路径不经 tools/list 预校验（与 Python 一致），完整 JSON Schema 依赖 core 生成器。
4. **Node RPC**：除 health/validate 外操作显式 `UNSUPPORTED_CAPABILITY`，等待 NodeRPC 全实现。
5. **Idempotency**：Begin/Finish journal 事务未在 gateway 内闭合，需 reliability/storage 与 surface 联调。
6. **行为未验证**：未编译/测试/构建；缺陷仅在静态交付与上游端口类型上对齐。

## 静态交付说明

本轮仅交付所辖源码、夹具与本报告。测试、构建与真实 provider 验证待用户通知后按统一计划 C01–C18 执行。