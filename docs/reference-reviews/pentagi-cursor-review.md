# PentAGI 参考设计 — Cursor 独立审查报告

| 项 | 内容 |
| --- | --- |
| 审查任务 | `task-8b9fd56e6f984643ab5921ac0322b2d3` |
| 被审基线提交 | `bb75b94776f854eaebedea49878176ce30f974c7`（仅含 PentAGI 设计文档） |
| ATO 源码核对提交 | `a56573469b3941c542b9c48fa59f6cf5e97a74ec`（与原设计声明的分析基线一致） |
| PentAGI 固定提交 | `cffed9485aa1cca70762cd08a57ac62a80406258`（公开 raw 源码取证，无本地稀疏检出） |
| main 只读对照 | `f1f74fc23e342d32caaa98496168ed8a508dcd76`（见 F-007） |
| 审查方式 | 静态源码与文档；未运行服务、测试、容器或第三方项目 |

## 总体意见

**结论：需修改后采纳。**

原设计在优先级划分、明确排除 PentAGI 控制循环、复用 ATO 证据与验收链上方向正确，且多数「能力差距」与 `a565734` 源码一致。但在 P0/P1 契约层存在几处**低估已有实现**或**高估 Codex 可转译范围**的表述，若按字面实施可能造成重复接口或验收范围过大。修正上述条文并收紧 B 包协议前置条件后，可按 A→B→C→D→E 顺序推进。

**审查覆盖：** 主文档优先级与差距矩阵；`source.md` PentAGI 调用链与 ATO 基线 §6；`contracts.md` P0–P2；`acceptance.md` 迁移/包/场景/验收矩阵。**未覆盖：** 运行中部署、`runtime-status` 现场、PentAGI 商业构建与 Enterprise 插件链、Graphiti/Langfuse 全路径背压实测。

**信心水平：** 对 ATO `a565734` 核心路径（executor、evidence 路由、observer_only、cluster schema/wire）**高**；对 PentAGI 固定 tree 关键符号**中高**（HTTPS raw，行号与 GitHub 一致）；对「未来包」字段级设计**中**（拟议、未实现）。

---

## 按严重度排序的发现

### F-001｜级别：中

| 字段 | 内容 |
| --- | --- |
| 原设计位置 | `docs/pentagi-reference-design.md` §基线与证据口径：「本 worktree `git rev-parse HEAD` 为 ATO `a565734…`」 |
| 原主张 | 读者会认为整棵交付 worktree 的 HEAD 即 `a565734`。 |
| 双侧证据 | **ATO：** 本审查 worktree `git rev-parse HEAD` = `bb75b94776f854eaebedea49878176ce30f974c7`；`git merge-base HEAD a565734` = `a565734`（设计提交仅为文档增量）。**设计：** 同段随后正确写出 cluster schema 5、wire 1，与 `ato/store.py` `SCHEMA_VERSION = 5`、`ato/cluster/__init__.py` `PROTOCOL_VERSION = 1` 一致。 |
| 触发条件 | 实施者用「worktree HEAD」而非「ATO 分析基线 SHA」拉取源码或写验收。 |
| 影响 | 证据引用错位、与后续任务分支提交哈希混淆。 |
| 最小修改 | 将表述改为「ATO 行为分析固定于 `a565734`；设计文档交付提交为 `bb75b94`」。 |
| 后续验证 | 静态：设计 PR 中基线表与 `git merge-base` 一致即可。 |

### F-002｜级别：中

| 字段 | 内容 |
| --- | --- |
| 原设计位置 | `docs/pentagi-reference/contracts.md` §1 最小实现首段；差距表「缺统一的原生子活动视图」 |
| 原主张 | 「从 `WorkerRequest` 增加可选类型化活动回调」。 |
| 双侧证据 | **ATO `a565734`：** `ato/adapters/base.py` L33–51 `WorkerRequest` 已含 `on_activity: object = None`；`ato/executor.py` L369、`L501` 注入 `runtime_control.activity_recorder` 并传入 `WorkerRequest`；`ato/adapters/codex_app_server.py` L133–134 在合法通知时调用 `on_activity()`。**ATO 缺口（支持差距表）：** `activity_recorder`（`ato/runtime_control.py` L32–48）仅节流 `touch` 运行时文件，无结构化 kind/phase 落盘；`evidence_operation`（`ato/workflows/interfaces.py` L246–258）无 `activity` section；`runtime_usage.SECTIONS`（`ato/runtime_usage.py` L148）仅 `runtime`/`usage`/`incidents`。**PentAGI `cffed948`：** `backend/pkg/providers/performer.go` 工具链持久化与 `backend/pkg/tools/executor.go` Toolcall 日志（原 `source.md` §1.5 已述）— 对比说明 ATO 缺的是**可查询关联视图**，非执行钩子。 |
| 触发条件 | 按契约新建平行 `WorkerRequest` 字段或第二回调通道。 |
| 影响 | 重复 API、adapter 分叉、与 reviewer/product 已有 `on_activity` 传参不一致。 |
| 最小修改 | 契约改为「扩展现有 `on_activity`/`activity_recorder` 为类型化、可落盘事件；P0-A 先只读投影」。差距表保留「无统一视图」，删除「增加回调」措辞。 |
| 后续验证 | 行为方案：单任务 app_server turn，断言 `events` 或 activity section 出现 `tool/*` 类 kind，且 `on_activity` 仍为单注入点。 |

### F-003｜级别：中

| 字段 | 内容 |
| --- | --- |
| 原设计位置 | `contracts.md` §1：`Session.receive` 可对稳定 item 通知做 allowlist 转译 |
| 原主张 | Codex opt-in 路径已接近完整原生子活动证据源。 |
| 双侧证据 | **ATO：** `ato/adapters/codex_app_server.py` L107–155 `receive` 校验 `threadId`/`turnId` 后，对通知仅无参 `on_activity()`；结构化处理限于 `turn/completed`、`item/completed` 中 `agentMessage`/`fileChange`（L135–144），未见通用 `tool/*` item 白名单落盘。**PentAGI：** `performer.go` L323–327 对重复工具达阈值硬中止链（`errors.New`），与原设计「计数仅可产生建议、ATO 禁用自动终止」对照合理，但说明原生侧信号丰富且语义需协议版本门控。 |
| 触发条件 | B 包在未冻结 app_server item schema 时承诺跨 CLI 版本稳定语义。 |
| 影响 | 假阳性 activity、与 batch `worker_dispatch_*` 边界冲突、验收场景一无法达到「稳定 event ID」承诺。 |
| 最小修改 | §1 拆成「batch：沿用 `worker_dispatch_open`/`worker_finished`/`worker_usage`」「app_server：单独授权包 + `unsupported` 默认」；删除「已可转译」推断，改为「可增量挂钩，项级语义待协议核对」。 |
| 后续验证 | 隔离假 peer + 固定协议 schema 快照测试（设计已写，不本次运行）。 |

### F-004｜级别：低

| 字段 | 内容 |
| --- | --- |
| 原设计位置 | `acceptance.md` 包 A「零 schema 变化」vs `contracts.md` §1「SQLite `events` 新版本 kind」 |
| 原主张 | 读路径与写路径对 schema 的假设未在同一页显式分层。 |
| 双侧证据 | **ATO：** `ato/store.py` L16 `SCHEMA_VERSION = 5`，事件写入均走既有 `append_event`；只读 `runtime_usage.read` 不依赖新 kind。**设计：** 包 A 表写「零 schema 变化」；包 B 写「显式迁移」— 逻辑可并存但 §1 落盘段落未指向 B。 |
| 影响 | 实施者可能在 A 包误加写入 kind 触发迁移争议。 |
| 最小修改 | `contracts.md` §1 首段加注「持久化写入归属包 B；包 A 允许聚合既有 kind 的只读投影」。 |
| 后续验证 | 验收矩阵 A 行：升级后旧 hash 不变（设计已有）。 |

### F-005｜级别：低

| 字段 | 内容 |
| --- | --- |
| 原设计位置 | `contracts.md` §3 资源回执 v1 字段全集 |
| 原主张 | 尽快引入与 PentAGI 容器生命周期对标的 `resource_id` 状态机。 |
| 双侧证据 | **ATO：** `ato/process.py` `stop_pid_group` + `birth`；`ato/executor.py` L769+ `request_stop`；`ato/runtime_control.py` `runtime_run_owner` / `activity_recorder`；`runtime_failure.pending` 占用语义（`source.md` §6.2 已对齐）。**设计：** 主文档 P1「按需求启用」与 acceptance 包 D「无受管资源则进程回执即可」— 与源码一致。 |
| 影响 | 无受管 Docker 场景过度设计 D 包。 |
| 最小修改 | 保持延期默认；在包 D 表「退出条件」首行强调「无 `adapter` 可证外部资源 ID 时不实现 container 态」。 |
| 后续验证 | 场景二 STOP/PID 复用（验收矩阵 D 行）。 |

---

## 未发现需升格的问题（已核对）

以下原结论与 `a565734` 双侧证据一致，**无确认缺陷**：

1. **observer_only / 无 wall-clock kill：** `ato/spec.py` `EXECUTION_POLICY`；`docs/observer-execution-policy.md` L3–20；`ato/watchdog.py` `Sampler` 周期采样 L429+，无任务静默 kill。与 PentAGI `repeatingDetector` 硬中止（`performer.go` L323–327，`helpers.go` L29 `RepeatingToolCallThreshold`）对比结论成立。
2. **活动终态不结算产品：** `contracts.md` §1「活动终态从不触发 `settle_owned_run`」与 `executor.py` 结算仅在 worker 结果/host check 路径一致（静态调用链，非额外编造）。
3. **P0 证据分页缺口：** `ato/server/service.py` L174–182 仅允许 `runtime_usage.SECTIONS` 与 `status/diff/trace/reviews`；拟议 `section=activity` 为增量，非错认已存在。
4. **P1 监督缺观察版本绑定：** `watchdog.findings`（`watchdog.py` L203–246）产出告警码，无 `proposal_id`/`input_revision`/`spec_sha256` 字段；`task_status.explain`（`task_status.py` L44+）解释阶段，非计划建议契约— P1 方向成立。
5. **cluster 固定 placement / journal：** `ato/cluster/store.py` lease/claim；`ato/cluster/journal.py`；与原设计差距表 Docker 行「保留 ATO 控制面」一致。
6. **排除第二套队列/GraphQL/默认外发遥测：** 对照 `contracts.md` §1 背压段与 ATO 无对应模块— 合理。
7. **PentAGI 许可证 NOTICE vs `go.mod` SDK 版本：** `source.md` §5 双侧核对与 MIT 推断— 保留待核实，未作为 ATO 实施依据。
8. **main `f1f74fc` 未推翻差距结论：** 相对 `a565734` 仅 `ato/adapters/codex.py`、`codex_app_server.py` 小 diff（22 行级），不改变 F-002/F-003 结论。

---

## 逐建议矩阵

| 建议/包 | 处置 | 说明 |
| --- | --- | --- |
| P0 关联运行/原生与宿主证据（A+B） | **修改后保留** | 收紧契约表述（F-002、F-003、F-004）；先只读再写入。 |
| P1 监督建议与材料来源（C） | **保留** | 复用 Watchdog + `task_material`/`runtime_handoff`；勿引入模型自动改 DAG。 |
| P1 执行环境回执（D） | **延期/按需求** | 默认进程+STOP 已够用（F-005）。 |
| P2 适用性与经验引用（E） | **保留** | 诊断优先；无第二记忆库。 |
| 排除模型循环/容器 socket/第二队列 | **保留** | 与 ATO 架构一致。 |
| GraphQL 订阅式活动推送 | **拒绝** | 设计已排除；PentAGI channel 丢事件（`source.md` §4）不支持照搬。 |
| pgvector/Graphiti 存储 | **拒绝/延期** | 无 ATO 验收语义。 |

---

## 未验证 / 取证限制

| 限制 | 说明 |
| --- | --- |
| 无 PentAGI 本地 tree | 依赖 `cffed948` GitHub raw；Enterprise/MCP 插件链未核实。 |
| 无运行态 | schema 现场、混合版本、provider 真行为、Docker 隔离强度未测。 |
| 无 `f1f74fc` 全量 diff | 仅抽查 `ato/` 与 observer 文档；其它目录若有行为变更未纳入。 |
| PentAGI 稀疏目录 | 未逐文件核对 tree 完整性；关键路径已 curl 取证。 |
| 宿主交接分支 `9ffb100` | acceptance 已标注 merge-base；未展开 diff，不推翻本审查。 |

---

## 建议修订顺序

1. 修正基线表述（F-001）与 WorkerRequest/Codex 契约（F-002、F-003）。
2. 明确 A/B schema 分层（F-004）。
3. 定稿 P0 只读 activity 投影字段与 `evidence_operation` 扩展点。
4. 冻结 app_server item allowlist 验收为独立授权任务后再开 B 包写入。
5. C 包建议状态机与 P1 验收场景三对齐。
6. D/E 维持按需与诊断默认。

---

## 总评

PentAGI 参考设计**可作为 ATO 增量演进的架构输入**，核心判断（证据关联优先、验收链不分权、observer 不升格为执行者）与 `a565734` 源码吻合。需修改处集中于**契约与现状对齐**及**Codex 协议范围**，不属于方向性错误。完成上述修订后建议采纳；实施仍应遵循 acceptance 矩阵与 synthetic fixture 测试授权，不以本审查替代人工验收或运行核验。

---

*审查人：Cursor worker（task-8b9fd56e6f984643ab5921ac0322b2d3），静态只读，仅新增本文件。*
