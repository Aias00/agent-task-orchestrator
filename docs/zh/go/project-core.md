# 项目协作核心

项目、事项和协作意图由项目所属控制端写入。Go 调用方通过
`ports.ProjectCommands` 和 `ports.ProjectQueries` 使用
`application.Projects`。仓储契约是 `ports.ProjectRepository`，SQLite 与
PostgreSQL 共用存储实现和授权语义。仓库快照及历史预览清理见[项目资源与历史预览](project-resources.md)。

## 接入

- 本机显式调用 `sqlite.MigrateProjects(ctx, tasksDB, controlID)`，再用
  `sqlite.OpenProjects` 打开 `*-collaboration.db`。同一任务库持续使用相同的
  `controlID`。可信本机入口可调用 `Projects.DefaultLocalProject` 为
  `@local` 创建个人项目，首次调用保存仓库别名。
- 集群在现有控制端使用 `postgres.Store.MigrateProjects` 和
  `postgres.Store.OpenProjects`。控制端的 cluster ID 是任务链接的控制端
  标识。协作使用独立的 `ato_collaboration` schema 及版本记录。
- 将已配置的 `ports.Authorizer` 以及本机 `*application.Local` 或集群
  `cluster.Service` 注入 `application.NativeProjectTasks`。后台使用服务器
  身份时，`Reload` 从宿主重新装载冻结主体的当前授权上下文。例如本机
  `host.LocalTrust` 的远端调用使用经过认证的 `auth.Principal`。
- 可信管理端通过 `application.ProjectIdentityAdmin` 登记主体及登录绑定。
  登录验证器核验签发方和 subject 后调用 `Projects.ResolvePrincipal`。
  每次业务访问传入认证层建立的 `ports.Caller`。登录入口负责重查绑定或
  让已经撤销的绑定失效。项目事务会重新核查 principal 的活动状态。
- 网页、CLI、MCP、机器人和外部调度器通过共享任务 API 派发。项目队列消费者是可信宿主
  入口，轮询 `ReadyProjectDispatches` 后调用 `DispatchProjectIntent`。
  用户入口通过 `QueueIssueDispatch` 和 `IssueDispatch` 写入及查询意图。

## 升级协作库

PostgreSQL processes that still use the legacy metadata-row-only write path
need to be stopped before starting writers that use project advisory locks.

协作 schema 版本 4 支持事项工作台、项目资源、团队工作流、触发器及 VCS 台账。
版本 1 至 3 均需执行显式迁移。本机执行
`ato project migrate --confirm`，控制端执行
`ato cluster project-migrate --config <配置路径> --confirm`。迁移补齐缺失的表和索引，
按原回执重算未结算的退修索引，保留已有记录、请求回执、时间线游标以及控制端绑定，
支持重复执行。

本机使用既有的 `ATO_PROJECT_CONTROL_ID`，默认值为 `local`。事项队列由项目 worker 消费，
旧自动化投递继续按记录中保留的绑定核对。外部事件和定时执行使用授权的普通任务入口。
[历史记录与外部交付](../trigger-vcs.md)

## 授权和分页

工作区所有者有该工作区内的项目管理权。项目管理员可维护成员和事项分享，
成员可编辑事项。访客需具备当前项目成员资格及该事项的明确分享；重新邀请
已撤权的访客需要重新分享。列表和搜索在 SQL 分页之前应用相同的事项可见性。
附件、统计、通知等聚合调用方使用 `AuthorizeIssue` 或
`AuthorizeIssueIn`，后者可在同一事务内校验 ACL 并读取扩展数据。

任务链接使用控制端和根 task ID。根任务只允许一个主事项。其他事项可保存
只读引用，展示前继续检查主事项和任务的当前可见性。访客还需要根任务所有者
启用明确的证据分享。已有任务授权覆盖仓库、节点及根任务可见性。有独立的
项目证据授权入口时，可以通过 `NativeProjectTasks.SharedRead` 注入，
在当前项目分享基础上核对仓库及目标成员。实际证据读取仍需使用任务权威
提供的读取契约。项目分享不能授权任务提交、人工决定、产物或 DAG 操作。

`AuthorizeIssueTask` 以链接根及可选的 child/final ID 检查单个读操作。
拿到包含多个成员、日志或附件的聚合结果时，应对每个实际目标执行同一检查。
旧 task ID 仍由原任务入口读取，可信本机 operator 可以显式关联旧任务。

写入的幂等键在一个控制端内按 principal 隔离。事项更新、指派、分享、关联
及派发入队同时比较预期修订。过期修订返回 `IssueConflict`，包括当前事项和
这段修订期间受改动的字段。原键重试须通过当前 ACL，正文变化返回
`IDEMPOTENCY_CONFLICT`。事项游标按创建顺序推进，时间线按事项内事件顺序推进。
游标绑定当前主体、控制端、查询条件和事项范围。每页按当前 ACL 过滤。
失权即时影响后续页，新取得旧记录访问权时可从起点重新读取。

## 派发、核对与降级

事项修订、入队事件、意图和幂等回执在同一协作事务提交。意图保存调用主体、
来源、规格、仓库、节点和独立的原生提交键。派发取到租约后重新核对协作 ACL
和现有任务准入。本机还保存并校对实际仓库绑定。提交在协作事务外使用原有
任务服务，DAG 引擎写入权威父子及 final 关系。单机事项也可派发普通任务，由服务
创建每个任务的独立工作区。 [普通任务](task-workspaces.md)

对发送结果未知的意图，派发器先按原主体、正文、绑定和原生键读任务日志。
任务权威内存在已受理记录时，在协作事务中回填根链接和回执。新增主链接推进
事项修订，过期写入可在冲突字段中定位这次关联。若所有者已将同一根任务关联
到该事项，则补齐原生请求键，沿用原关联的用途和分享设置。曾发送的意图
仍可在撤权后只读对账，撤权后的未发送意图会被拒绝。未取得权威结果的已发送
意图保留为 `unknown`；仍有当前授权时可按原参数重放。原生根任务已在其他
事项登记时，意图保留 `link_blocked` 供核对。每次结算都检查持久化的尝试编号，
旧执行者回执无法覆盖新尝试。

降级先调用 `DrainProjects` 冻结新协作写入并继续处理存量。待派发工作排空
后调用 `DowngradeProjects`。也可显式传入 `retainUnresolved=true` 保存待核对
的意图后降级，仍有活跃租约时返回 `BUSY`。降级模式保留事项、链接、回执、
游标和意图，继续支持已有读端。重新启用同一控制端时调用 `MigrateProjects`，
恢复积压处理。旧版 Python 和 Go 任务入口沿用原有任务库及状态版本。

团队协作和图修订的接入、升级与回执语义见[团队工作流与退修](team-workflow.md)。
