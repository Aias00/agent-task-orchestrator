# Go generation 2 独立静态审查报告

| 字段 | 值 |
| --- | --- |
| 审查任务 | `task-0cf5195bd1cd55fea21d8490f6447408` (attempt 1, revision 4) |
| 父任务 | `task-33a6fcdc80a258b59ee67cd5d2bcf9af` generation 2 |
| 工作树 | 分支 `ato/task-bc33ad5d822b57b1b65b584365356998`，HEAD `e32696258d2f22f3b6786440809a0a6abe4d0bd4` |
| 权威范围 | `docs/go-unified-implementation-plan.md`、`docs/go-rearchitecture-plan.md`、`docs/reference-upgrade-plan.md` |
| 方法 | 只读 ~250 个 `.go` 文件、125 行 matrix、29 份 lane 报告、3 份固定辅助产物、用户输入材料 12 条；`git show` 未用于跨 worktree，读本树 HEAD |
| 禁止项遵守 | 未改 `internal/`、未运行 test/build/vet/go run/发行脚本、未写 `.git` |

**本报告不构成批准、accept、编译通过或行为等价结论。**

---

## 1. 审查范围与证据链

### 1.1 静态覆盖

- **契约与矩阵**：`internal/ports/*`、`docs/go/contracts.md`（若存在）、`docs/go/operation-matrix.json`（125 行：`113 implemented`、`12 partial`、`125 not_run`）。
- **入口与装配**：`cmd/ato/main.go`（`RunStandalone` 先于 `Bootstrap`）、`host/bootstrap.go`、`gateway`、`cli`/`http`/`mcpbridge`/`node`。
- **持久与围栏**：`sqlite/*`、`postgres/*`、`parent/*`、`cluster/*`、`runtime/*`、`observer/*`、`provider/acpx.go`。
- **呈现与升级路径**：`presentation/*`、`verification/*`、`packaging/go/*`、`internal/integrationtests/*`（未执行）。

### 1.2  deliberately 未覆盖

- Python 运行时逐行对读、实机 PG/SQLite、provider 二进制、网络时序、崩溃窗口、发行脚本执行输出。

### 1.3 用户输入义务核对

| 输入 | 核对结论 |
| --- | --- |
| Bootstrap R1 调用链 | 见 §4 |
| `orchestration-repair-backlog.md` @ `9f7b3f7` | OGO-01–07 **仅清单**，源码无对应实现 |
| R2/R3 @ `fb1de62` | 端口与夹具在本树；装配见 §5 |
| Observer @ `3b341ee` | 已导入；剩余项见 §7 |
| manifest @ `92e5157` | 已导入并消费；见 §6 |
| 预审/包装固定交付 | 见 §3 |
| 父子阻塞通知诊断 | 见 §8 |
| DTO/scenario 辅助 | 见 §9–§10 |

---

## 2. 预审（PRE-001–015）重核处置

对照 **当前** 源码（非 WIP `d8856fe`），逐条记录：

| ID | 预审 WIP 主张 | 当前处置 | 源码证据 |
| --- | --- | --- | --- |
| PRE-001 | 集群 Status 丢失 execution 投影 | **已修** | `cluster/queries.go::Status` → `mergeNodeStatus` 合并 `Run`、`Execution.Inputs/Handoff`、`Checks/Review/Criteria`（L215–261）；`status_merge_test.go` |
| PRE-002 | 父成员仅用 PG `ch.Input` | **已修** | `memberObservation` 经 `RemoteBackend.Evidence` 调节点 Status 再 `mergeNodeStatus`（L187–203） |
| PRE-003 | matrix 全 planned | **部分更新** | 现 `113 implemented` / `12 partial`；仍 **125 not_run** |
| PRE-004 | 无库 Bootstrap 阻断一切 | **已澄清** | `cmd/ato/main.go:24–27` 独立维护先分流；普通任务缺库仍失败（与文档一致） |
| PRE-005/013 | `protocol:0` 放行 | **已收紧** | `postgres/capability.go:120` `d.Protocol != nodeProtocol(2)` → `ErrUnsupportedVersion` |
| PRE-006 | 集群 Recheck 等硬拒绝 | **维持差异** | `cluster/service.go:414–424` 恒定 `ErrTaskControlUnsupported`；本机 `application.Local` 有 Recheck——**非回归 bug 但未文档化到 matrix 拒绝语义** |
| PRE-007 | 父完成通知仅 LocalAuthority | **部分扩展** | `parent_notice.go::SampleParentException`；`observer/sample.go` 采样环调用；需有效 codex parent origin |
| PRE-008 | status 未接 execution evidence | **本机已接** | `host/local_queries.go` 多处 `runtime.ReadExecutionEvidence` |
| PRE-009 | manifest 准入 | **已接** | `parent/local.go` + `sqlite/child_manifest.go` + `runtime/dependency.go` |
| PRE-010 | SyncInputs grant 围栏 | **已静态接线** | `RuntimeHost.syncGrant`（integration 报告）；STOP 并发 **未验证** |
| PRE-011 | trace 历史删除风险 | **不成立** | 脱敏在 presenter；历史事件保留策略与 integration 一致 |
| PRE-012 | 无 queue sender | **仍成立** | 无 `codex_queue_bin` 时 completion 类 pending（设计行为） |
| PRE-013 | v1/v2 混部 | **部分** | v1 路由 opt-in（`node.go:157–160`）；Go controller 派发前 v2 检查 |
| PRE-014 | parent-scheduler 入口 | **已存在** | 发行文档与 CLI 子命令（静态存在，未执行） |
| PRE-015 | Bootstrap gateway | **已非空** | `host.Bootstrap` 注入 `LocalBackend` + gateway |

---

## 3. 固定辅助产物

### 3.1 预审 `b3d5ffd`

两文件已在本树。15 条 JSON 混合正向观察与 WIP 假设；**不得**计为 15 个已确认缺陷。本报告 §2 取代其对当前树的处置结论。

### 3.2 包装 `7a03fdd`

`packaging/go/{release,install,common}.sh`、`README.md`、`docs/go/operator/go-release.md` 已导入。`host/executor.go::Version = "2.4.0-go-dev"` 与发行 ldflags 对齐责任在 closure。脚本 SHA/清单逻辑 **未执行**。

### 3.3 DTO `59d49e2`、场景 `8d90aa9`

- 公开 DTO：`presentation/surfaces.go::InboxPageWithTotal`、`host/local_queries.go` inbox total（L877）已接线；status 扩展字段（pending/history run/acceptance 等）仍大量依赖 host 填充（`dto-metrics-remainder.md` §integration 1–4 **部分落地**）。
- 场景：`internal/integrationtests` 26 测试函数 + `scenarios.json` 索引；**全部 not_run**。`scenario-remainder.md` 称 v1 `workflow_query` 缺失 **已过时**——`transport/node/node.go:157` 已挂载。

---

## 4. Bootstrap R1/R2/R3 调用链（专项）

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| ACP `LaunchID` 非 Bridge 合成 | **满足** | `provider/acpx.go::onLaunch` 解析 ACP 行 `launch_id`，经 `inspectLaunch` 核对 PID/组身份后写入 `ACPLaunchWitness`；`sqlite/acp.go::RecordACPLaunch` 持久化原生 UUID |
| dispatch/ACK/cleanup 同启动围栏 | **满足** | `acpx.go::onDispatch`/`ack` 与 `WithACPAck`；`RecordACPLaunch` 与 intent 绑定 CAS |
| `GroupFinish.Witness` 宿主 Product/revision | **满足** | `sqlite/proof.go:726–740` 交叉审阅核对 `w.Product`、`ExpectedTaskRevision` 与库内 fingerprint/base |
| 历史 `returncode` / `RawDiagnostic` | **满足** | `sqlite/proof.go` 读写诊断 JSON；`ports/proof.go` 字段；`r1_test.go` 向量（未运行） |
| R2 检查派发产品绑定 | **静态存在** | `check_sources.go::bindCheckSources` |
| R3 父启动围栏 | **静态存在** | `sqlite/parent_launch.go`、`postgres/distributed_fences.go`（未运行） |

---

## 5. R2/R3 与 Node v1/v2

- **端口与事务**：R2/R3 组合提交产物反映在 `ports` 与 `sqlite` 事务 API；与本树签名一致（bootstrap 报告 generation 2 说明）。
- **v1 handler**：`node.go` 与 `legacy.go` 覆盖 `workflow_*` 操作表；PG `LegacyParentMember` 有测试夹具（`authority_test.go`，未运行）。
- **v2 派发**：`scheduler.go` 调用 `CheckNodeProtocol`；Python v1 节点缺 v2 声明将被拒绝（与 integration Node wire 文档一致）。
- **缺口**：混部活跃 run 热切换、丢响应 journal 重入、Go→Python typed 路径 **未验证**（`risk-register.md` 第一行）。

---

## 6. Manifest 准入（manifest-admission）

| 要求 | 状态 |
| --- | --- |
| 首任务 + 完整 manifest 同事务 | **实现** | `sqlite/child_manifest.go::CreateChildTask` |
| 换代同事务、历史不补造 | **实现** | `VerifyChildManifest` 只读核对；错代次 `ErrInvalidEvidence` |
| `runtime` 按代次消费 | **实现** | `runtime/dependency.go`（integration 声明） |
| 集群 `ChildStore` SQLite 装配 | **实现** | `cluster/wiring.go` `Tasks` 嵌入 `parent.ChildStore` |
| cluster status 读执行证据 | **已接** | §2 PRE-001/002 |

---

## 7. Observer 剩余项（对照 observer 报告）

| observer.md 剩余项 | 当前树 | 审阅 |
| --- | --- | --- |
| 跨进程 `observer.json` 原子发布 | 未实现 | surface 责任；`observer.go` 仅进程内 Status |
| Codex thread + rollout 会话核验 | 宿主注入 | `observer/queue.go` 接口存在，依赖宿主 `NewQueueSender` 验证器 |
| 原子 task/run/revision 读 | 部分 | 降序 run 历史 + `SaveWatchdog` 核对；完整 revision CAS **partial**（matrix `WatchdogTx`） |
| Watchdog revision CAS / Begin gate | 部分 | Begin 前复核；采样与 revision CAS 扩展待 storage |
| 历史 `notification_state`、ACP bridge 投影 | **未实现** | observer 报告 §权威与历史 第 6 点仍成立 |
| 公开 metrics 全字段 | 部分 | DTO 辅助已导入；旧 JSON 兼容读取在 `sqlite/watchdog` 路径 |

---

## 8. 父子阻塞通知（专项）

对照 `blocked-notification-diagnosis.md` 与 Go 修正要求：

| Python 缺陷 | Go 静态对照 |
| --- | --- |
| unsupported failure 取消 UNHANDLED_FAILURE | **改进** | `observer/sample.go::coversFailure` 仅 routable 状态抑制；`NoticeFailure` 且 `!coversFailure` 跳过去重键（L498–500） |
| child_task origin 无 session 导致 failure unsupported | **部分** | `parent_notice.go` 新增 `NoticeParentBlocked`/`NoticeParentInput`，要求父 state `origin` codex+UUID；**无本机 run 的预启动父异常仍无 child ledger**（integration §公开证据） |
| 阶段完成静默 | **保持** | `SampleParentException` 仅 blocked/waiting_input/awaiting_acceptance |
| unknown 不重发 | **保持** | outbox Begin unknown + Finish CAS（R2 合同） |
| 聚合不抹证据 | **设计意图** | 父通知 dedupe 前缀按 run/kind；需行为用例验证 |

**未运行用例**：`testdata/compat/integration` 父通知七类矩阵、`parent_notice_test` 路径（storage_test 有部分合成）。

---

## 9. 12 个工作包分类（本轮边界）

依据 `go-unified-implementation-plan.md` 表与源码抽样：

| 包 | 本轮 | 静态实现证据 | validation |
| --- | --- | --- | --- |
| UP-01 统一解释 | 在范围 | `task/rules.go`、`presentation/progress.go` | not_run |
| UP-02 基本分页 | 在范围 | `task/pages.go`、presenter trace cursor | not_run |
| UP-03 合同/输入/handoff | 在范围 | `task/input.go`、`runtime/material.go` | not_run |
| UP-04 五类通知 | 在范围 | `sqlite/outbox.go`、`observer/*` | not_run |
| UP-05/06 | 保留 | question/answer、usage 路径存在 | not_run |
| UP-07A | 在范围 | `presentation/verify.go`、`sqlite/check_sources.go` | not_run |
| UP-07B | 后置 | 无闭合输入证明复用 | — |
| UP-08A | 在范围 | `presentation/capability.go` | not_run |
| UP-08B–12 | 后置/无新增 | `implementation.md` §后续 | — |

**不得**将 UP-07B/08B/09–12 或 OGO 记为已实现。

---

## 10. 阻断发现（closure 前应处置或明确拒绝）

### AUD-B1 全局行为未验证

125 条 matrix `validation: not_run`；`internal/integrationtests` 26 函数未执行。统一计划 M1/M2 **实现交付**与**行为验收**分离——closure 不得在无授权测试下宣称可替换 Python。

### AUD-B2 父任务预启动异常无本地 run 路由

`integration.md` 与 blocked 诊断均记录：纯集成失败若无本机 child run，`SampleParentException` 无法经 child task outbox 投影（父 authority 设计缺口）。需在 closure 中补齐路由或写入支持的拒绝说明与操作员路径。

### AUD-B3 集群任务控制面与 Python 能力表差异未矩阵化

`cluster/service.go` Recheck/Cleanup/Ask/SetReviewer 恒拒绝。若 product 要求集群侧等价，属缺口；若有意收窄，须在 `operation-matrix.json` 与 operator 文档标 `rejected` 及错误码，避免静默能力缩水。

### AUD-B4 发行与版本切换未验证

`packaging/go` 与 `2.4.0-go-dev` 版本注入未经脚本或实机构建核对；schema5 drain、多库初始化顺序、Observer 唯一 owner 切换均为 **G5 行为门槛**（未运行）。

---

## 11. 主要发现

1. **AUD-M1**：`CheckNodeProtocol` 拒绝 `protocol!=2` 阻断未升级 legacy Python 节点无声明入队——混部需先 heartbeat 升级或仅用 v1 路由（`PRE-005` 已修但运维含义需文档）。
2. **AUD-M2**：集群父 status 依赖 PG checkpoint + 节点 RPC；多成员并发读一致性 **未证明**（dto-metrics §多次读事务）。
3. **AUD-M3**：SQLite token 汇总经 float64（`dto-metrics-remainder`）大整数精度风险仍在存储层，未在本审查范围修复。
4. **AUD-M4**：Observer 缺 Python 级 `notification_state`/ACP peer 投影，历史告警补投依赖窄读模型（observer §6）。
5. **AUD-M5**：PG schema 5→1–4 无逆迁移；`rollback-check` fail-closed 正确但 operator 须明示（integration §Node wire）。
6. **AUD-M6**：`scenario-remainder.md` 部分叙述滞后于当前 `node.go`（workflow_query 已接入），closure 应刷新避免误导 audit 读者。
7. **AUD-M7**：`coversFailure` 逻辑改进需与 Python 侧对照测试；不能单凭静态分析宣称生产等价。
8. **AUD-M8**：12 条 `partial` matrix 行集中在集群 NodeRPC 与 local status/evidence/watchdog——接线存在但未闭环验证。
9. **AUD-M9**：Basic Memory / 外部 MCP 仍不在 worker 范围；UP-10 边界保持。

---

## 12. 次要发现

1. **AUD-m1**：`host.Version` 字符串与 Python `2.4.0` 并存语义需在 `go-release.md` 保持显眼。
2. **AUD-m2**：Darwin nocgo 路径返回未知进程身份（packaging 报告）；平台矩阵未跑。
3. **AUD-m3**：MCP 默认 tool 注册与 Python 差异（bootstrap 报告）；transport 需行为对读。
4. **AUD-m4**：inbox 默认页大小 CLI 20 vs Python 100（dto 报告）——入口参数差异非 bug。
5. **AUD-m5**：`internal/verification/reviews.go` `AUTH_BLOCKED` 映射 `AUTH_EVIDENCE_UNKNOWN` 保留审阅语义，非 runtime auth_blocked 捷径。
6. **AUD-m6**：集群 `Evidence` 代理链 section=execution 时序未静态证明（预审猜测仍开放）。
7. **AUD-m7**：STOP 与 grant 并发（PRE-010）无合成用例执行记录。
8. **AUD-m8**：Git CAS、只读 tripwire、PID 复用依赖 platform 包测试（not_run）。
9. **AUD-m9**：OGO-05–07 动态 DAG/在线并发 **零源码**；禁止宣称调度器已优化。
10. **AUD-m10**：旧 generation lane 验收记录不可迁移为新图验收（用户输入 revision 3/4）。
11. **AUD-m11**：`tests/`、`ato/` Python 未改——符合 guardrail。

---

## 13. 未验证边界（清单）

- 编译/链接、`go test`、`scripts/run_tests.py`、发行脚本、真实 Codex queue、PostgreSQL 多节点 lease 竞争。
- v1↔v2 混部：Python controller→Go node、Go→Go、跨语言活跃 run。
- 通知：真实 sent/unknown 迁移、跨进程 Observer 启停、丢 Finish 重启。
- 容量：父 scheduler、provider 并发、AppArmor 加载见证。
- 数据：schema 升级/回退/ drain 实库、WAL 崩溃、历史 manifest unknown 对账。

---

## 14. 未运行用例索引（交付存在 ≠ 通过）

| 来源 | 路径 | 状态 |
| --- | --- | --- |
| bootstrap C01–C18 | `testdata/compat/contracts/`、各 lane `_test.go` | not_run |
| observer | `testdata/compat/observer/cases.json` | not_run |
| public-dto | `testdata/compat/public-dto/` | not_run |
| integration C01–C18 | `internal/integrationtests/`、`scenarios.json` | not_run |
| packaging | `packaging-assist.md` §后续验收 | not_run |
| R1 ACP/review | `sqlite/r1_test.go` | not_run |

---

## 15. 权限、unknown、fence、process 抽检

| 主题 | 结论 |
| --- | --- |
| principal/repo 绑定 | `transport/auth`、`host/local_queries.go::authorize` 先 `Auth.Authorize` |
| observer_only | 集群 status `Execution.Policy = ObserverOnly`（`queries.go:119`） |
| STOP/epoch | 父通知 `parent_notice.go` 读父 STOP；launch 围栏在 `parent_launch` |
| unknown 不重发 | outbox unknown 状态 + observer Finish CAS |
| PID/进程组 | `provider/acpx.go::inspectLaunch`、`platform/process_*`（未实机） |
| Git CAS | `gitops` + verification（组件测试 not_run） |
| JSON/canonical | `contract/*`、`ports` codec（C01 向量 not_run） |

---

## 16. 对 integration / closure 的建议（非本 worker 执行）

1. 关闭 AUD-B2–B4 或写入明确 product 拒绝与 matrix。
2. 刷新 `scenario-remainder.md` workflow_query 表述；保持 PRE JSON 原文，以本报告 §2 为当前处置权威。
3. 用户授权测试后：先 C09–C11 通知与 C12 检查，再混部 Node 与 PG 回滚。
4. 不得将本 audit `completed` 等同于父任务 accept。

---

## 17. 审阅签署语义

| 问题 | 答案 |
| --- | --- |
| 源码是否看起来完整替代 Python 全量？ | **不能断定**；大面积 implemented 但全无 validation |
| 是否发现空 gateway / Python fallback shim？ | **未发现**总线级空实现；集群四操作硬拒绝是有意 stub |
| 是否批准上线？ | **否** |
| 是否 blocked 于测试授权？ | **否**（按任务要求：无测试不标 auth_blocked）；行为门槛留给用户通知 |

审查交付完成。测试、构建、编译、vet、发行与合 main **均未执行**。