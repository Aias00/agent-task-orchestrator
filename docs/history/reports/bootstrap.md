# Bootstrap 交付报告

任务 `task-6710c10d23545548a7da0f2b78c47b0d`。源码 `7e9e1f8`，实施计划 `d7b71a2`。

## 迁移根因与冻结决定

现有行为分布在共同操作目录、分角色入口、SQLite/PG/节点 journal、Git 和 provider。单独照公开文档重写会遗漏授权、持久边界和旧重放。逐一读取了 Python CLI/REST/MCP/node 入口、业务封装、运行阶段、存储 DDL 和 adapter 实际调用，以 v2.4.0 现有实现承接基础 trace 分页、五类 outbox 和完整验收 argv。Go 采用 1.27.4、标准库 CLI/HTTP、官方 MCP SDK 和固定 SQLite/pgx/unix 版本。远程与本机 idempotency namespace 及受信任时间各按其来源处理。

## 文件与接线责任

| 产物 | 已冻结内容与消费方 |
| --- | --- |
| `go.mod`、`go.sum`、`docs/go/dependencies.md` | 模块与版本、校验、许可、SQLite/PG/SDK 适用边界。platform、storage、transport 消费固定依赖。 |
| `internal/ports/types.go`、`contract.go`、`application.go` | 版本与稳定错误、缺省/null 与未知、codec 及任务操作。core 提供严格与历史 codec，transport 提供 shallow 输入与协议映射，runtime/distributed 为同一任务接口提供后端。 |
| `internal/ports/storage.go`、`execution.go` | 请求与 run 事务、独立 launcher、STOP/PID、输入和使用量。storage 实现事务，platform 实现进程，runtime/reliability 负责启动、围栏和原收据。 |
| `internal/ports/{provider,proof,observer}.go` | 结构化 worker/review、证据行引用、独立宿主 checks、Git CAS、outbox claim/begin/finish。providers/platform/observer 实现对应接口，presentation 只读解释。 |
| `internal/ports/{parent,node}.go` | DAG/placement/generation、父收据、PG lease 与节点命令、bundle wire v1。distributed/storage 负责落地，节点与传输绑定同一逻辑 ID。 |
| `docs/go/contracts.md`、`docs/go/operation-matrix.json` | 状态、权限、adapter、摘要契约及 125 条操作和内部效果。每行有源码引用、Go 目标、owner、planned/not_run。 |
| `testdata/compat/contracts/` | C01 合成 canonical/拒绝/摘要输入预期字节、Python 源码 oracle 和维护说明。 |

本子任务范围止于 bootstrap 接口、DTO、矩阵和夹具。后续所需变更由各 lane 报出调用者、被调用者、并发围栏及受影响的历史契约，由 integration 统一修改锁定文件与矩阵状态。MCP 默认未注册 tool 行为与 Python 应用层错误存在路径差异，transport 须核对 SDK middleware 接入和旧请求重放。SQLite/PG 与协议迁移的稳定性仍需拿到差分证据。

## 未运行用例

- C01 对照 Python/Go 的 canonical bytes、拒绝码和 SHA。已交付 Unicode 排序和控制字符、null/缺省、数组顺序、legacy timeout、指数/舍入、负零和大整数等向量。core 补真实规范化、历史请求回执与 PG JSONB 夹具。异常摘要必须阻断相关写入。
- C02/C03/C16 在隔离环境核对 CLI/REST/MCP/Node 输入、固定错误 envelope、repo/child/parent/node 越权、trace 跨任务 ID 间隙和同端口角色。专项包含工具发现与调用的授权一致性、畸形 stdio/HTTP 帧、无会话的 stateless HTTP 及旧 replay。
- C04–C11 对照 intent 后崩溃、启动后未回写、死进程与 PID 复用、请求断开、前后台 owner、原生 steer 丢 ACK、outbox 五类和历史 schema 回滚。所有未知效果保留原 ID 供对账。
- C12–C15 核对 host 验收的独立性和来源、STALE/产品漂移、readonly tripwire、Git CAS、parent/child/final 重建、PG 旧 epoch 拒绝和断连保留容量。
- C17/C18 待授权验证平台沙箱、原生 CLI/provider、guest-test、发行切换和回滚。UP-01/03/07A/08A 的接线在各相应 lane 完成并随上述组验证。统一计划其余升级只在后续清单跟踪。

## 当前 generation 的接口修订

工作树从计划基线开始。依赖锁、依赖说明、原操作矩阵及兼容向量从固定提交 `90281a05aac522efaee201e5ddc3f7babec1730f` 恢复。共享端口和契约来自 R2/R3 组合提交 `fb1de624152626d00358263c1da091bf1ab6bc94`。矩阵继续记录 `planned` / `not_run`，由最终整合更新。

- R1 保留 ACP 原生 `LaunchID` 与宿主进程见证、派发和 `WithACPAck` 围栏。交叉审阅的 `GroupFinish.Witness` 绑定宿主产品和预期任务 revision。历史任务保留 timeout/reviewer 来源，检查诊断保留 `returncode` 和 `RawDiagnostic`。
- R2 纳入启动意图与原请求对账 DTO、`CheckSet` 的派发产品绑定，以及验证退出、原产品复查、工作树删除、本地发布的窄事务。调用方传入既有检查派发时负责结算。未知启动或发布回执沿原绑定对账。
- R3 的使用契约适用于下游装配。父历史索引包含终态，由查询层合并父任务及成员并在分页前授权。节点启动与输入前缀核对使用同一 PG 围栏。本地父启动在父库事务内核对 STOP、成员、epoch、代次、原 run 和 manifest。集中部署仍需接通并验证 Node wire 1 的任务 RPC 兼容路径。R3 的存储、调用方和报告由各自 lane 交付。
- 新接口行为验收待用户通知。合成场景包括 ACP launch/ACK 错配、历史诊断保真、失败检查与产品漂移、启动或 Git CAS 回执丢失、父历史分页、输入追加与 STOP 竞争、恢复后对新 run 处理 STOP，以及 Node wire 1 互通。

本次交付限于静态文件。ATO 宿主执行独立验收。测试、编译、构建、vet、兼容向量及真实 provider 验证均未运行。
