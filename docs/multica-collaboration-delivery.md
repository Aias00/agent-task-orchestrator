# ATO Multica 协作交付与离线验收

使用 Go 本机或团队控制端，从 `/workbench` 登录。已发出的任务保持原合同，由任务权威处理执行、STOP、补充输入、人工决定和依赖产物。协作库保存事项、分工和跨端操作回执。

| 阶段 | 实际入口 | 离线证据与限制 |
| --- | --- | --- |
| 一 · 飞书和浏览器 | 飞书既有会话的 `状态 <根任务 ID>` 查询任务投影。点击回复里的子任务问题链接，用个人凭据登录、回答，再按当前运行绑定恢复。REST `GET /api/v1/tasks/{task_id}/surface` 和 MCP `ato_task_surface` 使用同一投影。 | `TestCollaborationDeliveryFeishuExistingParentAndRevocation` 覆盖渠道受理、深链和撤权。集成回归从服务主体实际读取的状态生成飞书回复，再用浏览器会话回答、补充并恢复。服务主体只看到操作线索。 [飞书配置](feishu-webhook.md) |
| 二 · 项目工作台 | 在项目页创建事项或发布选中内容的草稿。事项页查看指派、图、产物、运行和验收。派发回执记录目标、输入引用、交付物、完成条件以及根任务 ID。 | `TestIssueWorkbenchDraftDispatchAndGraphAcrossSurfaces` 和 `TestIssueWorkbenchSessionAttachmentsBatchAndRevocation` 覆盖草稿、跨端、证据、并行图、冲突及访问隔离。集成回归重新打开 SQLite 读回事项和派发。历史任务可以显式关联，仍按原任务 ID 访问。 [工作台接口](issue-workbench.md) |
| 三 · 团队和续办 | 在项目页保存或查询 Skill、Agent、团队和工作流，选择仓库预览 Agent 能力。在事项页选用固定工作流，交接、提出退修、批准或对账。在任务证据中打开「历史产物与验收」，从指定版本续办。 | 集成回归重放丢失的审批响应，核对独立分支保留、受影响分支重建、旧验收留在历史、补充修订随产物覆盖，以及原执行器离线时按已通过版本续办。没有可用接手节点时保留拒绝回执。集群父图需要明确配置集成节点。跨任务使用版本化 Agent 配置，跨任务 Agent 身份 ID 延后。 [团队工作流](go/team-workflow.md) |
| 四 · 自动化和 Git | 在项目页发布、暂停、撤销规则、手动触发或查询回执。外部调度器送入定时到期记录，Git webhook 进独立接收器。事项页的「Git 交付与 CI」支持绑定、创建、刷新、对账。 | 集成回归给合成 GitHub 投递加签，核对重投、改正文冲突、Git 写响应丢失与对账、CI 和合并。其他 Git 平台使用各自的合成 HTTP 合同用例。定时需要部署侧调度器，PR/MR 创建需要已推送的准确 head 和独立 Git 写权限。 [自动化与 Git](trigger-vcs.md) |
| 五 · 快照、预览、统计、多端 | 项目页捕获所选工作区文件，事项成员任务处准备、启动、读文件、停止或清理预览。项目和事项页可筛选运行、用量和故障。飞书和 Telegram 使用同一只读投影与个人操作链接。 | 集成回归验证实际快照、隔离 Git 工作树、进程输出和浏览器鉴权读取。进程回归另外核对撤销访问与 PID 复用时的清理。浏览器以文本显示预览文件。本机使用本机适配器，团队控制端通过执行节点 RPC 按冻结 placement 处理。未知用量保持空值，成本估算带价目版本。 [资源与环境](go/project-resources.md) · [工作台部署与统计](workbench-self-hosting.md) |

## 在一个入口提交不同工作

1. 打开项目，新建事项或发布草稿。连续提交不同工作时，每项各有目标、任务关联和独立的执行记录。
2. 在事项页展开「派发任务」。填写仓库、用途、任务规范和本次交付条件。只有一个执行角色时可提交普通任务。需要并行、合并或独立审阅时，在原生任务规范中声明依赖和 reviewer，并为本次工作填写对应分工。使用 `agents` 可传固定 `agent: {name, revision}`，也可只传 `role` 由服务端选择当前可用配置。每条分工可带 `child`、`reviewer`、`deliverable` 和 `required_capabilities`。项目工作台的能力预览显示当前节点可用性。派发后从时间线打开回执，查看冻结版本、选择理由、目标节点和根任务。无兼容节点时，带交付计划的派发保留拒绝回执。修正条件后的新尝试使用当前事项修订和新键。
3. 在同一事项的任务区域查看输入覆盖、当前产物和历史验收。DAG 成员的历史页从控制端读取旧 run、代次、产物、提交和验收绑定。统计页按 run 查看执行所用 provider 和 model。只有权限范围内的任务和回执出现在界面。历史数据没有见证的字段显示未知。
4. 提交新要求时，在已通过的产物旁展开「基于该产物续办」，或从 DAG 任务的历史页选择已通过的版本。续办创建新派发，使用精确的提交作为 `base_ref`，把新增要求写入本次 worker 合同，并记录发起人、前后任务和输入证据。原任务 STOP 时须经其原生控制流程，执行未知时等待对账。新节点的仓库必须已经拥有该对象。独立任务续办选用当前已通过合同验收且有提交的产物，DAG 支持继续使用控制端保留的已通过历史代次。产物是否标记为旧代次，取决于原 DAG 证据。新派发沿用原生 validate/submit 和幂等回执。

同一写操作重投时，使用相同请求键和原正文。浏览器在同一标签页保留未确认请求的键，按登录主体、项目路径、方法与正文匹配。刷新后在原项目填写相同标题和目标，选择「创建或重试」取回原事项。选择「另建独立事项」可使用相同正文提交另一件事。派发或续办响应丢失时，刷新后在该事项的「未确认提交」继续原请求。该入口保留原正文、事项修订和请求键。需要新派发时，使用当前事项表单的「另建独立派发」或「另建独立续办」。Git 创建在「创建 PR / MR」下提供相同的恢复入口，原请求返回终态后移除待处理项。用 REST 调用时设置 `Idempotency-Key`，用 CLI 或 MCP 时在 JSON 参数中填写 `request_id`。命令沿用当前主体及项目授权。

```sh
ato project call --config local.json issue-dispatch @dispatch.json
ato project call --config local.json issue-dispatch-get '{"issue_id":"ISSUE_ID","dispatch_id":"DISPATCH_ID"}'
ato project call --config local.json --automation-config automation.json trigger-rule-list '{"project_id":"PROJECT_ID"}'
ato cluster issue-dispatch-get --config team.json --args '{"issue_id":"ISSUE_ID","dispatch_id":"DISPATCH_ID"}'
```

REST 使用 `POST /api/v1/issues/{issue_id}/dispatches` 与 `GET /api/v1/issues/{issue_id}/dispatches/{dispatch_id}`，对应 MCP 的 `ato_issue_dispatch` 与 `ato_issue_dispatch_get`。写入附 `revision` 或 `expected_revision`。可选 `plan` 声明 `objective`、`inputs`、`outputs` 和 `acceptance`，用于协作记录。原生任务规范声明真正执行的检查和审阅。可选 `continuation` 包含 `target`（根任务以及子任务或 final ID）、`run_id`、`product_id`、`generation` 和 `material`。本机与团队控制端使用同一资源 REST 和 MCP 操作目录。

## 入口与退修回归

| 操作 | 入口、证据和运行限制 |
| --- | --- |
| 单任务人工验收 | 工作台事项的任务卡片和个人任务页携带页面展示的 `product_id` 与 `run_id`。DAG 继续检查代次和输入摘要。共享任务权威校验当前工作树，SQLite 在写入时核对活动 run 与产物。团队节点也在落盘前核对。过时的页面会拒绝，已有验收的历史记录保留旧版本。 `TestCollaborationDeliveryStandaloneAcceptanceFromBrowser`、`TestCollaborationDeliveryWorkbench`。 |
| 原合同退修与新增前置任务 | 事项工作流读取绑定，提出退修并由主任务 owner 批准。独立任务需具有可核对的失败产物、已结算的运行及可恢复状态。受理后通过原生补充材料和恢复操作重跑同一合同，显示输入修订与运行或命令回执，事项回到 `return_to` 的当前有效经办人。需改变依赖时走 DAG 提案、批准与图修订。STOP、未决问题和执行未知继续受原生门槛约束。 `TestCollaborationDeliveryStandaloneRepairResumesOriginalContract`、`TestCollaborationDeliveryWorkbench`。 |
| 派发结果与刷新重放 | 项目页和共享建单、派发 API。收到明确拒绝且权威查询确认无受理记录时写入终态。传输中断时按原键对账。浏览器在同一标签页使用相同正文可取回原请求。 `TestCollaborationDeliveryDispatchRejectsOnlyConfirmedAbsence`、`TestCollaborationDeliveryBrowserReplaysUnconfirmedCreateAndDispatchAfterRefresh`。 |
| 事项订阅 | 时间线的「订阅事项」「取消订阅」，对应 `GET/POST /api/v1/issues/{issue_id}/subscription` 和 `GET …/subscription/events?cursor=…`。订阅使用协作库持久化。断线可持上次游标续读。浏览器打开事项时轮询，高层事件交付前按当前可见性过滤。 `TestCollaborationDeliveryIssueSubscriptionCursorAndRevocation`。 |
| 渠道受理与既有任务 | 飞书路由设置 `project_id` 后，`/ato run` 通过受权服务主体建事项并排队派发，原投递键绑定两步回执，受理后回填根任务。既有路由继续直接提交任务。Telegram 的既有任务授权按对应聊天的 `task_ids` 检查，未显式授权的任务仍需已有会话绑定。 `TestCollaborationDeliveryFeishuProjectSubmissionReplay`、`TestCollaborationDeliveryFeishuExistingParentAndRevocation`、`TestCollaborationDeliveryTelegramExistingTaskRoute`。 |
| 自动化委托和提醒 | 工作台发布规则可填写 `run_as`。规则记录发布者与执行主体，保存和运行均核对当前仓库及动作授权。提醒只与同规则版本、同事项及当前接收人的已投递提醒合并，每份输入保留回执。 `TestCollaborationDeliveryTriggerDelegationWakeHandoffAndNativeGates`。 |
| Git 绑定和附件 | 事项的「Git 交付与 CI」收到相同键时先从协作库读回原绑定。评论可按仓库别名、完整提交和路径引用文件。团队执行节点实读固定的 Git 对象，协作库保存摘要与字节，访问时重查事项和仓库授权。 `TestCollaborationDeliveryVCSReplayAndReconciliation`、`TestCollaborationDeliveryClusterPreviewAndGitAttachment`。 |
| 快照、预览及清理 | 项目资源页按选中仓库展示当前可用且授权的节点。团队快照绑定一个执行节点，准备和启动按目标任务或 DAG 成员的冻结 placement。节点按请求键及启动代次保存清理结果。通信中断并撤销资源后可以从项目页重试清理，旧清理键重放返回原结果。 `TestCollaborationDeliveryPreviewLifecycleAndRecovery`、`TestCollaborationDeliveryCleanupReplayKeepsNewLaunch`、`TestCollaborationDeliveryClusterPreviewAndGitAttachment`、`TestCollaborationDeliveryWorkbench`。 |
| Agent 对账 | 项目或事项统计按冻结配置的 `名称/版本` 筛选，provider 和 model 为独立字段。历史运行没有配置引用时显示未知。 `TestCollaborationDeliveryWorkbench` 用同一个模型派发两个配置并分别筛选。 |

## 本轮审阅的实现与证据

| 审阅项 | 实际入口和回归 |
| --- | --- |
| 人工验收门槛 | 工作台阶段推进及 `issue-dispatch` 从同一独立任务 run 和产物读取检查、审阅及人工决定。待人工验收只满足技术验证门槛。浏览器验收后才可推进 `passed` 阶段和续办，旧页面与旧回执不能授权新产物。 `TestCollaborationDeliveryStandaloneAcceptanceFromBrowser`。 [实现](../internal/application/team_native.go) |
| 附件来源授权 | 评论提交时保存实际提供内容的集群、节点和仓库绑定。下载对该来源复核授权、固定提交、路径和摘要。旧记录无来源时从仍有授权且可提供同一对象和摘要的仓库实读。两个节点同名仓库的回归撤销来源节点权限，另一节点仍授权但没有该提交，下载被拒绝。 `TestCollaborationDeliveryClusterPreviewAndGitAttachment`。 [实现](../internal/cluster/project_resources.go) |
| 独立任务退修对账 | 项目管理员在工作流调用 `reconcile_repair`，凭原批准键只读查找补充输入和恢复回执。在原批准人撤权及协作库排空后仍可登记已受理的恢复。没有发出的恢复可记录终止。回归核对一次启动、保留的输入和取消路径。 `TestCollaborationDeliveryStandaloneRepairResumesOriginalContract`。 [实现](../internal/application/team_workflow.go) |
| 退修待办标志 | v4 迁移重算旧的待办标志。已记录独立任务恢复或图修订回执的退修可以正常排空和关闭，真正未结算的批准继续阻止关闭。 `TestCollaborationDeliveryStandaloneRepairIndexUpgrade`、`TestCollaborationDeliveryPostgresStandaloneRepairIndexUpgrade`。 [实现](../internal/storage/projectsql/team.go) |
| 续办输入绑定 | 建立和发出派发意图时，分别核对原生产品记录中的输入修订和摘要。用覆盖补充材料的产物验证回执非空且精确匹配。已排队的旧产物在原任务重验后被拒绝，新产物验收后可派发。 `TestCollaborationDeliveryStandaloneAcceptanceFromBrowser`。 [实现](../internal/application/project_continuation.go) |
| 派发能力复核 | 实际约束合并固定 Agent 版本和分工要求。排队后仅 Agent 配置声明的 `live_input` 见证消失，或同一节点换了实例时，拒绝派发。 `TestCollaborationDeliveryFrozenAgentCapabilityRecheck`。 [实现](../internal/application/team_placement.go) |
| PR 明确拒绝 | GitHub 的结构化「分支间无提交」422 结束本次写入意图并释放创建绑定。修正后用新键提交同一 head/base。响应丢失按原关联标记查回，避免二次创建。 `TestCollaborationDeliveryVCSReplayAndReconciliation`。 [实现](../internal/vcs/client.go) |
| Linux 预览诊断 | `TestCollaborationDeliveryLinuxPreviewProbeLayout` 验证生产诊断命令的挂载参数，用合成文件权限核对只读探针、可写工作区与运行目录，并覆盖挂载缺失、宿主路径可见和探针可写三种失败。`TestCollaborationDeliveryPreviewRejectsFailedDiagnosis` 经节点启动入口核对诊断不可用时预览命令未执行、内容不可读。`TestCollaborationDeliveryLinuxNativePreview` 经正常节点入口核对原生启动、内容读取、停止和清理，需要启用 AppArmor 并加载 ATO 配置的 bubblewrap 宿主。 [实现](../internal/platform/sandbox.go) · [Linux 部署](ubuntu.md) |
| 旧启动键重放 | 节点保留每个启动键与代次的原始回执。工作台回归在节点启动成功后丢失协作回执，再启动并清理另一代，重放旧键仍保持清理结果。 `TestCollaborationDeliveryStartReplayAcrossLaunches`、`TestCollaborationDeliveryWorkbench`。 [实现](../internal/projectenv/node.go) |
| 预览调用与并发写 | 资源入口在短事务内冻结作用对象，复核授权后在事务外调用节点，再按原键结算。合成节点阻塞期间，另一个项目仍可撤销成员和建立新事项。 `TestCollaborationDeliveryClusterPreviewAndGitAttachment`。 [实现](../internal/application/project_resources.go) |

## 最终集成复核

| 复核项 | 用户入口与行为证据 |
| --- | --- |
| 飞书项目受理和查询 | 项目路由在本地队列保存项目、聊天、仓库、节点及派发引用。部署工作者重启后用原请求键补齐回执。已有派发引用时只轮询权威回执，超过提交重试窗口仍能关联稍后结算的根任务。查询及发送回执时复核路由和权威派发访问。个人链接按登录者权限打开。 `TestCollaborationDeliveryFeishuProjectSubmissionReplay` 覆盖重复投递、丢响应、重启、延迟结算、撤权后拦截状态及项目更换。 |
| 团队交接和退修待办 | 事项工作流首次返回及原键重试均按调用者当前可见性投影。退修待办携带有权查看的提案并打开事项工作流。 `TestCollaborationDeliveryStandaloneRepairResumesOriginalContract` 验证历史决定在授权恢复后仍可读、撤权后敏感字段隐藏、改正文冲突和待办定位。 |
| 预览操作与排空 | 在准入事务登记未结算请求，释放协作写锁再调用节点。排空后允许原键恢复及清理，普通关闭被未结算回执拦截。 `TestCollaborationDeliveryClusterPreviewAndGitAttachment` 覆盖节点阻塞、另一项目并发写、排空拦截及恢复。 `TestCollaborationDeliveryPreviewIntentUpgrade` 和 `TestCollaborationDeliveryPostgresPreviewIntentUpgrade` 校验 v4 意图保留及关闭门槛。 |
| 工作台派发和 PR 恢复 | 同一标签页刷新后继续原派发，已确认派发后可提交独立派发。外部 Git 回执未结算时保留原创建请求。 `TestCollaborationDeliveryBrowserReplaysUnconfirmedCreateAndDispatchAfterRefresh` 运行实际工作台脚本，通过浏览器会话和 REST 核对事项与派发 ID，并用合成 Git 回执检查创建请求的键和正文。 `TestCollaborationDeliveryVCSReplayAndReconciliation` 单独覆盖供应商侧仅创建一次。 |
| 受管事项编辑 | 在事项页编辑标题、目标、优先级、期限及标签。阶段和指派在团队工作流中办理。 `TestCollaborationDeliveryStandaloneAcceptanceFromBrowser` 校验普通字段写入和绕过工作流的阶段、指派更新被拒绝。 |
| Git 附件和快照并发 | 读取原节点对象或快照期间，其他项目可建立事项。提交前复核协作授权，并在事务内核对请求键。 `TestCollaborationDeliveryClusterPreviewAndGitAttachment` 覆盖这两类远端读取、来源授权和异常重试。 |
| 预览历史与 CI 分页 | `TestCollaborationDeliveryStartReplayAcrossLaunches` 使用超出旧读取上限的节点历史，通过重开节点验证旧键回执及当前进程状态。 `TestCollaborationDeliveryGitHubCIPaginatesCheckRuns` 验证两页 Checks 与经典状态合并，并保留次页不可用时的未知状态。GitHub Checks 每页最多 100 条，读取最多 10 页。 |

## 第六轮设计复审

| 复审项 | 入口、证据及限制 |
| --- | --- |
| 规则仓库授权 | 工作台、REST、MCP 和 CLI 共用规则服务。发布、暂停、撤销及人工触发校验当前仓库写授权，规则和历史回执校验各版本对应的仓库读授权。控制端缺少授权装配时拒绝操作。已保存的触发在发出前重新校验发布者、执行主体、仓库及委托。配置的仓库授权在控制端进程加载时生效。`TestCollaborationDeliveryTriggerRepositoryGrantsOnRESTAndMCP`、`TestCollaborationDeliveryTriggerDelegationWakeHandoffAndNativeGates`。 |
| 预览失败和重启对账 | 工作台环境操作、REST 和 MCP 以原键重试。节点对明确拒绝持久记录原结果并释放排空门槛，响应丢失或缺少节点证据时保留未决记录。恢复入口在有当前访问权限时可查已撤销快照的旧回执。执行节点实例变更后只读同一节点存储中的旧键。节点与控制端需部署支持回执查询的版本，节点存储需跨实例保留。`TestCollaborationDeliveryClusterPreviewAndGitAttachment`、`TestCollaborationDeliveryWorkbench`。 |
| 事项时间线权限 | 时间线和订阅从当前事项共享与原任务证据授权投影具体任务、run、产物、命令及材料修订。历史操作者撤权后只见授权范围内的事项事件。旧事件只有成员 ID 时按当前主要任务链接核对。`TestCollaborationDeliveryTaskActionSettlementAndCurrentVisibility`。 |
| 人工决定和追加材料 | 事项任务卡片的回答、验收、追加材料和恢复保存原生键、目标及请求摘要。响应丢失后在原事项「未确认提交」选择「继续原任务操作」，或经 REST/MCP 提交同一请求键和正文。浏览器同一标签页保存未确认正文，协作库保存摘要及经确认的回执。原生验收以 run 和产物为准，人工操作由当前授权的用户提交。`TestCollaborationDeliveryStandaloneAcceptanceFromBrowser` 注入原生验收回执写入失败，`TestCollaborationDeliveryTaskActionSettlementAndCurrentVisibility` 模拟追加材料后协作结算失败、重启、同键重投及改正文冲突。 |
| 自动恢复 | 自动化工作者保存发出时观察的 run 或 DAG 控制代次和原生键。重启后按原生回执对账，暂停或撤权后仍可核对已经发出的结果。持续缺失证据的记录保留待对账状态。发出前由原生控制端复核 STOP、待人工及执行状态。`TestCollaborationDeliveryAutomaticResumeReconcilesNativeReceiptAfterRestart`、`TestCollaborationDeliveryTriggerDelegationWakeHandoffAndNativeGates`。 |
| 退修待办 | 个人待办给具备原任务操作权限的批准人显示提案。当前经办人可以另有其人。已有批准待对账时，具有证据访问权限的项目管理员也能看到。`TestCollaborationDeliveryStandaloneRepairResumesOriginalContract` 验证移交后批准人继续收到待办、经办人权限不足时无批准待办，以及原批准人撤权后的对账。 |
| 派发和续办事务 | 各入口提交时在写事务外读取配置和来源产物，在短事务复核事项修订、成员、仓库、Agent 和主要链接后冻结意图。工作者在节点检查后再次校验并结算。`TestCollaborationDeliveryContinuationRechecksGrantsOutsideWriteLock` 在准入和发出两阶段分别阻塞原生证据读取，同时提交另一项目的事项并撤销来源项目成员。`TestCollaborationDeliveryFrozenAgentCapabilityRecheck` 检查冻结节点的实例和能力变化。 |
| 快照目录替换 | 捕获跟踪目录替换为普通文件时保存原有后代的删除记录与新文件摘要。应用先验证完整清单，再删除记录中的路径，并只清理替换路径下的空目录。存在不可纳入快照的跟踪路径时拒绝替换。`TestCollaborationDeliverySnapshotReplacesTrackedDirectory` 校验捕获和隔离工作树应用，覆盖正文篡改与路径越界。 |

## 部署与迁移

第六轮复用既有请求表和 JSON 记录。历史预览意图缺少发送阶段时按可能已发出处理。规则调用需要控制端装配当前仓库授权，本机自动化 CLI 使用 `--server-config` 加载仓库与主体，团队控制端从集群配置载入节点仓库授权。定时和 webhook 继续使用各自的部署配置。

- 本机运行 `ato project migrate --confirm --config local.json`，团队运行 `ato cluster project-migrate --config team.json --confirm`。本机可通过 `ATO_PROJECT_CONTROL_ID` 选定已有侧库的控制端标识。订阅存于既有工作台记录表，退修回执、规则主体和节点清理回执使用原文档的可选字段。协作库显式迁移至 v5，包含 v4 的退修待办修正和 v5 的未结算预览请求索引。升级保留原请求、回执和历史正文。旧任务库及 Python 状态版本沿用原格式。旧自动化规则缺少发布者时，只能沿用其已有执行主体及当前管理员授权。需要代执行的旧规则须按当前委托配置重发。
- 启动相应 Go server 和父任务调度器，配置允许的 Host、Origin、仓库别名、个人凭据和项目成员。手机通过允许的 HTTPS Origin 访问。渠道密钥、Git 读写令牌和服务凭据在部署侧配置。自动化需要 `--automation-config` 载入远端和来源，外部 webhook 使用独立的 `ato automation serve-webhooks` 入口。代执行在该配置的 `trigger_delegations` 中列出 `publisher`、`executor`、`repository`、`action`。执行者使用有对应任务 scope、仓库授权及项目成员资格的服务主体。配置或委托变更后重启各使用进程。
- 预览声明写在实际执行节点的 `$ATO_HOME/v2/project-previews.json`，配置固定参数、输出目录和有效期。团队使用配置中的认证节点 RPC，节点需升级到支持资源操作的 Go 版本。可传送的快照还受节点的 `max_body_bytes` 和 RPC 帧上限约束。声明更新后重新捕获资源版本。受限宿主应通过环境状态检查原生沙箱支持。可按需要配置 `insight_pricing` 并保留价目版本。 [单机与团队配置](workbench-self-hosting.md) · [部署示例](../examples/workbench)

## 复现与离线结果

仓库使用 Go 1.27.4 或兼容的更新工具链。运行前确认 `PATH` 上的 `go version` 满足要求。命令禁止 Go 联网拉取模块和工具链。

```sh
(
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  mkdir "$tmp/ato" "$tmp/codex"
  export ATO_HOME="$tmp/ato" CODEX_HOME="$tmp/codex" GOPROXY=off GOTOOLCHAIN=local
  go test -count=1 -timeout=0 ./... -run '^TestCollaborationDelivery'
  ATO_INTEGRATION_GIT=1 go test -count=1 -timeout=0 ./...
  python3.12 scripts/run_tests.py
)
```

`TestCollaborationDeliveryWorkbench` 使用本地 Git、SQLite、合成执行器、内存 HTTP 请求与 Git 供应商响应。两条事项分别通过 REST 和 CLI 派发，通过 REST 和 MCP 读回。用例串联飞书状态渲染、浏览器处理、材料覆盖、团队退修、历史产物续办、签名事件、Git 对账和资源环境。预览用例在测试进程内使用合成沙箱适配器，经实际预览进程、进程组和应用接口验证文件输出及清理。部署时由独立 supervisor 使用宿主原生沙箱。

第六轮在 macOS worker 使用 Go 1.27.4 验收。冻结具名回归通过 36 项，跳过 `TestCollaborationDeliveryPostgresStandaloneRepairIndexUpgrade`、`TestCollaborationDeliveryPostgresPreviewIntentUpgrade` 和 `TestCollaborationDeliveryLinuxNativePreview`。使用 `ATO_INTEGRATION_GIT=1` 的 Go 全量通过 425 项，跳过 17 项，其中 16 项需要 PostgreSQL，1 项需要 Linux 原生预览环境。读取共享 Git 元数据遇到阻塞时，全量检查使用 `GOFLAGS=-buildvcs=false`。Git 恢复后按冻结命令复跑具名检查，36 项通过。模块使用现有缓存。浏览器刷新回归使用 Node.js 执行实际工作台脚本。

主控对含 v4 迁移的工作树补跑了 PostgreSQL 数据库包全量。使用 Go 1.27.4 交叉编译 `internal/storage/postgres`，在本机已有的 `postgres:17.6` 镜像内以非特权 `postgres` 用户运行，容器使用 `--network none`、只读根文件系统和临时文件系统。包内全部数据库测试通过，无跳过，退出码 0，包括 `TestProjectCorePostgresMigrationAndHistory` 和 `TestCollaborationDeliveryPostgresStandaloneRepairIndexUpgrade`。主控随后在同版本隔离环境运行含 v5 迁移的数据库包全量，通过 `TestCollaborationDeliveryPostgresPreviewIntentUpgrade`。直接复跑需有 `initdb`、`pg_ctl` 和允许绑定 Unix socket 的宿主。

第六轮 `python3.12 scripts/run_tests.py` 在 worker 执行 412 项，406 项通过。其余 6 项均在 `test_unix_listener`，受 Unix socket 绑定权限限制。`run-58e93a30e69e402c87a91347b1dc76e8` 对上一代产品的独立 `integrated-go` 和 `python-compat` 均通过，当前产品由独立宿主复核。

Linux 原生预览待在部署宿主运行。当前 Colima Linux VM 缺少 bubblewrap 和 ATO AppArmor 配置。在满足相应前置条件的宿主沿用上述临时 `ATO_HOME` 和 `CODEX_HOME` 复跑。 [Linux 部署](ubuntu.md)

```sh
go test -v -count=1 ./internal/projectenv -run '^TestCollaborationDeliveryLinuxNativePreview$'
go test -v -count=1 ./internal/storage/postgres -run '^TestCollaborationDeliveryPostgres(StandaloneRepairIndex|PreviewIntent)Upgrade$'
```

## 真实外部联调

真实外部联调待部署后另验。包括飞书与 Telegram 真实会话及回复投递、供应商 Git 权限与实际 PR/MR、外部调度器、团队 PostgreSQL 和节点部署、HTTPS 反代与设备登录、生产宿主原生预览沙箱。真实试用从工作台的项目和事项页开始，由用户届时指定任务及完成标准。
