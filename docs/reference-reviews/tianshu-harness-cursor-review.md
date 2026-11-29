# Tianshu-harness 参考设计 — Cursor 独立审查报告

**任务 ID：** `task-cc08287e552e4236b9746294702a5f04`
**审查基线：** 原设计提交 `2ed441536306e95d07f3e2d074a4d7a9a646d1e5`（ATO 源码对照固定于 `d5f8b8f21072a46405f7778ddc0be8b6d7431cb7`；Tianshu 固定于 `2d0b22e0b3554686e1e4131f8bdc568ef768e060`）
**审查方式：** 静态只读源码与文档交叉核对；未运行双侧代码、测试或部署。

## 总体意见

| 项 | 结论 |
| --- | --- |
| **采纳建议** | **需修改后采纳** |
| **审查覆盖** | 主文档优先级与「不建议项」；`design.md` P0/P1/P2 四包；`source-analysis.md` 能力矩阵与 Tianshu 五类机制；`rollout.md` 依赖与验收场景；双侧 P0/P1 主张与 ATO 既有 shared task 入口 |
| **信心水平** | **中高**：本工作树 `ato/` 与基线 `d5f8b8f` 一致（仅其上叠加设计文档提交）；Tianshu 核心路径经 GitHub 固定 SHA 抽读核对；`main` 上 `f1f74fc` 相对基线的 `executor/watchdog/evidence/task_material` 无额外提交（本仓可见历史），故结论不以「事后 main 变更」推翻 |

原设计在边界取舍（拒绝 CVM 全套 hook、星域打分、静默 kill、跨任务验证缓存）与 ATO 冻结契约、Observer、`verification_dispatch` 围栏等方面整体对齐源码。**未发现**应整包否决的方向性错误。主要修订点集中在：**能力矩阵「已具备」表述偏满**、**P0 契约占位与基线 prompt 的真实差距**、**派发绑定与既有 `task_material.offer` / `verification_dispatch` 的去重**，以及 **C1 应对 `task_status_view` 做抽取而非平行大 schema**。

---

## 发现项（按严重度）

### F-001｜高｜P0 契约占位未覆盖冻结 command `checks`

| 字段 | 内容 |
| --- | --- |
| **原设计位置与主张** | `design.md` §A：`criteria` 含 `id/kind/description`，敏感 argv 按权限处理；主文档 P0「完整契约投影」。`source-analysis.md` 能力矩阵行「`extractTaskContract` ↔ spec/executor」标 **已具备**。 |
| **ATO 证据** | `ato/spec.py`（`d5f8b8f`）L603–612：`kind=="command"` 时规范化冻结 `checks`（argv 列表）写入 `worker_contract.acceptance`。`ato/executor.py` L46–48：`_build_worker_prompt` 仅渲染 `- [id] (kind): description`，**未**序列化 `checks`。 |
| **Tianshu 证据** | `src/context/task-contract.ts`（`2d0b22e`）L318–363：`renderTaskAnchor` 仅注入 **最多 2 条** `successCriteria`，且为对话抽取文本，非宿主冻结 argv。 |
| **类型** | **事实**（基线缺口）+ **推断**（矩阵「已具备」过宽） |
| **触发条件** | 验收含 `command` 类 criterion 且 checks 细节未写在 `description` 中；操作者依赖 prompt/投影证明 worker 看到与宿主一致的检查命令。 |
| **影响** | P0 若只加 hash/绑定而不改 prompt 或授权只读投影，**仍无法**证明执行器获知冻结 argv；与 Tianshu anchor「部分成功标准」问题同质，但 ATO 侧权威在 spec 而非模型附录。 |
| **最小修改建议** | 矩阵改为 **部分具备**；§A 明确 **最小 P0**：在 `_build_worker_prompt`（或同等只读 `contract_view`）中按角色输出 `checks`（高权限完整 argv，低权限 hash+摘要）；`contract_sha256` 纳入规范化 criteria（含 checks）。 |
| **后续验证** | 合成 spec：description 故意省略 argv；对比 `prompt_sha256` 与 spec 中 checks 变更是否改变绑定；CLI `ato status` 只读视图与 prompt 一致。 |

---

### F-002｜中｜派发绑定与 `task_material.offer` 双事件分裂

| 字段 | 内容 |
| --- | --- |
| **原设计位置与主张** | `design.md` §A：在 `worker_dispatch_open` 附 `prompt_binding`（含 `prompt_sha256`、handoff/材料修订等）；事务在 adapter 调用前。 |
| **ATO 证据** | `ato/task_material.py` L144–149：`offer()` 在派发前写 `native_input_offered` 类事件，detail 含 `prompt_sha256`、`revision`、`attempt`。`ato/executor.py` L511–515：随后 `worker_dispatch_open` 仅 `{attempt, execution, side_effects}`。 |
| **Tianshu 证据** | `src/agent/session-persist.ts`（`2d0b22e`）L176–242：会话落盘与输入边界分离多通道；**不适用**于 ATO 合并策略，仅说明「多记录拼权威」需显式设计。 |
| **类型** | **事实**（双写点已存在） |
| **触发条件** | 崩溃发生在 `offer` 之后、`worker_dispatch_open` 之前，或两事件 detail 不一致。 |
| **影响** | 操作者对账需 JOIN 两类事件；设计若只扩 `worker_dispatch_open` 而不统一权威，增加 **重复字段与不一致窗口**。 |
| **最小修改建议** | **合并**：以 `worker_dispatch_open` 为唯一派发绑定权威，从 `offer` 迁入必要字段或让 `offer` 只保留材料语义并引用 `dispatch_open` 的 `event_id`；读投影单入口。 |
| **后续验证** | 注入崩溃夹缝；`runtime_failure.pending()` 与对账 UI 能否单条定位完整绑定。 |

---

### F-003｜中｜`dispatch_seq` 与基线身份模型未对齐

| 字段 | 内容 |
| --- | --- |
| **原设计位置与主张** | §A/C：`receipt key` / `evidence_id` 含 `dispatch_seq`；格式修复重试不同 seq。 |
| **ATO 证据** | 基线 `ato/` **无** `dispatch_seq` 符号；派发围栏用 `events.id` 单调序（`runtime_failure.py` L112–117 `ORDER BY id DESC`）。`ato/evidence.py` L35–36：`receipt_id` 绑定 check 行，**可跨 run 同值**（设计已警告）。 |
| **Tianshu 证据** | `src/tools/verification-identity.ts`（`2d0b22e`）L11–53：验证执行身份与会话指纹；**类比**「执行身份≠业务收据」，非直接接口。 |
| **类型** | **设计推断**（字段未落地） |
| **触发条件** | 同 attempt 安全重试、format_retry、或 check 与 worker 派发并存时对账。 |
| **影响** | 实施若引入 `dispatch_seq` 而未与 `events.id` / `verification_dispatch_open` 统一，消费者会出现 **两套序**。 |
| **最小修改建议** | 首版用 `events.id`（或 `worker_dispatch_open.id`）作 `dispatch_seq` 别名并文档化；C2 `evidence_id` 与 store 主键对齐；避免新概念重复。 |
| **后续验证** | 同 attempt 两次 dispatch 事件 id 递增；投影幂等读。 |

---

### F-004｜中｜C2 `check_binding` 与 `verification_dispatch` 重叠

| 字段 | 内容 |
| --- | --- |
| **原设计位置与主张** | `design.md` §C producer：`check_binding`、检查组 intent 字段集；在 `_check_product` 路径追加。 |
| **ATO 证据** | `ato/runtime_failure.py` L92–107：已有 `verification_dispatch_open`/`resolved`，`source: host_checks`，`execution/side_effects: unknown` 围栏。`ato/executor.py` L117–120：`_check_product` 已包在 `verification_dispatch` 内。 |
| **Tianshu 证据** | `src/tools/run-tests.ts`（`2d0b22e`）L531+：独立执行与回执；**不适用**平行 intent 命名。 |
| **类型** | **事实**（能力已部分存在） |
| **触发条件** | 检查进程在写 receipt 前崩溃；操作者查询「进行中的检查副作用」。 |
| **影响** | 新建平行 intent 类型会增加 `pending()` 分支与迁移成本。 |
| **最小修改建议** | C2 **仅扩展** `verification_dispatch_open` detail（`product_before`、`argv_sha256`、`input_revision` 等），不新增事件 kind；投影从同一 fence 读。 |
| **后续验证** | 检查中途 kill；`pending()` 仍为单条 open；落盘后 resolved。 |

---

### F-005｜中｜能力矩阵「已具备」夸大冻结合同传递到 worker

| 字段 | 内容 |
| --- | --- |
| **原设计位置与主张** | `source-analysis.md` 矩阵 L70：`extractTaskContract` / `renderTaskAnchor` 对 ATO `spec`/`executor._build_worker_prompt`/`task_material.freeze` — **已具备**。 |
| **ATO 证据** | 冻结权威在 DAG/spec/store（`spec.normalize`、tasks.spec_sha256）；传递见 F-001。`task_material.freeze` L131–141 只固化材料 snapshot，**不**补全 prompt 内 checks。 |
| **Tianshu 证据** | `task-contract.ts` `renderTaskAnchor`：对话权威锚，非跨节点冻结 spec（见 F-001 Tianshu 侧）。 |
| **类型** | **事实** + **文档不一致** |
| **影响** | 读者可能认为 P0 仅为 hash/可观测性装饰，低估 **prompt 内容增量**。 |
| **最小修改建议** | 矩阵改为 **部分具备**；主文档 P0 首句区分「权威已冻结」与「可核对投影/传递到 adapter 仍不足」。 |
| **后续验证** | 文档回归；矩阵与 §A 措辞一致。 |

---

### F-006｜低｜C1 `delivery_evidence` 与 `task_status_view` 重复面过大

| 字段 | 内容 |
| --- | --- |
| **原设计位置与主张** | §C：新只读 `delivery_evidence`；调用 `task_evidence` / `task_status_view`。 |
| **ATO 证据** | `ato/executor.py` L1078–1236：`task_status_view` 已含 `checks`、`criterion_evidence`、`review`、`acceptance`、`product`、`host_finalization`、`watchdog` 等。`ato/workflows/interfaces.py` L162–173：`task_evidence` 路由 execution/manifest。 |
| **Tianshu 证据** | 分离陈述 deliver/verify/review（`source-analysis.md` §提交验证）— **产品叙事**，ATO 已有字段聚合。 |
| **类型** | **推断**（重复风险） |
| **影响** | 直接新建大 schema 易导致 CLI/REST/MCP **双份维护**与漂移。 |
| **最小修改建议** | C1 首版：**抽取** `build_delivery_evidence(task_status_view 子集)` 纯函数，可选键嵌套于现有 status；推迟独立顶层命令。 |
| **后续验证** | 三入口同一 task 的 hash 一致；字段增减只改一处。 |

---

### F-007｜低｜B 进展解释需与 `progress_hash` 语义解耦

| 字段 | 内容 |
| --- | --- |
| **原设计位置与主张** | §B：`work_change` 与 `acceptance_milestones` 分离；不误用日志当验收。 |
| **ATO 证据** | `ato/watchdog.py` L169–178：`progress_obj` 含 `checks`、`steps`、`native_turn` 与 diff；L321–322：`changed` 同时比较 `progress_hash` 与 `diff_signature`。 |
| **Tianshu 证据** | Sensorium/收敛（`source-analysis.md`）— **不建议照搬**；设计已拒绝。 |
| **类型** | **事实**（基线混合 hash） |
| **影响** | 若只加 `progress_detail` 而不调整 reducer，**acceptance 变化仍推高** `progressing`，与 §B 目标部分冲突。 |
| **最小修改建议** | `progress_detail` 旁路写入 watchdog metrics；`progressing` 默认 **仅** 看 `work_change`；里程碑单独列表。 |
| **后续验证** | 场景 2（长检查 quiet + check receipt 出现）：`activity=quiet`，`acceptance_milestones` 更新，`observation.state` 不因 check 单独 flip progressing。 |

---

### F-008｜低｜外部引用与未验证链接

| 字段 | 内容 |
| --- | --- |
| **原设计位置与主张** | `tianshu-harness-reference-design.md` L24：`memory://shared/preferences/working-agreements`；rollout 宿主交接 `memory://` 历史项。 |
| **证据** | 本审查 **无法** 静态解析 `memory://` 或运行中 adapter/skills 版本。 |
| **类型** | **未验证** |
| **影响** | 不构成设计逻辑错误，但审查不能为其中主张背书。 |
| **最小修改建议** | 保留为操作者本地约定时，在 rollout 自审表标注 **审查外资料**。 |
| **后续验证** | 人工核对共享约定与验收授权是否仍有效。 |

---

## 逐建议矩阵

| 建议包 | 裁决 | 说明 |
| --- | --- | --- |
| **不建议：全套 CVM hook / Sensorium 打分 / 静默 kill / 运行时自提交测试 / 跨任务验证缓存 / 自管 provider 前缀** | **保留** | 与 `ato/spec.py` L116 `observer_only`、`runtime_failure.pending`、宿主 check 路径一致；Tianshu hook 无通用 CLI 控制权（`source-analysis.md` 已论证）。 |
| **H：9ffb100 合入前核对** | **保留** | 本仓 `git merge-base` 证实 `9ffb100` **非** `HEAD` 祖先；独立分支不得当现状。 |
| **A：P0 契约投影与派发绑定** | **修改** | 补全 command `checks` 传递；合并 offer/dispatch 绑定；`dispatch_seq` 对齐 `events.id`（F-001/002/003）。 |
| **B：P0 Observer 进展解释** | **修改** | 与 `progress_hash` 解耦（F-007）；保持只读、无 STOP/租约副作用（与 `watchdog.py` L63–64 政策一致）。 |
| **C1：P1 交付证据投影** | **修改后合并** | 抽取自 `task_status_view`，避免平行 schema（F-006）。 |
| **C2：P1 check producer 绑定** | **合并进** `verification_dispatch` | 扩展 detail，不新建 intent kind（F-004）。 |
| **D：P2 Basic Memory/skills 候选** | **延期** | 与 P0/P1 无硬依赖；设计边界正确（无 ATO 记忆表、无 worker 调 BM）。 |
| **独立 `contract_view` JSON 对外新命令** | **延期** | 先嵌 `status`/evidence；rollout 已说无同名命令，审查同意。 |
| **内部子 agent 身份投影（B 末节）** | **延期** | 设计已写首版延后；与 DAG child_task 冻结一致。 |

---

## 已核对且未发现问题项（摘要）

1. **observer_only / 无执行 wall-clock deadline**：`ato/spec.py` L116 `EXECUTION_POLICY`；`executor.execution_policy` 叠加 **legacy** timeout 元数据但不等于 Observer kill（L185–189）。
2. **派发前 durable fence**：`worker_dispatch_open` + `runtime_failure.pending()`（`executor.py` L513–515，`runtime_failure.py` L110–129）。
3. **材料修订与完成闸门**：`task_material.require_fresh_completion` / `INPUT_PENDING`（L173–187）与 rollout 场景 1 一致。
4. **Tianshu 提交 vs 验证分离（当前树）**：`delivery-gate-v2.ts` L202–225 遗留 RED/YELLOW **提示文案**；`source-analysis.md` 引用 `delivery-runtime-separation.test.ts` 与 v3.37.0 说明 — 抽读 `run-tests` 工具定义与 gate 片段与文档一致（**未跑测试**）。
5. **Tianshu TaskContract ≠ ATO 冻结 spec**：`renderTaskAnchor` 限 2 条 success（F-001 Tianshu 证据）；设计「不建议」平行 CVM 权威 **成立**。
6. **拒绝 shared cwd SessionRegistry claim**：Tianshu `session-registry.ts` 分析正确；ATO 用 worktree/宿主 Git/DAG（矩阵 deliver 行 **方向正确**，见 F-005 措辞修正）。
7. **验收证据快照绑定**：`evidence.criterion_evidence` 的 `snapshot_mismatch` / `superseded_check`（L37–45）与 §C 失效规则一致。
8. **unknown 输入投递**：`runtime_live.unknown` → `INPUT_DELIVERY_UNKNOWN`（`executor.py` L554–559）。

---

## 未验证 / 取证限制

| 限制 | 说明 |
| --- | --- |
| 未运行 Tianshu/ATO 测试与 CLI | 行为链依赖静态推断；`delivery-runtime-separation.test.ts` 等 **未执行**。 |
| 浅克隆 / 无 v3.36.1 对象 | 与原文一致；旧分支细节标 **待核实**。 |
| 运行中 cluster/REST/MCP/已装 skills | 未核验；capability 探测结论 **不适用**部署态。 |
| `memory://` 与 spec.json 历史授权 | 仅阅读 `/Volumes/data/.codex/tasks/.../spec.json` 取证范围，**不**构成执行指令。 |
| `main` @ `f1f74fc` | 本工作树父提交为 `d5f8b8f`，未见其后对核心 `ato` 文件的本地历史；若远端 main 另有变更需单独 diff。 |
| DeepSeek 缓存命中率等作者数据 | 设计已标宣传/未复验 — **同意**。 |

---

## 建议修订先后顺序

1. **文档一致性**：F-005 矩阵 + 主文档 P0 措辞（checks 缺口）。
2. **A 包数据模型**：F-001 prompt/checks；F-002 绑定单权威；F-003 序与 event id。
3. **B 包**：F-007 reducer 解耦；验证场景 2。
4. **C1 抽取**（F-006）→ **C2 扩展 verification_dispatch**（F-004）。
5. **H 包**：持续跟踪 `9ffb100` 合入，避免 recheck/settlement 双套语义。
6. **D 包**：P2 授权后再写实施任务。

---

## 总评

原设计对 Tianshu 的机制拆解（CVM 会话权威、hook 成本、交付/验证/审阅边界、验证回执身份）与 ATO 既有 DAG、材料修订、handoff、`verification_dispatch`、Observer 只读策略的 **对照可信**，拒绝项有双侧源码支撑。**无阻断级**「方向错误」或「重复造 DAG/调度内核」类问题。

采纳前建议按 F-001–F-007 **收紧最小实现**：P0 必须包含 **冻结 checks 的可核对传递**，绑定与围栏 **扩展现有事件** 而非并行系统，C1 **薄包装 `task_status_view`**。完成上述文档与契约修订后，可进入分阶段实施设计评审（行为验收仍依 rollout 矩阵，需单独授权）。

---

*审查人：Cursor worker（独立静态审查）｜`reviewer=null`*
