# ATO 业务逻辑瘦身实施报告

Historical design or implementation record. The current execution contract is described in the [Observer execution policy](../../observer-execution-policy.md).

基线为 `9abd60cb58115c05e51e1400858ce8cd96c82d3f`。本轮完成源码重构和隔离回归测试源码，运行验证待用户通知。已核对近期的任务预检与结算、adapter 沙箱与审阅证据、集群 fencing 与父任务控制加固（`1a630e9`、`d8c047a`、`cb189f4`）。[历史瘦身报告](code-slimming.md)继续对应其原始基线。

## 原维护点与当前实现

| 范围 | 原维护点 | 当前实现 |
| --- | --- | --- |
| Standalone 写操作 | CLI `dispatch` 与本地 REST/MCP `Service.call` 各自准备提交和四类控制，部分 CLI 写操作递归调用 `dispatch`。人工验收的预检与落盘各自核对产物和附件。 | `ato/local_application.py` 共享提交预检、控制预检与实际调用。原 SQLite 请求日志移至 `ato/request_journal.py`，共享参数摘要的封装。 `product.validate_acceptance` 同时用于预检和写入时复核。 |
| 父子任务 | 本地与集群已共享目标选择和部分投影，各自准备控制参数、分派 evidence section 和计算分页回执。 | `workflows/interfaces.py` 在原目标选择基础上共享控制参数、验收字段、inbox 目标、evidence 路由、未准备的执行证据与父任务摘要。`projections.py` 共享已选条目的分页回执。 |
| 审阅有效性 | executor 的 checks-only 路径和 `LocalBackend.require_pass` 各自检查旧审批。初次执行与 recheck 重复落审阅事件和单 reviewer 收据。 | `joint_review.approval_blocker` 统一使用当前产物 ID、有效配置摘要、审阅 Run 结果和完整的审批证据。父任务发布前用 `product.product_id` 获取指纹。`executor._record_review_result` 共享新审阅的收据和事件写入。 |
| 任务契约 | 发现 schema 从 HTTP 配置取名称正则，核心提交契约和父子 normalization 再依赖 server schema。多处写入相同的字段范围。 | `spec.py` 提供核心限值、默认值和显式 deadline 校验。`task_contract.py` 提供 nested discovery schema，`task_arguments.py` 管理通用操作和浅层参数检查。CLI 和集群可直接用核心契约。 |
| Adapter | Codex、Claude、Pi 各自构造同形的已验证 worker 结果和脱敏进程错误，Cursor 也重复构造 STOP/timeout。Codex、AGY、Claude 重复校验 reviewer 收据并构造结果。 | `adapters/base.py` 共享四个小函数。调用位置保留各 provider 的错误优先级以及读取、校验、脱敏和记录顺序。 |

## 保留的行为差异

- CLI 保留文件读取、前台运行、注入 runner、根路径视图和人工验收后的任务状态。无 key 的 standalone CLI 控制直接调用 effect，使用 key 时由 `@local` 命名空间记录。REST/MCP 在请求日志查找前认证授权和核对仓库绑定，使用原有 alias、请求上限、环境清理和回执。完成回放使用原结果。冲突与未决继续分别返回 `IDEMPOTENCY_CONFLICT` 和 `REQUEST_UNRESOLVED`。读取提交文件和核对仓库仍按原 CLI 入口顺序进行。
- 本地父任务的 resume、accept 和 resolve 在 OS 锁下准备，经请求日志后提交状态。answer 在锁下核对问询和 epoch。STOP 在等待锁和清理前持久化。集群仍在 PostgreSQL 中入队并冻结 epoch、generation、run 和输入摘要。集群列表分批扫描已授权身份，现有完整子任务视图继续保留。本地列表使用精简字段。集群 inbox 可同时返回问询和不可用节点，远程检查历史仍可返回 `remote_error`。节点命令日志、容量、bundle 复用和产物绑定路径沿用既有实现。
- checks-only 可使用同一产物和同一配置的已完成审阅。单 reviewer 失败原因沿用 recheck 的区分，父任务发布入口统一报告 `CHECKS_REQUIRED`。新审阅继续按执行阶段落盘，panel 结算仍在事务中校验 owner、STOP、receipt 完整性与 revision。ACP 清理、worktree mutation tripwire 和 recheck 的 `expected_revision` 检查沿用原路径。
- JSON Schema 的字符串上限以字符计，规范化按原规则约束 UTF-8 字节、Git 对象、路径、权限及唯一 ID。普通 CLI/REST 默认 timeout、MCP 新请求的显式 timeout、父子各入口的显式 timeout 仍在各自的 admission 阶段生效。历史 replay 先于新请求校验。
- Cursor 在已有解析、泄露检查和日志抑制流程内使用 worker 断点结果构造，保留自己的 payload 和诊断。ACP 收据涉及桥接状态和清理，仍由 ACP 自己解码。各厂商继续负责 argv、流协议、会话恢复、认证诊断和日志策略。Codex 内置沙箱与其他 provider 外层沙箱各自保留。

## 同口径源码规模

统计基线的 Git 文件和本次交付的 `ato/` 内所有 `.py`、`.mjs` 和 `.js` 文本。物理行数包含空行与注释，排除包数据、文档、测试和脚本。

| 范围 | 基线文件 / 行 | 交付文件 / 行 | 行差 |
| --- | ---: | ---: | ---: |
| `ato/` 顶层 | 20 / 6,708 | 23 / 7,186 | +478 |
| `adapters/` | 11 / 2,284 | 11 / 2,274 | −10 |
| `cluster/` | 17 / 2,963 | 17 / 2,944 | −19 |
| `server/` | 8 / 1,088 | 6 / 717 | −371 |
| `workflows/` | 10 / 1,955 | 10 / 1,972 | +17 |
| **合计** | **66 / 14,998** | **67 / 15,093** | **+95** |

净增来自共享限值的命名、服务入口和投影函数。行数含原 server 契约和 journal 的迁移，收益以共同规则的维护点收拢衡量。

## 风险与待验证项

- 审阅状态的原有展示与准入存在一处差异。普通 panel 的 `approval_usable` 在产物和 Run 匹配时沿用已保存的聚合与配置。底层成员收据异常时，checks-only 和父任务产物发布仍会因重建失败而拒绝。展示行为留待独立处理。
- 新测试源码覆盖 CLI 与 API 的 key 隔离、STOP 副作用后丢失响应、跨入口回放与冲突、仓库授权先于回放、无 key 的前台 runner 注入、父任务控制权限、远程证据路由和 inbox 部分不可用、旧 Run 结果及缺失 panel 成员的审批拒绝。服务器、副作用故障恢复和远程 runtime 的实际表现仍待运行核对。
- 本轮只做静态源码审查、Python AST 解析与相对冻结基线的 Git 差异格式检查。历史 schema 与证据格式沿用原实现。本轮未执行单测、集成测试、冒烟、构建、真实 provider 或部署。

用户通知后，以临时 `ATO_HOME`、`CODEX_HOME` 与合成 fixtures 运行以下命令。Server 套件需要现成的可选依赖，集群套件使用脚本创建的临时 PostgreSQL 实例。

```sh
python3.12 scripts/run_tests.py
python3.12 scripts/run_tests.py --server
python3.12 scripts/run_cluster_tests.py
python3.12 scripts/check_server_transport.py
```
