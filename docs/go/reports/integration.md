# 跨模块集成与迁移交付

本轮继续 generation 2 集成工作树，保留原先已落地的集成修改。发行辅助以固定 `7a03fdd` 导入脚本和文档，预审原文以固定 `b3d5ffd` 导入 Markdown 和 JSON。R2/R3 报告与夹具来自 `fb1de62`。manifest 准入的 6 文件改动来自 `92e5157`，含生产者、SQLite 创建与换代、既有代次验证、测试及报告。OGO-01–07 保留 `9f7b3f7` 的后续清单。冻结图、原 lane 记录及宿主 Git 事务由原权威保留。

## 根因与接线

- 存储端的运行证据原先在集群 Status 处理中没有传到呈现层。 `internal/cluster/queries.go` 将读取绑定到冻结节点实例和本机 task ID，核对 PG 的当前 run、成员 generation 后再投影输入和 handoff。对外 Run 使用显式允许字段，保持观察状态与输入覆盖分开。 `local_runtime.go` 依据 PG 围栏中的确切 run 绑定补足 SQLite 本机记录没有的 generation。
- 旧 schema 5 不能先打开 schema 6 Bootstrap。 `system drain-legacy` 用只处理现有 schema 5 的存储维护入口记录持久 drain，不通过写版本绕过版本检查。独立维护入口覆盖任务、请求、父库及节点初始化；同一策略重试保留原节点身份。版本值连接 CLI、runtime 声明与 release ldflags。
- 集群父 inbox 对每个成员汇报节点不可用原因，其他可读成员保留分页。 本机父子 diff/trace/reviews/evidence/inbox 通过父权威解析选择器。SQLite usage、incidents 与 runtime summary 从任务范围事件进行分页与聚合，投影固定字段，未见证的历史 usage 不强制填零。本机与集群父级运行时汇总按成员聚合，final 只贡献 incidents，缺失的 child usage 保持未知。
- Observer 已连接跨进程状态、Codex 目标核验、CAS 与历史告警等运行路径。公开 metrics 兼容、配置变体及真实发送均需要单独验证。任务和节点 owner 继续由原围栏决定，Observer 活动不作为重新派发的证据。

## 预审处置

| 编号 | 当前处置与证据 |
| --- | --- |
| PRE-001 | standalone Status 改为冻结节点 RPC 和 PG 当前 run 匹配。见 `cluster/queries.go` 的 Status/mergeNodeStatus。 |
| PRE-002 | 父成员对照 PG 的成员 run/generation，保留较新的 PG revision，输入和 handoff 仅作展示。见 `cluster/local_runtime.go` 与 status 合并测试。 |
| PRE-003 | 矩阵全部行已登记静态源码状态和 `not_run`。 |
| PRE-004 | `cmd/ato/main.go` 先走 RunStandalone。缺库的普通任务入口明确失败，修正 Bootstrap 注释。 |
| PRE-005 | PG 的能力、准入与派发要求显式 v2。旧协议和缺标记排除于 typed RPC 效果面。 |
| PRE-006 | 这四项是原本机 project/agent 命令，与 Python 集群通用操作表范围不同。维持本机路径和集群角色限制。 |
| PRE-007 | 本机父完成通知在父权威产生，节点 execution authority 不发送父完成通知。见 `host/observer.go`、`parent/engine.go`。 |
| PRE-008 | 未配置队列程序的已有待发送行保留 pending，配置的 sender 核对 thread 及 rollout header。见 `host/codex_session.go`、`host/observer.go`。 |
| PRE-009 | 本机 Bootstrap 连接 request journal、task commands、queries 和 Projector。 |
| PRE-010 | manifest 准入的事务和消费者代次过滤保留。见 `sqlite/child_manifest.go`、`runtime/dependency.go`。 |
| PRE-011 | 历史 trace 页仍保留旧代事件引用，当前 run 投影单独生成。私有 handoff、manifest、native input 和恢复详情从 trace detail 中收敛。 |
| PRE-012 | 节点输入 grant 与当前 run/epoch/版本及已有输入前缀绑定。见 `host/runtime_host.go`、`sqlite/live.go`。 |
| PRE-013 | 默认 v2 与 opt-in v1 路径分离，v1 standalone 分支已存在。完整 v1 workflow 与混合角色兼容仍缺。 |
| PRE-014 | 本机父完成 outbox 装入父引擎，SQLite Begin 保持产品、epoch 与 STOP 核验。 |
| PRE-015 | status/trace/evidence 已走真实读取和 presenter。父级 runtime 已连接聚合，旧 DTO 完整对齐仍有差距。 |

## 验证与剩余接口

[场景索引](../../../testdata/compat/integration/scenarios.json) 列出 C01–C18 的可执行源码与未覆盖的端到端条件。本轮新增集群状态证据绑定、初始化重试与 schema 5 drain 和父 runtime 聚合用例。预审是固定 WIP 的只读报告，最终独立审阅仍有待执行。

阻塞完整源码交付的具体项包括 v1 workflow 适配与混部 authority、历史公开 DTO/metrics 和完整 C01–C18 端到端用例。PG rollback 范围见风险登记与发行操作文档。OGO 清单属于后续工作。已做源码、固定文件、gofmt 与差异空白核对。未运行测试、编译、构建、vet、发行脚本、真实 provider 或数据库操作。
