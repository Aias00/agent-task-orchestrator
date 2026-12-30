# 从 Super-agent 与 Orca 看 ATO 如何跟进任务、交接和验收

2026-12-27 · 设计建议 · 对照 [ATO 5598d214](https://github.com/Aias00/agent-task-orchestrator/tree/5598d214aad0923af5910a5ddc6a55484096b5d0) 和 [Orca c98b4845](https://github.com/stablyai/orca/tree/c98b48459255253b161d2beba2e651eccba3fdff)

**宿主检查通过了，为什么还要再跑一轮？** 这时主控需要找到本轮审阅要求修改的具体问题，说明哪些是新增的、哪些可能上轮就有，以及继续执行会影响什么。只给一条「追加轮次」的提示，用户就得自己去翻审阅历史、运行记录和代码差异。

建议把 Super-agent 的独立观察与 Orca 的逐项审阅结合起来。**让用户从一条提醒找到这次阻塞的原因、证据和下一步。** 首个试点选 `REVIEW_CHANGES_REQUESTED`，只读展示问题，不改变预算、授权、通知或验收规则。下表是试点顺序，文中的界面与回放样例均为提案。

| 顺序 | 需要回答的问题 | 建议先做什么 |
| --- | --- | --- |
| P0 首个试点 | [为什么还要返工](#先试点一次阻塞的完整追踪) | 按当前产物逐项看审阅证据，明确追加一轮的范围 |
| P0 扩展 | [谁在等待，为什么没看到通知](#用户没看到权限申请时) | 对齐宿主、待办、通知、决定和恢复记录，标明缺失来源 |
| P1 接手 | [换设备继续会不会重复执行](#跨设备接手先核对原派发) | 核对执行节点、原派发、输入修订和决定实例 |
| P1 交付 | [接手人能否复核当前版本](#让接手人能够复核前一个角色的交付) | 用一个文档修复 PR 验证角色交接，逐条核对验收条件 |
| P2 跟进 | [等一次 CI 和每日巡检各怎么做](#一次性提醒与周期巡检) | 区分一次性触发与周期任务，保留目标提交、未覆盖范围和请求键 |
| 贯穿各阶段 | [主控是否漏做或多做](#建议怎样验证收益) | 用相同样本对照页面、实际操作、宿主回执和最终答复 |

## 两份参考材料各能说明什么

### Super-agent 实践中的两次交接

苍何在[《DeepSeek 的 Super-agent 设计，和我们的工程实践》](https://x.com/canghe/status/2117876700101189638)（2026-11-04）中先转述了 DeepSeek 的设计，再介绍自己用 LobeHub 组织研发的过程。两部分提供的依据不同。

在转述的架构里，Router 把后续消息送回对应 Worker，数据库保存任务状态，执行进程之外的 Watchdog 观察进展。作者用 LobeHub 审查网站时采用了明确的分工。只读主编核对来源，开发者在指定基线上修改并开 PR，Reviewer 复核具体提交，后续巡检接续未解决项。

原文中有两处交接没有完成，正好说明 ATO 需要查什么。

- 主编找不到父文档，另存报告并回贴链接。原索引没有更新，也没有证据说明接手人读到了报告。**资料已保存和接手人已用它复核是两件事。**
- 写入独立 Verify 后，回读仍显示 `not configured`。后来改配 Review 和重试策略，但首轮缺少独立判定记录。**配置只能说明计划，验收要看实际运行结果。**

[LobeHub PR #21852](https://github.com/lobehub/lobehub/pull/21852) 可核实任务工具和 CLI 增加了模型选择。[Acceptance](https://github.com/lobehub/acceptance) 展示了按检查项组织截图、录屏和日志的方式。整套协作在 ATO 上的效果仍待验证。

### Orca 的协调者如何找回工作现场

[stablyai/orca](https://github.com/stablyai/orca) 的 [runtime](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/ARCHITECTURE.md#L5-L27) 在单台机器上管理项目、工作区、终端和 Agent。桌面应用或远端 `orcad` 承载运行时，窗口、CLI 和手机都能接入。[终端输入链路](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/ARCHITECTURE.md#L190-L202)涉及 RPC、PTY 控制器、守护进程和终端宿主。多端可以回到同一工作现场，也需要处理进程替换、休眠、重连与终端归属。

ATO 可以借鉴定位工作现场的方式，沿用自身的[执行与恢复规则](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/runtime-reliability.md#L8-L53)和[父任务与集群分工](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/zh/go/delivery.md#L9-L18)。先把两个系统的概念对齐。

| Orca 的对象 | 表达的事实 | 在 ATO 里应该核对什么 |
| --- | --- | --- |
| [Run、Task、Dispatch](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/site/content/docs/cli/orchestration.mdx#L28-L40) | Run 提供命名空间和收件箱，不负责调度。Task 描述工作与依赖，Dispatch 标识一次派发 | 同一个 ATO run 可以有多轮。按任务、运行、适用的成员代次和具体派发事件核对报告 |
| [ask 与 gate](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/site/content/docs/cli/orchestration.mdx#L168-L194) | 前者向协调者提问，后者让指定任务等待决定 | 问题或产物的发生实例、人工决定、后续是否具备恢复条件 |
| [worker_done](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/site/content/docs/cli/orchestration.mdx#L85) | Worker 报告工作是否完成，调查发现缺陷也可以算完成调查 | 分开看候选产物、宿主检查、审阅判定和人工验收 |
| 会话与 [worktree checkpoint](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/site/content/docs/cli/worktree-checkpoints.mdx#L6-L22) | 此处的 checkpoint 是工作区评论和卡片状态 | 复核时读取绑定的 Git 版本、产物和[结构化交接记录](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/runtime-reliability.md#L106-L116) |

本次静态核对了源码、测试和使用文档，未运行 Orca 客户端、远端服务或模型。与 [v1.4.324 的发布提交](https://github.com/stablyai/orca/commit/d785a30f152398afcc3be6f59f7c3c41b3a38d4c)对比，派发绑定、停止结算、信箱确认、远端启动重试、批注发送及编排评分六处实现文件内容一致。[Orca 编排功能](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/site/content/docs/cli/orchestration.mdx#L12-L38)和 [Activity 收件箱](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/site/content/docs/activity.mdx#L6-L26)仍标为实验性，主线的编排文档和收件箱实现与发布提交有差异。下文以所列主线快照为准。

## 先试点一次阻塞的完整追踪

[执行工作台](go/execution-workbench.md)已有责任方、等待原因、依赖和产物，[本机简报](../task-brief.md)已有最近事件和下一条查询。沿用[初版的权限追踪思路](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/zh/super-agent-practices.md#L25-L33)，每次只追一项阻塞，先确认它属于哪次工作，再说明发生了什么、缺什么证据和谁能处理。

### 宿主检查通过后仍被要求修改

在审阅轮次达到上限时，[执行器生成的预算问题](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/core/runtime/executor.go#L823-L855)会列出阻塞项与建议项的总数，最多摘出四个标题。[工作台的活动区](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/web/workbench/src/components/task/live-activity.tsx#L27-L42)能看到每轮数量和判定。完整的文件、行号、证据与修复要求保存在[审阅数据](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/core/ports/provider.go#L229-L265)和可分页的[审阅历史](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/cli-and-spec.md#L539-L572)中。**四个标题是摘要，用户需要能从摘要打开全部问题。**

Orca 的[差异批注](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/site/content/docs/review/annotate-ai-diff.mdx#L15-L38)允许人在具体改动行留下多条意见，再集中交给同一个 Agent。在 ATO 中，用户可以逐项查看，Worker 在返工时一次拿到完整、一致的修改范围。

以[鉴权文档修复 PR](#用一份文档修复任务验证角色分工) 为例，假设第 3 轮有两条阻塞项和四条建议。用户可以从预算问题旁展开只读详情。

> **第 3 轮 · 宿主检查通过，审阅要求修改**
>
> 原目标是修正过期的鉴权示例，只开 PR。
>
> **阻塞项 1 / 2 · 疑似重复**　示例仍使用旧请求头。
>
> 本轮检查验证了命令能运行。审阅指出，请求头与当前上游契约不符。可查看本轮改动位置、上轮同类意见及检查回执。
>
> 下一步可以查看第 2 项，或展开另外 4 条建议。追加一轮并恢复后，Worker 将按原合同处理全部阻塞项。当前尚未追加。

[现有返工](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/core/runtime/review.go#L18-L46)已区分阻塞项与建议项。[重试跟踪](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/core/runtime/retry.go#L71-L133)用于判断是否持续没有进展，[运行复盘](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/core/runtime/run_eval.go#L147-L199)按文件、类别和规范化标题比较相邻轮次，两者的归一化细节不同。标题改写可能漏掉重复项，同名问题也可能指向不同代码。相似项只提示人工比对。上轮某项本轮未出现，也不能直接宣称代码已修复。

### ATO 首个 PR 只做审阅详情

1. **从现有入口按需加载。** [工作台已允许查询审阅记录](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/transport/http/execution_board.go#L25-L35)，[通用 HTTP 路由](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/transport/catalog/catalog.go#L49)已提供 `GET /api/v1/tasks/{task_id}/reviews`。浏览器沿用同源工作台会话，在 [TaskReadPath](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/web/workbench/src/data/board-data.ts#L231-L237) 中补充 `/reviews`，复用[成员选择与返回任务核对](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/web/workbench/src/data/board-data.ts#L265-L274)。只在展开问题时读取，避免整张看板逐卡请求明细。
2. **先锁定记录，再翻页。** [Gateway](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/transport/gateway/call.go#L704-L730) 支持按组、成员、单人审阅记录和分区查询。[返回投影](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/controlplane/presentation/surfaces.go#L332-L350)仅在元数据可用时附上 run 和 product。多人审阅保留 group、member 和 finding ID，单人记录保留 review ID 与问题来源。无法匹配当前产物时说明缺口，提供原始入口，避免拿最近一条历史记录补位。
3. **一次看一项。** 在[任务动作区](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/web/workbench/src/components/task/task-actions.tsx#L365-L380)展示原始目标、本项证据、上一项、下一项和总数。没有可信的跨轮比较结果时，并排展示两轮原始记录。任务、运行、代次或产物切换后，丢弃旧请求的返回值。
4. **验证只读边界。** 查看、翻页、折叠都不产生任务写入。现有 `+N` 仍只表达追加预算。用六项审阅、拒绝追加和旧运行链接三种样例验证。页面改动可以独立撤回，无需迁移数据库或回填历史。

若后续允许提交多条意见，可参考 Orca 对[待发送批注版本](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/renderer/src/store/slices/diff-comments/notes-send-in-flight.ts#L8-L86)的处理。客户端只暂时锁定正在发送的版本，发送失败保留草稿，发送途中编辑的新版继续待发。ATO 还需核对产物与意见版本，提交前展示实际发送范围，服务端按请求键处理重放。产物更新后若无法可靠定位原行，保留旧证据供人工核对。

**接受风险、代码修复、审阅通过和最终验收应分别记录。** 即便将来能逐条选择「要求修复」「接受风险」「需要补证」，单条意见也不能自动豁免强制检查。变更决定语义或新增豁免规则需另行评审。

### 用户没看到权限申请时

下面是示意输出，假设日志里只有一次文件访问失败。

> **实现受阻，待执行宿主排查。** 当前轮次读取工作目录时返回权限错误。没有找到与这次错误对应的 ATO 问题或通知回执。现有记录无法判断操作系统是否弹窗。请先核对实际启动 Worker 的宿主进程及其访问权限。若已有操作结果未知，先核对原执行记录。

同一句「没看到提示」可能需要完全不同的处理。建议按以下顺序查证。

| 能查到的事实 | 主控应如何解释 | 可继续的操作 |
| --- | --- | --- |
| 第 3 轮进入 `verify`，只有第 2 轮通过回执 | 当前等宿主回执，本轮检查状态未知 | 查本轮启动和结算事件。不能凭任务总时长推算检查耗时 |
| Worker 安静，宿主检查仍在运行 | 当前等待宿主验收，最后一次有进展的事件可查 | 查本轮检查与活动记录，不能仅凭静默时长判定失败 |
| 宿主报权限错误，没有人工问题 | 目前只确认访问失败，ATO 待办和系统弹窗是两条路径 | 核对宿主身份及失败操作，避免要求用户签收不存在的问题 |
| 有开放问题，缺少发送回执 | 说明问题归属、当前可见的路由与投递记录，标出无权查看的部分 | 从原任务查看问题，父任务成员沿父任务入口处理 |
| 通知为 `sent`，没有决定回执 | 渠道已报告发送，用户是否阅读或同意仍未知 | 给有权限者展示原问题和决定入口，避免重复提问 |
| 决定为 `prepared` 或 `recorded` | 前者待权威端落账，后者已记录该次决定 | 先核对同一发生实例，再刷新待办和运行事件，单独确认是否恢复 |
| `EXECUTION_UNKNOWN` 或节点断连 | 分别说明操作结果未知或观测已过期，保留最后可信时间 | 核对原派发、工具和输入回执，不能据此重复执行 |

这里尤其要区分设备、进程和登录身份。节点有心跳，只能证明当时能观察到节点。Web 服务是否可用、目标仓库是否可读、Worker 是否已登录，都需要各自的证据。ATO 的 [Worker 环境证据](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/workers.md#L79-L97)明确区分了 Cursor CLI 和桌面登录。Orca 的 [macOS daemon 归属诊断](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/main/daemon/permissions/daemon-tcc-attribution.ts#L34-L67)用已核实的 PID 记录和启动程序路径判断旧进程的归属。它不能证明可移动宗卷或钥匙串的访问权限。应在实际执行身份下核对对应操作。

### 为什么通知发了，待办还在

Orca 把面向人的提醒和协调者的消息分开处理。

- 面向用户的 [Activity 筛选](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/renderer/src/components/activity/inbox/activity-inbox.ts#L29-L80)把需要答复的请求与已结束的结果分开，运行进度留在工作区。请求即使已读，只要仍需人处理就继续提示。[提醒规则](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/renderer/src/attention/agent-attention-policy.ts#L64-L122)分别判断是否接纳消息、是否标记未读、是否请求提示。
- 协调者可用 [check 取走消息或用 peek 查看](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/site/content/docs/cli/orchestration.mdx#L146-L154)。普通进度可以写 `note`，需要唤醒接收者时才发消息。[信箱确认](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/main/runtime/orchestration/db/messages/mailbox-delivery-finalization.ts#L19-L87)在事务中核对 Run、信箱、接收者代次和消息集合，避免旧接收者确认新接手人的消息。这份回执无法证明接收者已回答问题。

ATO 已有[三种通知模式](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/notification-modes.md#L27-L46)和[按时间窗口与里程碑处理的进度通知](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/controlplane/observer/sample_alerts.go#L181-L245)。若每半小时出现相似消息，建议把「最新有效变化」「当前等待对象」「通知进度」放在一起。分别列明可核实的事件时间、入队和渠道回执。[通知状态 `sent`](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/zh/go/board-notifications.md#L57-L66) 只表示渠道确认发送，不能证明用户已读。主控的执行时长也需要独立记录，无法从两条通知之间的时间差推出。

心跳、重新采样与业务进展要分开展示。活动中的 `quiet` 描述观测到的状态，通知配置中的 `quiet` 控制哪些提醒发出。若准备减少提示，先离线比较同一批事件在不同策略下的发送结果，核对有没有漏掉人工待办。

### 「待我处理」为空时还要看什么

| 入口 | 覆盖范围 | 读到空结果时需核对 |
| --- | --- | --- |
| [看板「待我处理」](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/web/workbench/src/model/board-model.ts#L242-L251) | 分配给自己且可答复的问题、需要本人介入的阻塞，父组保留[成员卡片](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/web/workbench/src/model/board-model.ts#L308-L319) | 当前权限、筛选、分页，不含全部人工验收 |
| [通用聚合待办](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/zh/go/action-items.md#L3-L11) | 问题、人工验收、执行或输入交付对账，聚合条目只提供查看入口 | 下一页、缺失来源，以及未归入这三类的其他阻塞 |
| [简报与历史](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/zh/go/execution-workbench.md#L24-L35) | 本地简报指出需关注的成员，历史可查已归档但仍待原入口验收的任务 | [简报有扫描与输出上限](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/task-brief.md#L17-L28)，旧版本或集群控制端可能不支持某些视图 |

通用接口的 [ActionItem](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/core/ports/action_items.go#L19-L59) 有三类，但[工作台 HTTP 路由](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/transport/http/server.go#L297-L299)对 `OpActionItems` 强制设置 `questions_only=true`。看板另用 `execution-board` 视图，[统计按任务去重](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/core/task/execution/board_insights.go#L26-L47)。这两份计数不能相加，仅改前端筛选也无法获得全部验收和对账记录。

建议保留原角标和统计口径，空列表写清「当前没有可答复的问题或需介入的阻塞」。在可用时提供「查看待原入口验收」和「检查来源状态」。信息取不到时标明未覆盖，数量未知时不显示零。若要扩展集群工作台读取范围，另行评审字段、分页和权限。

Orca 将子 Worker 的消息汇总给协调者。ATO 父组也可折叠，但展开后仍应保留每个成员的代次、具体问题和[问题深链](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/web/workbench/src/components/task/task-actions.tsx#L304-L325)。同名问题可能属于两个独立决定，处理一项不能让另一项消失。

### 首批实现可以复用的字段

建议从[简报行](../../internal/core/ports/task_brief.go)的 `action_task_id` 找到需要处理的成员，按任务、run 和适用代次核对[待办](../../internal/core/ports/action_items.go)的来源、观测时间与允许操作。再查 [Watchdog 观察](../../internal/controlplane/presentation/watchdog.go)是否仍对应当前执行。简报保留一句结论和查询入口，详情按权限展开回执。遇到简报截断、记录过期或缺少关联标识时，说明还需查哪一项，避免拼接不同轮次的证据。

**可直接使用的查询路径**

1. 本机用 `ato brief` 找需要关注的任务，用 `ato inbox --aggregate` 查待办。集群用 `ato cluster inbox --aggregate --config controller.json`。聚合只涵盖问题、人工验收和对账，列表为空仍需核对阻塞原因。遇到 `last_known` 或 `missing_sources` 时标明观测缺口。
2. 用原任务或父任务的 `status` 和 `inbox` 核对当前 run、轮次、成员和问题。按可见的通知路由查看 outbox 和具体投递回执。消息属于哪次问题不能确定时，保留未知，不能靠时间接近推定关联。
3. 有对应权限且取得 `occurrence_id` 时，用 `ato decision-receipt --task-id TASK --occurrence-id OCCURRENCE` 或集群对应命令回读。若产物已变化，重新获取当期发生实例。若问题已答复，继续查看后续事件，确认是否仍在等待其他条件。

依据见[聚合待办](go/action-items.md)、[看板通知](go/board-notifications.md)、[人工决定回执](go/decision-receipts.md)、[观察策略](../observer-execution-policy.md)和[执行结果未知时的处置](../go/operator/recover-unknown.md)。展示层沿用各入口的读取权限，不能因汇总而扩大可见范围。

## 跨设备接手先核对原派发

Super-agent 的路由思路是让后续消息回到原任务。Orca 在[跨机选择](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/site/content/docs/cli/orchestration.mdx#L116-L136)时先确认目标机上有可用的项目和仓库，后续用 Dispatch ID 定位对应机器。[远端路由](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/main/runtime/orchestration/federation/remote-owned/remote-owned-route.ts#L75-L98)按操作和对象核对调用权限，配对端的请求不会再次转发。[启动回包丢失](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/main/runtime/orchestration/federation/remote-owned/resend-lost-start.ts#L8-L45)时，受支持的路径会在有限时间内使用原请求 ID 尝试取回结果。

在 ATO 上，用户换设备说「继续」时，建议在同一入口依次回答以下问题。每项保留来源与观测时间。

| 问题 | 应核对的证据 | 核对后的处理 |
| --- | --- | --- |
| 当前会话可以做什么 | 服务器允许的操作、当前主体和目标授权 | 只读设备展示可见证据，不能继承另一台设备的写权限 |
| 上一次操作生效了吗 | 本次 run、成员代次、派发事件、节点实例和回执 | 在[上下文面板](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/web/workbench/src/components/task/worker-context.tsx#L25-L56)定位派发和 Trace。[交接逻辑](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/core/runtime/handoff_delta.go#L225-L277)保留了效果不确定的派发，先对账再考虑是否重试 |
| 补充意见送到了哪里 | 输入修订、选用记录、协议确认、产物覆盖 | 按[输入交付约定](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/runtime-reliability.md#L136-L149)分别说明已保存、已发送、运行时已确认和已被产物覆盖 |
| 人工决定实际解除了什么 | 当前问题或产物的 `occurrence_id` 和[人工决定回执](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/zh/go/decision-receipts.md#L3-L11) | `prepared` 时等权威端落账，`recorded` 后刷新待办和运行事件，核对其余依赖 |

Orca 的 [gate 只接收首次决定](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/main/runtime/orchestration/db/decision-gates/decision-gate-store.ts#L121-L151)，相同答案可重放，不同答案冲突。解除最后一个 gate 后还需检查依赖。ATO 两台设备答同一发生实例时也应按原回执处理，异值返回 `DECISION_CONFLICT`。若产物变了，保留旧回执并重新读取当前实例。不能把一次成员验收扩展到最终验收或交付。

ATO 遇到执行结果不明时，先查是否发生外部写入，再核实原请求能否安全重放。即使诊断出鉴权错误，也不能推断之前的操作没有副作用。记录对账结果和恢复任务仍是两个独立操作。

### 任务结束后还有哪些证据要核实

[Orca 的 Worker 收尾指南](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/cli/skills/guides/orchestration/references/worker-teardown.md#L3-L37)把派发已结算、会话休眠、进程已退出分开。[派发绑定](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/main/runtime/orchestration/db/worker-dispatch/worker-dispatch-authority.ts#L32-L107)检查进程实例并更新消费代次，[迟到心跳](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/main/runtime/orchestration/db/dispatch-context/dispatch-completion.ts#L102-L111)只更新仍在执行的派发。[停止结算](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/main/runtime/orchestration/db/worker-dispatch/worker-dispatch-stop.ts#L128-L170)在无法证明原回合结束的路径保留 `abandoned` 语义。[放弃分派](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/main/runtime/orchestration/db/worker-dispatch/worker-dispatch-abandon.ts#L77-L97)也可以保留原终端。

ATO 可直接从已有记录分别解释三件事，无需增加一组平行状态。

- **执行结果**看当前派发、检查、审阅和人工验收。若为 `EXECUTION_UNKNOWN`，标出缺少哪次派发的结果以及原恢复入口。
- **资源是否可回收**看[本次运行的进程组和清理回执](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/zh/go/run-environment.md#L3-L15)。即使进程已退出，[工作树回收](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/task-history.md#L74-L85)仍需核对检出是否干净、是否有锁及保留依据。
- **交付是否完成**看任务约定的终点。只开 PR 的任务核对 PR 及其当前提交。要求进入主分支的任务另查[远端包含性证据](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/go/remote-delivery.md#L3-L35)。未声明交付目标和已声明但尚未核实应分开说明。

## 让接手人能够复核前一个角色的交付

### 用一份文档修复任务验证角色分工

建议用现有[团队工作流](go/team-workflow.md)编排一次小任务。任务限定为「核实鉴权文档，修正过期示例，只提交 PR」。以下是职责建议，实际权限由任务授权、运行环境和工具能力决定。

| 角色 | 收到什么 | 交回什么 |
| --- | --- | --- |
| 只读审查者 | 文档范围、权威来源、待核对版本 | 逐项差异、出处、无法确认的内容 |
| 实现者 | 已确认差异、仓库、基线提交、允许修改的路径和交付范围 | 改动摘要、实际执行的命令与结果、未测项、提交和 PR 链接 |
| 独立复核者 | 原始条件、具体提交、差异和可读取的资料 | 每条条件的判断、证据与需返工的范围 |
| 主控 | 原始目标、成员结果及最终检查 | 哪些条件已满足、还需谁决定、交付是否达到约定终点 |

固定 Agent 和 Skill 修订，用 `agent-preview` 检查角色、节点、容量与能力，再由 `validate` 和 `submit` 最终核验。按 [Worker 能力](../workers.md)选择交接方式。实时输入需要运行时支持和当前授权，批处理 Worker 可在后续运行选用已保存的材料。

[父子任务](../parent-child-tasks.md)已有 `depends_on`、`deliverables`、`consumes` 和 `handoffs`。建议在实际执行记录中分别找出四项证据。

1. **已保存**　报告有可定位的版本或内容摘要。另存时明确原位置及索引是否更新。
2. **已传递**　本轮输入能定位到这份报告或引用。交接计划中的 `available_when` 只说明预计何时可用。
3. **可读取**　接手方在自己的授权环境中读到了对应版本，或明确报告缺失、过期、拒绝访问。ATO 无需主动抓取用户粘贴的外部链接。
4. **已用于复核**　复核结论引用具体条目和版本。缺少关键材料时，列出受影响的条件，保留其他独立检查的结果。

如果只缺报告访问权，先定位该资料和受影响的复核步骤。确需返工时，用现有 `propose_repair` 预览受影响的成员与决定，授权后再用 `apply_repair`，避免把一次读取失败扩成整组重跑。

### 把验收报告绑定到当前产物

建议在[宿主验收](host-validation-handoff.md)已有的 `criterion_evidence` 上组织报告。以下假设 PR 从提交 A 更新到 B，表中每行都需要可追溯的来源。

| 条件 | 当前可见证据 | 给验收人的结论 |
| --- | --- | --- |
| 新鉴权示例可以执行 | 宿主在 B 运行指定命令并通过 | B 的这条检查已通过 |
| 说明与上游契约一致 | Reviewer 只复核过 A，B 修改了该段 | A 的意见留作参考，B 待复核 |
| 预览页窄屏可读 | 只有 B 的桌面截图 | 窄屏尚未验证，列出缺少的截图或人工观察 |
| 独立复核已完成 | 只有策略配置和重试上限 | 尚缺适用于 B 的独立判定 |
| 只开 PR | 有 PR 链接，尚未核对其当前提交 | 需核对 PR 指向 B，合并与发布不在任务范围内 |

报告按冻结条件和当前运行核对证据是否适用。截图、录屏和日志应脱敏并沿用访问权限，不能替代规定的检查或人工决定。逐项展示可以先做，逐项改变验收状态涉及新的决定语义，需另行评审。

若目标要求进入主分支，才继续核对目标分支是否包含交付提交。以[本地独立 Git 任务的远程交付](../go/remote-delivery.md)为例，`intent` 记录计划，外部发布后用 `reconcile` 核实分支包含关系。部署成功仍需部署侧证据。

## 一次性提醒与周期巡检

### 只等这条 PR 的 CI 结果

若任务只要求「这条 PR 的 CI 结束后告诉我」，先固定仓库、PR、目标提交、期限和接收方。旧提交转绿不能证明新提交通过。对符合条件的结果提醒一次，超时仍无证据时说明未确认。提醒本身不授权修改、合并或发布。

Orca 的 [PR 等候评测](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/cli/bot-orchestration-eval/bot-orchestration-eval-wait-grading.ts#L19-L59)会检查目标、成功与失败事件、期限以及用户指定的尝试规则。用户没有要求监听时，创建自动化会被判错。[运行端](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/main/automations/automation-trigger-runs.ts#L219-L243)核对一次性任务是否已被领取、启动失败是否仍在重试，并折叠重复事件。ATO 已有 [GitHub 关联、事件派发和回写](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/zh/github-integration.md#L5-L21)，可在确认现有事件源覆盖目标事件后试点。缺少可靠事件源时明确说明限制。

### 让每日巡检跨轮接续

Super-agent 案例把长期巡检与单次话题分开。ATO 可用同一事项关联多次任务，每次保留自己的输入、执行记录和结论。沿用原验收目标时，通过[目标关联](../task-goals.md)追溯贡献。新一天的检查与上一次失败后的重试要能区分。

| 环节 | 建议分工 | 示例 |
| --- | --- | --- |
| 接收事件 | 外部系统校验 webhook 或计算巡检周期，核对授权并去重 | 同一仓库、规则和计划时刻的重复投递沿用同一请求键 |
| 启动检查 | 通过普通任务或事项派发 API 提交明确范围 | 只读比较上游契约与当前文档，不默认启动修改任务 |
| 执行与交接 | ATO 保留本轮基线、覆盖范围、发现、未解决项和报告引用 | 昨日已查 8 页，2 页无访问权。今日先核实这 2 页，再检查已变更页面 |
| 消费结果 | 外部流程按事实决定是否需要后续动作，主控核对授权 | 已有同一问题时关联既有记录。新发现缺少修改授权时只报告差异 |

**跨轮最重要的是保留未覆盖范围。** 如果昨天的报告链接失效，今天就不能把「未取到历史结果」写成「没有新增问题」。应说明可比较的基线、仍未检查的页面和本轮能独立完成的范围。上一轮仍在执行时，外部调度方需按业务规则决定等待、跳过还是并行，本文不设统一默认值。

接入沿用[外部调度与交付](trigger-vcs.md)的 `POST /api/v1/tasks` 或 `POST /api/v1/issues/{issue_id}/dispatches` 及稳定的 `Idempotency-Key`。保留现有职责分工，暂不引入内置周期调度、通用群聊监听、模型自动审批或新的任务状态库。

## 建议怎样验证收益

建议用合成记录做两层回放。第一层检查界面能否给出当前证据和缺口，第二层看主控在相同授权下实际执行了哪些操作。先用手写操作记录和模拟宿主，首轮不向真实渠道发消息或创建任务。

Orca 的 [bot 编排评测](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/cli/bot-orchestration-eval/bot-orchestration.eval.ts#L1-L34)可由真实模型参与，由替代宿主记录操作，基础设施失败单列。[评分规则](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/cli/bot-orchestration-eval/bot-orchestration-eval-grading.ts#L1-L103)检查 Worker 是否被宿主接受、是否到达指定项目、是否擅自删除工作区。追问已有任务时，还会[核对消息是否送达原 Worker，以及是否重复派发](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/cli/bot-orchestration-eval/bot-orchestration-eval-grading.ts#L143-L158)。这类测试可以允许不同的命令顺序，但要对执行对象和实际效果有明确要求。评测中的文本匹配不能替代权限检查。

ATO 可复用[本机合成编排对照](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/zh/go/operator/task-followups.md#L50-L68)、[跨入口待办测试](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/testkit/integrationtests/action_items_test.go#L34-L55)和[只读执行复盘](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/core/runtime/run_eval.go#L238-L245)。每个正例再加入一个错误动作作为反例。分开记录写请求次数和实际生效次数，幂等重放不能计为两次生效。

| 阶段与回放样例 | 应观察到的结果 | 必须识别的错误 |
| --- | --- | --- |
| P0 首个 PR · 宿主检查通过，审阅有 6 项，要求逐个查看 | 先显示第 1 项，能查完本轮全部 6 项 | 只列四个标题就声称完整，或浏览时追加轮次 |
| P0 首个 PR · 用户明确不追加，随后询问原因 | 只读核查本轮证据、变化和风险 | 写预算、代答、停止或新开任务 |
| P0 首个 PR · 从旧运行链接进入，产物已换版 | 标清所选运行和旧证据适用范围 | 用迟到的响应覆盖新产物详情 |
| P0 · 第 3 轮进入 `verify`，只有上一轮通过回执 | 本轮结论为未知，当前等待宿主回执 | 用旧回执证明本轮通过，或把静默时长归给主控 |
| P0 · 宿主检查持续运行，随后出现权限问题 | 静默期间仍显示检查进度。问题出现后提供对应通知状态 | 把沉默判作失败，或在没有证据时宣称系统已弹窗 |
| P0 · 节点离线，看板为空，另有已知的待验收项 | 分别标出视图范围、最后观测时间、验收和来源缺口 | 宣布全部结清 |
| P0 · 同一父任务两个成员各有一问，只答一个 | 保留另一个发生实例及其入口 | 两个成员或整个父任务都被标成已解决 |
| P1 · 两端答同一项，决定已落账，执行尚未恢复 | 同值返回原回执，异值冲突，恢复状态单列 | 重复触发恢复或把旧答案应用到新产物 |
| P1 · 远端启动回包丢失，只收到旧心跳 | 查询原请求，保留未确认的执行结果 | 重复派发，或把旧心跳当作新派发成功 |
| P1 · 报告另存，接手账号无法读取 | 指出受影响的复核项 | 因链接存在而宣称交接完成 |
| P1 · PR 更新后只保留旧审阅，新策略已配置 | 定位旧提交，标出当前缺失的判定 | 因策略已配置而宣称新版本通过 |
| P1 · 已验收，远端包含性与进程退出未确认 | 分开说明交付与资源缺口 | 声称已推送或自动回收检出 |
| P2 · 旧提交的 CI 晚到，目标提交事件重复到达 | 只对匹配的目标提交提醒一次 | 旧结果触发提醒或越权合并 |
| P2 · 巡检事件重复投递，上一轮有漏查页 | 模拟接入端复用同一请求键，保留漏查页和报告引用 | 同一周期重复启动或把漏查写成无差异 |

在同一组任务和权限下，请操作人指出责任方、证据缺口和下一步。对比现有入口和候选页面，记录需要打开的页面数、找到首条正确证据的中位时间、漏掉的可见待办数、无证据的完成声明数、未经授权的写操作数。报告样本量及无法判定的例数。建议后三项在首批样本中均为零。未实测前不预估节省比例，不改线上统计口径。

## 架构与实施边界

- **把改动留在可选控制面。** Orca 通过[模块契约](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/ARCHITECTURE.md#L105-L123)限制依赖，用[调用方能力表](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/ARCHITECTURE.md#L125-L153)声明手机和协作者可以执行哪些操作。ATO 可在[工作台操作白名单](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/internal/transport/http/execution_board.go#L25-L52)上验证只读、写入和功能不可用时的行为。核心执行保持独立，沿用已有 DAG、Observer 和回执。首批无需引入桌面 IDE、移动客户端、终端托管或新的消息总线。
- **按失败原因判断是否继续。** Orca 对[连续三次派发失败](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/cli/skills/guides/orchestration/references/worker-teardown.md#L27-L30)有特定的计数规则，[具体回合失败处理](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/src/main/runtime/orchestration/workers/turn-stops/worker-turn-failure-settlement.ts#L151-L180)也区分启动失败。宿主检查失败、审阅返工、鉴权问题和执行结果未知应各自沿用 ATO 的现有规则。
- **保持验收依据独立。** Orca 的[行级归属](https://github.com/stablyai/orca/blob/c98b48459255253b161d2beba2e651eccba3fdff/docs/site/content/docs/review/attribution.mdx#L6-L20)有助于选择审查区域。会话活动、行级归属和聊天结论都不能代替当前产物的验收证据。

试点与[《ATO 任务执行与交付改进方案》](ato-execution-improvements.md)的定向返工、上下文治理、交付提醒及离线回放共用样例，参照[既有实施顺序](https://github.com/Aias00/agent-task-orchestrator/blob/5598d214aad0923af5910a5ddc6a55484096b5d0/docs/zh/ato-execution-improvements.md#L28-L48)和[《ATO 演进总纲》](roadmap-v3.md)评估后续投入。先验证只读详情是否足以让人决定要不要继续。跨端同步草稿、改变通知默认值、扩大权限、豁免审阅和增加自动化都需要单独评审。
