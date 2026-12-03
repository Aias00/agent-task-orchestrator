# 执行工作台（Circle 基线）与 ATO 任务协调改造计划

2026-12-02 修订稿，待复审。原方案基于 ATO `f59c18e`，本轮对照 `83522f8`。

1. **生产前端采用 Circle 页面源码与 Vite。** 从固定提交取用 Circle 的 React 页面布局、卡片、筛选与 UI 组件，接入 ATO 数据和路由。Vite 构建静态包，由 Go 同源托管。Plane CE 作为父任务泳道、侧栏预览和显示选项的交互参考。上游版本、组件路径和适配边界见[前端集成契约](go/execution-workbench-design.md#circle-源码复用与-vite-集成)。
2. **本期面向本人这一位操作者。** 工作台、CLI 和飞书是本人处理同一批任务的不同入口。“待我处理”包含本人当前可答复的普通问题，项目任务和独立任务采用同一规则。飞书沿用白名单与单服务凭据。 查询和追加材料须有当前任务、操作与目标聊天的授权，通知单独订阅。飞书通知中的普通问题链接指向新工作台，由用户登录本人会话答复。
3. **人工验收沿用原入口。** 有目标权限的用户通过原 `/workbench` 或 CLI 办理。新工作台的 Inbox、计数和操作均排除人工验收，飞书不提供跨端确认。

配套设计文档：[Go 接口与状态设计](go/execution-workbench-design.md) · [任务协调与飞书方案](task-coordination-plan.md)

## 现有演示与参考资产

当前仓库与本机演示资产均保留作交互与视觉对照，生产环境全部接入 ATO 真实权威数据源：

- [Circle 风格演示](../examples/workbench/lifecycle-demo.html)：用于核对 Linear/Circle 风格的紧凑信息密度、暗色主题、列表/看板布局与时间线呈现。
- [Plane 原生演示启动入口](../examples/workbench/open-plane-native.command) 与 [早期 Plane 风格演示](../examples/workbench/plane-demo.html)：仅保留作交互对照（父任务泳道、侧栏 Peek、父子与依赖跳转），不进入生产代码与发布包。

## 正式页面、能力归属与技术边界

| 页面 | 复用 `ln-dev7/circle` 的部分 | 按需借鉴 Plane / Linear 并由 ATO 驱动的部分 |
| --- | --- | --- |
| 项目、工作项列表与看板 | 工作空间侧栏、列表/看板视图切换、卡片视觉、顶部筛选栏、暗色/亮色主题与响应式布局 | **父任务泳道 × `display_phase` 列**矩阵看板；每个子任务一张卡；行首展示父任务进度、计划并发上限、实测活跃数与当前等待对象；重试沿用原卡并列出历次 run；保留无项目归属独立任务的独立入口。 |
| 原位预览、详情与依赖 | 卡片点击响应、基础属性标签、紧凑排版 | **侧栏原位预览（Peek Drawer）**与完整详情路由；不丢失当前看板滚动位置；依赖边分别展示计划输入与实际收到的产物/回执；并行分支汇合前明确指出未满足的前置边；详情按 run 查看宿主检查、回执、错误、脱敏日志片段、Trace、Token 与产物。 |
| Inbox、搜索与视图 | 搜索框、基础筛选菜单 | 从控制端摘要筛出本人可答复的当前 `question`，再计算分页和角标。打开问题后按目标任务读取正文；系统等待、自动返工与历史错误留在执行详情；支持按任务、run、产物或错误码定位；Display 选项支持折叠已通过项与保存个人视图。 |
| 实时看板与历史 | 组件状态管理（Zustand）与局部无闪烁更新 | 默认展示最新权威观测；并发卡片可同时活动，**执行卡跨列仅以 ATO 权威回执为依据，禁止拖拽直接改执行状态**；支持减少动态效果；首版开放单 run 可查时间线，跨节点全量生命周期回放留待后续批次。 |

**前端构建与 Go 同源托管边界**：

- 前端代码放在本仓库独立目录，保留 Circle MIT 许可声明及随包第三方声明，基于 React 19 + TypeScript + Tailwind CSS v4 + shadcn/ui + Zustand，通过 **Vite 构建为纯静态 SPA**，输出入口 HTML 与带内容哈希的 JS/CSS/字体静态资源；成熟后可直接同库发布（支持外置目录或 `//go:embed` 单二进制交付）。
- Go HTTP 服务保留原 `/workbench` 给既有协作工作台，新执行工作台挂载在独立同源路径 `/workbench/board`（自动继承 Wave 1/2 的 `--base-path`，例如 `/cluster/workbench/board`），支持配置级特性开关秒级回退。
- Go 依据 `--base-path` 分别生成页面挂载点、带哈希资产 URL 和工作台 API 前缀。入口 HTML 使用 `no-store`，资产长缓存，深链回退仅用于页面导航。新入口 CSP 增加同源外置样式、图片和字体支持，使用 `style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'`。完整策略及子路径示例见[集成设计](go/execution-workbench-design.md#circle-源码复用与-vite-集成)。
- 本地 SQLite、集群 PostgreSQL、父任务 checkpoint 与执行节点账本继续保存各自的权威事实；协作事项的阶段、指派、优先级和排序继续走事项修订接口，与执行卡严格分轨。[项目工作台](issue-workbench.md) · [人工决定回执](go/decision-receipts.md)

## 实施批次与依赖

| 批次 | 实施范围与依赖 |
| --- | --- |
| **P0-A · 后端执行基座与看板查询** | Go 应用层、presentation、存储端口和 HTTP Gateway。统一 `display_phase` 确定性状态机（CLI `status --overview` 与看板共用）；盘点并补齐 `phase_since`、`last_observed_at` 等持久化字段；新增按授权、根任务分页且**零集群节点扇出**的 `GET /workbench/api/v1/execution-board`（ETag 绑定 `auth.ConfigStore.Version()`）；扩充工作台只读操作白名单并支持独立任务。 |
| **P0-B · Circle 基线只读执行工作台** | 移植固定版本的 Circle 页面与组件，用 Vite 构建静态 SPA，挂接 `/workbench/board`（兼容 `--base-path` 与深链刷新）。对接 P0-A 真实接口完成父任务泳道看板、列表、Peek 侧栏、依赖交接与运行证据详情；首版采用条件轮询（ETag / 304）。 |
| **P1-A · 统一通知路由与工作台答复** | 依赖 P0 身份与状态契约。在 ATO 核心建立结构化 `notification_routes` 与权威通知 outbox，Observer 仅核对终态/当前发生实例并投递本机 Codex（**不持飞书密钥、不直连外网**），`ato-webhook` 消费授权通知流投递飞书并退役 `chat_completion.go` 盲轮询；工作台开放普通问题答复、恢复与回执展示。 |
| **P1-B · 可信失败归因与有限返工** | 与 P1-A 可并行。用规范化失败指纹 + 跨 `resume` 持久化验证处置台账替换现行内存脆弱签名；仅 ATO 框架自身结构化基础设施错误归为环境故障走复检；先在 `status` 和工作台展示归因与责任方，验证准确后再启用「同一验证问题最多自动返工一次」。指纹记录跨 `resume` 保留，连续验证失败计数沿用现行 `max_attempts` 与重置规则。 |
| **P2-A · 飞书连续讨论与任务交接** | 依赖 P1-A 通知与发生实例语义。一期沿用 `sender_open_ids` 白名单与单服务凭据；在 `ato-webhook` 拆分飞书会话 Go 包，支持稳定 `conversation_id`、私聊/白名单群话题延续、带来源消息 ID 的长对话摘要、通过可撤销的任务与会话授权关联跟进、追加材料，通知单独订阅；人工答复通过深链回工作台完成。 |
| **P2-B · 派发预检与运行分析** | 为父任务子项增加可选轻量结构化 `deliverables` / `consumes` 声明，校验预览标出无人承接接口与无声明依赖边；补齐跨任务搜索、扩展个人保存视图（含旧 JSON 兼容）与成本明细。 |
| **后续 · 跨节点全量回放** | 验证历史 checkpoint、成员代次与时钟覆盖率后再确定回放索引与保留窗口。 |

周期性通知的现有实例配置独立于看板刷新周期。[Observer 现行规则](observer-execution-policy.md)

### ATO 实现子任务

父任务最多并行 3 项。每项在独立工作树中交付，依赖项通过后由 ATO 将产物交给下游。

| 子任务 | 上游 | 交付 |
| --- | --- | --- |
| `phase-contract` | 无 | 共用状态裁决、Go 查询端口和卡片数据契约 |
| `circle-pages` | 无 | 固定版本 Circle 页面与组件、Vite 静态构建 |
| `local-projection` | phase-contract | SQLite 摘要、权威写入和按根任务分页读取 |
| `cluster-projection` | phase-contract | PostgreSQL 摘要、节点观测与无节点 RPC 的批量读取 |
| `board-api` | local-projection、cluster-projection | 鉴权的看板 API、条件轮询、CLI 状态及 Go 同源挂载 |
| `board-ui` | board-api、circle-pages | 真实数据泳道、依赖交接、Peek 和运行证据 |
| `notify-outbox` | board-api | 授权通知路由、持久 outbox、Observer 本机投递 |
| `question-actions` | board-ui、notify-outbox | 本人待办、答复回执、恢复与深链 |
| `verification-rework` | phase-contract | 失败归因、跨恢复的指纹台账和有限返工策略 |
| `feishu-followup` | notify-outbox、question-actions | 飞书授权会话跟进、材料追加、通知消费与旧轮询切换 |
| `dispatch-preflight` | phase-contract | 可选交付声明、依赖预检和预览 |
| `views-insights` | question-actions、verification-rework、dispatch-preflight | 个人保存视图、搜索、分工与成本明细 |
| `integration` | views-insights、feishu-followup | 端到端联调、灰度开关、发布静态包和回退说明 |

集成产物交给 ATO 的独立最终检查。跨节点全量回放仍属后续批次。

## 上线、灰度与回退

1. **双入口并行灰度**：P0-B 先对指定项目开放 `/workbench/board` 只读执行看板，原 `/workbench` 保持不变；上线后重点观测首屏耗时、数据库查询次数以及「宿主通过 → 父登记」「父登记 → 页面可见」两段延迟。
2. **按项目渐进开放写动作**。P1-A 通过 Gateway 开放普通问题答复与恢复。答复以本人 `human` 权限绑定当前问题的 `occurrence_id`，提交后按同一实例查询决定回执。恢复以 `control` 权限校验任务目标和可恢复状态。两个写操作各自使用独立的幂等键。人工验收继续由有权用户在原工作台或 CLI 办理。
3. **秒级回退**：遇到页面或轮询异常时，通过配置开关关闭 `/workbench/board` 入口即可立即回退至原 `/workbench` 或 CLI，已落账的答复、输入修订与任务回执均不受影响；涉及 SQLite/PostgreSQL schema 升级时按版本记录迁移与恢复步骤。[Go 发布与回滚](go/operator/go-release.md)
4. **运行资源与外部集成边界**：运行资源收尾仍按进程身份核验退出，worktree 通过显式 `cleanup` 或 `archive` 回收；Git 事件解释和 PR/MR 对账继续由负责该操作的外部工具或 agent 执行。[工作树归档](go/operator/worktree-archive.md) · [外部触发边界](trigger-vcs.md)
