# ATO 执行工作台

Circle 基线采用 [ln-dev7/circle b0ba7dd](https://github.com/ln-dev7/circle/tree/b0ba7ddcc3d0f4c16092236ca6a01b56c0614810)。`src/components/ui/{button,sheet,tabs,select}.tsx` 与固定版本逐字一致。布局、侧栏、任务页两行工具栏、卡片和详情沿用 Circle 同名源码的结构。侧栏保留折叠和移动端抽屉，搜索与筛选走 ATO 查询。项目、独立任务和待办使用同一数据入口。许可证随静态包交付。

## 构建与验收

从仓库根目录运行，使用 Node 22.16+ 或 Node 24+。

```sh
npm --prefix web/workbench ci
npm --prefix web/workbench run build
node --test web/workbench/tests/packaged.test.mjs
```

交付目录为 [`release/`](release/)。把入口 HTML、Vite 清单、资产和许可声明作为同一版本交付。部署和回滚以整个目录为单位。部署和 smoke 测试只需已入库的文件，smoke 测试使用 Node 内置模块、合成响应和真实构建产物。Vite 发出的 JS、CSS、WOFF2 位于 `release/assets/`，文件名包含内容哈希。

## Go 托管契约

- `release/index.html` 是入口模板，`release/manifest.json` 是 Vite 原生清单。入口脚本取 `manifest["index.html"].file`。递归遍历入口的 `imports` 取静态 JS 预加载和依赖 CSS。全局 CSS 位于 `manifest["style.css"].file`，因为构建配置使用了 `cssCodeSplit: false`。使用带哈希的 CSS 路径并去重。
- 以 `--base-path=/cluster` 为例，发送 HTML 时将 `ato-board-base` 和 `ato-api-base` 两个 meta 的 `content` 分别填为 `/cluster/workbench/board/` 和 `/cluster/workbench/api/v1/`。两值都使用带尾斜杠、经过 HTML 转义的同源绝对路径。用页面挂载点加清单路径生成首屏脚本、CSS 和预加载标签，确保 `/cluster/workbench/board/tasks/task-root/task-child?run=run-2` 刷新时也能加载它们。
- Vite 基址是 `./`。CSS 内字体 URL 相对于 CSS 文件解析。入口根路径可由普通静态托管器直接提供。自定义静态挂载点可以留空两个 meta，此时页面从模块 URL 识别挂载点并显示 API 配置状态。挂载点以 `/workbench/board/` 结尾时，空的 API meta 默认为同源的 `/workbench/api/v1/`，继承前置路径。
- Go 只对页面导航提供 SPA 回退，缺失资产返回 404，API 保留自己的状态码。入口使用 `Cache-Control: no-store`，带哈希资产可长缓存。`base-uri 'none'` 下无需插入 `<base>`。
- 页面路由包括挂载根目录、`projects`、`standalone`、`inbox` 和 `tasks/{root}[/member]`。`run` 查询参数指定运行。下文所列看板筛选键和来源视图随任务深链保留。

## 数据适配

[`src/board-data.ts`](src/board-data.ts) 定义 `WorkbenchData`。[`src/board-model.ts`](src/board-model.ts) 定义控件使用的视图模型。后端格式如有差异，在实现适配器时映射到该模型，页面以服务端给出的阶段和权限为准。

- `readBoard(filters, cursor, etag, signal)` 返回 `{ page, etag }` 或 `{ notModified: true }`。默认适配器对 Go 同源 `execution-board` 发送 GET，带上授权会话、筛选、根任务页游标及 `If-None-Match`。适配器支持 `project_id`、`display_phase`、`responsible`、`node`、`assigned_to_me`、`search`。页面依赖 `groups[].cards`，并消费可选的 `snapshot_seq`、`next_cursor`、`inbox_count`、`missing_sources` 和 `filters`。已授权的 Inbox 聚合和分页由后端负责，界面额外校验问题类型、发生实例和答复权限。
- `readTask(target, signal)` 由 `board-ui` 接入单目标详情与运行证据接口。把授权结果映射为 `{ card, description?, dependencies?, runs? }`，其中检查、回执和日志字段只消费后端已裁剪、已脱敏的内容。默认 HTTP 适配器只实现看板读取，详情先显示当前可见卡片摘要。下游在 `src/main.tsx` 将扩展的适配器传给 `Workbench`。
- 生产入口只接受同源配置和服务端数据。测试夹具位于 `tests/`。执行卡通过后端快照切换阶段。用户操作当前限于导航、筛选、显示选项和复制链接。问题答复与恢复通过后续授权接口接入。
