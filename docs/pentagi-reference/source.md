# 固定源码调用链

[返回设计总览](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/pentagi-reference-design.md)。下文的 PentAGI 链接固定到 `cffed9485aa1cca70762cd08a57ac62a80406258`，ATO 链接固定到 `a56573469b3941c542b9c48fa59f6cf5e97a74ec`。符号和行号用于定位源码行为。运行效果、吞吐、安全强度与真实 provider 行为均未验证。

## 1. 入口、决策与执行

1. **启动与接入。** PentAGI 的 `main` 加载实例配置，初始化可选观测，设置并验证 PostgreSQL schema/search_path。在带 advisory lock 的迁移后构造 Docker client、provider controller、subscriptions 和 FlowController，先 `LoadFlows` 再暴露 HTTP。REST `FlowService.CreateFlow` 校验请求、权限、provider 和 resources 后调用同一 FlowController，查回已创建 Flow，返回 201。GraphQL `CreateFlow` 经 resolver 权限校验、资源校验和按用户取 provider，委托同一控制器。成功应答提供 Flow 身份，准备执行在后台继续。[main][main] · [REST][rest] · [GraphQL][gql] · [迁移锁][dbtenant]
2. **创建行先于运行。** `CreateFlow → reserveFlow` 先建 PostgreSQL Flow 行，状态 `created`。进程内 `reserveEntry` 安装准备槽，发布事件，`prepareFlow` 用独立且有界的 context 建 worker。其 `closing/committed` 判定裁决并发 Finish 与准备提交。构造过程中把 flow/task/log、provider selection、sandbox/resource lifecycle 和发布器接到 FlowContext。准备失败写 `failed` 后尝试通知，若准备期被关闭则走资源回收。由此可推断 HTTP 重复创建与同一 Flow 槽竞争是两类问题，所示创建链缺请求幂等键和 DB 回放收据。[FlowController][flows] · [reserve/build][flowbuild] · [Flow SQL][flowsql]
3. **模型规划与任务状态。** Flow worker 处理输入时可续当前 waiting task，或创建并执行新 task。`NewTaskWorker` 先建 Task 行并记录输入，交给 SubtaskController 生成初始计划。 `Task.Run` 在子任务数量边界内逐个 `PopSubtask` 并执行。子任务返回错误或 Task 进入 waiting 时离开当前运行，仅在该步返回且无需等待时请求 `RefineSubtasks`。Generator/Refiner 使用 typed 结果和上下文，解码结果后才由控制器写子任务行。所示 refiner 路径只替换已选的 `created` 项，先删除再逐项插入，源码 TODO 明示尚未收进同一事务。Task、Subtask 和消息链各持久化，计划查询限定 task_id 和状态。中途失败可能留下部分计划。模型输出适合做候选计划，ATO 应保留历史版本和授权裁决。[输入][flowinput] · [Task 创建][tasknew] · [Task.Run][taskrun] · [计划写入][subtasks] · [生成与细化][planner] · [结构化结果][planschema] · [Task 与 Subtask SQL][tasksql] · [计划状态 SQL][subsql]
4. **主角色和专业角色。** `Subtask.Run` 将状态置 running，准备或恢复消息链，调用 `PerformAgentChain`。Provider 管理 prompt、模型参数、角色映射、链及工具 schema，主 Agent 可使用注册的角色委派 handler。Adviser 可取执行上下文和补充材料，Memorist/Enricher 等各用独立链类型与结果 schema。调用记录可关联发起角色、执行角色、任务及子任务，属于同一 Flow 的执行证据。Provider 的子链类型与模型选项能够独立选择；所示路径依赖当前 Flow 上下文，未展示 ATO 式按子任务独立冻结规格、节点授权与产物发布的保证。[Subtask.Run][subrun] · [主链与终止 barrier][primary] · [Adviser][adviser] · [其他角色][roles]
5. **工具执行和写入窗口。** `performAgentChain` 先持久化模型返回含工具调用的链，逐项 `execToolCall`，将响应加入链并保存。角色级 executor 对定义与 handler 做配对，注册受选的 builtin 和 barrier。 `customExecutor.Execute` 查找 handler、解析参数、先存 Toolcall 日志再调用 handler，之后写耗时、结果或失败，部分结果摘要或截断，barrier 决定何时回到控制逻辑。Msgchain 和 Toolcall 更新分别发生。Toolcall ID、结果和日志关联帮助取证，进程崩溃在执行与回执之间时仍无法由消息链证明外部效果。记录补写失败后可见日志错误，也可能保留缺响应链。所示 SQL 可用 call_id 查询日志，状态按行 ID 更新。该查询不能提供跨重启幂等承诺，数据库更新也无法与外部效果构成原子事务。[模型循环][chain] · [角色工具表][toolset] · [写入与执行][tools] · [Toolcall SQL][toolsql]
6. **结果、通知与验收。** `Subtask.Run` 根据 typed `PerformResult` 写 waiting/finished/failed。 `Task.SetStatus` 写 DB、取子任务、发布更新，并反向更新 flow 到 running 或 waiting。Task 走 Reporter 时独立写 result、status 和 report 消息。报告落盘与广播可分别失败，报告结论也只是模型产出。 `Finish` 分支还可能把剩余工作记为 finished 以关闭生命周期，因此读取 finished 时须保留来源。这里查到的是运行编排终态，ATO 对应的宿主检查、只读 review、人工验收与产物授权仍需走自身绑定关卡。[子任务结算][subrun] · [状态回传][taskstatus] · [Reporter][report] · [关闭未加载 Flow][finish]

## 2. 恢复、重复、取消与监督

- **恢复路径。** `LoadFlows → LoadFlowWorker` 对 DB 可恢复的 running/waiting Flow 重建 provider、资源、消息链相关控制器和 worker。初始 created Flow 不通过该加载状态分支，因此创建行后、准备前的崩溃需要其他路径处理，本轮未找到等价的 durable 准备队列。 `LoadSubtaskWorker` 把重启时遗留的 running 子任务回拨到 created。Flow worker 对加载后仍未完成且未等人输入的 task 执行续跑。 `EnsureChainConsistency` 为缺响应的调用补默认响应以修复消息格式。这些动作恢复模型上下文。外部操作若已发生但回执缺失，补齐响应仍无法证明其结果。也没有观察到跨实例 active-flow 独占租约与 fencing 介入这条恢复路径。数据库迁移锁只覆盖迁移。[LoadFlows][flows] · [加载 Flow][flowload] · [回拨][subload] · [续跑][flowresume] · [补链][chainfix] · [迁移锁][dbtenant]
- **重复与关闭。** 控制器用进程内 mutex、Flow 槽及 Task slot 避免同实例的并发冲突。重复模型调用检测是同一链上按函数与规整参数比较，区别于 HTTP 重发幂等，也区别于 ingest/receipt 的跨重启去重。 `StopFlow` 锁定 Flow 后取消当前 task/report，尝试清理容器命令并限时等待；清理失败可能只写告警。Finish 有关闭槽和按持久化 container ID 清理未加载 Flow 的路径。Report 可占用同一 slot，取消并等待原任务退出后接手，以减少旧状态写回覆盖。以上体现了取消、排空、记录状态和资源释放的不同边界；也不能据此证明所有外部副作用已知或所有命令已停止。[槽与 Stop/Finish][flowstopentry] · [Stop 与清理][stop] · [Report 排空][reportdrain] · [关闭清理][finish]
- **三种模型干预。** 模型没有给出预期工具调用时可进入 Reflector，链内有次数上限。 `executionMonitor` 用配置开关、同一工具连续调用数或累计调用数触发 Adviser，主链在执行后根据可用工具调用 Adviser，再按相应分支重置计数。另一个 `repeatingDetector` 对规整后相同调用给软反馈，超过上限硬中止链。Planner/Refiner 在任务执行结果后重算未开始项，状态写入仍在控制器及工具 handler。重复查询可能是合法轮询，名称相同的操作可能面向不同输入或有有效增量，低调用频率也可能是缓慢或安静的正常工作。计数仅可产生建议；ATO 中采样不能取得终止权限。链内 advisor 失败、模板不匹配、摘要遗漏或旧建议迟到都需保留原先的确定性动作路径。[配置][monitorcfg] · [检测器][detector] · [触发][execmonitor] · [Reflector][reflector] · [计划更新][subtasks]
- **上下文体积。** provider 在可用 model window 与 schema 占用下尝试压缩消息链，失败保留原链。保留摘要或补缺消息能减轻模型负载。它们无法充当权限快照或执行收据。ATO 已有直接传送完整任务合同、冻结材料与基于事实的 handoff，可保留已知约束并仅缩减可重取的历史工作过程。[窗口压缩][compact] · [ATO handoff][ato-handoff] · [ATO 材料][ato-material]

## 3. 执行隔离和分布式边界

- **实际资源生命周期。** Flow 构造先 `Executor.Prepare`，按持久化的主容器记录检查并尝试复用，或清理陈旧资源后按 `WorkerSpec` 和 `RunContainer` 创建容器、同步资源。Docker client 维护 DB 行、daemon 容器身份和 volume，按绑定/命名空间归属处理清理。Release 和 Finish 可走不同的清理层。Runner 进程恢复、容器存在、任务完成及资源释放是分离的信号。以稳定执行身份和清理回执复用这点，ATO 可先覆盖现有宿主与沙箱。[Prepare][prepare] · [Release][release] · [容器记录与资源][container] · [关闭清理][finish]
- **Docker 信任边界。** Compose 的 server 以 root 运行并挂入 Docker socket。服务操作的 daemon 和 worker 可选得到的 daemon 是两个边界。源码对后者有单独端点选择与可选 startup policy probe。无法验证的配置可关闭 worker 的 Docker 访问，也存在配置关闭探测时保留访问并告警的路径。 `WorkerSpec` 以 CapDrop 全量丢弃及明确的 CapAdd 组装，client 另行设置 PID 限制及网络选项。源码显示该版本的容器创建有条件和兼容设置，因此 README 的完全隔离是作者宣称。权限强度还取决于 daemon 身份、策略、挂载、内核、用户及网络边界。ATO 继续依赖自身配置和 adapter 的权限证明，生产职责与安全范围由冻结契约裁决。[Compose][compose] · [daemon 选择][daemon] · [WorkerSpec][workerspec] · [探测裁决][sandbox] · [作者描述][claim]
- **远程执行与协调。** README 的两节点布置把 worker 容器放到独立主机，结合远程 daemon 和网络边界。源码仍是一个持有 Flow worker 和订阅内存状态的应用进程。实例 namespace、共享 PG 和容器跨宿主只提供各自的能力。未找到可据以承诺相同 tenant 的多副本协调、命令恰好一次、故障自动换节点或线性扩展的控制面证据。ATO 已用 PostgreSQL authority 的 `claim/renew/fence`、工作流 lease/control epoch、固定 placement、node SQLite journal 验证和绑定产物传输解决另一层问题。lease 过期允许控制器接手核对，旧进程的外部效果仍需取证，网络分区要保留 unknown 占用。[参考部署描述][twonode] · [ATO authority][ato-cluster] · [ATO node journal][ato-journal] · [ATO workflow store][ato-workflow] · [ATO 产物传输][ato-transfer]

## 4. 记忆、观测与身份

- **pgvector。** 主进程为 vector store 使用独立受限的 pgxpool。flow executor 从 provider 取得 embedder，在配置可用时建立 pgvector store。执行后，符合条件的工具结果写入带工具、用户/Flow/Task/Subtask 等可用 metadata 的文档。检索先用指定 filter，没命中时可退到更宽过滤，语义搜索后合并并去重。这里的相似度和工具 handler 的 success 可以作为检索信号，无法代表方案受权或宿主验证通过。知识文档入口另有权限和记录，其全部 filter 组合与不同角色的跨用户检索边界留待验证。[连接池][main] · [store 构造][vectorinit] · [落库][vectorwrite] · [检索][vectorread]
- **Graphiti。** 可选 client 按配置启用。provider 往按 Flow 构造的 group 写 Agent 响应和工具执行 episode，其中含 task/subtask/trace 等关联。工具使用服务器附带的 group 做时间、上下文、关系等查询。配置以 tenant 前缀做 group namespace，对 group ID 有校验。调用有 context 边界，掉线可降级；该处未验证图服务或嵌入 provider 的部署权限、所有调用点的隔离，以及远程写入在取消后的实际结局。ATO 只取来源、scope 和时点设计，可继续由 Basic Memory 管经验正文。[Graphiti 写入][graphwrite] · [查询][graphread] · [可选服务][graphcompose] · [group 命名][tenant]
- **Langfuse、指标与数据边界。** `main` 对 Langfuse/OTel 初始化失败降级，并以短超时执行退出 drain。Flow 上下文可复用 trace_id，将 flow/task/subtask/chain/tool 标在 observation 上。参考 Compose 提供 OTel 与 Grafana、VictoriaMetrics 等服务及 Prometheus 兼容指标链，README 将其概括为 Grafana/Prometheus。trace 会附 Flow 输入，tool observation 也接收 args，日志/工具结果存在长度限制与规范化。长度限制和针对某些出口的处理无法证明所有 trace、API 与 stdout 共用脱敏。未核实 Langfuse 客户端全路径的缓存上限、丢弃与重试语义。ATO P0 采用本地有界证据游标，零外发默认。[观测启动/退出][main] · [trace 输入][flowbuild] · [tool observation][toolobs] · [观测 Compose][obscompose]
- **API 事件的背压。** 例如 Task 状态先写数据库再调 publisher，订阅按用户和 Flow 来源限定。内存 channel 有缓冲，发送带超时，慢连接可丢事件。WebSocket 有 origin/身份校验与 ping/pong；通过 REST/GraphQL 重读已持久状态可补齐当前视图。该订阅路径无事件游标或 durable 回执证据。发送等待会累计于 fan-out 路径，也不应把收包当成已读、处理或验收。[状态写入][taskstatus] · [订阅 resolver][gqlsub] · [channel][channels] · [WebSocket][ws]
- **鉴权与 tenancy。** 路由的 token tier 与 user tier 有不同资源权限，REST 与 GraphQL 可走 Bearer，另有 Cookie/session。 `tryProtoTokenAuthentication` 验 token、缓存内状态、用户和权限，把身份放入请求上下文，具体资源仍由服务/resolver 按归属或管理员权限判定。 `TENANT_ID` 属于**实例配置**，参与 DB schema/search_path、cookie/auth salt、Docker 命名与标签、Graphiti group、遥测标识。单实例内部 `user_id` 另作资源归属。schema 名称和标签是隔离构件，其实际强度依赖 DB grants/role、共享 daemon 与收集端配置，不能由用户传入 tenant 名取得访问。ATO 继续使用 principal/repo 绑定与独立 node 认证。单回环端口仅分流到三个 UDS 服务，各自保留 Host、Origin 和 bearer 验证，仍需核验真实运行的版本和角色。[鉴权路由][router] · [路由权限分层][router-tiers] · [Bearer][auth] · [租户命名][tenant] · [schema 检查][dbtenant] · [ATO HTTP][ato-http] · [ATO 单端口][ato-ports]

## 5. Community、Enterprise 与许可证

- 固定 tree、Community 后端 router、内建工具注册表及调用链支持上文结论。官方商业页面宣称 Enterprise 提供可自带工具的 plugins、agent profiles、MCP 客户端及 gateway，公共社区有 MCP 支持 RFC/issue 与独立镜像变体线索。Community 固定版未核实通用 MCP/plugin registry、授权和执行链，因此不计入源码交付；镜像内容也不能反推服务端集成。这里仅核对产品边界，效果和规模宣称没有进入设计依据。[固定提交][fixed] · [Community 工具构造][toolset] · [Enterprise 页面](https://pentagi.com/enterprise/) · [社区提案](https://github.com/vxcontrol/pentagi/issues/296)
- 根 `LICENSE` 是 MIT，源码复制或实质部分的分发需保留版权和许可声明。 `EULA.md` 将 MIT 源码与整体软件、预构建镜像和产品使用条款分别描述，并写明涉及源码时如有冲突由 MIT 条款优先。 `licenses/README.md` 说明依赖报告在构建产出，固定 tree 的该目录只有说明和忽略配置，未审计交付镜像的依赖或报告。根 `NOTICE` 对 Cloud SDK 仍称 AGPL-3.0 及官方例外，但固定 `go.mod` 的 SDK 版本是 `v1.0.1`，该 tag 的 LICENSE 与 PentAGI README 的 SDK 章节均标 MIT。保留两处表述的差异，服务访问仍有单独许可及条款，任何未来移植应按精确组件、版本、分发产物复核。本文为独立设计，仅引用源码位置和机制，未复制实现、接入 SDK 或使用商业服务。[LICENSE][license] · [EULA][eula] · [NOTICE][notice] · [第三方说明][licenses] · [依赖版本][gomod] · [SDK v1.0.1 LICENSE](https://github.com/vxcontrol/cloud/blob/v1.0.1/LICENSE) · [固定 README 许可段][readmelicense]

## 6. ATO 基线核对

1. **任务事务。** CLI、REST/MCP 共用任务参数和应用边界。local 有 SQLite request journal、Run execution claim、STOP 和 owner 结算；cluster PostgreSQL authority 先写命令，调度器校验 lease，节点用本地 journal 做 reserve/prepared/receipt 和 epoch/version 校验。DAG 引擎独占冻结依赖、派发与产品授权；父子收据随 checkpoint 写入，查询后的 ack 归消费者，成功产物按 generation、run、input 与 artifact 绑定。[local][ato-local] · [控制器][ato-service] · [Store][ato-store] · [DAG][ato-dag] · [父子回执][ato-collab]
2. **执行与验收。** executor 记录 dispatch intent，通过 `WorkerRequest` 调现有 CLI；Codex 可选 app_server 验证 thread/turn 并在同一运行轮次处理 steer。批处理可观察的是启动/退出、结构化结果、有限使用量和外层权限。宿主独立核对 guardrails、checks 与产物；只读 reviewer 还受 worktree mutation tripwire、panel 绑定和 ACP 清理约束；人工 accept 绑定实际产品/Run/Input。需 Git 的动作由宿主按冻结授权和 ref CAS 完成。 `runtime_failure`、`runtime_recovery` 已处理执行/副作用不确定性。[executor][ato-executor] · [app_server][ato-native] · [证据][ato-evidence] · [review][ato-review] · [可靠性][ato-reliability]
3. **运行观察。** `observer.serve` 独占 daemon 锁后采样状态及 Watchdog，并交给已有 notification outbox。Watchdog 告警与业务通知分开去重；状态投影标 source/time 和可行动作。 `observer_only` 的运行没有执行 deadline，`request_stop` 的清理仍核对 PID 出生身份。以 actor/run 绑定 input material、安全恢复或短时资源回执可以复用这些信息，不需要添加第二个控制循环。[架构][ato-arch] · [Observer][ato-observer] · [执行策略][ato-policy] · [协作][ato-collab]

[fixed]: https://github.com/vxcontrol/pentagi/commit/cffed9485aa1cca70762cd08a57ac62a80406258
[main]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/cmd/pentagi/main.go#L54-L253
[rest]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/server/services/flows.go#L306-L360
[gql]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/graph/schema.resolvers.go#L31-L83
[dbtenant]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/database/tenant.go#L147-L211
[flows]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/flows.go#L237-L358
[flowbuild]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/flow.go#L133-L313
[flowsql]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/sqlc/models/flows.sql#L27-L46
[flowinput]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/flow.go#L1261-L1309
[taskrun]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/task.go#L312-L355
[subtasks]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/subtasks.go#L65-L176
[planner]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/provider.go#L329-L502
[planschema]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/performers.go#L120-L176
[subrun]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/subtask.go#L277-L351
[primary]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/provider.go#L699-L855
[adviser]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/handlers.go#L149-L222
[roles]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/performers.go#L514-L760
[chain]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/performer.go#L180-L260
[toolset]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/tools/tools.go#L711-L752
[tools]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/tools/executor.go#L263-L382
[toolsql]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/sqlc/models/toolcalls.sql#L24-L66
[taskstatus]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/task.go#L227-L282
[report]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/task.go#L355-L398
[finish]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/flow_finish.go#L27-L211
[flowload]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/flow.go#L317-L450
[subload]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/subtask.go#L76-L128
[flowresume]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/flow.go#L1218-L1236
[chainfix]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/helpers.go#L288-L300
[flowstopentry]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/flows.go#L614-L689
[stop]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/flow.go#L820-L857
[reportdrain]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/flow.go#L934-L995
[monitorcfg]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/providers.go#L504-L566
[detector]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/helpers.go#L80-L185
[execmonitor]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/performer.go#L286-L384
[reflector]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/performer.go#L566-L641
[compact]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/window_compaction.go
[prepare]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/tools/tools.go#L446-L506
[release]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/tools/tools.go#L692-L709
[container]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/docker/client.go#L237-L430
[compose]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/docker-compose.yml#L202-L239
[daemon]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/docker/client.go#L125-L166
[workerspec]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/docker/worker_spec.go
[sandbox]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/docker/sandbox.go#L203-L272
[claim]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/README.md#L65-L80
[twonode]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/README.md#L669-L682
[vectorinit]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/tools/tools.go#L385-L408
[vectorwrite]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/tools/executor.go#L553-L633
[vectorread]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/tools/memory.go#L52-L184
[graphwrite]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/performer.go#L905-L1080
[graphread]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/tools/graphiti_search.go#L107-L268
[graphcompose]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/docker-compose-graphiti.yml
[tenant]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/config/tenant.go
[toolobs]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/tools/executor.go#L159-L232
[obscompose]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/docker-compose-observability.yml
[gqlsub]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/graph/schema.resolvers.go#L2513-L2531
[channels]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/graph/subscriptions/controller.go#L350-L432
[ws]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/server/services/graphql.go#L93-L156
[router]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/server/router.go#L247-L301
[auth]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/server/auth/auth_middleware.go#L200-L269
[license]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/LICENSE
[eula]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/EULA.md#L3-L23
[notice]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/NOTICE
[licenses]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/licenses/README.md
[gomod]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/go.mod#L49-L61
[readmelicense]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/README.md#L4231-L4247
[ato-handoff]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_handoff.py
[ato-material]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_material.py
[ato-cluster]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/cluster/store.py#L448-L528
[ato-journal]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/cluster/journal.py#L69-L110
[ato-workflow]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/cluster/workflow_store.py#L124-L262
[ato-transfer]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/cluster/workflow_products.py
[ato-http]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/server/http.py
[ato-ports]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/colocated-http.md
[ato-local]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/local_application.py
[ato-service]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/cluster/service.py
[ato-store]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/store.py
[ato-dag]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/engine.py
[ato-collab]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/task-collaboration.md
[ato-executor]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/executor.py#L332-L818
[ato-native]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/adapters/codex_app_server.py
[ato-evidence]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/evidence.py
[ato-review]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/joint_review.py
[ato-reliability]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/runtime-reliability.md
[ato-arch]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/architecture.md
[ato-observer]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/observer.py
[ato-policy]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/observer-execution-policy.md
[tasksql]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/sqlc/models/tasks.sql#L36-L69
[subsql]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/sqlc/models/subtasks.sql#L44-L107
[router-tiers]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/server/router.go#L449-L500
[tasknew]: https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/controller/task.go#L48-L116
