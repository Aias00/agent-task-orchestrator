# Go 工具链与依赖冻结

核对日期 2026-11-29。模块名为 `github.com/Aias00/agent-task-orchestrator`。采用 Go **1.27.4**，写入 `go.mod` 作为最低版本。发行和未来复测固定使用该补丁版。官方稳定下载元数据同时列出 1.27.4 和 1.26.11。Go 支持最近两个大版本系列，选择 1.27 系列作为本轮统一基线。宿主已有的 1.27.3 只用于读取版本和下载依赖。 [Go 下载元数据](https://go.dev/dl/?mode=json) · [Go 支持周期与发布历史](https://go.dev/doc/devel/release) · [Go 工具链选择规则](https://go.dev/doc/toolchain)

| 模块 | 版本与上游 tag 提交 | 上游 go 指令 | 许可与用途 |
| --- | --- | --- | --- |
| modernc.org/sqlite | v1.63.0 · `65d59984f4cd1416aad39e11a0d25c20e7f190b5` | 1.26.0 | BSD-3-Clause，SQLite C 上游 public domain。通过 database/sql 打开现有 SQLite 文件。源码载明目标平台使用 SQLite 3.54.1。 [源码及许可](https://gitlab.com/cznic/sqlite/-/tree/v1.63.0) · [固定版本文档](https://pkg.go.dev/modernc.org/sqlite@v1.63.0) · [SQLite 版权](https://sqlite.org/copyright.html) |
| github.com/jackc/pgx/v5 | v5.13.0 · `1e38d71d74e94fd3b35cbe5b3415109a870d5b91` | 1.25.0 | MIT。使用 pgx 和 pgxpool，采用参数化扩展协议，显式事务和连接池。 [发布](https://github.com/jackc/pgx/releases/tag/v5.13.0) · [许可](https://github.com/jackc/pgx/blob/v5.13.0/LICENSE) |
| github.com/modelcontextprotocol/go-sdk | v1.8.0 · `3f3b699b2b67e1ed033a63d6651671dab53c2d32` | 1.25.0 | 官方 SDK。该 tag 的 LICENSE 记载向 Apache-2.0 过渡，未获得重新授权同意的历史贡献仍为 MIT，文档贡献条款为 CC-BY-4.0（规范除外）。打包保留适用许可及上游声明。 [发布](https://github.com/modelcontextprotocol/go-sdk/releases/tag/v1.8.0) · [许可](https://github.com/modelcontextprotocol/go-sdk/blob/v1.8.0/LICENSE) |
| golang.org/x/sys | v0.50.0 · `00227f1d192842e243cba7763c1f9a1fcb1c4344` | 1.26.0 | BSD-3-Clause。使用 unix 系统调用，Darwin birth 证据仍需 libproc。 [源码及许可](https://go.googlesource.com/sys/+/refs/tags/v0.50.0/) |

模块及传递依赖通过 Go 公共模块代理下载，使用 Go checksum database 验证并写入 `go.sum`。 `go.mod` 列出直接依赖和静态核对的运行依赖，`go.sum` 还保留当前下载图中的上游依赖校验。具体导入集合在 integration 再复核。HTTP 用标准库 `net/http`，CLI 用标准库封装，保持完整命令树和重复选项拒绝。所有平台继续调用 Git CLI/plumbing。Darwin 如需 cgo 读取 libproc，发行物应声明系统链接。首批待验证的目标为 darwin/arm64、linux/amd64、linux/arm64。

## SQLite 与 PostgreSQL 接线

- SQLite 的固定版本源码有 URI per-connection pragmas 和 `_txlock` 支持。每条连接分别应用 foreign keys、busy 和同步设置，检查 write transaction 的 `user_version`，本地写对照 `BEGIN IMMEDIATE`，只读入口使用真正只读连接。WAL/FULL、JSON trigger、检查点/备份与旧文件读写仍需隔离验证，无法满足时由 integration 裁定候选。
- pgx 源码有 `TxOptions`、pool 和 context 化 Begin/Commit/Rollback。池的 Begin context 只封住启动事务，调用者明确结束事务。忠实保留数据库时钟、advisory/row lock 与原超时配置。提交状态不确定时对账原命令与输入发布记录。JSONB 的数字类型及词法兼容按历史摘要夹具核对。
- Git、Codex CLI、Claude CLI、Cursor CLI、Pi、DSH、AGY、Node/ACP bridge、Pi path guard、Darwin sandbox-exec、Linux Bubblewrap/AppArmor、macOS guest SSH 仍按对应 adapter/platform 能力使用。版本与路径由设置和本机诊断提供，将本地诊断与实际运行见证分开。

## MCP SDK 静态结论与待确认项

- 已见固定 tag 的 `mcp.StdioTransport`、`Server.Run`、`NewStreamableHTTPHandler`、`StreamableHTTPOptions.Stateless/JSONResponse/MaxRequestBodyBytes` 及初始化/协议协商代码。Python v2.4.0 的 `/mcp` 使用**每 principal 单独的 stateless JSON manager**。同端口 Go 应先对每个请求做 ATO 自身 Bearer、Host、Origin、body 限制，再选择对应 principal 的 SDK Server/handler。保留 stdio 显式 principal。SDK 默认 localhost 防护与 ATO 精确 allowlist 的组合需验证，含 UDS、指定 Host 和反向代理配置。 [SDK HTTP 源码](https://github.com/modelcontextprotocol/go-sdk/blob/v1.8.0/mcp/streamable.go) · [SDK stdio 源码](https://github.com/modelcontextprotocol/go-sdk/blob/v1.8.0/mcp/transport.go)
- `Server.AddTool`（方法）支持按 principal 注册 discovery schema，传给 handler 的参数是 `json.RawMessage`。底层 handler 可以同时构造文本、`StructuredContent` 和显式 `IsError`。用此入口把严格浅层验证和历史重放送到同一应用服务。避免通过泛型 AddTool 自动执行新规格 schema 验证。 [SDK server 源码](https://github.com/modelcontextprotocol/go-sdk/blob/v1.8.0/mcp/server.go) · [协议 DTO](https://github.com/modelcontextprotocol/go-sdk/blob/v1.8.0/mcp/protocol.go)
- SDK 的默认 server 查找对未注册的 tool 返回 JSON-RPC InvalidParams。基线则将工具名交给应用返回 ATO envelope。公开的 `Server.AddReceivingMiddleware` 可在 SDK 分发前接入同一应用调用，需核对 middleware 对 scope 过滤后的已知工具及未知工具的分支。其余待确认项包括缺失/non-object arguments、伪造或交叉 principal 的 session header、同协议版本初始化和 GET/DELETE，以及 stdio 外层重复键在 SDK 解析后的可见性。HTTP 已有 body 边界先做严格 JSON，再交给 SDK。角色绑定、历史重放或协议形状若无法由官方接口保持，应记录具体差异及受影响入口。 [SDK 分发及 middleware](https://github.com/modelcontextprotocol/go-sdk/blob/v1.8.0/mcp/server.go)
