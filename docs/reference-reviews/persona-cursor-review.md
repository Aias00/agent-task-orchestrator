# Persona 参考设计 · Cursor 独立审查报告

| 项 | 内容 |
| --- | --- |
| 审查任务 | `task-6d8616a579cb45a2adf965676892a767` |
| 被审基线提交 | `55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f`（设计文档集） |
| ATO 源码基线 | `a56573469b3941c542b9c48fa59f6cf5e97a74ec` |
| Persona 源码基线 | `76a2a9c10f11a2c81771babd1d43e143b570ab50` |
| 对比参考（未改变本审结论） | ATO `main` `f1f74fc23e342d32caaa98496168ed8a508dcd76` 上 `inbox.py` / `observer.py` / `projections.py` / `store.py` 相对 `a565734` 无额外提交 |
| 审查方式 | 固定 SHA 静态只读；未运行服务、测试或参考项目 |
| **总体意见** | **需修改后采纳** |
| 覆盖范围 | 主文档优先级与约束、能力差距矩阵、P0/P1/P2 增量契约、实施包与验收矩阵、Persona 对照链（Hub/inbox/occurrence/通知） |
| 信心水平 | **中高**（ATO 侧为完整工作树核对；Persona 侧为公开固定提交抽样 + 设计已引链复核；运行态与移动链路未验证） |

## 执行摘要

原设计对 ATO 与 Persona 的边界划分扎实：复用 task interfaces、DAG 回执、journal、Observer、handoff/material，拒绝连接器市场、全端客户端与模型循环再造，与 `a565734` 源码及 `docs/observer-execution-policy.md` 一致。P0「跨任务授权读 + 发生实例级真人回执 + 通知对账」与当前缺口（无 `occurrence_version`、无全局 inbox API、question 通知无统一 unknown 栅栏）匹配，**必要性成立**。

需在采纳前修正三类表述：（1）将「通知统一栅栏」从「部分具备延伸」写清为 question 类今日不走 `claimed→unknown`；（2）删除或降级不可复核的 `memory://` 运行 anecdote；（3）明确本机 CLI 与 REST principal 授权不对称，避免 P0 只改 HTTP 而遗留 CLI 越界读。P2 包 F 与部分 provenance 字段可与现有 `task_material` 合并以减负。

---

## 发现项（按严重度）

### F-001 · 高 · 通知「统一 unknown 栅栏」与现状不符

| 字段 | 内容 |
| --- | --- |
| 级别 | 高 |
| 原设计位置 | `docs/persona-reference/ato-design.md` 能力差距矩阵「推送/事件」行（约 L17）；P0「通知与主控接管」（约 L44–50） |
| 原主张 | 补「问题/必要失败/总任务完成」的同一 outbox 语义；必要通知经 `pending → claimed → unknown → sent`，发前持久化 `unknown` |
| **ATO 证据（事实）** | `ato/observer.py` `dispatch_pending`（`a565734` L67–94）：仅当 `notice["kind"]` 为 `parent_task_completion` 或 `watchdog` 时 `durable_delivery=True`，并调用 `store.claim_notification_delivery` / `begin_notification_delivery`（`a565734` `ato/store.py` L1502–1520，发送前写入 `state='unknown'`）。`ask_question` 入队的 `kind="question"` 通知（`a565734` `ato/inbox.py` L22–28）不在该分支，发送后直接 `sent` 或 `failed`（`observer.py` L86–94），**无**持久 `unknown` |
| **Persona 证据（对照）** | Persona 将传输、呈现、用户答复分轨（`source-analysis.md` 已引 `eventlog.go`、`push_withdraw.go`）；固定提交下 `codexAnswerAtMode` 用 `createdAt` 匹配 occurrence（`76a2a9c` `server/internal/node/codexask.go` L764–816），与 ATO question 行级幂等不同层 |
| 触发条件 | 主控按文档假设「question 必要提醒」已具备与 parent/watchdog 相同的崩溃对账语义 |
| 影响 | 实施范围低估：B 包须扩展 question（及拟议 failed-outcome）到 durable_delivery 或等价表，而非配置开关；验收矩阵「崩溃/重启 unknown」对 question 今日不成立 |
| 最小修改建议 | 在差距矩阵将 judgment 改为「**缺口**：question/失败提醒尚无 unknown；watchdog/parent 已有」；P0 通知节加「现状 / 目标」两列表；B 包退出条件单列 question unknown |
| 后续验证 | 隔离 ATO_HOME：在 `begin_notification_delivery` 后杀 Observer，确认 question 行保持 `unknown` 且不重发（行为测试方案，本任务未执行） |

### F-002 · 中 · `memory://` 通知丢失记录不能作设计依据

| 字段 | 内容 |
| --- | --- |
| 级别 | 中 |
| 原设计位置 | `docs/persona-reference/ato-design.md` P0 通知默认段（约 L49） |
| 原主张 | 历史经验说明仅按版本相等过滤会丢通知，并链接 `memory://shared/projects/...` |
| **ATO 证据** | `a565734` `ato/observer.py` L41–44：parent completion 用 generation/product commit 与 `Engine.status` 复核，**非**单纯版本相等；`store.pending_notifications`（`store.py` L1492–1498）含 `claimed` 超时回收 |
| **对照证据** | 该 `memory://` URL 不在 ATO/Persona 固定 Git 提交内，无法静态归档为源码事实 |
| 触发条件 | 读者将 memory 当作已发生回归 |
| 影响 | 夸大 P0 通知策略变更紧迫性；与「证据等级」自述矛盾 |
| 最小修改建议 | 改为「**未验证·运行 anecdote**」或移至附录；策略论证仅保留 Observer/repo mute/目标修订机制 |
| 后续验证 | 若保留主张，需附隔离重现步骤与 SQLite 行级导出 |

### F-003 · 中 · 集群 `_read` 被并列列为 P0 读投影落点易误解为已具备钩子

| 字段 | 内容 |
| --- | --- |
| 级别 | 中 |
| 原设计位置 | `docs/persona-reference/ato-design.md` P0 读投影「落点」（约 L35）；`delivery.md` 包 C |
| 原主张 | 复用 `cluster.service._read` 等与 `projections` 实现 v1 聚合 |
| **ATO 证据** | `a565734` `ato/cluster/service.py` `_read`（L186–245）：`status` / `evidence` 路由与 `task_status.explain` 组合，**无** inbox 聚合、无跨 task 游标；`ato/projections.py`（L15–29）`inbox_row`/`inbox_page` 仅为字段投影与 offset 分页 |
| **Persona 证据** | Hub `inbox_routes` / `mergedInbox`（`76a2a9c`，设计已链）显式多 Manager 合并与降级全量 |
| 触发条件 | 实施者先在 cluster `_read` 加字段即认为完成 A/C |
| 影响 | 包 C 的 PG 摘要与 node 水位被低估；与「先本机后 cluster」一致但未写清「cluster 今日零聚合」 |
| 最小修改建议 | 落点表分列「**现有只读 explain/status**」与「**待建 inbox v1 索引**」；包 A 验收与包 C 验收拆开 |
| 后续验证 | 静态：确认 `GET /api/v1/inbox` 不存在（`ato/server/http.py` 仅 `tasks/{task_id}/inbox`） |

### F-004 · 中 · 本机 CLI 与 REST inbox 授权模型不一致，P0 未点名

| 字段 | 内容 |
| --- | --- |
| 级别 | 中 |
| 原设计位置 | `docs/persona-reference/ato-design.md` 差距矩阵 inbox 行；P0 CLI 提案（约 L56） |
| 原主张 | 服务端分页前统一授权 |
| **ATO 证据** | `a565734` `ato/inbox.py` `list_inbox`（L33–36）：`list_questions(state="open")` **无 principal/repo 过滤**；`ato/cli.py`（L335–348）无 `--task_id` 时扫全库后仅剔除 DAG `cluster_mirror` child；`ato/server/service.py`（L39–44, L195–199）REST inbox 经 `_task` + principal repo alias |
| **Persona 证据** | Hub inbox relay 按 owner/Manager 归属（`76a2a9c` `inbox_routes.go` 设计已引） |
| 触发条件 | 多 repo 本机 CLI 操作员使用 `ato inbox` |
| 影响 | 仅实现 REST `all_authorized` 仍留本地越界读；与安全出口主张冲突 |
| 最小修改建议 | P0 包 A 明确 **CLI 与 REST/MCP 同契约**；`list_inbox` 改为授权感知或弃用全局模式 |
| 后续验证 | 两 repo 夹具：restrict principal 的 REST 与 CLI 输出一致（方案） |

### F-005 · 低 · P0「答复回执」与现有 journal 层级需写清，避免重复造表

| 字段 | 内容 |
| --- | --- |
| 级别 | 低 |
| 原设计位置 | `docs/persona-reference/ato-design.md` P0 真人决定（约 L39–43） |
| 原主张 | 同事务写 question、真人凭证与 trace；`decision_receipt_id` / `occurrence_version` CAS |
| **ATO 证据** | `store.answer_question`（`store.py` L1456–1469）：同文幂等、异文 `DECISION_CONFLICT`，**无** actor 列；`local_application.control` answer（`local_application.py` L68–90）+ `Journal.perform`（`request_journal.py` L62–96）仅 transport 层 `principal`+`key_hash` |
| **Persona 证据** | `fleet_link.resolve` / `codexask` occurrence（设计链 + `76a2a9c` `codexask.go` L764–816） |
| 影响 | 若新建 receipt 表而不扩展 `questions` + journal 结果封套，易出现双份幂等键 |
| 最小修改建议 | B 包：优先 `questions` 增 nullable occurrence + `decision_receipt` JSON，journal 存 transport 复用；集群对齐 `cluster/node.py` command journal（设计已引 L308–329） |
| 后续验证 | 竞答 + 同 Idempotency-Key 异参拒绝（验收矩阵 B 行，方案） |

### F-006 · 低 · P2 `provenance_v1` 与现有 material 字段重叠，可合并首期范围

| 字段 | 内容 |
| --- | --- |
| 级别 | 低 |
| 原设计位置 | `docs/persona-reference/ato-design.md` P2（约 L91–92） |
| 原主张 | 新增 `provenance_v1` 结构 |
| **ATO 证据** | `task_material.append`（`task_material.py` L53–55）已有 `actor`、`source`（origin）、`request_id`、`revision`、`sha256`；`INPUT`/`SNAPSHOT`/`OFFER` 事件链（L15–18, L131–149） |
| **Persona 证据** | KB ingest 重意图/receipt（`76a2a9c` `kb/ingest.go` 设计已引）— 重量级，设计已拒抄 |
| 影响 | P2 首期 schema _migration 成本偏高 |
| 最小修改建议 | E 包首期 = 规范映射 `provenance_v1` → 现有列 + 可选 `provenance_json`；缺字段读 `unknown` |
| 后续验证 | 晚到 input / `INPUT_PENDING`（矩阵 E 行，方案） |

---

## 逐建议矩阵

| 建议 / 包 | 判定 | 说明 |
| --- | --- | --- |
| P0 统一待办读投影（A） | **保留** | 缺口真实；落点 `projections` + 新 aggregator 合理 |
| P0 REST `GET /api/v1/inbox` | **保留** | 今日仅 task-scoped（`http.py`） |
| P0 发生实例 + 答复回执（B） | **修改** | 合并 F-001/F-005；先扩展 question 通知 durable + questions 字段 |
| P0 通知去重与重启对账（B） | **修改** | 写清 question 现状无 unknown |
| P0 集群摘要（C） | **延期可分批** | 本机 A+B 可先交付；C 依赖 PG 迁移，设计已分阶段但宜写明最小集群可仅用 RPC 扫授权 task |
| P1 status/explain 扩展（D） | **保留** | `task_status.explain`（L44+）已具备扩展点；无 native_binding 今日 |
| P2 provenance（E） | **合并** | 见 F-006 |
| P2 知识候选（F） | **延期** | 设计已标可选；无现网刚需证据 |
| 拒绝：连接器市场/全端/远控 | **保留** | 与 `architecture.md` 边界一致 |
| 拒绝：Basic Memory worker 直启 | **保留** | worker 侧无硬编码 BM MCP；主控材料入口在 `task_material` |

## 已核对无问题项（摘要）

| 主题 | 覆盖证据 |
| --- | --- |
| 主文档 P0/P1/P2 优先级与延后项 | 与 `a565734` 产品边界一致；未把 Persona runtime 切换当作 ATO 目标 |
| DAG 回执 pull/cursor/ack | `workflows/collaboration.py` `capture`/`read_receipts`/`acknowledge`（L52–135） |
| 执行调度/材料冻结/handoff | `executor.py` L470–534 + `task_material.freeze` L131–141 |
| answer 同文幂等 / 异文冲突 | `store._require_answerable` L1442–1446 |
| STOP 后仍可回答（不自动 resume） | `inbox.record_answer` 无 `stop_requested` 检查；`task_status.explain` STOP 分支 L92–97 |
| Observer 无 wall-clock kill | `docs/observer-execution-policy.md` L3–9；`observer.dispatch_pending` 不停止 run |
| PID 出生身份停止 | `process.stop_owned_group` L197–229 |
| material 默认无 live_steer | `task_material.CAPABILITY` L12 |
| Persona 源码链（Hub→node→occurrence） | 抽样与 `source-analysis.md` 一致（`codexask.go` L764–816 等） |
| 许可证/不移植 | `source-analysis.md` MIT + THIRD_PARTY_NOTICES 陈述 |
| 设计约束 1–5（冻结 spec/unknown/人类 accept） | 与 `local_application` human/control、`product.validate_acceptance` 一致 |

## 未验证 / 取证限制

- 未运行 Observer、Codex queue、集群 PG、移动客户端；通知与跨设备时序均为**方案级**。
- Persona 除设计已链文件外未全仓通读；客户端与 push 真实现场合差异未排除。
- `memory://` 与任何现场安装版本未核对。
- 未读取主仓库未提交工作区；结论仅绑 `a565734` / 设计提交 `55c6928`。
- 未 clone `/tmp` 只读副本；ATO 以本工作树（`merge-base` = `a565734`）为准。

## 建议修订先后顺序

1. 修正 F-001/F-002 文案（通知现状 + 删除不可复核 memory 依据）。
2. 锁定 P0 包 A：授权聚合 + CLI/REST 一致 + 分页合同（F-003/F-004）。
3. 包 B：question durable 通知 + occurrence/decision 字段与 journal 对齐（F-005）。
4. 包 D 与 A 并行（只读字段，无新写入）。
5. 包 C 在 A/B 本机验收通过后启用 PG 摘要。
6. P2 E 合并 provenance；F 待明确需求再开。

## 总评

原设计**可以**作为 Persona 启发下的 ATO 增量蓝图：差距判断大多有源码支撑，拒绝项与 observer_only、DAG、人工验收约束一致，实施包依赖关系合理。主要风险是**把拟议通知语义写成接近既有能力**、以及 **CLI/REST 授权不对称** 未被 P0 单独点名。按上表修改后，建议**修改后采纳**；不表示实施已验收。

---

*审查人：Cursor worker（静态独立审查）。交付物：`docs/reference-reviews/persona-cursor-review.md`。*