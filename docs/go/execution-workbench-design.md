# ATO 执行工作台后端与前端集成设计

2026-12-02 修订稿，待复审。原方案基于 ATO `f59c18e`，本轮对照 `83522f8`。下文的执行看板接口、状态机枚举与持久化增量构成 P0-A / P0-B 的实施契约。产品选型（`ln-dev7/circle` MIT + Vite 纯静态 SPA）、批次顺序与灰度回退见[改造总计划](../plane-workbench-plan.md)，通知路由与飞书策略见[任务协调方案](../task-coordination-plan.md)。

## 任务身份与数据归属

执行工作台的列表、泳道看板、筛选、Inbox、Peek 预览与详情页统一通过适配层消费 ATO 权威接口。前端 Zustand store 只保存 UI 态（选中项、抽屉开关、滚动位置、已加载页与显示选项），所有执行事实均来自 Go 服务。

| 对象 | 身份与归属 | 用途 |
| --- | --- | --- |
| 项目与事项 | 项目控制端的 project、issue 及其修订 | 人工编排工作，可修改事项阶段、指派和优先级；一个事项可关联多次派发。 |
| 父任务与成员 | 控制端及根任务标识，成员使用稳定的任务 ID | 父任务形成看板泳道，每个成员占一张卡；独立任务直接占卡；按根任务去重，主事项和只读引用保留各自授权语境。 |
| 执行与产物 | 节点来源、run、成员代次及产物绑定 | 并发计数、重试、宿主检查、回执及成本；重试产生新执行记录，原卡保留。 |
| 待办与答复 | 当前问题的发生实例（`occurrence_id`）及可执行操作主体 | 区分已读、已答复、答复已登记、任务已恢复；新工作台只收录本人有权答复的普通问题。 |
| 提交与通知 | 入口尝试（`ingress_id`）、业务幂等键、通知路由及投递回执 | 被拒提交可有 ingress 引用；只有受理并取得任务身份后才建立执行卡。 |

沿用本地 SQLite、集群 PostgreSQL、父任务 checkpoint 和执行节点账本。飞书网关保存会话原文、引用链、话题顺序与消息投递证据；明确交接的任务材料及其修订进入 ATO。查询任务、订阅通知与获得操作权分别登记、分别核验。

## 确定性 `display_phase` 状态机与裁决优先级

为消除看板与 CLI 语义漂移，由 `internal/presentation` 提供单一纯函数将 ATO 原始状态、控制标记与证据投影为有限枚举 `display_phase`，由 CLI `status --overview` 和 `execution-board` 共用。原始状态码与原因码始终随卡片一并返回。

当多类事实同时存在时，严格按下列**从高到低优先级**裁决唯一 `display_phase`（`quiet` 属于最近活动采样维度，独立展示，不覆盖阶段）：

执行看板把这些阶段归入五个固定宽度的列，依次为等待中、执行中、校验中、待处理、已结束。空列显示 0，按具体阶段筛选后仍保留五列。卡片展示具体阶段；对账按责任方归入执行中或待处理。父任务交付通知显示在父任务标题旁，无法判定阶段的任务从观测缺口明细打开。

| 优先级 | `display_phase` | 阶段含义 | 判定条件（基于权威事实） | 默认 `responsible` |
| --- | --- | --- | --- | --- |
| 1 | `stopping` | 收尾/异常 | 已确认停止请求，且该请求的终态结算或进程清理尚未完成；仅有活跃进程不足以判定 | `execution_host` |
| 2 | `stopped` | 已结束 | 权威记录已停止或取消（`stopped` / `cancelled`），且该停止请求涉及的收尾已完成 | `none` |
| 3 | `reconciling` | 产物变更／待对账 | 父任务处于 `reconciling`，或当前成员因上游产物变更／重置进入 `invalidating` / `resetting`（正在清理失效执行）或 `invalidated`（等待重新核对）。附触发对账的原因、受影响的依赖边、代次与产物 | 清理时 `execution_host`，待核对时按实际责任方返回 `parent_scheduler` 或 `operator` |
| 4 | `awaiting_acceptance` | 待原入口验收（只读） | 独立任务按 `ManualActionPending` 判断当前产物的有效人工回执，覆盖 `awaiting_acceptance`、`blocked + MANUAL_REQUIRED` 以及含人工条件且仍待验收的 `completed`。父任务成员按 `ParentAwaitingAcceptance` 核对当前产物、run、代次与输入绑定。由有权用户在原工作台或 CLI 办理 | `human` |
| 5 | `running` | 执行中 | 成员处于 `integration_conflict`，当前冲突的修复回执为 `running`，卡片显示“自动修复中” | `worker` |
| 6 | `queued` | 排队中 | 成员处于 `integration_conflict`，当前冲突的有效修复回执为 `ready`，卡片显示“等待应用修复” | `parent_scheduler` |
| 7 | `passed` | 已通过 | 独立任务 `completed` 且无阻断；父任务成员在权威 checkpoint 已为当前代次及绑定产物登记通过（`passed`） | `none` |
| 8 | `blocked` | 需介入/失败 | 权威状态为 `blocked` / `failed`，或已确认集成冲突仍未解决且未命中上述修复规则。冲突修复失败、缺少授权或需要人工处理时展示当前回执原因 | 按原因细分（`controller` / `operator` / `execution_host`） |
| 9 | `needs_input` | 需人工答复 | 存在当前未决普通问题（`item_type=question`）；答复权按实例另行核验 | `human` |
| 10 | `awaiting_parent_receipt` | 等待系统登记 | 同一成员代次、run 与产物已满足冻结契约要求的全部技术检查及审阅，且从当前父 checkpoint 核实仍缺该绑定的通过登记。未配置 reviewer 时审阅显示“不适用”；配置了 reviewer 时须有该产物的有效通过证据 | `parent_scheduler` |
| 11 | `verifying` | 校验/审阅中 | 存在当前活跃运行且阶段处于 `verify`（宿主检查）、`review`（独立审阅），或成员处于 `integrating`（集成合流） | `execution_host` |
| 12 | `running` | 执行中 | 存在当前活跃运行且阶段处于 `implement` / `review_rework` / `verification_repair`（且非纯宿主检查） | `worker` |
| 13 | `queued` | 排队中 | 冻结依赖已满足，处于 `queued` / `pending` / `reserved` / `retry_pending` / `preparing` / `launching` / `resuming`，等待父任务并发槽位、节点准备或执行器领取 | `parent_scheduler` / `node` |
| 14 | `waiting_dependency` | 等待前置 | 存在未满足的冻结上游依赖边（标明具体缺失的 `waiting_for` 上游成员与产物） | `upstream_member` |
| 15 | `unknown` | 观测缺口 | 控制端/节点观测失联或历史旧记录不足以确定阶段（附 `missing_sources` 与最后观测时间） | `operator` |

冲突修复使用 `CurrentConflictRepair` 选取当前冲突的回执。应用候选修复前须核对 epoch、manifest 和授权。历史回执只在详情中展示。待原入口验收的卡片不进入新 Inbox，也不提供验收按钮。[冲突修复](../../internal/parent/conflict_repair.go) · [人工验收判定](../../internal/task/action_items.go) · [可选审阅](../../internal/runtime/executor.go)

**进度计数规则**：按当前冻结计划统计普通子任务总数和已登记通过数，分别返回父任务状态。只计当前代次、当前绑定产物的通过回执。上游产物变更后，旧回执保留在历史详情。父任务对账状态只投影到父行，成员卡按各自证据裁决。父任务摘要行、`__final__` 最终验收节点、重复引用和重试次数均不计入普通子任务总数。[产物失效与清理](../../internal/parent/control.go) · [现有父任务摘要](../../internal/presentation/parent_overview.go)

父行单独读取父 checkpoint 的状态。即使普通子任务已到 **15/15**，父任务仍可能在执行最终节点或对账。父状态为 `notifying` 时显示“交付通知中”，仅在权威状态为 `completed` 时显示“已完成”。无需执行完成通知的任务可以直接进入 `completed`。[父任务结算](../../internal/parent/engine.go)

## P0-A 持久化证据增量与真实数据源边界

核对 `83522f8` 源码，现有 `ParentOverview` 仅包含 `parent.Updated`，尚未沉淀成员级阶段时间戳，且集群单父查询 `observeParentMembers` 会在 2 秒内并发触发最多 8 路节点 RPC。为保证看板首屏**零集群节点扇出**，P0-A 需先补齐以下持久化与边界约定：

1. **持久化时间与活跃投影字段**：
   - 在本地 SQLite 与集群 PostgreSQL（父任务成员 checkpoint / 任务摘要投影）中记录并维护：`phase_since`（进入当前阶段的时间戳）、`last_observed_at`（来源节点或本地 Observer 最近一次观测时间戳）、`checks_passed_at`（当前绑定产物宿主检查通过时间）及 `active_worker` 布尔/采样时间戳；
   - 历史旧记录或尚未上报的成员缺失上述字段时显式返回 `null`（UI 展示“未知”），绝不用刷新时间或 `parent.Updated` 伪造等待时长。
2. **集群看板零节点扇出**：
   - `GET /workbench/api/v1/execution-board` 在集群模式下**仅读取控制端 PostgreSQL 中的权威 checkpoint 与最近观测投影**，禁止在列表/看板分页接口中循环调用 `NodesRPC` 扇出执行节点；
   - 节点心跳超时或成员观测超过新鲜度阈值（如 90 秒）时，保留最后观测并在响应 `missing_sources` 中显式标注缺口；只有用户点击具体任务卡片进入详情/日志时，才按需触发单目标节点证据查询。
   - 首屏、翻页与条件轮询共用控制端已保存的问题摘要计算“待我处理”筛选、列表和角标。该路径不调用会探测节点健康的集群 `ActionItems`，也不逐任务读取 inbox/status。摘要过期或缺少发生实例时，在 `missing_sources` 标明覆盖不全，角标仅统计已确认可答复的问题。其他任务照常返回。[集群待办读取](../../internal/cluster/action_items.go)
3. **可读日志与 Token 用量边界**：
   - 当前 Gateway 尚无独立全量流式 `OpLogs` 操作；首期详情页中的“日志与错误”复用受授权、有字节上限、经脱敏的检查回执与执行证据片段（来源于未提供日志的节点时显式标为 `unavailable`），原生会话全文、环境变量与凭据严禁进入看板；
   - Token 明细读取 `EvidenceUsage`，合计复用同一任务的 `usageSummary`。写侧用 `sample_id` 识别重复采样；读侧的 `effectiveUsage` 在任务内按 `run_id, attempt, provider, source, thread_sha256, scope` 分组。有累计样本时取该组最后一条累计记录，否则累加全部增量样本。跨节点汇总只计一次授权可见的权威执行来源，控制端镜像不重复计入。界面沿用覆盖率与缺失值语义，未知显示为 `null`，实测零显示为 `0`；原生费用与估算费用分别保留币种，缺价留空。[用量采集](../../internal/storage/sqlite/live.go) · [有效样本与汇总](../../internal/storage/sqlite/runtime_evidence.go)

## 首屏查询接口与 HTTP 边界

新增只读操作 `GET /workbench/api/v1/execution-board`（Gateway 解码与鉴权，应用层筛出可见根任务并批量读取摘要，由存储端口隔离本地 SQLite 与集群 PostgreSQL 批量查询）：

- **查询参数**：可选 `project_id`、`display_phase`、`responsible`、`node`、`assigned_to_me`（待我处理，按本人可答复的当前问题筛选）、`search`、`cursor`（根任务页游标）、`limit`（页大小，默认 20，上限 50）。
- **入口权限与白名单收敛**：
  - 现有 [workbench.go](../../internal/transport/http/workbench.go) 要求 `catalog.ProjectList` 且仅放行 4 个任务操作（`list`、`submit`、`artifact`、`artifact-read`）。P0-A 需放宽为“任一有效个人会话主体即可进入 `/workbench/board`，按实际持有的 `read` / `control` / `human` / 项目 scope 动态裁剪可见内容”，使无项目归属的独立任务拥有清晰入口；
  - 同源 `/workbench/api/v1/` 白名单显式扩充执行工作台所需的受控操作：`execution-board`、`status`、`inbox`（`GET /workbench/api/v1/tasks/{task_id}/inbox`，在打开问题详情时读取正文、核实发生实例；独立任务用自身 ID，经父任务查询成员时必须带 `child_task_id`，限定到该成员）、`trace`、`evidence`、`diff`、`reviews`、`action-items`、`input-list`（筛选下拉项由 `execution-board` 返回当前授权可见候选项，集群需要时可按需开放只读 `nodes`），以及在 P1-A 按开关启用的 `answer`、`resume`、`stop`、`input-add`（写操作维持现有 `Origin` 强校验与 `Idempotency-Key`）。
  - P1-A 同时放行只读 `OpDecisionReceipt`（`decision-receipt`）。工作台调用 `GET /workbench/api/v1/tasks/{task_id}/decisions/{occurrence_id}`，经父任务选择成员时附 `child_task_id`。Gateway 每次读取均核验 `human` 与同一目标的仓库、节点权限。[决定回执](decision-receipts.md)
- **分组、分页与计数语义**：
  - 按根任务稳定排序分页（带身份键兜底）；超大父任务在组内给出成员总数、当前页与续页游标；项目筛选仅纳入有明确项目归属的任务，无项目独立任务归入独立分组；
  - 每组返回已通过子任务数、普通子任务总数、父任务状态、计划并发上限、实测活跃数、观测覆盖情况与累计执行次数；带过滤条件时分别返回 `matched_count`（当前筛选命中数）与 `total_count`（全组授权可见总数）；无权查看的成员、边和计数在服务端完成裁剪。
- **依赖边与交接诊断**：
  - 依赖边区分计划声明（生产者、消费者、预期产物及对应验收项）与运行交接（当前绑定产物、宿主检查与父任务登记回执）；尚无结构化产物声明时仍展示已冻结的 `depends_on` 边；
  - 详情按同一 `task_id + run_id + generation + product_id` 展示宿主检查通过、父任务登记通过、下游领取输入的时间与证据引用；跨节点时钟不可比时并排展示各自时间与来源标识；`acknowledged_cursor` 仅代表消费者读取进度，绝不增加业务通过数。[父任务回执读取](../../internal/storage/record/parent_receipt.go) · [消费者确认语义](operator/lifecycle-trace.md)

简化卡片载荷示例（ID 与时间均为示例）：

```json
{
  "root_task_id": "task-release",
  "task_id": "task-package",
  "title": "打包",
  "raw_status": "running",
  "display_phase": "awaiting_parent_receipt",
  "generation": 2,
  "run_id": "run-package-2",
  "product_id": "product-package-2",
  "responsible": "parent_scheduler",
  "phase_since": "2026-12-02T04:15:00Z",
  "last_observed_at": "2026-12-02T04:17:00Z",
  "next_step": "等待父任务登记本次产物的通过回执",
  "allowed_actions": ["inspect"]
}
```

### 条件轮询与 ETag 权限一致性

首版看板按当前可见页执行条件轮询（`If-None-Match` / HTTP `304 Not Modified`），鉴权必须在计算或返回 `304` 前完成：

- **ETag 组成必须纳入权限代数**：ETag 摘要必须包含 `principal + auth.ConfigStore.Version() + normalized_query + response_payload_digest`（响应同时携带单调快照序号，前端丢弃乱序到达的旧响应）。一旦 Wave 2 的 `SIGHUP` 配置热重载轮换策略或撤销权限，`ConfigStore.Version()` 立即递增，杜绝误返旧缓存的 `304`。
- 详情页时间线沿用既有 `task/run timeline` 签名游标；当并发执行或历史任务量造成查询压力时，再依据实测数据引入可重建摘要索引或增量订阅。[运行时间线](run-timeline.md)

## 详情、动作与视图权限模型

| 能力面 | 后端读写与安全契约 |
| --- | --- |
| 任务卡与详情 | 复用成员状态、依赖证据、运行时间线、宿主检查、产物、有效用量样本及其汇总；点击详情时按需加载单目标证据与脱敏输出片段。 |
| 个人 Inbox | 聚合读取只需 `read`，返回的 `inspect` 仅允许查看。本期只有一位操作者。项目任务和独立任务均按 `item_type=question`、本人对目标任务的 `ScopeHuman` 授权和当前可答复实例筛选，再计算总数、角标和分页。事项指派不参与筛选。旧记录缺少实例标识时可在对应任务详情核实。`manual_acceptance` 排除在新 Inbox 与计数外，`reconciliation` 仅在执行详情只读展示。已读与稍后提醒为个人状态。[待办类型](../../internal/ports/action_items.go) · [跨任务待办](action-items.md) |
| 普通问题答复（P1-A） | 本人会话以 `human` 权限对当前 `occurrence_id` 提交 `answer`。集群返回 `prepared` 时显示“已提交”，按同一目标与实例读取决定回执，取得 `recorded` 后显示“已落账”。实例冲突时重读当前问题。 |
| 恢复执行（P1-A） | `resume` 使用 `control` 权限、任务目标（需要时指定子任务）与独立的幂等请求键。Gateway 按任务当前状态判定能否恢复，无需问题实例 ID。提交后读取实际运行状态更新卡片。 |
| 个人保存视图（P2-B） | 扩展现有 `SavedIssueView`（[workbench.go](../../internal/ports/workbench.go)）以支持分组、排序、可见属性、完成项折叠，同时保持旧 JSON 记录无损解码。个人视图沿用 `principal/project` 作用域。打开时按本人当前权限重新执行保存的查询。 |
| 有限自动返工（P1-B） | 扩展执行策略与持久化验证失败台账，按 `task_id + criterion_id + normalized_fingerprint` 跨 `resume` 记录已消费的自动返工机会与环境复检次数，调度时以处置记录唯一键去重。只有本轮连续验证失败次数低于 `max_attempts`，且当前指纹仍有返工机会，才可自动派发返工。[计数与重置规则](../task-coordination-plan.md) |

## Circle 源码复用与 Vite 集成

生产前端取用固定版本的 Circle 源文件，保留其 MIT 声明与随包第三方许可声明。Vite 替换 Next.js 运行时，Plane CE 仅供交互对照。下表路径相对于 [Circle 上游提交 b0ba7dd](https://github.com/ln-dev7/circle/tree/b0ba7ddcc3d0f4c16092236ca6a01b56c0614810)。

| 处理方式 | 来源与实现范围 |
| --- | --- |
| 原样取用 | `components/ui/` 下的 `button.tsx`、`sheet.tsx`、`tabs.tsx`、`select.tsx`，沿用既有样式、键盘与焦点交互。 |
| 基于上游源码适配 | 从 `components/layout/main-layout.tsx`、`components/layout/sidebar/app-sidebar.tsx`、`components/layout/headers/issues/`、`components/common/issues/issue-grid.tsx` 和 `components/common/issues/details/issue-details.tsx` 移植布局、侧栏、筛选、卡片和详情。保留组件结构和交互，将 Next.js 导航、演示数据和事项动作替换为 SPA 路由、ATO 查询与实际允许的操作。 |
| ATO 新增 | 按父任务和执行阶段构建双轴泳道，组合上游 Sheet 实现卡片 Peek，接入依赖交接、状态裁决、回执、用量与任务级权限。 |

| 维度 | 生产实现契约 |
| --- | --- |
| 视觉与布局基线 | 复用 Circle 的侧栏、紧凑卡片、列表/看板切换、筛选条与暗色/亮色主题；在此基础上新增**父任务泳道 × `display_phase` 列**矩阵布局，行首展示父任务摘要，大泳道支持折叠，已通过列默认可折叠展开。 |
| 原位预览与导航 | 空格键或点击卡片打开右侧 Peek 抽屉，标题链接进入完整详情路由；`Esc` 恢复焦点与滚动位置；复制深链保留根任务、成员、run 与主筛选条件；移动端以全屏预览替代抽屉。 |
| 依赖、证据与防误操作 | 预览与详情清晰区分计划依赖与实测交接产物、展示 `phase_since` 与观测新鲜度、展示脱敏检查回执与错误归因；**执行卡严禁通过拖拽改写执行阶段，仅由后端权威回执驱动跨列**；协作事项阶段/指派修改单独走事项修订接口并带 `expected_revision`。 |
| 构建与挂载 | Vite 以相对资源基址（`base: './'`）构建并设置 `build.cssCodeSplit: false`，生成 manifest 与单一带哈希 CSS。Go 从 manifest 解析入口、预加载依赖与 CSS，将首屏标签 URL 锚定到部署挂载点，避免 CSP 启用 `base-uri 'none'` 时深链刷新下动态分片 CSS 按 `document.baseURI` 解析 404；动态 JS 分片及 CSS 引用的字体、图片相对已加载资产解析（若日后拆分动态 CSS，须确保其 URL 相对 `import.meta.url` 解析并覆盖深链刷新测试）。 |
| 并发与动作反馈 | 所有请求经由前端单飞/版本序保护，旧响应不覆盖新快照；写操作按提交中、已收单、已登记、冲突或失败反馈，轮询刷新期间保持当前选中卡片与抽屉稳定。 |

以 `--base-path=/cluster` 为例，Go 生成页面挂载点 `/cluster/workbench/board/`、资产前缀 `/cluster/workbench/board/assets/` 及 API 前缀 `/cluster/workbench/api/v1/`。路由器使用页面挂载点作为 basename，请求使用单独注入的 API 前缀。直接刷新成员详情时，浏览器首轮加载的脚本和样式同样指向资产前缀。只有页面导航回退至 SPA 入口，缺失资产返回 404，API 保留自身状态码和响应体。

入口 HTML 使用 `Cache-Control: no-store`，带内容哈希的资产使用长缓存。新页面的 CSP 如下，允许同源 Vite 样式表及组件内联样式，沿用同源脚本和连接限制。

```text
default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'
```

实施顺序、灰度与回退安排见[改造总计划](../plane-workbench-plan.md)。

实现参考：[现有项目工作台](../../internal/transport/http/workbench.js)、[工作台 HTTP 入口](../../internal/transport/http/workbench.go)、[父任务摘要](../../internal/presentation/parent_overview.go)、[依赖证据](../../internal/parent/dependency_evidence.go)、[工作台命令](../../internal/transport/gateway/workbench.go)、[人工决定回执](decision-receipts.md)、[运行时间线](run-timeline.md)。
