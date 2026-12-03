# ATO 执行工作台

Circle 基线采用 [ln-dev7/circle b0ba7dd](https://github.com/ln-dev7/circle/tree/b0ba7ddcc3d0f4c16092236ca6a01b56c0614810)。`src/components/ui/{button,sheet,tabs,select}.tsx` 与固定版本逐字一致。布局、侧栏、任务页两行工具栏、卡片和详情沿用 Circle 同名源码的结构。侧栏保留折叠和移动端抽屉，搜索与筛选走 ATO 查询。项目、独立任务和待办使用同一数据入口。许可证随静态包交付。

## 构建与验收

从仓库根目录运行，使用 Node 22.16+ 或 Node 24+。

```sh
npm --prefix web/workbench ci
npm --prefix web/workbench run build
npm --prefix web/workbench test
```

交付目录为 [`release/`](release/)。把入口 HTML、Vite 清单、资产和许可声明作为同一版本交付。Go 发行包嵌入该目录。`--execution-board-dist` 可挂载其他完整的版本目录。Node 测试使用合成响应和真实构建产物。Vite 发出的 JS、CSS、WOFF2 位于 `release/assets/`，文件名包含内容哈希。

## Go 托管契约

- `release/index.html` 是入口模板，`release/.vite/manifest.json` 是 Vite 原生清单。入口脚本取 `manifest["index.html"].file`。递归遍历入口的 `imports` 取静态 JS 预加载和依赖 CSS。全局 CSS 位于 `manifest["style.css"].file`，因为构建配置使用了 `cssCodeSplit: false`。使用带哈希的 CSS 路径并去重。
- 以 `--base-path=/cluster` 为例，发送 HTML 时将 `ato-board-base` 和 `ato-api-base` 两个 meta 的 `content` 分别填为 `/cluster/workbench/board/` 和 `/cluster/workbench/api/v1/`。两值都使用带尾斜杠、经过 HTML 转义的同源绝对路径。用页面挂载点加清单路径生成首屏脚本、CSS 和预加载标签，确保 `/cluster/workbench/board/tasks/task-root/task-child?run=run-2` 刷新时也能加载它们。
- Vite 基址是 `./`。CSS 内字体 URL 相对于 CSS 文件解析。入口根路径可由普通静态托管器直接提供。自定义静态挂载点可以留空两个 meta，此时页面从模块 URL 识别挂载点并显示 API 配置状态。挂载点以 `/workbench/board/` 结尾时，空的 API meta 默认为同源的 `/workbench/api/v1/`，继承前置路径。
- Go 只对页面导航提供 SPA 回退，缺失资产返回 404，API 保留自己的状态码。入口使用 `Cache-Control: no-store`，带哈希资产可长缓存。`base-uri 'none'` 下无需插入 `<base>`。
- 页面路由包括挂载根目录、`projects`、`standalone`、`inbox` 和 `tasks/{root}[/member]`。`run` 查询参数指定运行。下文所列看板筛选键和来源视图随任务深链保留。

## 数据适配

[`src/board-data.ts`](src/board-data.ts) 解码 Go 响应信封和看板分组，使用服务端的 root / member 游标、可见筛选候选及快照序号。条件请求使用 `If-None-Match`。父任务摘要采用登记进度、并发上限、观测覆盖和阻塞原因。

[`src/task-data.ts`](src/task-data.ts) 按需读取授权目标的状态、输入清单、宿主检查、版本化 Trace 和运行用量。成员请求带 `child_task_id`，运行深链保留筛选和 run。当前问题正文需要与看板摘要的发生实例关联。交接显示计划边、上游登记产物和下游输入绑定。缺少时间或证据的老记录显示为未知或不可用。日志区域使用受限的结构化检查诊断与事件引用。执行卡的阶段由 Go 快照推进。

## 个人待办与答复

“待我处理”和角标使用控制端保存的授权摘要，统计当前可答复的普通问题。打开任务后，工作台用本人会话读取该目标的问题正文。飞书通知的 `task_id`、可选 `root_task_id` 和 `occurrence_id` 定位到任务中的问题。

启用 `execution_board_actions` 后，有 `human` 权限的会话可提交绑定实例的答复。集群接收请求时显示“已提交”，查到决定回执并用原请求键确认答复结果后显示“已落账”。实例冲突时刷新目标和问题。恢复使用 `control` 权限与独立请求键，提交后按实际运行状态刷新。人工验收仍通过原工作台或 CLI 办理。

## 浏览器 smoke

使用本机已安装的 Playwright Chromium，从仓库根目录运行。将 `ATO_BOARD_PLAYWRIGHT` 指向 Playwright 的 ESM 入口。如浏览器安装在用户缓存中，设置 `PLAYWRIGHT_BROWSERS_PATH` 为其绝对路径。

```sh
ATO_BOARD_PLAYWRIGHT=/path/to/playwright-core/index.mjs \
PLAYWRIGHT_BROWSERS_PATH=/path/to/browser-cache \
  sh scripts/run_go_tests.sh -run '^TestExecutionBoardBrowser$' -v
```

测试使用临时 SQLite 数据、临时 HOME、回环网络上的 Go HTTP 服务及内置发布包。浏览器仅允许同源请求，校验真实登录、父泳道、列表、键盘 Peek、ETag 刷新、运行证据、通知深链答复及会话撤销。Darwin smoke 以 Chromium 单进程模式启动，继承 worker 沙箱。

宿主可通过 `go test -count=1 ./internal/integrationtests -run '^TestExecutionWorkbenchFlow' -v` 核验实际 `ato serve`、静态包、SQLite 权威数据、父调度器和宿主执行器。夹具使用合成 worker 和临时 Git 仓库。带上同样的 Playwright 环境变量时，另核对真实浏览器渲染的 13/15 泳道和等待登记的成员深链。
