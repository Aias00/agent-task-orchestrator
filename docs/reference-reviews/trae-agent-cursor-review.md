# Trae Agent 参考设计 — Cursor 独立审查报告

**审查任务：** `task-aa43e2fbb03e41f69f1d96205bed9752`（attempt 1）

**被审基线提交：** `c8cb173ae9eb4ccf4553a5777baefe995a39393c`

**ATO 源码核对提交：** `a56573469b3941c542b9c48fa59f6cf5e97a74ec`（本 worktree 中 `ato/` 与该提交一致）

**Trae 参考提交：** `e839e559ac61bdd0e057c375dd1dee391fee797d`（经 GitHub raw 固定树抽样）

**后续 main 交叉：** `f1f74fc23e342d32caaa98496168ed8a508dcd76`（仅 `git diff a565734..f1f74fc --stat` 静态核对）

## 总体意见

| 项 | 结论 |
| --- | --- |
| **采纳建议** | **需修改后采纳** |
| **审查覆盖** | 四份设计文档全文；ATO `ato/` 与 `docs/` 中引用链、P0/P1/P2 主张与固定 SHA 双侧抽样；Trae 核心循环、工具、Lakeview、task_done、MCP 工具约 15 处 curl 对照 |
| **信心水平** | ATO 静态源码：**高**；Trae 固定树机制陈述：**高**（未本地克隆全树）；运行部署/真实 native CLI 协议字段：**未验证** |

原设计在「不内嵌模型循环、不复制 Lakeview/全量 trajectory、宿主检查与人工验收优先于模型完成信号」上与 ATO 固定基线一致，Trae 侧 source-analysis 中多条机制描述经独立抽样可复现。主要修订点集中在 **P0 与既有 `explanation` 的分工**、**P1 首批粒度过重**，以及少量契约命名与事实源边界补注。

---

## 发现项（按严重度）

### F-001 · 中 · P0 `progress` 与既有 `explanation` 职责重叠、未写清合并策略

| 字段 | 内容 |
| --- | --- |
| **原设计位置与主张** | `docs/trae-agent-reference/design.md` §P0：在 `projections.py` 组装只读 `progress`，事实源含 stage、`criterion_evidence`、`runtime_failure` 等；同时写「动作提示连接既有 explain」。 |
| **ATO 证据** | `ato/executor.py` 中 `task_status_view`（约 L1078–1237）已聚合 stage、`criterion_evidence`、`failure_evidence`、`watchdog`、`runtime_evidence` 等，并在返回前附加 `explanation`（L1237）。`ato/task_status.py` 的 `explain`（L44 起）已实现 phase/reason/responsible/actions 推导，DAG 侧 `ato/workflows/interfaces.py`（L65–68、L89–90）同样调用 `explain`。 |
| **Trae / 设计侧证据** | P0 动机（多字段分散阅读）成立，但设计未声明 `progress` 与 `explanation` 是 **超集替换、并行字段还是薄包装**。 |
| **触发条件** | 实施包 A 在 CLI/REST/MCP 增加 `progress` 而不改 `explanation` 契约时。 |
| **影响** | 双份 phase/actions 语义易漂移；客户端有的读 `explanation`、有的读 `progress`，违背 rollout「同一投影」目标。 |
| **最小修改建议** | 在 design.md P0 增一节：**默认 `progress` 由纯函数生成，其 `summary`/`facts[]` 为权威只读事实，`actions`/`phase` 必须委托或内联调用 `task_status.explain` 同一套规则**；或明确 **v1 仅在 `explanation` 外包装 `facts[]`，不重复推导 phase**。实施时函数放在 `projections.py` 或 `task_status.py` 二选一并在文档钉死。 |
| **后续验证** | 契约测试：同一冻结 SQLite 快照上 `progress.phase` 与 `explanation.phase` 一致（V1 A/B 矩阵扩展一行，仅设计、不运行）。 |

### F-002 · 中 · P0 事实源未标注 `Store.list_events` 默认截断

| 字段 | 内容 |
| --- | --- |
| **原设计位置与主张** | `docs/trae-agent-reference-design.md` 能力矩阵：ATO 轨迹对应 `Store.list_events`；P0 要求证据引用可定位同一 run。 |
| **ATO 证据** | `ato/store.py` `list_events`（L1562–1573）：`ORDER BY id DESC LIMIT ?`，默认 `limit=200`，再 `reversed` 返回。长任务或高事件量任务 **更早事件不会出现在默认列表**。 |
| **Trae 证据** | `TrajectoryRecorder` 全量写 JSON 文件（source-analysis 已述局限），与 ATO 分页模型不同——对比公平，但 P0 不应暗示「列事件即可全轨迹」。 |
| **触发条件** | 历史 run 事件数 >200 且 P0 投影依赖 `list_events` 而非按 `evidence_ref` 点查。 |
| **影响** | 阶段摘要缺事实却显示 `current`，或遗漏早期 dispatch/check 回执。 |
| **最小修改建议** | 在 P0「事实源表」中标注：`list_events` **非**默认全量；progress 必须通过 **receipt ID / event ID / runtime_usage.report 分页** 点查；矩阵「部分具备」旁加注「默认 200 条窗口」。 |
| **后续验证** | V13 混读场景加断言：超 200 事件任务仅凭 `list_events` 不得声称 coverage complete。 |

### F-003 · 中 · P1 `native_tool_observation` + HMAC `operation_id` + 辅助写入消费者首版偏重

| 字段 | 内容 |
| --- | --- |
| **原设计位置与主张** | `design.md` §P1：新 event kind、HMAC operation_id、有界队列、每 executor 一个辅助 writer、幂等键与 `observation_conflict` 等。 |
| **ATO 证据** | 基线无 `native_tool_observation`（全库检索仅设计文档）。`ato/adapters/codex_app_server.py`（L107–155）已在 adapter 进程内解析 `turn/completed`、`item/completed` 等并维护 terminal/final/usage；`ato/runtime_usage.py`（L35–60）已有 `worker_usage` 幂等写入模式。`ato/runtime_failure.py` 的 `Failure` / `pending`（L21–129）与 executor 中 `worker_failure_evidence`（`ato/executor.py` 约 L533）已区分宿主失败栅栏。 |
| **Trae 证据** | Trae `ToolResult.success` 由 `error_code==0` 判定（`tools/base.py` L182–244，固定 SHA curl），MCP `isError` 不设 `error_code` 会标成功——source-analysis 正确；**不构成**在 ATO 复制该路径的理由。 |
| **触发条件** | 无明确排障需求即开启 C 包，或首版同时上 HMAC writer 与集群读投影。 |
| **影响** | SQLite 争用、STOP 边界测试面扩大（V3/V4/V6），维护协议 item 矩阵成本高；若工具观测误入 `worker_failure_evidence` 会污染 `pending`（设计已警告，但实现面广易失误）。 |
| **最小修改建议** | 维持 P1 默认关闭；**首版 C** 仅：(1) adapter 内可选回调把 **脱敏** tool class + outcome 写入现有 `events` 表且 kind 钉死版本；(2) `operation_id` 用 **规范元组 SHA256**（run/attempt/thread/turn/item）即可，HMAC 与进程内密钥 **延后**；(3) 读侧复用包 A 的 `facts[]` 引用 event row id。**辅助 writer 与消费者** 仅在压测证明 adapter 线程不能短事务写入后再加。 |
| **后续验证** | V3/V4 保留；首版可缩减为「单进程 inline append + 幂等键」通过后再加队列。 |

### F-004 · 低 · 场景文档命名 `tool_lifecycle_v1` 与 P1 契约 `native_tool_observation` 不一致

| 字段 | 内容 |
| --- | --- |
| **原设计位置与主张** | `rollout.md` 端到端场景表：「原生 `tool_lifecycle_v1` 可缺失」；`design.md` P1 表定义 `native_tool_observation` detail `version:1`。 |
| **证据** | 基线代码无二者实现；属建议契约。 |
| **影响** | 实施与验收 V3 措辞混用，夹具 ID 分裂。 |
| **最小修改建议** | 统一对外名 **`native_tool_observation_v1`**（event kind + schema version），场景表改同一术语。 |
| **后续验证** | 包 B 夹具 `fixture_id` 与 event kind 一致即可。 |

### F-005 · 低 · P0 夹具对 `f1f74fc` MCP 排除的依赖应写入实施包 B 前置条件

| 字段 | 内容 |
| --- | --- |
| **原设计位置与主张** | `rollout.md` §收尾版本交叉：`f1f74fc` 仅改 `ato/adapters/codex.py`、`codex_app_server.py`、`docs/cli-and-spec.md`；P0 夹具应覆盖宿主 MCP 排除。 |
| **ATO 证据** | `git diff a565734..f1f74fc --stat` 与上述一致。**本 worktree `ato/` 仍为 a565734**，`grep` 无 MCP exclusion 实现。 |
| **影响** | 在 a565734 分支上跑 B 包验收会 **假阴性**（非设计逻辑错误，而是基线滞后）。 |
| **最小修改建议** | 实施包 B「依赖」行写明：**夹具场景「MCP 排除」需 `>= f1f74fc` 或等价补丁**；固定分析基线 a565734 文档保留，单列为「实施后 merge 项」。 |
| **后续验证** | 合并 f1f74fc 后合成 `CODEX_HOME` 两条启动路径（rollout 已述，待行为任务）。 |

---

## 逐建议矩阵

| 建议 / 包 | 决策 | 说明 |
| --- | --- | --- |
| 不复制 Trae 内循环 / server / 全量 trajectory | **保留** | 与 `ato/executor.py` `execute_run`、adapter 边界一致。 |
| 不复制 Lakeview / 模型步骤摘要 | **保留** | Trae `lake_view.py` 与 tool 结果脱节（source-analysis 与独立 curl 一致）。 |
| P0 阶段摘要（包 A） | **修改后保留** | 见 F-001、F-002；优先薄增量而非新语义层。 |
| P0 adapter 夹具（包 B） | **保留** | 对齐 `tests/fixtures/codex_native_rpc.py` 与既有 reliability 测试风格。 |
| P1 原生工具观测（包 C） | **修改 / 可延期** | 默认关闭；见 F-003 缩小首版。 |
| P2 材料索引（包 D） | **延期** | `task_material` / `runtime_live` 已具备进度字段（`ato/task_material.py` `progress` / `local_progress`）。 |
| P2 经验 CAS（包 E） | **延期** | 与 AGENTS/skills 治理一致，设计已推荐默认关闭。 |
| rollout V1–V13 | **保留** | 作后续授权测试蓝图，本轮未执行。 |
| observer_only / 无 wall-clock kill | **保留** | `ato/spec.py` L116 `EXECUTION_POLICY`；`docs/observer-execution-policy.md` 与 `max_no_progress_rounds`（证据型阻塞，非静默 kill）并存，设计表述正确。 |

---

## 已核对且无问题的核心主张（节选）

1. **Trae `task_done` 先于同批工具执行** — `base_agent.py` L225–236（`e839e559`）：`llm_indicates_task_completed` 为真则不走 `_tool_call_handler`。
2. **Trae MCP `isError` 可能被标为 success** — `mcp_tool.py` L48–58 返回无 `error_code` 的 `ToolExecResult`；`ToolExecutor` 以 `error_code==0` 判 success（`tools/base.py` L182–244）。
3. **ATO 完成路径强于 `task_done`** — `ato/evidence.py` `criterion_evidence`（L25–58）绑定 host check / 人工 acceptance；`ato/product.py` 检查与产物授权独立于 worker 自述。
4. **工具失败不应写入 `worker_failure_evidence` 栅栏语义** — `runtime_failure.pending`（L110–129）查 `worker_dispatch_open` / `worker_failure_evidence`；design P1「工具失败不能写成 worker_failure_evidence」与 executor 用法一致。
5. **Codex app-server 侧已有 turn/thread 过滤** — `codex_app_server.py` L118–155；P1「归属验证」为增量而非从零造 adapter。
6. **共享任务投影已存在** — `workflows/interfaces.py` + `task_status.explain` 覆盖父子 DAG 读路径；包 A 应 **扩展** 而非另起编排。
7. **Trae 侧许可摘要** — 根 MIT + 文件头 Anthropic/Aider 声明（source-analysis §许可）；独立参考不触发移植义务，表述妥当。

---

## 未验证 / 取证限制

| 限制 | 说明 |
| --- | --- |
| 运行态 | 未启动 CLI/executor、Observer、集群节点、真实 Codex/Claude provider。 |
| Trae 全树 | 未克隆完整仓库；除列证路径外未逐文件核对 line number 漂移。 |
| 主仓库未提交改动 | 未读取他人本地未提交变更。 |
| `f1f74fc` 行为 | 仅 `git diff` 与文档描述一致，未跑合成 `CODEX_HOME` 启动。 |
| Lakeview 时延 | source-analysis 已标「未测时延」；审查不新增运行数据。 |

---

## 建议修订先后顺序

1. **F-001**（P0 与 `explanation` 关系）→ 更新 design.md P0 与 rollout 包 A 退出条件。
2. **F-002**（`list_events` 窗口）→ 更新主矩阵与 P0 事实源表。
3. **F-004**（命名统一）→ rollout 场景表。
4. **F-005**（B 包 merge 前置）→ rollout 实施包 B。
5. **F-003**（P1 瘦身）→ 待 A/B 落地并有排障需求再开 C。

---

## 总评

原参考设计 **方向正确、与 ATO 权威链和 observer_only 约束相容**，Trae 源码分析 **独立复核关键结论成立**，未见把 Trae server 路线图或 benchmark 宣传误标为产品能力。采纳前建议用较小文档修订消除 P0 投影与既有接口的重复风险，并将 P1 首版收成「可关、可测、可回滚」的窄观测，避免 первый 迭代即引入独立 writer 与 HMAC 运维面。完成上述修改后，**适合按 A→B→（按需）C** 拆分为后续 ATO 实施任务**；本审查不替代原任务人工 acceptance，亦不表示设计已通过。
