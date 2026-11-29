# QwenPaw 参考设计 — Cursor 独立审查报告

**任务 ID：** task-b269d3ab4f1142a0919749fa346ef07d
**审查基线：** 设计交付提交 `045cab27160a1eaa21231da5212f06d1d3f43a7d`（ATO 源码事实以 `d5f8b8f21072a46405f7778ddc0be8b6d7431cb7` 为准）
**对照 main（只读）：** `f1f74fc23e342d32caaa98496168ed8a508dcd76`
**审查方式：** 静态只读源码与公开固定提交取证；未运行服务、测试或参考项目。

---

## 总体意见

| 项 | 结论 |
| --- | --- |
| **采纳建议** | **需修改后采纳** |
| **覆盖范围** | 四份设计全文；ATO 基线 `ato/` 与 `docs/observer-execution-policy.md` 等交叉文档；QwenPaw `0853f0ca` 许可证与 P1a 对照机制抽样 |
| **信心水平** | **ATO 侧高**（工作树 `ato/` 与 `d5f8b8f` 无 diff）；**QwenPaw 侧中**（GitHub raw 抽样，未做全树调用链复核）；**行为/部署未验** |

设计对 ATO 与 QwenPaw 的职责边界、延期项（Cron/Channel UI/ReAct 宿主/自动换模）和 observer_only 约束的判断**大体正确且由源码支持**。P1a（普通原生通知投递不确定性）与 `codex_notify`「零退出无队列 ID」分支是**真实、可定位的缺口**。主要修订点在于：**P0 不应表述为从零构建三入口状态**，而应明确为在现有 `task_status_view` 上增加带来源/绑定的只读投影；**修正 `projections.py` 与部分 GitHub 行号引用**；P1a 实施顺序上**优先堵住 `sent` 无 receipt 的误报**，再谈 `attempt_id` CAS 扩展。

---

## 发现项（按严重度）

### F-001 · 高 · 普通原生通知未走 durable outbox（P1a 核心缺口属实）

| | |
| --- | --- |
| **原设计位置** | `docs/qwenpaw-reference/ato-design.md` §3；`docs/qwenpaw-reference-design.md` 能力矩阵「shared response driver / 部分具备」 |
| **原主张** | `dispatch_pending` 仅对父任务完成与 watchdog 进入 `claim/begin`；普通原生通知仍走旧 sender/result 分支，重启后存在发送与记账窗口。 |
| **ATO 证据** | `d5f8b8f` · `ato/observer.py` · `dispatch_pending` · L67–74：`durable_delivery = parent_completion or watchdog_notice`，仅此时 `claim_notification_delivery` / `begin_notification_delivery`；L74–94 普通路径直接 `send_fn` 后 `update_notification`。 |
| **QwenPaw 证据** | `0853f0ca` · `src/qwenpaw/channel_protocol/shared_response_driver.py` · `_send` / unknown 归档路径（抽样 raw 取证存在该类与持久 intent/unknown 处理）；与 ATO 父级 pull 机制**不同产品边界**，借鉴点合理。 |
| **触发条件** | 任务 `origin_kind=codex`、通知 `kind` 非 `parent_task_completion`/`watchdog`、存在 `target_session`。 |
| **影响** | 进程在 `send_queue_notice` 返回后、DB 更新前崩溃，或网络侧已投递但无 receipt 时，操作者无法像父级通知一样依赖 `unknown` + 对账协议。 |
| **最小修改建议** | 保留设计 P1a 方向：将**带 `target_session` 的普通 codex 通知** opt-in 纳入与 L67–74 相同的 claim/begin 路径；**不要**新建 Channel Manager。实施前在 `ato-design.md` 明确「仅 codex + 有 target」范围，避免 workflow 类 notice 误扩。 |
| **后续验证** | 按 `rollout.md` A4：合成 sender + claim 前后 kill-point；查 `notifications.state` 与 `list_notifications` 不回显 claim token（`ato/store.py` L1541）。 |

---

### F-002 · 高 · `exit 0` 且无队列 ID 仍记为 `sent`（设计已写，实施须列为 P1a 硬门槛）

| | |
| --- | --- |
| **原设计位置** | `ato-design.md` §3 末段对 `send_queue_notice` 的说明 |
| **原主张** | 严格 stdout 解析可证明队列 ID；零退出无 ID 分支仍缺回执，不能构造 `sent`。 |
| **ATO 证据** | `d5f8b8f` · `ato/codex_notify.py` · `send_queue_notice` · L90–99：`returncode == 0` 且未匹配 receipt 时 `return True, None, ""`。`ato/observer.py` L86–88：`if ok:` 则 `state="sent"`，`receipt_id` 可为 `None`。 |
| **QwenPaw 证据** | 不适用（ATO 自有 `codex queue` 集成）；QwenPaw 侧 driver 对 unknown 更保守，**不能**直接映射为 ATO 已具备同等语义。 |
| **触发条件** | `codex queue` 进程退出 0 但 stdout 未匹配 `Queued message … for thread …`。 |
| **影响** | 状态投影与 P0「delivery.state」误导为已投递；违背「无 receipt 不 sent」及 observer_only 下人工对账原则。 |
| **最小修改建议** | P1a 第一处改动：`observer.dispatch_pending` 在普通路径要求 `ok and receipt_id` 才 `sent`，否则 `unknown` 或保留 `begin` 后的 `unknown`；与 `codex_notify` 返回值契约一并文档化。**先于** `attempt_id` CAS。 |
| **后续验证** | A4/A5：mock sender 返回 `(True, None, "")`；status 不得为 `sent`；重复拉取幂等。 |

---

### F-003 · 中 · P0 优先级表述夸大：三入口已共用 `task_status_view`，缺口是投影元数据而非缺失视图

| | |
| --- | --- |
| **原设计位置** | `qwenpaw-reference-design.md` P0 表；`ato-design.md` §3「最小方案」 |
| **原主张** | P0「在共享 task 接口体现责任方、时间、回执」「消除三入口证据解释差异」。 |
| **ATO 证据** | `d5f8b8f` · `ato/executor.py` · `task_status_view` · L1078–1237：已含 `input`（`task_material.local_progress`）、`execution`、`delivery`、`completion_notification` 等。`ato/server/service.py` L186、`ato/workflows/interfaces.py` L236、`ato/cli.py` L330 均调用同一函数。`ato/projections.py` 仅 `task_summary`/`inbox_page` 等列表投影（L1–29），**不参与**任务状态语义。 |
| **QwenPaw 证据** | Console/channel 多入口各自状态机（`source-trace.md` Q2）；与 ATO 集中式 task authority **不适用照搬**。 |
| **触发条件** | 操作者对比 CLI / REST / MCP 同一 `task_id`。 |
| **影响** | 若按 P0 理解为「新建共享状态层」，易重复实现并破坏现有字段兼容；实际工作量应是**薄包装** + 文档契约。 |
| **最小修改建议** | 将 P0 改名为「统一只读投影契约（v1）」：在 `task_status_view` 输出上**可选**增加 `source`/`observed_at`/`binding`/`reason_code` 子对象；删除或降级对 `projections.py` 的依赖表述；示例 JSON 标注「建议字段」与「已存在字段」对照表。 |
| **后续验证** | A1：三入口字段子集一致；集群子视图见 `ato/cluster/node.py` L151 仍基于同一函数时的差异说明（node observation 时间戳）。 |

---

### F-004 · 中 · `begin_notification_delivery` 后 `update_notification` 无状态/attempt CAS（P1a 方案必要，但当前基线更弱）

| | |
| --- | --- |
| **原设计位置** | `ato-design.md` §3 对 `Store claim/begin/update` 与 `attempt_id` 的提案 |
| **原主张** | `begin` 提交后可能已有外部副作用；结果更新需 `notice_id + attempt_id + binding` CAS；重复结算幂等。 |
| **ATO 证据** | `d5f8b8f` · `ato/store.py` · `begin_notification_delivery` L1514–1520：提交后 `state='unknown'` 且 `receipt_id=NULL`（claim 丢弃）。`update_notification` L1522–1530：无 `WHERE state=?` 或 attempt 校验。父级路径在 L79–85：`unknown` 统计后 `continue`，依赖 `begin` 已写入的 `unknown`。 |
| **QwenPaw 证据** | `shared_response_driver` 侧 route/attempt 与 receipt store（`source-trace.md` Q2 外链）；语义上支持设计中的 attempt 绑定思路。 |
| **触发条件** | 多 Observer 实例、重启、或迟来回执与新一轮 claim 交错（当前 Observer 有锁 `ato/observer.py` L187–193，但**不能**替代 DB CAS）。 |
| **影响** | 单实例下尚可；版本升级或多写者时可能覆盖 `unknown`/`sent`。 |
| **最小修改建议** | 采纳设计 §3 的 `attempt_id`（可哈希 claim token）与条件更新；**合并** F-002 修复，避免无 receipt 的 `sent` 抢先写入。 |
| **后续验证** | A4 多次重启 + 同 `notice_id` 重复 `update`；A7 老 Observer 与新 schema 共存策略（`rollout.md` §2 已述，保留）。 |

---

### F-005 · 低 · 部分 GitHub 永久链行号漂移

| | |
| --- | --- |
| **原设计位置** | `ato-design.md` §1 派发链 · `Engine` 链接 `#L118` |
| **原主张** | `Engine._reconcile_execution` 等符号位于引用行。 |
| **ATO 证据** | `d5f8b8f` · `ato/workflows/engine.py`：`_reconcile_execution` 定义在 **L125**（调用点在 L119）；`Service.call` L62 准确。 |
| **影响** | 审查与实施时一键跳转失败，不改变世界行为结论。 |
| **最小修改建议** | 维护文档时改为符号锚点或校正行号；审查报告以 **SHA + 路径 + 符号** 为准。 |

---

### F-006 · 低 · main 分支未改变核心 P0/P1 模块（设计基线仍然有效）

| | |
| --- | --- |
| **原设计位置** | 全文默认 `d5f8b8f` |
| **事实** | `git diff --name-only d5f8b8f f1f74fc -- ato/` 未包含 `observer.py`/`store.py`/`executor.py`/`task_material.py`/`runtime_live.py`；变更限于 `adapters/codex*.py`、`cli.py`、`server/entrypoints.py` 等。 |
| **影响** | F-001–F-004 在 main 上**仍成立**；P2 Codex 细节若在 main 有增量，实施前应再读 adapter diff，**非**本设计逻辑错误。 |
| **最小修改建议** | 在 `ato-design.md` 脚注注明「notification / status 核心链截至 d5f8b8f；adapter 线若在 main 演进，P2 实施前 diff 复核」。 |

---

## 建议矩阵

| 建议 | 裁决 | 说明 |
| --- | --- | --- |
| P0 共享状态投影 | **修改** | 薄契约 + 元数据；不新建状态源；修正 `projections.py` 角色（F-003） |
| P1a 普通通知 outbox | **保留** | F-001/F-002/F-004 证实必要；先于新 origin |
| P1b 材料 `source` / handoff refs | **保留** | `runtime_handoff.build`（L23–74）已有 facts，无版本化 `source` 合理增量；与冻结 spec 并列叙述正确 |
| P2 adapter descriptor | **保留** | `adapters/base.py` 无静态 descriptor（基线检索无匹配）；与 `cluster/node.capabilities` 方向一致 |
| P3 Basic Memory 试点 | **保留** | 纯流程/人工；不要求 worker 调 BM；符合 AGENTS 边界 |
| 延期：Cron/Channel UI/ReAct/热加载/全工作区回滚 | **保留** | ATO 已有 DAG/admission/observer；QwenPaw 能力不适用或成本过高 |
| 条件：独立插件进程 / 只读 advisor | **延期** | 设计 §5–6 已写条件；无源码证明瓶颈前拒绝 |
| 直接引入 QwenPaw Channel Manager | **拒绝** | 设计 §3 取舍已否定；审查同意 |

---

## 已核对且未见实质性错误项

1. **observer_only**：`ato/spec.py` L116 `EXECUTION_POLICY`；`docs/observer-execution-policy.md` 与 `executor.execution_policy` 一致；设计未偷偷恢复 wall-clock kill。
2. **输入 / 覆盖 / live steer**：`task_material.freeze` L131–141、`runtime_live.Delivery.event` L68–124、`require_fresh_completion` L173–187 与矩阵「Console steer / 已具备」一致。
3. **父级 pull 回执**：`workflows/collaboration.py` `read_receipts` L101–118、`acknowledge` L121–135 单调 ack。
4. **集群 lease / fence**：`cluster/store.py` `fence` L476–481 与文档引用一致。
5. **请求去重 / 未决**：`request_journal.perform` L62–95 与 `REQUEST_UNRESOLVED` 语义。
6. **unknown 不盲重放**：`runtime_failure` / `runtime_recovery` 链路与 `ato-design.md` §1 异常恢复表一致（已 spot-check `observer.py` L79–85 与 `runtime_live.unknown` L64–65）。
7. **QwenPaw 许可证**：`0853f0ca` 根 `LICENSE` raw 取样为 Apache-2.0，与 `source-trace.md` 一致。
8. **排除项**（自建 Cron、Heartbeat 执行器、Code Mode 入 ATO）：与 `ato/workflows/engine` 显式 DAG 及 adapter 边界一致，**无重复造轮子**。

---

## 未验证 / 取证限制

| 限制 | 说明 |
| --- | --- |
| 参考项目运行行为 | 未安装/启动 QwenPaw；channel driver 持久去重、Cron misfire、ReMe 效果等均仍为设计中的**推断/未知**。 |
| QwenPaw 全树 | 仅对 `LICENSE`、`shared_response_driver.py` 等抽样 raw；`source-trace.md` 大量行号**未逐条回读**。 |
| 集群多节点现场 | `node_unreachable`、STOP 跨节点脚本见 `rollout.md` S3/A6，**无**本任务 RPC 实测。 |
| 真实 Codex 队列 | `codex queue` stdout 契约未对真实 provider 拨测；F-002 来自源码分支逻辑。 |
| 宿主交接 `9ffb100` | 设计已声明未合入；未检该分支 executor/store。 |
| main 上 adapter 差异 | `f1f74fc` 中 `codex_app_server.py` 等变更未全文 diff；不影响 F-001–F-004 结论。 |

---

## 建议修订先后顺序

1. **文档**：修正 P0 范围（F-003）、`projections.py` 与 Engine 行号（F-005）、footnote main/d5f8b8f（F-006）。
2. **实现（若授权）**：F-002 `sent` 门槛 → F-001 扩大 durable 至普通 codex 通知 → F-004 attempt CAS。
3. **P1b**：在 F-002/F-001 稳定后交付 `source` descriptor + handoff refs（与 P1a 可并行，但 handoff 不应依赖通知 receipt 误报修复）。
4. **P2/P3**：维持设计顺序；P2 首版仍不 provider 探测。

---

## 总评

QwenPaw 参考设计在**能力矩阵、权威归属、延期边界**上经得起 `d5f8b8f` 源码对照；对 QwenPaw 会话/频道/投递机制的提炼与 ATO task/DAG/evidence 模型的**不对齐**处理得当。需修改处主要是 **P0 实施范围表述**与 **P1a 与现有 `sent` 逻辑的优先级**，避免实施误解为「重建状态层」或「仅文档化已存在 outbox」。在完成上述文档修订并承诺 F-002 为 P1a 第一补丁后，**建议主控采纳为实施输入**；人工 acceptance 仍须按 `rollout.md` 矩阵在隔离 fixture 中执行，本审查**不构成**方案通过。

---

*审查人：Cursor worker（task-b269d3ab4f1142a0919749fa346ef07d）· 仅新增本文件*
