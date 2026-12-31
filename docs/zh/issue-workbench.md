# 项目工作台

Go 控制端提供项目工作台。可以从 `/workbench` 登录，在「等我处理」查看提及、未指派事项、待答、验收和退修。项目支持列表、看板和执行依赖视图。任务详情继续使用 `/tasks/<task-id>`，并与工作台共用个人会话。飞书任务深链会定位到相应任务或问题。

项目与事项提供用量、费用和故障信息，事项时间线支持续读任务执行事件。单人和团队配置、手机访问与 Telegram 接入参见[自托管工作台](workbench-self-hosting.md)。

## 启用

在已初始化的本机任务库上运行以下命令。Collaboration 使用独立 SQLite 文件。`--config` 指定现有 Go 服务配置并登记其中的主体。配置启用 `personal: true` 的个人凭据需要 `read`，执行权限沿用 `control`、`human` 和仓库授权。

```sh
ato project migrate --confirm --config server.json
ato serve --config server.json
```

监听配置须包含浏览器访问的确切 Host 及同源 Origin。环回地址可使用 HTTP。团队入口使用 HTTPS。浏览器会话保留八小时，退出或服务进程重启后重新登录。个人凭据通过登录表单提交，浏览器后续使用 HttpOnly 会话 Cookie。配置中的服务主体可以按授权调用 REST 或 MCP。

本机迁移命令返回 `@local` 的默认项目。使用默认项目时，通过本机 CLI 授予个人主体项目角色。个人主体也可以在工作台创建自己的工作区和项目。

```sh
ato project call project-member '{"project_id":"<project-id>","request_id":"invite-alice-1","principal":"alice","role":"member","active":true}'
ato project call issue-find '{"search":"接口迁移"}'
```

在已初始化的集群控制端运行 `ato cluster project-migrate --config controller.json --confirm`，再运行同一配置的 `ato cluster serve`。协作记录存在该控制端 PostgreSQL 的独立 schema。通过 `ato cluster issue-find --config controller.json --args '{"search":"接口迁移"}'` 可使用配置中的 CLI 主体。控制端在正常监听和调度入口处理待派发记录。

## 从草稿到验收

1. 从项目模板或私有请求建立草稿。可以修改仓库、位置、目标和任务规范。单机普通任务可以留空仓库和位置。提交时选择要共享的私有消息。勾选派发后，事项和派发意图同事务保存。 [普通任务与项目协作](go/task-workspaces.md)
2. 在事项中查询派发状态。控制端通过原有任务入口验证并受理规范，按持久请求键重试。已有任务可用根任务 ID 关联，原任务记录和入口继续可用。
3. 在事项内查看子任务、依赖和输入修订。评论、提及和文本附件写入事项。补充材料会写入所选任务的原生输入接口。本机控制端也支持固定 Git 提交或提交中普通文件的文本快照，需同时具备项目与仓库访问权限。
4. 在任务对应的卡片回答问题、按当前运行绑定恢复，或填写人工验收说明。DAG 验收使用当前产物、运行、代次和输入清单摘要。看板阶段用于协作跟踪，技术验收结果由任务控制端记录。

### 在派发预检中保存私有计划

在原生来源的执行工作台中筛选项目，打开“派发预检”。选择“查看我的草稿”可分页查看此项目未发布的个人草稿，核对版本后再替换编辑内容。编辑仓库、节点或规格后，先校验并预览，再按“保存私有计划”或“更新私有计划”。保存沿用个人草稿和项目写权限，需要工作台已开启操作和预检。只创建或更新草稿，不发布、不预留名额、不派发任务。

保存和预检相互独立。未保存的编辑只留在当前表单。若其他标签页先更新，表单保留输入并显示最新修订与变更字段。可以载入新版，或保留编辑再次预检。同一目标的有效任务图可以对照，目标变化或缺少可比图时需人工核对。确认后再保存，当前版本的模板、私有消息和来源随草稿保留。响应丢失时，同一表单内重试相同内容复用请求键。换页后先查询已有草稿。

## 同一组操作

REST 在 `/api/v1/workspaces`、`/api/v1/projects`、`/api/v1/issues` 和 `/api/v1/me` 下提供接口。`/api/v1/openapi.json` 列出当前已启用的路由。MCP 提供同名的 `ato_*` 工具，例如 `ato_issue_find` 和 `ato_draft_publish`。本机 CLI 使用 `ato project call OPERATION JSON_OR_@FILE`。

REST 修改使用 `Idempotency-Key`，CLI 和 MCP 使用 `request_id`。事项编辑要提供当前 `revision`。批量编辑按项提交修订和请求键并返回每项回执。时间线与搜索可携带返回的游标继续读取。附件、关联事项、提醒和任务证据按当前身份及项目授权读取。以 `active:false` 取消成员资格时，访客分享同步撤销。
