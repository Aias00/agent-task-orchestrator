# ATO 执行工作台

Circle 基线采用 [ln-dev7/circle b0ba7dd](https://github.com/ln-dev7/circle/tree/b0ba7ddcc3d0f4c16092236ca6a01b56c0614810)。执行页移植了 `components/board/{grouped-issues-view,group-issues,issue-grid,issue-line}.tsx`、`components/layout/header/` 及侧栏的工作区和待办导航。保留双行工具栏、50px 列头和独立卡片栈。ATO 使用五个固定的 16rem 阶段列，搜索和筛选由服务端执行；窄屏将次级筛选折叠到「筛选」按钮中。可从连续看板空白处拖动圈选卡片，底部浮条展示已选数量并支持一键复制任务 ID 或清空，点击空白处或按 Esc 清除。支持 `/` 聚焦搜索、`r` 刷新与 `Esc` 从详情返回列表。项目视图以卡片网格展示各项目的任务数、进行中与阻塞计数。深浅色主题持久化在 `localStorage`，侧栏提供退出登录入口。

「显示」面板沿用 Circle 的 `components/layout/headers/display-options.tsx` 层级，本地状态基于 React 19 `useSyncExternalStore` 实现。工具栏和面板共用列表／看板布局。执行任务、已选项目、独立任务和待我处理各自记住浏览器设置，待我处理默认为列表，其他任务集合默认为连续看板。打开个人保存视图时会应用其布局、分组、排序、已通过项可见性和卡片属性。可按项目或责任方对当前页分组和排序，也可按标题或最近观测排序。项目／责任方分组和排序、子任务可见性，以及运行 ID 和最近观测字段的显隐保存在当前浏览器。项目个人视图支持无分组、父任务分组，以及服务端顺序、标题和最近观测排序。「重置显示」恢复当前集合的显示默认值并保留筛选。

「显示」左侧的柱状图按钮打开「洞察」。面板沿用 Circle 的布局，按执行阶段展示柱状图与明细表，用责任方分色。点击柱或阶段行会应用阶段筛选。再次点击当前阶段或选择「清除阶段筛选」可清除。其他筛选保留，浏览器后退和前进会恢复相应筛选。窄屏使用可关闭的右侧浮层。 [Circle Insights](https://github.com/ln-dev7/circle/blob/b0ba7ddcc3d0f4c16092236ca6a01b56c0614810/components/common/issues/insights-panel.tsx)

洞察覆盖当前集合和服务端筛选下的全部分页。统计包括符合筛选的父任务、子任务和最终验收任务，按任务 ID 去重。每页卡片数仍取决于分页和显示设置。独立任务仅含无项目归属的独立任务。待我处理仅统计具有当前可答复问题的任务，每个任务计一次。可见但阶段无法确定的任务计入「观测缺口」。前端未识别的新阶段计入「其他阶段」，未知责任方计入「未知」。旧接口缺少洞察时显示不可用，空结果显示零。

详情移植了 `components/task/{issue-details,activity-feed,issue-properties-panel,content-blocks}.tsx` 的正文、活动流和属性栏。详情顶部的吸顶分段栏支持在「全部 / 概览 / 活动 / 证据 / 交付」间切换（通过 CSS 隐藏保留实时活动流和输入草稿），任务操作条（停止、恢复、答复）跨分段常驻；撤回待选用输入采用行内二次确认。主栏展示运行交接、Trace、检查与回执，属性来自当前任务快照。窄屏将属性放到正文下方。Peek 的属性、证据和详情链接随当前卡片更新。无 run 参数的详情随任务更新运行证据。「新建任务」支持可选模型覆盖与命令验收检查，「新建任务」与「派发预检」在关闭并重新打开弹层时保留草稿。通过「查看原任务页」可访问由 ATO 按权限提供的原有操作。主题及 Circle MIT 声明随静态包交付。

右上角可切换 English 和简体中文。工作台优先使用浏览器中保存的界面语言，其次使用浏览器语言，默认回退到英文。切换语言保留当前页面、筛选和任务内容。侧栏和移动端顶栏在构建时内联与项目首页共用的 [ATO 标识](../../docs/assets/logo.svg)，深色模式下反色显示。更换标识时，将同一份 SVG 导出为 32×32 的 [浏览器标签页图标](ato-favicon.png)，再重新构建工作台。

## 构建与验收

从仓库根目录运行，使用 Node 22.16+ 或 Node 24+。

```sh
npm --prefix web/workbench ci
npm --prefix web/workbench run build
npm --prefix web/workbench test
```

交付目录为 [`release/`](release/)。把入口 HTML、Vite 清单、资产和许可声明作为同一版本交付。Go 发行包嵌入该目录。`--execution-board-dist` 可挂载其他完整的版本目录。Node 测试使用合成响应和真实构建产物。Vite 发出的 JS、CSS、WOFF2 位于 `release/assets/`，文件名包含内容哈希。

## Go 托管契约

- `release/index.html` 是入口模板，`release/.vite/manifest.json` 是 Vite 原生清单。入口脚本取 `manifest["index.html"].file`。递归遍历入口的 `imports` 取静态 JS 预加载和依赖 CSS；GitHub 视图、目标与简报及洞察面板按需动态分包，列入 `dynamicImports` 并由同一静态资源边界托管。全局 CSS 位于 `manifest["style.css"].file`，因为构建配置使用了 `cssCodeSplit: false`。使用带哈希的 CSS 路径并去重。
- 以 `--base-path=/cluster` 为例，发送 HTML 时将 `ato-board-base` 和 `ato-api-base` 两个 meta 的 `content` 分别填为 `/cluster/workbench/board/` 和 `/cluster/workbench/api/v1/`，同时输出 `ato-board-actions`、`ato-board-control`、`ato-board-answer`、`ato-board-submit` 等能力标记（刷新时同步读取 `GET board/capabilities`）。两值都使用带尾斜杠、经过 HTML 转义的同源绝对路径。用页面挂载点加清单路径生成首屏脚本、CSS 和预加载标签，确保 `/cluster/workbench/board/tasks/task-root/task-child?run=run-2` 刷新时也能加载它们。
- Vite 基址是 `./`。CSS 内字体 URL 相对于 CSS 文件解析。入口根路径可由普通静态托管器直接提供。自定义静态挂载点可以留空两个 meta，此时页面从模块 URL 识别挂载点并显示 API 配置状态。挂载点以 `/workbench/board/` 结尾时，空的 API meta 默认为同源的 `/workbench/api/v1/`，继承前置路径。
- Go 只对页面导航提供 SPA 回退，缺失资产返回 404，API 保留自己的状态码。入口使用 `Cache-Control: no-store`，带哈希资产可长缓存。`base-uri 'none'` 下无需插入 `<base>`。
- 页面路由包括挂载根目录、`projects`、`standalone`、`inbox`、`github` 和 `tasks/{root}[/member]`。进入任务详情或 GitHub 视图时自动暂停主看板 15 秒后台轮询。`run` 查询参数指定运行。下文所列看板筛选键和来源视图随任务深链保留。

## 数据适配

[`src/data/board-data.ts`](src/data/board-data.ts) 解码 Go 响应信封和看板分组，使用服务端的 root / member 游标、可见筛选候选及快照序号。条件请求使用 `If-None-Match`。父任务摘要采用登记进度、并发上限、观测覆盖和阻塞原因。

[`src/data/task-data.ts`](src/data/task-data.ts) 按需读取授权目标的状态、输入清单、宿主检查、版本化 Trace 和运行用量。成员请求带 `child_task_id`，运行深链保留筛选和 run。当前问题正文需要与看板摘要的发生实例关联。交接显示计划边、上游登记产物和下游输入绑定。缺少时间或证据的老记录显示为未知或不可用。日志区域使用受限的结构化检查诊断与事件引用。执行卡的阶段由 Go 快照推进。

## 个人待办与答复

“待我处理”和角标使用控制端保存的授权摘要，收录当前可答复的普通问题以及本人可介入的阻塞任务。打开任务后，工作台用本人会话读取问题正文和当前运行的介入通知结果。飞书通知的 `task_id`、可选 `root_task_id` 和 `occurrence_id` 定位到任务或其中的问题。[绑定目的地与核对回执](../../docs/zh/go/board-notifications.md#给任务绑定介入通知)

启用 `execution_board_actions` 后，有 `human` 权限的会话可提交绑定实例的答复。集群接收请求时显示“已提交”，查到决定回执并用原请求键确认答复结果后显示“已落账”。实例冲突时刷新目标和问题。恢复使用 `control` 权限与独立请求键，提交后按实际运行状态刷新。人工验收仍通过原工作台或 CLI 办理。

## 目标与简报

面板按需读取 `brief`、`tasks/{task_id}/goal`、`tasks/{task_id}/changes`、`tasks/{task_id}/events/{event_id}` 和带 `history_view` 的 `tasks`，沿用工作台的同源会话与读授权。简报按权威端排序，历史与变更按返回的游标翻页。事件路径始终使用流的任务 ID，父工作流的事件保留成员为主体。切换任务或刷新会取消旧读取，重连后重新查询。缺少接口时其余工作台仍可使用。

五项功能的迁移案例见[执行工作台](../../docs/zh/go/execution-workbench.md#目标与简报)。`web/workbench/tests/goals-brief.test.mjs` 使用 Chromium 运行真实 `release/`，所有接口响应来自离线合成夹具。

## 浏览器 smoke

使用本机已安装的 Playwright Chromium，从仓库根目录运行。将 `ATO_BOARD_PLAYWRIGHT` 指向 Playwright 的 ESM 入口。如浏览器安装在用户缓存中，设置 `PLAYWRIGHT_BROWSERS_PATH` 为其绝对路径。

`npm --prefix web/workbench test` 在设置 `ATO_BOARD_PLAYWRIGHT` 时也运行打包界面的显示和洞察面板测试。测试使用合成接口响应，在浏览器中校验布局、分组、历史导航、跨页统计、阶段筛选及窄屏键盘操作。

```sh
ATO_BOARD_PLAYWRIGHT=/path/to/playwright-core/index.mjs \
PLAYWRIGHT_BROWSERS_PATH=/path/to/browser-cache \
  sh scripts/run_go_tests.sh -run '^TestExecutionBoardBrowser$' -v
```

测试使用临时 SQLite 数据、临时 HOME、回环网络上的 Go HTTP 服务及内置发布包。浏览器校验默认列栈、圈选、筛选零态、分页、父任务泳道、列表依赖摘要、窄屏横滚、宽屏双栏、Peek 的焦点与运行切换、原任务页的操作者及只读权限、通知深链答复和会话撤销。设置 `ATO_BOARD_SCREENSHOTS_DIR` 可把默认看板、圈选和宽屏双栏详情的 PNG 写到指定目录。Darwin smoke 以 Chromium 单进程模式启动，继承 worker 沙箱。

宿主可通过 `go test -count=1 ./internal/integrationtests -run '^TestExecutionWorkbenchFlow' -v` 核验实际 `ato serve`、静态包、SQLite 权威数据、父调度器和宿主执行器。夹具使用合成 worker 和临时 Git 仓库。带上同样的 Playwright 环境变量时，另核对真实浏览器渲染的 13/15 泳道和等待登记的成员深链。

## Worker 证据浏览器验收

在「新建任务」或「派发预检」中输入集群执行节点，展开「执行环境」查看已授权的心跳和诊断。版本选择、CLI 登录、仓库与工作树磁盘访问分别沿用节点记录的来源和时间。此处读取已保存的节点清单，请求为 GET。

任务详情的「执行器活动证据」显示当前运行的最近监控采样，Trace 使用既有分页和续读游标。按任务和运行切换时重新绑定证据。旧节点、缺字段或权限拒绝时显示未知或不可用。断连后保留同一来源的历史 Trace，并显示观测缺口。

「运行证据」中的[Worker 上下文](../../docs/zh/go/execution-workbench.md#worker-上下文)在展开时读取 `evidence?section=context`。清单按任务、运行和代次核对，仅供当前运行查看。

「输入修订」首先显示保存的修订号。已有运行的「输入回执记录」按所选运行展示选取、准备、派发提供、厂商确认、拒绝和产物覆盖的可用证据。回执缺少轮次时显示未知。批处理未选取的新修订可处于待后续运行选用状态。原生投递结果未知单独显示。回执读取沿用现有任务授权和游标。

从仓库根目录使用已安装的 Playwright 和浏览器缓存运行下面的命令。构建离线使用 `npm ci --offline --ignore-scripts --no-audit --no-fund` 和 `npm run build`，产物位于 `web/workbench/release/`。

```sh
ATO_BOARD_PLAYWRIGHT=/path/to/playwright/index.mjs \
PLAYWRIGHT_BROWSERS_PATH=/path/to/browser-cache \
  node --test web/workbench/tests/worker-experience.test.mjs
```

实测环境为 macOS 27.0 arm64、workspace-write worker 沙箱、Node.js 24.22.1、Playwright 1.65.0 和 Chromium 158.0.8127.18。Chromium 以 Darwin 单进程模式渲染实际发布包。请求由浏览器路由拦截，节点、厂商版本、工具、运行和输入回执使用合成响应。覆盖 390 px 窄屏、键盘与中英文、旧节点、权限拒绝、脱敏、Trace 断线续读、跨运行及跨任务导航、以及保存与回执的区别。缺少 Playwright 配置时浏览器用例跳过，发布验收要求运行这些用例且跳过数为零。

Go HTTP 与 MCP 竞态测试也在同一沙箱运行，包含使用临时 SQLite 和回环 HTTP 的现有 Chromium smoke。监听前执行了 worker 环境回环预检，结果为 `ok: true`，退出码为 0。

本次浏览器验收未覆盖真实厂商登录、模型或配额、实际 CLI 版本与磁盘探测、线上集群、多宿主协议传输，以及 Linux 沙箱。厂商和协议行为及既有 DSH 实测记录见 [Workers and reviewers](../../docs/workers.md#worker-evidence-in-the-execution-workbench)。独立宿主可使用相同合成夹具复验。

## 审阅证据回放

任务详情的「审阅详情」从已授权的 `GET tasks/{task_id}/reviews` 读取。单人审阅按运行、产物与轮次核对 `legacy` 列表，再用 `review_id` 读原文。多人审阅按 `group_id` 绑定聚合记录，可按 `member_id` 读取成员原始或修订后的发现。列表按审阅 ID 续页，明细按数组偏移续页。旧记录无法唯一匹配时显示未知。[阅读步骤与证据缺口](../../docs/zh/go/execution-workbench.md#逐项阅读审阅发现) · [English guide](../../docs/go/execution-workbench.md)

配置已有的 `ATO_BOARD_PLAYWRIGHT` 和 `PLAYWRIGHT_BROWSERS_PATH` 后，从仓库根目录运行：

```sh
node --test --test-reporter=tap web/workbench/tests/review-evidence-browser.test.mjs
```

回放拦截构建包的网络请求，使用合成子任务与审阅回执。覆盖中英文、窄屏键盘操作、两条阻塞和四条建议、预算暂缓、单人和多人分页、历史和不完整记录、产物切换与绑定冲突。回放还验证跨产物后续轮次、目标来源、上轮原文的阻塞数量、只读预算说明及历史栏 404。比对返回 401 或 404 时，回放核对整页清除预算正文、草稿和操作入口。404 后用原任务 GET 核对权限，区分任务隐藏和仅历史记录缺失。单人和多人回放也核对新运行的较高记录 ID、状态重读期间保留的原文，以及旧运行较低 ID 的对照。独立宿主验收要求本文件有实际通过的用例且零跳过。

## 待办与通知证据回放

`attention-evidence-browser.test.mjs` 从构建包加载工作台，通过 Playwright 路由提供合成 API 回执。四个场景覆盖上轮通过而本轮检查未知、进程静默时的访问诊断、节点失联时的空待办与待验收项，以及父组两个成员中仅一项答复落账。用例核对轮次、来源、时间、责任方、成员选择器、问题实例和实际写请求。在第 3 轮回放中，看板缺少产物号时还会核对同一运行的状态产物，排除其他产物的通过回执、运行观测和上轮记录。它们使用现有的 `ATO_BOARD_PLAYWRIGHT` 与 `PLAYWRIGHT_BROWSERS_PATH`，可单独运行。

```sh
node --test --test-reporter=tap web/workbench/tests/attention-evidence-browser.test.mjs
```

工作台的 `questions_only` 接口和看板计数各自沿用原有范围。空态中的待验收入口使用授权历史视图。[执行工作台指南](../../docs/zh/go/execution-workbench.md#从待我处理核对阻塞证据)

任务摘要中的「跨设备接手」打开当前运行的 Worker 上下文，可按派发事件核对远端回包、协议活动、节点诊断、输入回执和人工决定。运行或回执缺失时可沿原任务入口核实。接手视图按需读取，操作继续使用现有权限及入口。「追加轮数并继续返工」会在答复落账后重新核对原问题、产物与控制权限，普通刷新期间仍可结算同一绑定的请求。[接手说明](../../docs/zh/go/execution-workbench.md#跨设备接手) · [构建包离线回放](tests/takeover-evidence-browser.test.mjs)

在任务详情的「概览 → 冻结指令」展开「按产物核对验收」，或从「交付与依赖」进入。逐项核对冻结条件、当期运行及产物对应的回执、输入来源、复核引用与材料缺口。首次运行前也能按条件核对已保存的输入修订，派发与复核仍待核实。交付记录分别展示验收、约定终点、远端包含性、进程释放和工作树处置。宿主条件回执、父登记回执和脱敏审阅正文各有来源；同一产物重验后应核对本轮条件。开放 PR 的交付记录省略头提交，可在交付记录、任务状态及审阅详情中核对各自可证实的版本。[操作位置与证据说明](../../docs/zh/go/execution-workbench.md#按产物核对交接和验收) · [离线回放](tests/handoff-acceptance-browser.test.mjs)

## 父任务执行拓扑

在父任务概览的「父任务分工」上方打开「执行拓扑」。拓扑按需读取授权总览的 `children`、`dependency_index` 与 `final_acceptance`，支持分工分页与旧版成员边。选择节点可查看依赖缺口、登记产物、输入绑定及运行证据。运行阶段、宿主检查和审阅分别展示。证据栏目受限会触发状态重验，确认任务失权时同步撤下旧详情和操作。原分工入口仍可用于操作。构建包回放沿用本页的 Playwright 环境变量。[中文指南](../../docs/zh/go/execution-workbench.md#阅读父任务执行拓扑) · [English guide](../../docs/go/execution-workbench.md#read-a-parent-execution-topology)

```sh
node --test --test-reporter=tap web/workbench/tests/execution-topology-browser.test.mjs
```
