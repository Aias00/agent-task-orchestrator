# ATO Go 重构与迁移方案

日期：2026-11-29（America/Los_Angeles）

状态：设计提案，尚未开始 Go 实现或验证。

源码基线：v2.4.0 / 7e9e1f825365ee79eb2c8bdf34a3b4c389ea975e。

本次授权：制定重构方案；不包含实施、测试运行、部署、迁移真实状态或再次发布。

## 1. 决策摘要

建议将 ATO 的自有控制面、执行器、Observer、存储访问和 CLI/API/MCP 入口重构为 Go，采用同仓库分阶段迁移。最终发行以一个 ato 二进制提供不同运行角色；长任务执行器仍是可独立存活的宿主进程，不能退化为 HTTP handler 内的 goroutine。

迁移的第一目标是减少运行环境依赖、明确状态与副作用边界、降低多入口实现分叉。吞吐、内存和安装速度是否改善，要由后续同环境测量回答，本文不承诺性能倍数。当前瓶颈可能主要来自外部模型、Git 和存储锁，换语言不会消除这些成本。

推荐路径：

1. 固定 Python v2.4.0 的外部契约、存储布局和历史证据，区分预期行为与已知缺陷。
2. 先完成 Go 的严格解析、摘要兼容、只读查询及平台进程身份能力。
3. 在全新的隔离 ATO_HOME 中做完整本地任务链，随后补齐所有现有 adapter、父子任务和集群。
4. 在经验证的协议矩阵内迁移节点，最后切换主控与 Observer；同一个数据库/任务始终只有一套获得授权的写入者。
5. 所有对外能力达到等价门槛且回滚演练通过后，发行 Go 主版本，逐步移除 Python 运行依赖。

不建议逐个 Python 文件机械翻译、不建议同时重做数据库布局和外部 API，也不引入新的 workflow 产品对象。用户概念继续是父子 task；现有 Python workflows 目录只是内部历史命名。

## 2. 当前实现与迁移基线

以下为源码静态事实，不代表本机已部署版本或新发布代码已通过行为测试。

| 领域 | 当前实现 | Go 迁移要求 |
| --- | --- | --- |
| 入口与权限 | cli.py、task_arguments.py、server/service.py、server/http.py、server/mcp.py；仓库别名、principal scopes、Bearer、Origin/Host 等传输约束 | 共用操作目录与应用入口；保留各传输的实际鉴权语义 |
| 合同与摘要 | spec.py、task_contract.py；冻结 spec、严格 JSON、canonical_json、历史规范化 | 字节级摘要兼容先于任何写入 |
| 独立任务 | local_application.py、executor.py、request_journal.py | 保留持久 intent、独立宿主检查、STOP 与 uncertain settlement |
| 父子任务 | workflows/engine.py、interfaces.py、backend.py、products.py | 同一 task 模型，冻结 placement、generation、依赖、集成与 final 验收 |
| 集群 | cluster/store.py、scheduler.py、node.py、journal.py 及 workflow_* 内部模块 | PostgreSQL 权威、任务级租约、多主控、节点命令围栏与本机执行证据 |
| 执行与恢复 | process.py、runtime_control/failure/recovery/live/handoff.py | PID/birth 身份、持久派发、清理、原生输入及显式恢复 |
| 产物与审阅 | product.py、host_git.py、reviewer.py、joint_review.py、review_package.py | 原产物算法、冻结 checks、review tripwire、panel 聚合、Git ref CAS |
| 观察与通知 | observer.py、watchdog.py、codex_notify.py、store.py | observer_only；持久 claim/begin/finish；unknown 不自动重发 |
| Worker | codex、claude、cursor、pi、dsh；Codex batch 与 app-server | 按当前能力表逐个达到兼容，不推测所有 provider 支持相同协议 |
| Reviewer | codex、claude、agy、codex_acpx | 保留各自会话/授权/只读/清理语义，不自动指定 Claude |
| 平台辅助 | sandbox.py、codex_network.py、guest_test.py、AppArmor profile、JS bridge | 可保留必要外部组件，不能以“Go 单文件”名义削弱沙箱 |

### 2.1 当前存储边界

- 本地/节点 ato.db：SQLite schema 6，含 task/run/check/review/question/event/notification 等业务事实。
- 本地 ato-workflows.db：父子任务图与绑定；锁目录配合本机 OS 锁。保持其独立版本，不能套用 ato.db 的版本号。
- transport-requests.db：本地入口的幂等 intent 与回执。
- 节点 node-journal.db：远端命令到本机执行的 fence、intent 和结果。
- PostgreSQL：集群 schema 5，负责 placement、期望状态、输入、命令、租约、容量与父子任务权威。
- 节点 wire protocol：1。runtime handover、数据库版本、接口 envelope 版本是不同版本轴。
- worktrees、runtime 日志与 profile、settings、Observer 锁和心跳文件仍是协议的一部分。

Go 首版继续采用这些权威边界。SQLite 不放到网络共享目录，不把 PG 和节点 SQLite 包成伪分布式事务，不把事件表改造成新的事件溯源写权威。

### 2.2 v2.4.0 的位置

本次重构必须承接刚修复的 trace 分页、通知投递与完整验收 argv。它们已合并发布，但回归用例尚未运行。G0 要将这些用例纳入待验证基线；不能把发布标签当作行为正确性的证明。

如果后续验证暴露缺陷，先登记“预期契约、Python 实际行为、Go 目标行为和影响范围”，修正权威实现与夹具，不能为了对比通过而复制缺陷。

## 3. 目标架构

采用模块化单体与角色进程，不新增 Redis、消息中间件、Kubernetes、Raft 或通用 agent 编排框架。

~~~mermaid
flowchart TD
    CLI["CLI"] --> App["Task Application / 操作目录"]
    REST["REST"] --> Auth["认证、仓库和操作授权"]
    MCP["MCP SDK"] --> Auth
    Auth --> App
    App --> Local["Local authority / 本地持久意图"]
    App --> Cluster["Cluster authority / PG 租约与命令"]
    Local --> Exec["独立 Run executor"]
    Cluster --> Node["Node agent / 命令 journal"]
    Node --> Exec
    Exec --> Adapter["Provider adapter"]
    Exec --> Verify["Checks / Review / Product / Git"]
    Obs["Observer"] --> Local
    Obs --> Outbox["本机通知 outbox"]
    Read["共享只读投影"] --> Local
    Read --> Cluster
~~~

建议仓库布局（拟议，不代表已存在）：

~~~text
cmd/ato/
internal/contract/          严格输入、操作目录、版本与兼容编码
internal/task/              任务/运行/输入/证据类型和纯规则
internal/application/       submit/control/query 用例
internal/parent/            DAG、generation、集成与 final
internal/runtime/           执行阶段、恢复、live input、handoff
internal/provider/          各 CLI / 原生协议 adapter
internal/platform/          process、sandbox、socket、OS lock
internal/storage/sqlite/    按现有库划分的显式 repository
internal/storage/postgres/ 集群 authority 与迁移
internal/cluster/           scheduler、node、command reconciliation
internal/verification/      checks、review/panel、产物证据
internal/gitops/             worktree、产物快照、host ref CAS
internal/observer/           liveness、watchdog、通知调度
internal/transport/         cli、http、mcp、node RPC
internal/config/            主机设置、角色配置与脱敏
testdata/compat/             脱敏协议与存储夹具
docs/                       设计、迁移、验证和操作说明
~~~

边界规则：

- transport 不直接写任务表；从已认证主体进入 application。
- 纯任务规则不依赖 HTTP、MCP SDK、SQL driver 或 provider。
- 事务方法表达具体业务原子边界，如提交派发意图、绑定一次验收、开始通知投递；避免导出无限制 UpdateTask。
- SQLite 与 PG 共享业务语义，分别表达实际锁和事务，不做隐藏差异的万能 Store。
- 每个模块只在真实隔离边界定义小接口；不为每张表创建通用 repository/service/factory 三层。
- 所有状态、execution、证据和下一步操作从同一事实投影生成，控制端在 fence 下复验，不能以 UI 状态代替执行授权。

## 4. 技术选型与取舍

| 项目 | 推荐 | 条件与备选 |
| --- | --- | --- |
| Go | 实施时仍受支持的稳定版本，固定 toolchain 和补丁版本 | 本文不猜测未来版本；G0 记录选择及依赖兼容 |
| HTTP | net/http | 先保留路由、envelope、限流/大小限制、鉴权与同端口分区语义，不为迁移引入大型 Web 框架 |
| CLI | cobra 或标准库封装，经 G0 原命令树映射后固定一种 | 不改变原参数名、退出码、JSON stdout 与 stderr 分离 |
| MCP | 官方 Go SDK github.com/modelcontextprotocol/go-sdk 候选 | 核实实际版本、许可、stdio/Streamable HTTP、初始化、会话与错误形状；缺能力不自制协议替代 |
| SQLite | modernc.org/sqlite 候选 | 先验证 WAL、FULL durability、busy/锁/事务、JSON trigger 与既有文件兼容；无法满足时评审 mattn/go-sqlite3 |
| PostgreSQL | pgx/v5 | 明确连接池、事务隔离、lock/statement timeout 和数据库时间 |
| 进程与锁 | Go OS API + golang.org/x/sys/unix；Darwin 小范围 libproc binding | macOS 必要时使用 cgo/native build，不为了纯 Go 改用仅 PID 或模糊 ps 输出 |
| Git | 继续调用 Git CLI / plumbing | 保留原对象、路径字节、模式与 CAS 语义，不在此阶段替换为另一套 Git 实现 |
| 日志 | log/slog，结构化有限字段 | 业务事实与日志分离；不得写入原始敏感提示、token、原生会话正文 |
| 模式定义 | Go 中单一操作目录 + 固定输出 schema 文件 | 生成 CLI/MCP/OpenAPI 外观，仍需业务语义校验；不用反射静默接受未知字段 |
| 发布 | 按 OS/arch 构建压缩包、校验和和版本 manifest | Darwin 允许依赖系统库；不声称所有平台静态链接。首批 darwin/arm64、linux/amd64、linux/arm64；darwin/amd64 单独验证再列支持 |

ATO 自有 Python 运行依赖最终退出；Codex、Claude、Cursor、Pi、DSH CLI、Git、Node/ACP bridge、macOS/Linux 沙箱工具及用户自定义验收命令仍可能需要安装。单个 ATO 二进制不等于任务环境没有外部依赖。

## 5. 必须保持的契约与不变量

### 5.1 输入、JSON、摘要与 ID

这是首个阻断门槛，而不是迁移末尾的格式优化。

现有 canonical_json 使用 Python json.dumps(sort_keys=True, separators=(",", ":"), ensure_ascii=False, allow_nan=False)。Go 默认 encoding/json 不保证产生相同字节，差异包括 HTML 转义、浮点格式、负零、整数字面量、Unicode 和 null/省略字段。

要求：

1. 保留 task/run/request/product ID、规范化 spec、spec_sha256、input/check/review/request digest 与历史 receipt。
2. 严格 JSON 保留重复键拒绝、UTF-8 合法性、字节长度、整数范围、布尔与整数区别、未知字段规则；不使用 float64 承接所有 JSON 数字。
3. 历史任意 JSON 数值需要能表达大整数；浮点须匹配 Python 的有限值及序列化规则。Go 的 UseNumber 只能防精度损失，不能直接解决规范化兼容。
4. 对已有字段和版本，先做明确的 Python-compatible codec。不能直接换为 JCS 或“看起来等价”的 JSON。
5. 冻结原文若已经存在则保持原文；仅有 PG jsonb 的路径仍须重建相同 canonical bytes，不能假设所有历史库都有原始字节。
6. 历史带 timeout 默认值的合同继续按原规范化重放；新执行仍是 observer_only。不重写历史 SHA。
7. golden vectors 覆盖：中文、非 BMP、控制字符、<>&、U+2028/2029、路径/空格、空数组/null/缺字段、1 与 1.0、-0.0、指数边界、超过 2^53 的整数、重复键和非法编码。
8. 若无法证明兼容，只能阻止该类写入并完成 codec；不得默认迁移中重哈希历史数据。新摘要版本须另立 ADR 与双读设计，不能成为隐式捷径。

### 5.2 统一任务接口

保持现有 CLI 命令、ato_* MCP 名称、REST 路由、错误码/退出码、权限边界和 envelope。合同冻结后不因 Go struct 默认值而增加字段、丢失空值或改变原请求摘要。

- standalone、parent、child、final 继续同一组任务操作。
- 先核对 principal、repo、task/child 归属和冻结节点，再读证据；幂等命中也不能绕过授权。
- 同主体、操作、键、内容返回原回执；同键异内容为冲突；未知 intent 不允许换键盲重放。
- 同一端口承载 local/cluster/node 路由时仍按角色授权，不能仅依据“来自 tailnet”放行。
- Tailscale 只是网络选项，任何满足认证和网络连通条件的部署均可工作。
- Trace 无参保留最近 200 条的原形状；显式分页保留 v2.4.0 的 task-scoped ID 下界、limit 1–20 与 next_cursor。父 receipts/ACK 是另一个游标域。
- MCP tools/list 是发现信息，不替代调用时认证与历史幂等重放。

### 5.3 运行生命周期与 Go context

HTTP/MCP 请求取消只取消当前请求等待，不得取消已经准入的任务。任务总时长、worker、reviewer、宿主 check 不设置新的默认 deadline。

建议生命周期：

~~~text
authenticate → validate/replay → persist task and dispatch intent
                                      ↓
                            owned executor launch
                                      ↓
                    worker → checks → review → settle
~~~

- durable executor 的生命期由 run owner、STOP 和真实失败决定，不继承 request.Context()。
- 启动采用先落意图再 spawn；PID/birth 回写有崩溃窗口，恢复须辨认原执行，不因没有回写就再次启动。
- 短 RPC、握手、锁、租约、STOP grace 和清理仍有界；每类超时有独立错误和未知语义。
- 单一 Run 内顺序推进阶段；同任务共享写入仍受事务/fence 保护，goroutine 不是互斥证明。
- 队列采用有界背压，日志/活动采样可丢样，但 STOP、终态和业务 receipt 不得丢弃。
- 请求中断、网络断开、quiet、lease 到期不能证明执行结束或释放节点容量。
- Observer 退出不终止 executor。进程重启不能自动重投未知 worker、未知原生输入或未知通知。

### 5.4 本地进程、沙箱和 Git

- Linux 保持 PID + boot_id + starttime 身份；Darwin 保持 libproc 的 PID + start_sec/start_usec，兼容原 birth 摘要。
- 验证进程组/会话和原成员身份；父退出后用已见证的后代锚定，无法证明则停止清理并保留 unknown。
- 明确 Go Cmd.Wait 的回收时机。过早回收组长可能失去 PID/PGID 锚点，不能将“Wait 返回”当成整个组已清理。
- macOS sandbox-exec 与 Linux Bubblewrap/AppArmor 的授权、只读审阅、敏感路径、网络 opt-in、MCP 排除、同机 socket 与 guest-test 能力按原合同保留。
- 读取 symlink 文本、Gitlink、文件模式、原字节和忽略规则，兼容原 product_id。
- 宿主提交仍绑定候选 tree/commit、原验收证据与固定 ref CAS；未知发布结果恢复时只对账，不重复 commit/push。
- 不提供默认全权限开关，不让 worker 用临时 index 绕过 Git 元数据限制；主控/宿主 Git 收尾和 worker 角色分离。

### 5.5 验收、联合审阅与输入覆盖

- checks 的 argv 顺序、空格与 Unicode 原样传递，不拼成 shell 字符串。
- worker completed 只开启独立验收链，不等于 task 已通过全部条件。
- reviewer 只在冻结配置存在时执行；单 reviewer 与 panel、交叉审阅、mutation tripwire、ACP ownership 和清理门槛全部保留。
- 检查/审阅需匹配 run、attempt、产物、配置与输入版本，不以内容相同的 receipt hash 代替行来源。
- 保留 stored/offered/runtime_acknowledged/consumed/covered 的不同事实；原生 ACK 不能推进人工验收或伪造 covered_revision。
- 首轮完整合同，恢复/返工增加现有 handoff；本机 Basic Memory 依旧由主控按需提供材料，不成为 worker 默认运行依赖。

### 5.6 通知与观察

- 五类通知复用一个本机 outbox；question 与入队在同事务。
- claim → begin 前核对原绑定，begin 持久 unknown/attempt/payload，外部调用在提交后进行。
- finish 仅允许同 attempt、target、payload 结算；重复同回执幂等、异回执冲突；无回执/错目标保持 unknown。
- mute/cancel 不得覆盖已开始发送的事实；父任务通知保留 product、final 归属和 STOP 门槛。
- Go 与 Python Observer 不同时持有发送权。shadow 只计算候选，绝不调用 codex queue。
- 新旧 sent/unknown 和历史不可证明未发的 pending 不能迁移成“可补发”；没有 exactly-once 承诺。

## 6. 数据迁移与混合版本

### 6.1 首版策略

先兼容现有 schema，不因语言更换合库或改主键。Go 的迁移命令必须明确列出每个库的源/目标版本、所需锁、备份范围和回滚条件。

旧 v5 ato.db 的处理与语言迁移分开：先使用已核验的 v2.4.0 显式维护步骤升级 v6，或在后续已验证的 Go 管理命令内复用相同迁移语义。不能在只读查询/启动时静默升级。

开始写入前应盘点：所有 DB 的版本及 journal、未决 intent、unknown、人工等待、父任务容量、active runs、原生会话、未完成 Git 收尾和通知。SQLite 备份必须通过一致性备份或停写后正确处理 WAL，不能只复制一个活跃 .db 文件。

### 6.2 owner 切换

- 单机/单节点以 ATO_HOME 为切换单位，保持现有 OS 锁位置，并核对所有 old executor/node/Observer/service 的进程身份。
- 对非终态任务，Go 只在具备所有相关 reader、writer、恢复与 STOP 能力时接管。活跃 Python run 默认等待完成；遇到长任务可明确选择继续保留旧 owner，或经授权 STOP/清理/对账后迁移。不能以迁移期限强杀。
- 人工等待和 unknown 也算未完成：未具备对应恢复能力时不能因为没有 worker PID 就视为可迁。
- 跨语言热交接只作为后续单独能力，未经完整交接验证不纳入首版。
- Go shadow 不启动会写库的旧 Store 初始化路径；只访问已授权只读快照或语义明确的 read-only 连接。
- 混合节点只在协议矩阵验证后允许；每个节点仍只有一种 runtime 负责其本机库和任务。已有任务不能在 Python/Go 之间按一次请求临时选实现。

### 6.3 集群迁移顺序

1. 保留原 Python PG 主控与调度器；完成 Go 节点的隔离协议验证。
2. 为一个无未决任务的试点节点安排维护窗口，关闭其新分配并完成 drain/清理，再切 Go 节点。
3. 用显式绑定的新任务验证 Python controller → Go node；之后验证 Go controller → Python node 和 Go → Go。
4. 验证通过才扩大节点范围；控制端和 scheduler 在维护窗口统一切换，首版不把 Python/Go 多主控混跑作为默认模式。
5. 最后切各主机 Observer，保证原通知 owner 退出后才接管。若节点包与 Observer 不支持拆分升级，则同窗口切换。

协议号同为 1 只表示声明，不是兼容证明。发现语义不兼容时显式提升版本、拒绝混连，保留可解释错误。多 Go 主控继续使用 PG 任务级 lease/epoch，不引入全局唯一主控。

## 7. 分期工作包

各包均交付代码、文档和待执行用例；运行测试、行为验收、生产切换按后续授权单独进行。“门槛”描述未来必须取得的证据，不表示本次已执行。

| 阶段 | 实现范围和交付 | 进入下一阶段的门槛 |
| --- | --- | --- |
| G0 契约冻结 | CLI/REST/MCP/Node 操作矩阵、全部 schema/文件布局、adapter 能力表、三类摘要清单、Python 已知问题账本、ADR、合成夹具来源 | 无未归类写入口；v2.4.0 三项修复验收有结论；工具与平台选型得到证据 |
| G1 兼容内核 | Go 工程、严格 codec、ID/error/spec normalization、只读 storage/query、process 身份试验实现 | 摘要 golden vectors 字节一致；拒绝非法输入一致；只读结果差异已裁定 |
| G2 本地纵向链 | 新 ATO_HOME，Codex batch，standalone submit/resume/STOP/input/question、checks、产物、通知、Observer、持久 executor | 派发/结算/通知崩溃窗口、进程清理、幂等与长任务存活场景通过 |
| G3 能力等价 | 全部现有 worker/reviewer、app-server steer、ACP/AGY、panel/cross-review、host Git、沙箱与 guest-test、CLI/REST/MCP | 操作×角色×adapter 能力表全部通过或明确不支持且不得替换旧部署；不存在暗中回退 Python |
| G4 父子与集群 | 本地 DAG、集成/final、collaboration receipts，PG、node journal、租约/容量、跨设备恢复 | 本机+MacBook Pro M4、Linux 节点及多主控的矩阵通过；断网不重复派发、不错放容量 |
| G5 切换与发行 | 维护工具、备份/迁移/rollback、二进制包、版本发现、安装器、节点灰度 | 合成快照与授权环境回滚演练通过；Go 发行的支持范围明确，无未声明 Python 依赖 |
| G6 清理与增量 | Python 写运行时退出，保留历史 reader/兼容夹具；按后续需求推进 UP 工作包 | 默认发行独立运行；所有剩余 Python/JS 依赖去向可查；旧任务和回执仍能解释 |

实现依赖主线为 G0 → G1 → G2 → G3 → G4 → G5 → G6。可并行准备文档、adapter 夹具和只读投影；同一阶段验收前不允许多个 worker 同时各自重写核心状态机。

后续用 ATO 派发时，建议一个父 task 管总体交付，子 task 按 package 分工，最后集成/final 检查原子边界。不能把“worker 返回 completed”作为 Go 替代完成条件。此处仅给出拆分方法，未派发实施任务。

### 7.1 首个实施包建议

G0 与 G1 可作为第一批：

- 完整迁移矩阵与版本 manifest。
- 严格 JSON/规范化兼容模块和 testdata/compat。
- 不写库的 Go status/trace/evidence 内部读模型。
- Linux/Darwin process identity 的平台实现与合成/实机用例代码。
- 构建配置与依赖锁定文件，但本次不会运行构建或测试。

首包不接管生产任务、不替换默认 ato 命令、不发通知。后续集成后才提供完整公开命令入口。

## 8. 验证方案

### 8.1 三层证据

1. **静态契约核对**：源码、schema、公开操作清单、调用链、锁顺序与错误映射。用于设计和实现审查。
2. **隔离差分与故障注入**：在独立临时 ATO_HOME、合成 repo 和隔离 PG 中，向 Python/Go 提供同样输入、时钟和随机源；比较授权结果、状态、证据与外部效果账本。
3. **授权实机验证**：真实 provider、沙箱、Mac mini/M4/Linux、断网和交接。必须与合成协议测试分开报告。

差分只对语义及受契约约束的字节比较；时间、随机 ID、路径等非语义差异由固定输入或明确映射处理，不允许大范围删除字段掩盖差异。shadow 不重复调用 provider、Git 发布、通知或其他外部写入。

### 8.2 必须覆盖的场景

| 编号 | 场景 | 必须保留的结果 |
| --- | --- | --- |
| C01 | JSON/canonical 历史与边界向量 | digest、spec hash 和 request replay 一致；非法输入明确拒绝 |
| C02 | CLI/REST/MCP/Node 同操作，含越权、跨 repo 与 child selector | 同授权语义、错误和任务绑定 |
| C03 | >200 events、跨任务 ID 间隙、最后一页、权限变化 | 分页正确，无跨任务泄漏；原无参形状保持 |
| C04 | 同键重放、异内容、提交落盘后响应丢失 | 单一任务/意图，原回执或 unresolved，不再次启动 |
| C05 | intent 后/spawn 前、spawn 后/PID 回写前、worker 后/settle 前崩溃 | 可证明未发才重试，否则保留未知并走恢复 |
| C06 | HTTP 断开、主控退出、Observer 退出、长期 quiet | 已准入 run 持续；无默认十分钟终止 |
| C07 | PID/PGID 复用、组长退出、后代残留、权限不足 | 不杀无关进程，不伪报清理成功 |
| C08 | 原生 steer 错 turn/epoch、丢 ACK、重复和迟到 | 不重发不确定输入，不把 ACK 当 covered |
| C09 | 五种通知各 claim/begin/send/finish 故障点及竞态 | unknown 不重发；同绑定幂等；mute/cancel 不破坏已发意图 |
| C10 | question 与 outbox 事务回滚、已答问题、父 STOP | 不产生孤立投递事实；发送前有效性检查 |
| C11 | v5→v6、已有 sent/unknown/pending、逆迁移与迟到 writer | 历史保留、明确隔离，不补发历史通知 |
| C12 | check/review 迟到、产物漂移、panel 部分结果、reviewer 写入 | 原宿主门槛仍阻止错误通过；未配置 reviewer 不新增阶段 |
| C13 | Git ref 更新前后崩溃、symlink/Gitlink/二进制/模式 | 原 product_id、candidate 和 CAS 可对账，不重置其他提交 |
| C14 | DAG 并行上限、依赖失败、child rebuild、final/recheck | 单一父子关系、generation/输入覆盖一致，未通过不放行 |
| C15 | 多主控竞租、旧 epoch 命令、节点断网、容量耗尽 | 无双执行；不可见节点保留未知和容量 |
| C16 | local/cluster/node 同端口与 Bearer/Origin/Host 检查 | 角色隔离，MCP 会话不得继承错误 principal |
| C17 | macOS/Linux 沙箱、MCP 排除、本机 socket、guest-test | 只执行明确授权能力；无权限自动扩张 |
| C18 | 安装/升级/降级、运行版本与二进制替换 | 可定位实际 owner 版本，不能把磁盘新二进制当成在跑新版 |

未来测试命令可包括 go test ./...、go test -race ./... 及现有 Python 隔离脚本；它们是待执行计划，本轮未运行。race 通过只说明被执行路径未检出竞态，不替代故障窗口和数据库一致性验证。

### 8.3 性能和维护收益验收

在相同硬件、fixture、事件量、并发数和 SQLite/PG 设置下记录：CLI 冷启动、空闲与执行期 RSS、status/trace p50/p95、通知积压、锁等待、STOP 响应、控制面吞吐、二进制大小与依赖数量。分别测量纯控制面和真实 provider 等待。

G0/G1 先取得 Python 基线，再确定绝对预算和允许回退比例；不可用其他项目的 Go 数据代替。正确性与可恢复性是硬门槛，不用更快的平均延迟抵消重复执行或误投通知。

## 9. 上线、回滚与停止条件

本节是未来操作手册设计，不授权现在操作真实环境。

每次切换要保存：来源/目标二进制版本与摘要、各库 schema、DB/WAL 一致备份、settings 与节点映射、进程 PID/birth、锁 owner、所有未决 intent 和最后可信 receipt。保密数据保留在受控 operator 目录，不提交仓库。

| 切换状态 | 可用回滚方式 |
| --- | --- |
| Go 只读 shadow，尚未接管 | 停止 Go，原 Python owner 不变 |
| 已停旧 owner，Go 尚未写入 | 恢复旧二进制/入口并核对锁及 owner |
| Go 已写入，但全部行仍被 Python v2.4.0 正确解释 | drain、停止 Go、核对未决效果和进程清理，用当前数据库启动兼容 Python；不可回放缺失新事实的旧备份 |
| Go 已生成旧 runtime 无法解释的格式/意图 | 停写；使用兼容读取/修复版本或已验证的显式逆迁移，不能直接启动旧 writer |
| 外部操作已发生而本机结果未知 | 原 run/receipt 对账；恢复备份不等于撤销 provider、Git 或消息效果 |

下列任何一项阻止扩大灰度：摘要不一致、越权读取、重复派发/通知、PID 清理无证明、输入覆盖错误、独立验收被绕过、未知容量提前释放、旧回执丢失、回滚重新投递历史通知。遇到长时间静默本身不触发回滚或停止任务。

建议 Go 首次完全替代发行使用新的主版本（例如 v3.0.0，最终号在发布时决定）。主版本变化不自动废弃接口/历史状态兼容；初期 v3 prerelease 不覆盖默认安装渠道。v2.4.x 保持必要的回迁和关键修复窗口，其结束条件是旧 owner 清空、所有支持能力达到门槛且回滚窗口完成，而不是任意固定天数。

## 10. 与九份参考报告的关系

原整合方案见固定提交 93a36e81ee8e6eb1692c700afb8345eae1bdaf3e 的 docs/reference-upgrade-plan.md（尚未作为文件合入当前 main），以及已发布的[参考方案页面](https://app.aias.eu.org/ato/upgrade-plan/)。以固定提交为内容来源，网页仅是阅读副本。

| 原工作包 | 本轮 Go 迁移定位 |
| --- | --- |
| UP-01 统一状态解释 | 迁移中共享纯投影，先保留原公开语义；更丰富预览单列增量 |
| UP-02 trace | v2.4.0 基本分页必须迁入；签名快照游标和精确点查不是既有能力 |
| UP-03 合同/输入/handoff | 完整 argv 和已有 revision/ACK/coverage 必须迁入；新增来源装配单列 |
| UP-04 通知 | v2.4.0 durable outbox/CAS 作为强制迁移门槛，不另造发送服务 |
| UP-05 人类业务决定 | 保留已有 question/answer/accept；跨端发生实例等改造后置 |
| UP-06 类型化活动 | 保留已有回调；新增观测 writer 不与语言切换同时默认启用 |
| UP-07 验收解释/复用 | 保留所有现有检查；shadow 及闭合复用试点后置，不以迁移免验收 |
| UP-08 节点能力 | 迁移声明/诊断/见证分开，补迁移兼容矩阵；不自动授予远程控制 |
| UP-09 授权待办 | 原 inbox 保持；新聚合读模型在 Go 基线稳定后实现 |
| UP-10 经验候选 | 后置，Basic Memory/skills 继续外部 owner，不内置第二知识库 |
| UP-11 环境与资源 | 原沙箱/PID/清理必须迁入；新外部资源管理按需后置 |
| UP-12 周期任务 | 后置，复用既有外部触发，不把重写变成新 cron 平台 |

“语言迁移完成”和“12 个升级包全部实施”是两套验收范围。Go 基线先达到现有能力与恢复语义等价，再按优先级吸收新增设计，减少迁移差异的来源。

## 11. 待确认但不阻碍设计的事项

- Go/SDK/SQLite driver 的具体固定版本：G0 通过来源、许可与平台兼容评估确定。
- 原生进程接口的 cgo 边界：推荐允许 Darwin 小范围 cgo，以实证正确性优先；若要求全平台纯 Go，需重新评估工期与实现风险。
- 首次试点节点：优先新 ATO_HOME 的本机隔离环境，随后用户已具备 Codex 的 MacBook Pro M4；上线前重新核实节点和网络，不从历史记录猜当前状态。
- 任务排期：按 G0–G6 门槛推进。尚无 Go 原型和差分数据，不承诺具体日期；G1 后依据兼容差异和平台难点估算。

## 12. 来源与本次交付边界

关键源码：[contract](../ato/spec.py)、[arguments](../ato/task_arguments.py)、[application](../ato/local_application.py)、[executor](../ato/executor.py)、[store](../ato/store.py)、[process](../ato/process.py)、[parent engine](../ato/workflows/engine.py)、[cluster authority](../ato/cluster/store.py)、[node journal](../ato/cluster/journal.py)、[MCP](../ato/server/mcp.py)、[notifications](../ato/observer.py)。

关键说明：[现有架构](architecture.md)、[运行恢复与交接](runtime-reliability.md)、[无执行截止时间](observer-execution-policy.md)、[分布式控制](distributed-control.md)、[父子任务](parent-child-tasks.md)、[宿主 Git 收尾](host-git-finalization.md)、[v2.4.0 修复与 schema 迁移](confirmed-fixes-implementation.md)、[v2.4.0 发布](release-v2.4.0.md)。

本次仅新增设计文档，读取源码、历史方案及相关共享记忆，并做文档差异检查。未创建 Go 工程、未派发实现 worker、未运行测试/构建/协议实验、未切换服务或迁移数据库。实施、测试与生产切换均需后续明确任务范围。
