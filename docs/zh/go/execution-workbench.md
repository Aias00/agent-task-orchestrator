# 执行工作台发布接口

打包后的 React 执行工作台由 `ato serve` 和 `ato cluster serve` 提供：

- 看板页面在 `/workbench/board/*`，读写接口在 `/workbench/api/v1/*`。
- 验收深链是 `/workbench?task_id=...`，独立任务浏览在 `/tasks/{id}`。
- 五列是 `Waiting`、`Running`、`Validating`、`Needs Action`、`Ended`。空列保留；`Ended` 超过 10 项时自动收起。
- 任务和父任务详情顶部回答四个问题：谁在处理、在等什么、谁在等它、交付了什么。详情包含 run 证据时间线、尝试差异和用量。
- 并发 `IssueConflict` / `409` 保留进行中的草稿，刷新最新授权修订和回执，提交前需要再次确认。
- 整页洞察是只读的。界面支持英文和简体中文。

自托管见 [工作台部署](../workbench-self-hosting.md)。

单机和集群控制端的配置都支持 `"execution_board_enabled": true`。启用后，用现有个人凭据登录 `/workbench/board`。普通独立任务可以直接进入该入口。配置中的 `"execution_board_actions": true` 开启答复、恢复、停止、输入修订和规格预检的浏览器路由，各操作沿用原任务授权。关闭任一开关后发送现有配置重载信号 SIGHUP 即可应用。原协作工作台继续使用 `/workbench`。

`ato serve` 和 `ato cluster serve` 默认从同一版本的 Go 二进制读取 Circle 静态包，两者都支持 `--base-path=/cluster`。预演自定义构建时，可通过 `--execution-board-dist=/path/to/release` 指定包含清单和全部资产的版本目录。覆盖目录的切换需要重新启动相应服务。 [灰度与回退](operator/go-release.md#执行工作台灰度与回退)

## Vite 发布包

- 使用 `base: './'`、`build.manifest: true` 和 `build.cssCodeSplit: false`。保留默认 HTML 入口键 `index.html`、manifest `.vite/manifest.json` 及 manifest 中引用的 `assets/` 产物。Go 从 manifest 读取脚本、静态依赖预加载和样式标签，并提供带 `id="root"` 的页面容器。
- 从 `meta[name="ato-board-base"]` 读取路由基址，从 `meta[name="ato-api-base"]` 读取请求基址。使用 `--base-path=/cluster` 时，值分别为 `/cluster/workbench/board/` 和 `/cluster/workbench/api/v1/`。`meta[name="ato-board-actions"]` 提供写路由开关，取值 `true` 或 `false`。
- 页面及详情深链使用同源个人会话。程序可向当前页面 URL 发送带 `action=logout` 的表单以注销。Go 以挂载点生成资产 URL，入口不缓存，带哈希的已登记资产可由浏览器长期缓存。部署时发布完整目录。

## 查询与分页

向 API 前缀下的 `execution-board` 发 GET。可按 `project_id`、`display_phase`、`responsible`、`node`、`assigned_to_me`、`search` 筛选。`limit` 和 `member_limit` 默认 20，最高 50。根任务翻页把 `next_cursor` 作为 `cursor`，组内翻页改用 `root_task_id` 和 `next_member_cursor` 对应的 `member_cursor`。继续传入原筛选与页大小。筛选本人当前可答复问题及渲染角标均使用看板查询。

可选的 `data.insights` 返回 `matching`、`standalone`、`inbox` 三组 `{display_phase, responsible, count}`。SQLite 和集群投影在应用授权与查询筛选后、根任务和成员分页前按任务 ID 去重。`root_task_id` 将聚合限定在对应根任务组。仅当父任务本身匹配时才计入父任务，符合条件的子任务和最终验收分别计数。`standalone` 仅计无项目归属的独立任务。`inbox` 仅计具有当前授权可答复问题的任务，人工验收不计入。该字段随原有 ETag 更新，空数组表示该集合零匹配，旧服务可以省略统计字段。`unknown` 阶段保留可见任务的观测缺口。

首次读取保存 `ETag`，同一查询轮询携带 `If-None-Match`。304 时复用已有数据。200 响应的 `data.snapshot_sequence` 用于丢弃较早开始的并发请求返回的快照。授权或筛选变化后重新读取第一页。查看问题正文时读取对应任务的 `inbox`，通过父任务查看成员时附 `child_task_id`。写请求携带 `Idempotency-Key`，普通问题答复同时提交当前 `occurrence_id`。人工验收仍在原工作台或 CLI 办理。

搜索覆盖当前授权任务摘要，可用 `task:`、`run:`、`product:`、`error:` 限定字段。历史运行可从目标任务详情打开。列表和看板共用排序选择。创建和更新时间支持 `sort=created_desc`、`created_asc`、`updated_desc`、`updated_asc`，挂载路径、详情深链和项目个人视图可以保存排序。标题、最近观测、项目、责任方只重排当前页，项目和责任方排序仅保存在浏览器。独立任务页按时间排序时加 `standalone_only=true`，在分页前选取未关联项目的独立任务。

服务端先筛选授权内容，再用根任务自身的时间排序和分页。父任务匹配到成员时仍按父任务的时间定位该组，普通成员只在本组内独立排序和分页，最终验收保留独立位置。相同时间按任务 ID 升序，两个方向都将未知值排在末尾。时间排序游标绑定授权范围、筛选、排序和对应页面集合的排序键。可见 ID 或所选时间变化时，旧游标返回 409，工作台可从第一页重新读取。仅观测刷新、另一时间字段或非排序内容变化可以继续分页。

卡片和详情从 `created_at`、`updated_at` 显示任务生命周期时间。单机独立任务读任务表，DAG 则记录父任务、成员和最终验收的准入及持久变更时间。单独刷新观测时，DAG 生命周期时间保持原值。旧父任务沿用工作流行的既有更新时间，旧成员的缺失时间显示未知。集群独立任务使用控制端记录的准入和持久变更时间。PostgreSQL schema 8 保留历史创建时间，历史更新时间在首次可确认的任务变更前显示未知。

父任务详情展示冻结分工、可见交付声明、前置等待和 Worker 进程启动观测。展开成员可查冻结指令和输入记录。在任务详情可查看输入的存储、选用和采用等修订；启用动作且拥有任务控制权限时可追加、替换或撤回。派发预检通过现有 `validate` 接口展示计划交接和缺失声明。

新建任务与派发预检通过 `GET nodes` 展示所选节点已保存的 Worker 环境证据，按现有集群读取权限投影。运行详情使用当前状态的监控采样和既有 `trace` 游标展示工具与原生子 Agent 归属。输入回执从任务的 `surface?details=true` 读取，通过父任务查看成员时附 `child_task_id`。回执分页使用该接口的 `next_cursor`，界面按所选 run 展示。保存、厂商确认、拒绝、结果未知及保留产物覆盖各自使用对应的证据。[协议矩阵](../../workers.md#worker-evidence-in-the-execution-workbench)

运行详情按所选 run 展示验证失败归因和价目估算。任务用量明细从权威执行源读取有效样本和任务累计，保留尝试覆盖、实测零、未知值及不同费用口径的币种。完整的跨节点历史回放仍取决于各节点的历史覆盖。

## 登记延迟与覆盖

用个人会话打开父任务泳道，持续查询同一个 `execution-board?root_task_id=task-…` 页面并携带上次的 ETag。按 `task_id + run_id + generation + product_id` 配对成员记录。保留首次返回匹配 `passed` 卡片的 200 响应到达时刻。需要测量实际可见时间时，在浏览器记录同一张卡片与父泳道计数首次渲染的时刻，并保留请求时间和轮询周期。

1. **宿主检查通过 → 父登记**。从匹配卡片记录 `checks_passed_at`。父任务在该绑定进入 `passed` 后，取该卡的 `phase_since`。通过父任务下成员的 `evidence?section=manifest&child_task_id=…` 核对 `registered_receipt` 的产物、运行、代次和回执 ID。回执的 `at` 保留整秒精度。对具有可用阶段时间的记录用 `phase_since - checks_passed_at` 计算延迟，包含必要审阅与调度登记等待。
2. **父登记 → 可见**。计算同一绑定首次可见时刻减去 `phase_since`。记录采样是 HTTP 响应还是浏览器渲染，并标出轮询间隔、304 次数和是否手动刷新。默认页面在上次请求结束后 15 秒轮询。304 沿用前一份快照。多页时连续查询包含该成员的同一授权页。

灰度记录同时保留总样本、可配对样本、缺失的来源或时间及可配对样本的 p50/p95。跨主机减法需要已核对时钟偏差。时间缺失、绑定变更或出现负值时记录覆盖缺口。旧 PostgreSQL 心跳及历史 checkpoint 的覆盖应在有临时 PostgreSQL 和模拟节点的宿主上独立核验。全量历史回放还依赖各节点保留的 checkpoint、代次和可比较时钟。
