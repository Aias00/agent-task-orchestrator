# LobeHub 参考设计 — Cursor 独立审查报告

**任务 ID：** `task-7ee2839c9e764692921f51ae20067ed9`
**设计基线提交：** `988becc9978128b041134f29dd4936852d0beec2`
**ATO 源码对照提交：** `d5f8b8f21072a46405f7778ddc0be8b6d7431cb7`（与本工作树 `ato/` 一致；`git diff d5f8b8f..HEAD -- ato/` 为空）
**LobeHub 对照提交：** `1a918627564baeb4a349228acc877e36059fbc4d`（经 GitHub raw 只读取证，未克隆运行）
**主仓库 `main` 快照（差异参照）：** `f1f74fc23e342d32caaa98496168ed8a508dcd76`（`ato/` 相对 d5f8b8f 仅 6 文件约 220 行，主要为 `server/listener.py` 与 Codex MCP 排除，未改变本审查所涉核心编排/验收路径）

## 总体意见

| 项 | 结论 |
| --- | --- |
| **采纳建议** | **需修改后采纳** |
| **审查覆盖** | 主文档 6 份 + 历史 `spec.json` 需求对照；ATO `ato/` 与相关 `docs/` 静态追链；LobeHub 关键机制双侧抽样（验收 carry-forward、任务图 canceled、许可证） |
| **信心水平** | **中高**（ATO 本工作树可逐行核对）；**中**（LobeHub 依赖固定 SHA 远程片段，未行为验证）；**低**（真实服务、provider、跨设备运行） |

设计在能力差距、Observer 不变量、拒绝群聊 supervisor/反向连接默认、以及 LobeHub 许可证边界等核心判断上**与双侧源码大体一致**，P0 优先级（证据可读性、事件边界、父子解释）合理。主要修订点集中在：**避免与既有 `task_status.explain` / `native_*` 事件读模型并行再造**、**收敛 P1 验收复用的首版数据面**、以及**在 delivery 中更明确“扩展现有投影”而非新子系统**。未发现需阻断全文推翻的单一事实错误。

---

## 分级发现

### F-001｜级别：高

| 项 | 内容 |
| --- | --- |
| **原设计位置与主张** | `control.md` P0-C：新增结构化 `dependency_explanation`（含 `blocked_by` 理由、产物指针、`dispatchable_now`）；`delivery.md` P0-D：status 可选附加该字段。 |
| **ATO 证据** | `ato/workflows/interfaces.py` 中 `child_view` 已对每子节点输出 `dependencies`（含上游 `status`）、`blocked_by`（仅直接依赖 task_id）及 `task_status.explain(...)` 生成的 `explanation`（含 `phase: dependency_wait` / `code: DEPENDENCIES_PENDING`）。`ato/workflows/engine.py` 在 pending 时仅将**直接**未 `passed` 依赖写入 `blocked_by`，不传 product/receipt/manifest 级原因。 |
| **LobeHub 证据** | `apps/server/src/services/taskGraph/index.ts`（`1a918627…`）在规划中区分 satisfied / blockedExternally / 缺失边，并将 `completed`/`canceled` 视为上游可满足（`TERMINAL_STATUSES`）；设计文档已正确声明**不得**照搬 canceled 规则。 |
| **触发条件** | 实施 P0-C 时若新增平行 JSON 字段而不先扩展 `explain` / `child_view`，将出现 CLI/REST/MCP 两套阻塞语义（`explanation.phase` vs `dependency_explanation`）。 |
| **影响** | 读模型漂移、集群与本地投影不一致、运维脚本需选字段。 |
| **最小修改建议** | 将 P0-C 定义为：**在现有 `child_view` + `task_status.explain` 上增量扩展**（例如 `blocked_by` 元素增加 `child_key`、`reason`、`product_id`/`receipt_id` 指针），`dependency_explanation` 若保留则作为 `explanation` 的结构化子对象而非并列顶字段。P1 预览只读调用同一 gate 函数。 |
| **后续验证** | 合成 DAG fixture：对照同一快照下 `ato status --child-task-id` 与拟议 preview API，`explanation.phase` 与扩展 `blocked_by` 一致；预览 HTTP 不产生 `reserve`/`_save` 调用（设计 C4，实施时测）。 |

### F-002｜级别：中

| 项 | 内容 |
| --- | --- |
| **原设计位置与主张** | `runtime.md` P0-B：统一 `event_version` envelope、`idempotency_key`、新 kind 幂等索引；跨适配器读模型。 |
| **ATO 证据** | `ato/store.py`：`events` 表仅为 `(task_id, run_id, kind, detail_json, created_at)`，**无**幂等键列。`ato/adapters/codex_app_server.py` 已经 `self.event("native_turn_started" \| "native_turn_terminal" \| "native_input_*")` 写入同类 events；`ato/watchdog.py` 将 `native_turn_*` 与 run 关联；`ato/runtime_live.py` 对 `native_input_offered/ack/rejected` 有完整状态机。 |
| **LobeHub 证据** | `packages/heterogeneous-agents/src/types.ts` + `apps/server/src/services/heterogeneousAgent/index.ts`（`1a918627…`，设计所列链接）体现 ingest/finish 分流与事件类型；静态未跑通全链路。 |
| **触发条件** | 按草案另起一套 `runtime_events_v1` 并行 kind，而不映射既有 `native_*` / `checks_finished`。 |
| **影响** | trace 分页、Observer 关联、live input 对账需双读或迁移；违背 delivery「优先扩展现有表/事件」。 |
| **最小修改建议** | P0-B 首版：**规范化和补全既有 `native_*` detail 字段**（run/attempt/node/sequence），新 envelope 作为 `detail_json` 内 `schema` 升级；仅对**新**外来源（非 codex app-server）引入新 kind。幂等索引设计为 `(task_id, run_id, kind, idempotency_key)` 部分唯一索引，并文档化与 `runtime_live` 去重的关系。 |
| **后续验证** | B1–B3 合成：重复 steer、乱序 terminal、伪造 stdout 不升格为终态；`list_events` 与 cluster trace 分页 cursor 不回滚到旧 run。 |

### F-003｜级别：中

| 项 | 内容 |
| --- | --- |
| **原设计位置与主张** | `evidence.md` P1-A：首版即绑定 `coverage profile`、`tree_digest`、`scope_digest`、环境指纹与 v2 `verification_manifest`。 |
| **ATO 证据** | `ato/product.py` `run_checks` 对冻结 acceptance **全量**执行 command criteria（L377–388）。`ato/executor.py` `_check_product` 调用 `run_checks` 后 `save_checks`（L117–138）。`ato/evidence.py` `criterion_evidence` 仅做**当前产品快照**下的只读有效性投影，无闭包/复用判定。`ato/store.py` `save_checks` 按 `task_id/run_id/attempt` 幂等，无「验证代次」键。 |
| **LobeHub 证据** | `carryForward.ts`（`1a918627…` L48+）按 `sourceRunId`/`checkItemId` 携带 `carriedFrom` 元数据；未见等价于 ATO「宿主 coverage profile」的单一关卡（设计推断：LobeHub 复用更偏运行结果模型）。 |
| **触发条件** | P0-A shadow 与 P1-A 启用同一套重型 digest/profile 迁移。 |
| **影响** | 首版实现面过大，阻碍 P0「只读判定」上线；profile 错误可能导致 false pass 风险被设计本身标为高，但工程上易拖延 P0。 |
| **最小修改建议** | **拆分**：P0-A 仅持久化「逐 criterion 绑定元数据 + shadow eligibility（reused/invalid/unknown）」且**不跳过执行**；P1-A 再引入 profile 与实跳过。首版闭合范围证明先限「单命令 + 声明 closed_scope 列表」而非 whole_tree digest。 |
| **后续验证** | A1 shadow：计数器证明仅 API/package 重跑；A2 无 profile 全量回退；未授权 preview 零子进程。 |

### F-004｜级别：中

| 项 | 内容 |
| --- | --- |
| **原设计位置与主张** | `evidence.md`「来源与时间」：单独使用 `receipt_id` 无法区分实际执行来源。 |
| **ATO 证据** | `ato/product.py` L423–425：`receipt_id = sha256(canonical_json({task_id, criterion_id, state, invocations}))`，**不含 `run_id`/`attempt`**，故跨尝试内容相同 argv 可产生相同 `receipt_id`。`ato/store.py` `checks` 表与 `criterion_checks`（L1076+）以 `(run_id, attempt, criterion_id)` 绑定并含 `superseded` 逻辑。 |
| **LobeHub 证据** | carry-forward 使用 `checkResultId`/`verifyRunId` 指针（见 F-003 LobeHub 段）。 |
| **触发条件** | 操作员或 API 只展示 `receipt_id` 而不展示 run/attempt/evidence_id。 |
| **影响** | 表述略绝对化，易误导实施忽略现有表结构。 |
| **最小修改建议** | 文案改为：**`receipt_id` 不是全局唯一执行指纹**；对外判定记录必须暴露 `(run_id, attempt, evidence_id 或 checks 行 id)`。P0-A manifest 指针应引用 store 行主键，而非仅 `receipt_id`。 |
| **后续验证** | 同一 criterion 两次尝试 UI/API 同时显示 run_id 与 receipt_id；复用指针指向源 attempt。 |

### F-005｜级别：低

| 项 | 内容 |
| --- | --- |
| **原设计位置与主张** | `runtime.md` P0-B 能力三层 `declared/diagnosed/verified`；baseline 称 ATO 缺跨适配器能力证据。 |
| **ATO 证据** | `ato/cluster/node.py` L29–42 `capabilities()` 已通过 `doctor_all` 返回 `codex_app_server: {declared, installed, provider_verified: None}` 等；`ato/adapters/base.py` L487+ `doctor_all` 将版本探测与执行约束分离。 |
| **LobeHub 证据** | 异构 registry + adapter 协商（设计 baseline 表第二行引用链）。 |
| **触发条件** | 实施时新建 capability 子系统而非扩展 `capabilities()` 字典。 |
| **影响** | 重复抽象、集群节点协议版本碎片化。 |
| **最小修改建议** | baseline/control 明确写「**扩展 `node.capabilities` / `doctor_all` 输出 schema**」，第三层 `verified` 写入可选 witness 数组，与现有 `provider_verified: null` 对齐命名。 |
| **后续验证** | B4：替换二进制后 diagnosed 变、verified 不继承；读 API 不触发模型调用。 |

### F-006｜级别：低

| 项 | 内容 |
| --- | --- |
| **原设计位置与主张** | `delivery.md` 共享契约：`evidence?section=verification_plan` 等新区段。 |
| **ATO 证据** | `ato/workflows/interfaces.py` L246–258 `evidence_operation` 已将 `section` 路由到 `manifest`/`runtime_usage.SECTIONS`/`diff`/`reviews`/`trace`/`execution`，**尚无** `verification_plan`。 |
| **LobeHub 证据** | 不适用（读模型为 ATO 自有）。 |
| **触发条件** | 新段绕过 `evidence_operation` 在 CLI/HTTP/MCP 三端分叉实现。 |
| **影响** | MCP 与 REST 能力漂移。 |
| **最小修改建议** | P0-D 实施清单显式列出：**在 `evidence_operation` + `task_arguments.OPERATIONS` 单点注册** section 枚举；集群 `workflow_service` 与 local `Engine` 共用投影函数。 |
| **后续验证** | I1：同一 section 从 CLI/REST/MCP 返回一致 `schema_version` 与 task binding。 |

---

## 逐建议矩阵

| 建议包 | 裁决 | 说明 |
| --- | --- | --- |
| P0-A 证据绑定与影子判定 | **保留（修改）** | 收敛首版字段；见 F-003、F-004 |
| P0-B 事件与能力事实 | **修改** | 扩写 `native_*` 与 `doctor_all`，避免平行事件子系统；见 F-002、F-005 |
| P0-C 父子依赖解释 | **修改** | 并入 `explain`/`child_view`；见 F-001 |
| P0-D 共享读接口 | **保留** | 单点 `evidence_operation`；见 F-006 |
| P1-A 本地受限复用 | **延期（部分）** | profile/whole_tree 延后；shadow 留在 P0 |
| P1-B 材料装配 | **保留** | 与现有 `task_material`/`runtime_handoff` 一致 |
| P1-C 已有任务预览 | **保留** | 须与 P0-C 共用 gate |
| P1-D 经验提案 | **保留** | 首包只读提案，符合 ATO 边界 |
| 后置 N 反向通道 | **延期** | 与原文一致 |
| 后置 W 受授权应用 | **延期** | 与原文一致 |
| 群聊 supervisor | **拒绝（引入）** | 与 DAG 重复 |
| 内化 AgentRuntime 循环 | **拒绝（引入）** | `get_worker_runner` 边界成立 |
| LobeHub Signal 队列 | **拒绝（引入）** | 设计已拒绝 |

---

## 已核对且与源码一致（无确认问题）

1. **全量独立检查**：`product.run_checks` + `_check_product` 路径证实「缺按项复用/失效闭包」判断成立（`d5f8b8f` `ato/product.py` L374–434，`ato/executor.py` L117–138）。
2. **只读证据投影**：`evidence.criterion_evidence` 按当前 `product_id`/`run_id` 与 check 行匹配，无复用计划（`ato/evidence.py` L25–58）。
3. **父子 DAG 与产物**：`Engine._reconcile_execution` 要求 verified 产品与输入覆盖；`blocked_by` 仅直接依赖且需 `passed`（`ato/workflows/engine.py` L125–164、L390–406）；**不适用** LobeHub `canceled` 满足边（LobeHub `taskGraph/index.ts` L14–22、L68）。
4. **Observer 无任务 wall-clock kill**：`docs/observer-execution-policy.md` 与代码/tests 一致；设计约束未提议静默 STOP（静态：policy 文档 + `ato/observer.py` 采样循环无 run deadline）。
5. **直连集群 RPC、无反向连接**：`ato/cluster/transport.py` `NodeClient.call` 仅出站 HTTPS POST（L19–57）。
6. **Worker/Review 边界**：`WorkerRequest`/`ReviewRequest` 与 `get_worker_runner`/`get_reviewer_runner` 分离（`ato/adapters/base.py` L34–79、L471+）。
7. **实时输入与 steer 语义**：`codex_app_server.Session.steer` 处理 `activeTurnNotSteerable`、turn 绑定（`ato/adapters/codex_app_server.py` L276–299），与 `runtime.md` 场景 B 一致。
8. **许可证**：LobeHub 根 LICENSE 为 Community License（`1a918627…/LICENSE` 文首），设计警示有效。
9. **基线边界**：`9ffb100` 非 `d5f8b8f` 祖先（`git merge-base --is-ancestor` 失败）；设计未将未合并分支当作事实。
10. **后置项合理**：群聊 supervisor、设备通用隧道、内化 LLM 循环 — 设计与 ATO 职责划分一致。

---

## 未验证与取证限制

| 限制 | 说明 |
| --- | --- |
| 未运行 LobeHub / ATO 服务 | 所有 LobeHub 机制除抽样 raw 文件外，依赖设计内链接与本次 curl 片段 |
| 未行为测试 | 验收矩阵 A1–I2 仅作后续方案，本轮未执行 `scripts/run_tests.py`（任务授权排除） |
| `main` 漂移 | `f1f74fc` 含 MCP listener 小改，不改变本报告对 d5f8b8f 结论；若实施以 `main` 为准需重扫 `ato/server/listener.py` |
| 本地 `/tmp` 克隆 | 未使用；缺文件以 GitHub 固定 SHA 补足 |
| provider 真握手 | `provider_verified: null` 默认与 B4「合成后再采 witness」相符，未实测 |

---

## 建议修订顺序

1. **文档收敛（无代码）**：按 F-001、F-002 合并 P0-C/P0-B 与现有 `explain`/`native_*` 叙述；按 F-003 拆分 P0-A 与 P1-A 数据面。
2. **P0-D 契约草案**：注册 section 与错误码（F-006），冻结读 envelope 再动存储。
3. **P0-A + P0-C 实现**：影子判定与依赖解释同批交付，避免 status 语义分裂。
4. **P0-B 事件规范化**：迁移/包装既有 kind，再加索引。
5. **P1 包**：在 P0 读路径稳定后按矩阵启用；复用执行跳过最后上线。

---

## 总评

该参考设计**完成了 spec 要求的深度对照与阶段化路线**，对 ATO 不变量（冻结 spec、独立检查、人工 accept、unknown/STOP、Observer）把握准确，对 LobeHub 的**选择性吸收**而非移植的判断有源码支撑。主要短板是部分 P0 项在文档层面**像 greenfield 子系统**，而 ATO 在 `task_status`、`native_*` events、`evidence_operation`、`node.capabilities` 上已有可扩展锚点。按上文最小修订后，**适合作为实施拆分输入**；P1 重型验收复用与反向连接仍应保持默认关闭/后置。

---

*审查人：Cursor worker（静态只读）｜交付文件：仅本报告*
