# CowAgent 参考设计 · Cursor 独立审查报告

| 字段 | 值 |
| --- | --- |
| 审查任务 | `task-0ce3225b3b7c45a7a87872ca7faee3e6`（Cursor worker，attempt 1） |
| 被审基线提交 | `c4f055eadd6bde3ed2a97dc716798c053aeb3275`（仅 `docs/cowagent-reference*` 设计交付） |
| ATO 源码固定基线 | `a56573469b3941c542b9c48fa59f6cf5e97a74ec`（本工作树 `ato/` 与该提交无 diff） |
| 对照 main（只读） | `f1f74fc23e342d32caaa98496168ed8a508dcd76`：`ato/store.py` 中 `list_events` 与基线相同，未发现削弱 P0 结论的后继变更 |
| CowAgent 固定点（抽样） | `817e6dc4701f12dae85c22e2929a7e7026faed1f`（`step_writer.py` 等经 HTTPS 只读核对） |
| 审查方式 | 静态源码与文档；未运行服务、测试、CowAgent 或 provider |

## 总体意见

**结论：需修改后采纳。**

原设计对 ATO 与 CowAgent 的机制划分、不建议项（聊天前端、第二调度器、Python 插件宿主等）和 P0/P1 优先级大体与固定提交源码一致；P0 缺口（standalone 事件游标、普通 Codex 终态通知缺少与 parent/watchdog 同级的发送栅栏）有双侧证据支撑，且落点选在既有 Store/Observer/`task_status` 链上，方向正确。

需在采纳前修订四处：披露 `evidence` 契约对 `trace` 已接受 `cursor` 却未生效的既有行为；P0b 与现有 `begin_notification_delivery` 合并描述避免双栅栏；P0a 明确 parent 父收据分页已具备而 standalone `list_events` 未具备的不对称；P1b `proposal.v1` 首包收敛为只读候选投影。

**审查覆盖：** 主文档优先级表、`source-analysis.md` 差距矩阵、`design.md` P0–P2 与权威边界、`acceptance.md` 实施包与验收表；ATO 侧逐条核对 `task_material`、`runtime_live`、`observer`、`store` 通知、`collaboration` 收据、`task_status.explain`、`task_arguments`、`workflows/interfaces` 证据路由。CowAgent 侧全文采信设计内链，另对 `step_writer` 模块描述做远端对象存在性核对。

**信心：** ATO 基线机制 **高**；CowAgent 机制 **中**（无完整本地 tree，依赖公开固定对象抽样）；运行部署与 Docker Compose 细节 **未验证**。

---

## 发现清单（按严重度）

### F-001 · 中

| 项 | 内容 |
| --- | --- |
| 级别 | 中 |
| 原设计位置与主张 | `design.md` P0 路径一、`acceptance.md` P0a：建议新增 `trace.v1` 游标分页，并称首版复用 `Store.list_events`（`cowagent-reference-design.md` 表 P0）。 |
| 双侧证据 | **ATO（基线）：** `ato/task_arguments.py` L75–81 的 `evidence` 操作已声明可选 `cursor`、`limit`；`ato/workflows/interfaces.py` L246–258 中 `evidence_operation` 对 `section=trace` 的 options 为 `set()`，不传递游标；`ato/server/service.py` L193–194、`ato/workflows/interfaces.py` L228–229 均直接 `store.list_events(task_id)`，无游标、无 `has_more`。`ato/store.py` L1562–1574：`list_events` 固定 `LIMIT ?`（默认 200），按 `id DESC` 取尾部再反转，超长任务静默截断。**CowAgent（固定点）：** Web SSE 以 `after_seq`/`Last-Event-ID` 与 `resync_required` 处理游标失效（设计 `source-analysis.md` L17 引用 `channel/web/core/channel.py` 区段，机制类型为推断对齐而非逐行复阅）。 |
| 触发条件 | 客户端经 MCP/REST `evidence` 带 `section=trace` 且 `cursor>0`，或事件数 >200 时重连续读。 |
| 影响 | 客户端可误以为游标分页已存在；长任务 trace 丢失早期事件且无 `resync_reason`；P0a 新契约若未说明与既有参数行为差异，易造成重复实现或兼容事故。 |
| 最小修改建议 | 在设计中增加「现状」段：`trace` 的 `cursor`/`limit` 今日被校验后丢弃；P0a 首包优先（1）对 `list_events` 增加单调 `event_id` 分页与截断说明，或（2）显式拒绝 trace 上的 cursor 直至实现完成；验收 A1/A2 增加「误传 cursor 不得静默成功」负例。 |
| 后续验证 | 合成 SQLite：写入 >250 条 `events`；REST/MCP `evidence` section=trace 带/不带 cursor，断言响应形状与 `next_cursor`/`resync_required`（行为测试方案，本审查未运行）。 |

### F-002 · 高

| 项 | 内容 |
| --- | --- |
| 级别 | 高 |
| 原设计位置与主张 | `design.md` P0 路径二：`durable_notice_v1` 将 Observer 的 claim/begin 栅栏扩展到「当前仍直接发送」的既有 kind（`source-analysis.md` 差距表 L61、`acceptance.md` P0b）。 |
| 双侧证据 | **ATO：** `ato/observer.py` L67–94：`durable_delivery = parent_completion or watchdog_notice`；仅二者走 `claim_notification_delivery` + `begin_notification_delivery`。`kind=completion` 的 `_terminal_notice`（`ato/executor.py` L83–97、L742–747）与 `inbox.ask_question` 的 `kind=question`（`ato/inbox.py` L22–29）入队后走非 durable 分支：发送前无 `unknown` 栅栏，失败记 `failed`（L92–94），成功即 `sent`。**CowAgent：** `channel/chat_channel.py` 发送异常至多两次尝试、无统一送达账本（`source-analysis.md` L10，设计已正确否定其为 ATO 送达判据）。 |
| 触发条件 | 普通 Codex 任务完成/失败/提问通知在 `codex_notify.send_queue_notice` 返回后、Observer 写库前崩溃；或重复扫描 pending。 |
| 影响 | 与 P0b 场景二一致：可能出现「产品已验收但原会话送达 unknown/重复」；设计主张成立，但文档未枚举受影响的 `kind`（至少 `completion`、`failure`、`question`），实施包范围易漏。 |
| 最小修改建议 | 在 P0b 表格式列出 kind→是否 durable 的现状矩阵；实现时复用现有 `begin_notification_delivery` 语义扩展至上述 kind，而非仅 parent/watchdog；`delivery.v1` 投影纳入 `executor.task_status_view` 已有 `delivery` 列表（`ato/executor.py` L1225）与 `completion_notification`（L1230–1234）。 |
| 后续验证 | 验收 A5/A6：完成通知在 send 后 kill Observer，断言状态为 `unknown` 且无第二条 dedupe；迟回 transport receipt 仅核销同一 `notice_id`。 |

### F-003 · 中

| 项 | 内容 |
| --- | --- |
| 级别 | 中 |
| 原设计位置与主张 | `design.md` P0 路径二 L32–34：建议同事务追加 `notice_send_intent` 保存 token 摘要供 CAS。 |
| 双侧证据 | **ATO：** `ato/store.py` L1514–1520：`begin_notification_delivery` 已将行置 `state='unknown'`、清空 `receipt_id`、设 `DELIVERY_UNCONFIRMED`，注释写明发送后可能存在外部副作用。`ato/observer.py` L79–85： durable 路径在无 receipt 时保持 `unknown` 并 `continue`，不再重发。**CowAgent：** 无等价持久 notice 表（设计已否定照搬）。 |
| 触发条件 | P0b 实现若新增平行 intent 表/列而未定义与 `notifications.state` 关系。 |
| 影响 | 双轨栅栏增加迁移与回滚成本；operator 在 status/evidence 中需读两套字段。 |
| 最小修改建议 | 将 `notice_send_intent` 合并为对现有 `notifications` 行上可选 JSON 扩展或单列表字段，与 `begin_notification_delivery` 同一事务；设计文档删除「平行 intent 存储」表述，改为「扩展现有 unknown 栅栏元数据」。 |
| 后续验证 | 故障注入：begin 后崩溃，断言仅一条 notice 且 state=unknown，升级后字段可读且无重复 claim。 |

### F-004 · 低

| 项 | 内容 |
| --- | --- |
| 级别 | 低 |
| 原设计位置与主张 | `design.md` P0 路径一：建议 `trace.v1` 含 `high_watermark`、`resync_reason`（L19）。 |
| 双侧证据 | **ATO：** `ato/task_material.py` L58–62：`input-list` 的 `page()` 已有 `next_cursor`；`ato/workflows/collaboration.py` L105–118：父收据 `read_receipts` 已有 cursor/limit/has_more。Standalone `list_events` 无上述字段（见 F-001）。**CowAgent：** SSE `resync_required`（设计引用，见 F-001）。 |
| 触发条件 | 实施 P0a 时仅改 standalone trace，未在文档中写清 parent 已具备分页。 |
| 影响 | 读者误以为父任务也要新建收据分页；浪费实施沟通成本。 |
| 最小修改建议 | P0a 范围表增加一行：「parent `receipts`：已有 cursor；child/standalone `trace`：待补」。 |
| 后续验证 | 只读调用 parent `receipts` 与 child `trace`，对比响应字段集合（行为测试方案）。 |

### F-005 · 低

| 项 | 内容 |
| --- | --- |
| 级别 | 低 |
| 原设计位置与主张 | `design.md` P1 路径三、`proposal.v1` 全状态机（L45–52）与 `acceptance.md` P1b 分两阶段交付表述并存。 |
| 双侧证据 | **ATO：** 任务复盘写入归属已在 `ato/executor.py` L117–145 宿主 check、`ato/joint_review.py` 与 `ato/product.py` 产物门；无自动将 worker 总结写入 skill 的路径。**CowAgent：** `agent/evolution/executor.py` 模型直写文件与进程内回滚（设计 L38–39，远端未全量复读）。 |
| 触发条件 | 首包同时实现 evaluate/authorize/CAS 全链。 |
| 影响 | 与「reviewer=null、无自动评审门」及_observer_only_ 约束的冲突风险；维护成本高于 P1a。 |
| 最小修改建议 | 采纳 acceptance 中「先 candidate 只读投影 + 人工入口」；设计正文将 `evaluated→authorized→applying` 标为二期，一期只落 `candidate` 与拒绝原因事件。 |
| 后续验证 | A8 缩减为候选入库与无授权写拒绝；应用链另开 spec。 |

---

## 逐建议矩阵

| 建议/包 | 判定 | 说明 |
| --- | --- | --- |
| 不建议：聊天前端/全渠道/第二调度器/独立记忆库 | **保留** | 与 `ato/workflows/engine.py` DAG、`task_material` 边界一致 |
| P0 回执恢复语义（总述） | **修改后保留** | 方向对；补 F-001/F-004 现状披露 |
| P0a `trace` 游标与状态解释 | **保留** | 最小落点 `list_events` + 公开投影；先修 cursor 静默丢弃 |
| P0b 原会话投递栅栏 | **修改后保留** | 必要；补 kind 矩阵并与 F-003 合并栅栏模型 |
| P1a `material_ref.v1` | **保留** | `validate_material` 仅 path/commit，扩展合理 |
| P1b `proposal.v1` 全链 | **延期** | 一期仅候选只读（F-005） |
| P1c `native_activity.v1` | **保留** | `adapters/base.py` 试点，cap 不足则 unsupported |
| P2a 周期触发 | **延期** | 设计已默认外部 controller `submit` |
| P2b 证据复用 | **延期** | `executor.recheck(..., checks_only=True)` 已存在窄路径，先写失效说明 |
| CowAgent 差距矩阵（团队/插件/7×24 宣传） | **保留** | 与 ATO DAG/Observer 责任划分一致 |
| 许可证 MIT / vendor 清单 | **保留** | 远端 `LICENSE` 与 `step_writer` 存在性已核对 |

---

## 已核对且未见确认问题项

1. **P0 输入三元组（stored / snapshot / runtime ack / covered）** — `ato/task_material.py` L131–187、`ato/runtime_live.py` L127–146 与 `task_status.input_view`（`ato/task_status.py` L31–41）及 `executor.task_status_view`（`ato/executor.py` L1180、L1237） Wiring 与设计叙述一致；`INPUT_PENDING` 与 `require_fresh_completion` 阻断覆盖未经 ack 的 revision。
2. **Parent 收据拉取与 ack** — `ato/workflows/collaboration.py` L52–135 checkpoint 与去重键；与 DAG generation 门（`engine.py` L592–616 区，设计引用正确）分工清楚，未将 consumer ack 冒充调度授权。
3. **Observer observer_only** — `docs/observer-execution-policy.md` L3–9、L63–66：无 wall-clock kill；`watchdog` 仅告警（`ato/watchdog.py` L224–227 报 `REPEATED_NO_PROGRESS` 不自动 STOP）。与设计「不得以监督恢复自动中止」一致。
4. **运行时重试门** — `ato/runtime_failure.py` L38–41 `safe_to_retry` 要求 pre_execution 且无侧面；与设计引用 CowAgent fallback 对比项一致。
5. **明确不建议项** — 未发现设计将 CowAgent cron/任务板表述为 ATO 现成命令；P2a 正确退回既有 `submit`/journal。
6. **基线 SHA 主张** — 本工作树 `ato/` 相对 `a565734` 无变更；与主文档固定基线表一致（**事实**）。
7. **CowAgent StepWriter「按 step 持久化」** — 固定点 `817e6dc` 文件头注释与 `source-analysis.md` L15 一致（**事实**，仅抽样）。

---

## 未验证与取证限制

| 限制 | 影响 |
| --- | --- |
| 未读取本地 CowAgent 稀疏 clone；Docker Compose blob 未取 | CowAgent 渠道/调度细节依赖原设计链接，本审查未独立走读全树 |
| 未运行 ATO 服务、Observer、集群节点 | 运行版本、通知实投递、schema 现场迁移未核实 |
| 未读主仓库未提交改动 | 不将他人工作区状态当作基线事实 |
| Basic Memory provider CAS/ACL | P1a/P1b 依赖运维面，仅能做契约级审查 |
| `9ffb100` host handoff | 设计已标为另线协调，本审查未展开 |

---

## 建议修订顺序

1. **文档修订（阻塞采纳）：** 写入 F-001/F-002/F-004 现状与 asymmetric 表；P0b kind 矩阵与 F-003 栅栏合并说明。
2. **P0a 实现：** `list_events` 分页 + status/evidence 统一 `trace.v1`；拒绝或实现 trace `cursor`。
3. **P0b 实现：** 扩展 durable 栅栏至 `completion`/`failure`/`question` 等；投影 `delivery.v1`。
4. **P1a：** `material_ref` 单一类型试点。
5. **P1c：** 单 adapter `native_activity` 只读。
6. **P1b / P2：** 按矩阵延期至候选只读与外部触发需求确认后。

---

## 总评

CowAgent 参考设计是一份**以 ATO 固定提交为主证据、以 CowAgent 机制为对照边界**的增量方案，核心判断（任务级材料与回执优先、记忆/复盘走授权门、拒绝第二调度器与聊天运行时）与源码相符，P0 缺口真实且可最小实现。主要不足是**未充分披露 ATO 已有能力碎片**（parent 收据分页、`evidence` schema 游标、parent/watchdog 已有 unknown 栅栏），以及 P0b 数据模型有轻微重叠风险。按本报告修改后，建议以 P0a→P0b→P1a 顺序进入实施 spec；P1b 与 P2 维持延期。

**本报告结论不通过被审方案，亦不构成对原任务人工验收的替代。**
