# 执行工作台发布接口

单机和集群控制端的配置都支持 `"execution_board_enabled": true`。启用后，用现有个人凭据登录 `/workbench/board`。普通独立任务可以直接进入该入口。配置中的 `"execution_board_actions": true` 开启答复、恢复、停止、输入修订和规格预检的浏览器路由，各操作沿用原任务授权。关闭任一开关后发送现有配置重载信号 SIGHUP 即可应用。原协作工作台继续使用 `/workbench`。

`ato serve` 和 `ato cluster serve` 使用相同的发布参数，可同时指定 `--execution-board-dist=/path/to/dist` 与 `--base-path=/cluster`。发布目录由前端构建并随版本交付。未传发布目录时，已启用的查询接口仍可调用，已登录的页面入口返回 503。

## Vite 发布包

- 使用 `base: './'`、`build.manifest: true` 和 `build.cssCodeSplit: false`。保留默认 HTML 入口键 `index.html`、manifest `.vite/manifest.json` 及 manifest 中引用的 `assets/` 产物。Go 从 manifest 读取脚本、静态依赖预加载和样式标签，并提供带 `id="root"` 的页面容器。
- 从 `meta[name="ato-board-base"]` 读取路由基址，从 `meta[name="ato-api-base"]` 读取请求基址。使用 `--base-path=/cluster` 时，值分别为 `/cluster/workbench/board/` 和 `/cluster/workbench/api/v1/`。`meta[name="ato-board-actions"]` 提供写路由开关，取值 `true` 或 `false`。
- 页面及详情深链使用同源个人会话。程序可向当前页面 URL 发送带 `action=logout` 的表单以注销。Go 以挂载点生成资产 URL，入口不缓存，带哈希的已登记资产可由浏览器长期缓存。部署时发布完整目录。

## 查询与分页

向 API 前缀下的 `execution-board` 发 GET。可按 `project_id`、`display_phase`、`responsible`、`node`、`assigned_to_me`、`search` 筛选。`limit` 和 `member_limit` 默认 20，最高 50。根任务翻页把 `next_cursor` 作为 `cursor`，组内翻页改用 `root_task_id` 和 `next_member_cursor` 对应的 `member_cursor`。继续传入原筛选与页大小。筛选本人当前可答复问题及渲染角标均使用看板查询。

首次读取保存 `ETag`，同一查询轮询携带 `If-None-Match`。304 时复用已有数据。200 响应的 `data.snapshot_sequence` 用于丢弃较早开始的并发请求返回的快照。授权或筛选变化后重新读取第一页。查看问题正文时读取对应任务的 `inbox`，通过父任务查看成员时附 `child_task_id`。写请求携带 `Idempotency-Key`，普通问题答复同时提交当前 `occurrence_id`。人工验收仍在原工作台或 CLI 办理。

搜索覆盖当前授权任务摘要，可用 `task:`、`run:`、`product:`、`error:` 限定字段。历史运行可从目标任务详情打开。个人视图在显示菜单中按项目保存，沿用个人作用域及现有修订接口，打开时按当前权限重新查询。排序作用于当前页。

父任务详情展示冻结分工、可见交付声明、前置等待和 Worker 进程启动观测。展开成员可查冻结指令和输入记录。在任务详情可查看输入的存储、选用和采用等修订；启用动作且拥有任务控制权限时可追加、替换或撤回。派发预检通过现有 `validate` 接口展示计划交接和缺失声明。

运行详情按所选 run 展示验证失败归因和价目估算。任务用量明细从权威执行源读取有效样本和任务累计，保留尝试覆盖、实测零、未知值及不同费用口径的币种。完整的跨节点历史回放仍取决于各节点的历史覆盖。
