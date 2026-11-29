# Raven 参考设计独立审查报告（Cursor Worker）

**审查对象：** 基线提交 `06cd326d6d812597689a616a31a8cb80d07f5d73` 所交付之四份设计文档（`docs/raven-reference-design.md`、`docs/raven-reference/ato-design.md`、`docs/raven-reference/raven-source.md`、`docs/raven-reference/rollout-and-acceptance.md`）。

**ATO 源码基线：** `d5f8b8f21072a46405f7778ddc0be8b6d7431cb7`（设计声明与双侧矩阵引用一致）。**对照只读提交：** `f1f74fc23e342d32caaa98496168ed8a508dcd76`（`main`），用于区分“原结论错误”与“后续版本变化”。

**Raven 源码基线：** `8a8c36db19b56fc4bfb2f77f90d50736db5e6148`（经 GitHub raw 抽检验证部分路径；本机无完整稀疏 clone）。

---

## 总体意见

| 维度 | 结论 |
| --- | --- |
| **是否可采纳** | **需修改后采纳** |
| **审查覆盖** | 四份设计全文；ATO 侧 `executor` / `store` / `evidence` / `runtime_handoff` / `task_material` / `workflows/*` / `adapters/codex_app_server` / `observer` / `runtime_recovery` / `task_arguments` / CLI·REST 证据路由；Raven 侧设计所引核心路径经网络 raw 抽检；未运行任何服务、构建或行为测试。 |
| **信心水平** | ATO 静态结论：**高**（与工作树 `d5f8b8f` 祖先关系内源码一致）。Raven 机制复述与矩阵裁剪：**中**（依赖设计文档内链路与有限 raw 抽检，未全树 blob 对照）。运行效果、供应商实网：**未验证**。 |

主文档对 ATO **冻结 DAG、observer_only、独立 host check / review / human accept、集群固定放置与 recovery** 的主线描述与 `d5f8b8f` 源码总体一致；P0/P1 所指能力缺口（跨视图运行证据关联、可核对交接）有真实依据。需在采纳前修正若干**落点/术语/能力完成度**表述，并明确 P0 与既有 `trace`/`execution` 的边界，避免重复接口与错误持久化假设。

`main`（`f1f74fc`）相对设计基线仅有 `ato/adapters/codex_app_server.py` 的 `worker_mcp_args()` 启动差异，**不改变**本审查对优先级、差距矩阵或增量契约的结论。

---

## 按严重度排序的发现

### F-001｜级别：中

**原设计位置与主张：** `docs/raven-reference-design.md` 双侧矩阵「压缩与记忆」行：**部分具备**「runtime handoff、task_material revision、**共享 Basic Memory/skills**」。

**双侧证据：**

- ATO（`d5f8b8f`）：`ato/runtime_handoff.py` 提供 `build()`（L23–74）；`ato/task_material.py` 提供 `freeze` / `offer` / `revision`（约 L131–170）。全仓 `ato/` **无** `Basic Memory`、`expected_checksum`、`bm` 等符号（静态检索为零命中）。
- Raven（`8a8c36db`）：`raven/context_engine/segments/memory.py`、`raven/memory_engine/store_pipeline.py` 等为 Raven 自有记忆管线（设计 `raven-source.md` §4），与 ATO 无代码耦合。

**触发条件：** 读者将矩阵「部分具备」理解为 ATO 已集成 Basic Memory 或 worker 无需外部步骤即可 CAS 回读。

**影响：** P2「Apply/Rollback」若按矩阵理解会**高估现网能力**；运维可能假定 orchestrator 内建记忆 CAS，而实际仅能依赖 Cursor/Codex 侧 skills 或手工外部存储。

**最小修改建议：** 矩阵改为「**部分具备** handoff + material revision；skills 为宿主/工程侧制品；Basic Memory **仅作 P2 可选外部目标**，非 ATO 内置能力」。P2 契约保留人工发布，但删除「共享 Basic Memory」与 ATO 完成度并列表述。

**后续验证：** 文档 diff 即可；实现阶段用合成夹具验证外部 CAS 回读时再写验收项（本任务不执行）。

---

### F-002｜级别：中

**原设计位置与主张：** `docs/raven-reference/ato-design.md` §P0 新增 evidence section `timeline`；CLI `ato project evidence --section timeline`（L11–15）。主文档称现有 trace/runtime/usage/checks **缺少穿过视图的稳定引用**（合理）。

**双侧证据：**

- ATO：`ato/task_arguments.py` L40 将 **`trace`** 定义为 “Read the **bounded task event timeline**”；L75–76 `evidence` 的 `section` 枚举含 `trace`、`execution`、`runtime`、`usage`、`incidents` 等，**不含** `timeline`。`ato/cli.py` L148–154 在 `ato project` 下同时提供 `trace` 与 `evidence`。`ato/store.py` `list_events()`（L1562–1573）按 task 分页、默认 limit 200，**无 run_id 过滤、无游标**。`ato/server/service.py` L193–194 `trace` 直接返回 `store.list_events`。
- Raven：`raven/rpc/methods/trajectory.py`、`raven/trajectory/index.py` 等为独立轨迹 RPC（设计已声明不移植全量 replay）。

**触发条件：** 实现 P0 时新增 `timeline` 而不调整 `trace` 文案与契约。

**影响：** 操作者面对 **两个 “timeline” 语义**（`trace` 与 `timeline`）；MCP/OpenAPI 枚举膨胀；投影逻辑可能与 `execution`/`status` 中已有 `watchdog`、`runtime_evidence`（`ato/executor.py` L1235 等）重复维护。

**最小修改建议：** 在契约中 **二选一**：(a) 将 P0 定为 **`trace` 的 run 作用域扩展 + 结构化 ref**（保留一名称），或 (b) 保留 `timeline` 但 **明确弃用/只读兼容 `trace`** 并写清字段差异。矩阵中「P0 timeline」与 `task_arguments` 枚举变更列入同一包。

**后续验证：** 更新 `task_arguments.OPERATIONS["evidence"]` 与 golden schema；合成任务断言同一 run 分页稳定顺序（设计 rollout 场景 A 已覆盖思路）。

---

### F-003｜级别：高

**原设计位置与主张：** `docs/raven-reference/ato-design.md` P0 L13–14：**在 `codex_app_server.Session.receive` 取通知**，经 **`ato/adapters/base.py` 的 request callback** 复用 run/attempt 绑定，由 **`executor` 在 `Store.append_event` 共用路径** 持久化。

**双侧证据：**

- ATO：`ato/adapters/base.py` `WorkerRequest`（L33–51）仅有 `on_activity`、`usage_sample` 等字段，**无** “request callback”。`ato/adapters/codex_app_server.py` L133–134 在 receive 中调用 `self.req.on_activity()`。`ato/executor.py` L369 将 `on_activity` 设为 `runtime_control.activity_recorder(task_id, run_id)`。`ato/runtime_control.py` L32–48 `activity_recorder` **仅 touch** 运行时目录下 `last-activity` 文件，**不调用** `Store.append_event`。结构化用量走 `usage_sample` → `runtime_usage.record()`（`ato/runtime_usage.py` L35–60，kind `worker_usage`）。`Session.receive`（L107–155）处理 `turn/completed`、`item/completed` 等于内存状态，**未见**子 agent span 落盘。
- Raven：tracing span 写入 `TraceStore`（设计 `raven-source.md` §3），机制不同。

**触发条件：** 实施者按设计在 base “callback” 上挂接 timeline 事件。

**影响：** **错误落点**导致无持久化或误写在非事务路径；与「可选记录与 dispatch 同一写事务」（P0 文案）不一致。

**最小修改建议：** 将持久化 owner 改写为：**在 `executor._execute_claimed_run` 闭包内注入 `append_runtime_activity` 回调**（或扩展 `usage_sample` 同类管道），由 `codex_app_server` 在身份校验通过后调用；`on_activity` 继续保持轻量文件节拍。文档删除 “request callback” 措辞，改为 `WorkerRequest` 上**新增可选字段**的精确名。

**后续验证：** 静态单测：mock adapter 通知 → 断言 events 表 kind/去重键；失败分支不参与 settle（契约已要求）。

---

### F-004｜级别：低

**原设计位置与主张：** P1「可核对交接」扩展 handoff；场景 C 多轮材料覆盖（`rollout-and-acceptance.md`）。

**双侧证据：**

- ATO：`ato/executor.py` L481–485：`handoff = runtime_handoff.build(...)` **仅当** `run["kind"] == "resume" or turn > 1`，首轮 worker **无** machine handoff 事件（L487–490 `worker_handoff` 同理）。`_build_worker_prompt`（L28–65）首轮仍含 **完整** contract 与 `task_material.prompt_section`。
- 设计 P1 未显式排除首轮，易被理解为每轮 offer 均有 envelope。

**影响：** 首轮仅缺结构化 envelope，**非功能错误**，但与「每轮可核对来源」表述略有不齐。

**最小修改建议：** P1 场景表增加一行：「attempt 1 以冻结合同 + material 为准；handoff envelope 自 attempt 2 / resume 起」。或将 `build()` 扩展为首轮只读 projection（更小 diff 则写进 P1 local 包范围）。

**后续验证：** rollout 场景 C 步骤 3 复用；首轮读取 `execution` 无 handoff section 时显示 `not_applicable`。

---

### F-005｜级别：低

**原设计位置与主张：** P1 建议只读 evidence section `handoff`（`ato-design.md` L56）。

**双侧证据：**

- ATO：`task_arguments.py` L75–76 `evidence.section` 为 **封闭 enum**，无 `handoff`。`server/service.py` L182 对非法 section 抛 `TASK_CONTROL_UNSUPPORTED`。

**影响：** 属预期增量，但若遗漏 **OpenAPI/MCP/父任务 EVIDENCE_READS** 同步，cluster 混合版本会拒读。

**最小修改建议：** 在 rollout P1 包表中将 `task_arguments.py`、`workflows/interfaces.evidence_operation`、`cluster/node.py` evidence 路由列为 **硬依赖**（与 P0 `timeline` 相同）。

**后续验证：** schema 生成与静态枚举测试（后续授权）。

---

## 建议处置矩阵

| 建议包 | 处置 | 说明 |
| --- | --- | --- |
| P0 运行证据关联 | **修改后保留** | 方向正确；需 F-002 命名/边界、F-003 持久化落点 |
| P0a 本地投影 | **保留** | 与现网 events/usage/watchdog 互补 |
| P0b 集群证据 | **保留** | 复用 `cluster/service.py` / `node.py` 已有 evidence 分支模式 |
| P1 handoff / coverage | **修改后保留** | 澄清首轮（F-004）；只读 section 列入枚举（F-005） |
| P2 候选/评估 | **保留** | 矩阵修正 BM 表述（F-001）后可采纳 |
| 暂缓 DAG 动态编排 | **保留** | 与 `Engine` 冻结图一致 |
| Raven 全量 replay / Evolver 生产晋升 | **拒绝（迁入 ATO）** | 设计已排除，审查同意 |
| 独立 timeline 命名（若不与 trace 合并） | **合并/修改** | 见 F-002 |

---

## 已核对且未见问题的核心项

1. **observer_only：** `ato/spec.py` L116 `EXECUTION_POLICY`；`docs/observer-execution-policy.md` 与 `watchdog` 行为与主文档「无任务 wall-clock kill、quiet 不 STOP」一致（`ato/executor.py` `request_stop` L769+ 为有界 grace，非 wall-clock deadline）。
2. **执行认领与 PID：** `execute_run` → `claim_run_execution`（`executor.py` L332–356，`store.py` L979+）与设计主文一致。
3. **验收证据绑定：** `evidence.criterion_evidence`（`evidence.py` L25–59）product/run/base 失配时保持 pending，支持矩阵「模型完成不取代 host check / human accept」。
4. **父任务 receipt：** `collaboration.capture` / `read_receipts` / `acknowledge`（`collaboration.py` L52–135）游标 ack、不改 DAG 权威，与「P0 只加链接、不新队列」一致。
5. **材料 revision / INPUT_PENDING：** `task_material.record_uncovered`（`task_material.py` L167–170）与 Engine `_uncovered`（`engine.py` L157–158）放行逻辑与设计场景 C 一致。
6. **Recovery 幂等：** `runtime_recovery.record`（`runtime_recovery.py` L23–58）同 token 同 hash 返回原收据，未知不重放副作用。
7. **Raven 不宜直搬：** `dag_tool.py` / `dag_runner.py` 立即后台 `run_dag`、judge 路径（设计 `raven-source.md` §2）与 ATO `product.run_checks` / `joint_review` 分工不同——主文档「暂缓 live replan」判断成立。
8. **Raven `_watch_stall`：** raw 抽检与文档一致——提示、**不 FAIL 节点**（`dag_runner.py` L166+），与 ATO observer 政策相容。
9. **许可证：** Raven 根 `LICENSE` Apache-2.0（网络抽检）；设计 §6 提醒 NOTICE/AGPL 组件——采纳「机制借鉴、不引入上游制品」足够。
10. **分支 `9ffb100`：** 非 `d5f8b8f` 祖先（`git merge-base` 检查），主文档声明正确。

---

## 未验证 / 取证限制

| 限制 | 影响 |
| --- | --- |
| 未运行 ATO/Raven 服务、未构建、未行为测试 | 无法证实 provider 事件格式、集群断连场景的实际时序 |
| 本机无 Raven 稀疏工作树 | §5 Curator 实验模块正文未独立 blob 对照；依赖设计已标注的测试链接与 CONTEXT.md |
| 未读 `/Volumes/data/.codex/tasks/ato-raven-reference-design-20261129/spec.json` | 本任务以已提交四份设计为准；历史 spec 指令不覆盖本审查 |
| `main` 仅差异 MCP 启动参数 | P0 native 活动标识仍取决于实网 Codex app-server 协议（设计待决策表已列） |

---

## 建议修订顺序

1. **文档修正（阻断理解）：** F-003 持久化落点、F-001 矩阵措辞、F-002 trace/timeline 边界（不改代码亦可先合文档）。
2. **P0a：** 新事件 kind + 只读投影（含 `task_arguments` 枚举）；与 F-003 一致的原子写入策略。
3. **P0b：** 集群 evidence 与 capability 声明（`timeline_version` 等）。
4. **P1 local：** handoff 只读 section + prompt/envelope（含 F-004 首轮语义）。
5. **P1 cluster / P2：** 依赖前一阶段；P2 保持任务化评估，不新增常驻 Evolver 服务。

---

## 总评

Raven 参考设计在 **不侵蚀 ATO 冻结授权与结算主线** 的前提下，给出了可实施的 P0/P1 增量方向；对 Raven 能力的裁剪（不做动态 DAG、不做生产 Evolver）与源码证据相符。主要风险集中在 **P0 接口命名与持久化路径的文档精度**，以及能力矩阵对 **Basic Memory** 的轻微高估。完成上述修改后，建议按 rollout 文档依赖图分阶段实施；本审查**不构成**对原任务人工验收的替代。

**审查人：** Cursor 独立 worker（task-ed9d1265c65f47c78795f369b5288efe）
**完成时间：** 2026-11-29（静态审查）
