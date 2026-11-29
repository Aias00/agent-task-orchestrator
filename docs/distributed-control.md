# 跨设备执行与分布式主控

状态：2026-11-28 已确认首版范围；首版代码、文档及隔离合成测试代码已实现，待用户通知测试。基线 v2.2.0 / c65583a。实现与未验证边界见 [实现报告](distributed-control-implementation.md)。

## 目标与授权

用户确认：跨设备调度不依赖 Tailscale；多台主控可同时调度不同任务，同一个任务同一时刻只有一个调度负责人；主控故障后接管已有远端执行。最后授权为「好可以开始吧」。

首版实现完整纵向链路：多个 MCP/API 入口、共享任务状态、指定执行节点、任务租约和接管、远端执行及查询/停止/恢复/证据读取。整个任务的 worker、检查与所有 reviewer 在同一执行设备完成。自动负载分配、执行设备故障后跨机迁移工作树、跨设备 reviewer 拆分留到后续。

本轮允许代码、设计、测试代码、示例和本地任务分支提交；先实现与静态审查，不运行测试、测试性质构建或真实 provider 验证，不部署服务、不创建真实数据库、不改现有凭据/白名单、不合并 main、不推送或发布。测试执行等待用户后续通知。本条是本次明确任务约束，优先于仓库默认测试命令。

## 当前边界

- `ato/executor.py` 创建本机工作树并启动本机 Python 执行器。
- `ato/store.py` 使用 SQLite WAL、revision、进程出生标识和工作树文件锁。
- `ato/server/service.py` 通过本机仓库别名验证权限，传输幂等记录也在本机 SQLite。
- `ato/observer.py` 是本机单实例。它不能充当跨主机一致性机制。

禁止把现有 SQLite 或工作树放到网络共享目录后宣称实现集群。

## 架构选择

保留默认单机模式及现有接口语义。集群模式作为显式可选功能，使用 PostgreSQL 和单独的可选依赖，单机不强制安装数据库驱动。

1. **入口**：无状态 MCP/API 实例，使用相同集群权威状态与权限配置。任意入口可以操作同一任务，不能依赖入口机器上的仓库目录或本机 transport journal。
2. **调度器**：多个实例通过数据库事务竞争任务级租约，不需要唯一的全局调度进程。调度器不直接启动远端 OS 进程。
3. **执行节点**：稳定 node_id、服务地址、协议版本、能力、容量和本机仓库映射。执行节点复用现有 ATO runner 和 SQLite 管理本地工作树、进程、检查、审阅和事件。
4. **共享状态**：PostgreSQL 保存逻辑任务、目标节点、规范冻结、操作幂等、租约及控制版本、派发意图与确认、节点状态、远端执行映射和结果摘要。采用独立版本化集群 schema，避免冒充已将本地所有 SQLite 语句移植到 PostgreSQL。

首版以主控到执行节点的认证 HTTP(S) 协议完成控制；应明确公开协议与版本，未来可增加拉取传输。局域网、公网、VPN、隧道均可，不查询 Tailscale API，不把 IP 当节点身份。TCP 可达不等于协议或认证成功。

## 状态归属与一致性

- 集群 task_id 为稳定公共 ID；远端本机 task_id/run_id 作为显式映射，查询不得意外使用入口机器的本机任务。
- 调度租约使用数据库时间、到期时间、owner_id 和单调递增 fencing epoch；领取、续租、状态转换及派发意图需有事务和条件更新。
- 共享幂等键至少包含集群/主体/操作/request_id，绑定规范摘要；同键同参返回原结果，同键异参冲突。
- 派发采用持久意图及可恢复确认机制。执行端持久去重执行编号和请求摘要，重复消息不再启动进程。
- fencing 必须在实际副作用入口生效。仅在主控检查租约或传一个数字不足以阻止过期请求；实现需说明并落实执行端验证当前控制权的方式、验证失败关闭，以及验证与派发提交的竞态边界。首次未知 epoch 不能只因其大于本地值就接纳。
- 已授权启动的 worker 可在主控切换期间继续执行。新主控先查询同一执行编号，再补齐确认/结果；租约到期、RPC 超时、连接断开都不等于远端执行停止。
- 对远端提交结果未知的任务，保留 dispatch_unknown/reconciling 等明确状态，不重新分配到另一设备，不创建另一个执行编号绕过去重。
- 所有新执行/恢复要求有效授权、可用共享状态和容量事务；共享数据库不可用时不接受新调度。已运行任务可继续保存本机证据，恢复后对账。
- STOP 为持久期望状态，执行端确认与进程退出应分别呈现；远端仍使用 PID 出生标识保护。STOP 与 submit/resume 竞态必须防止取消后迟到启动。
- 恢复为新的 run/attempt，继承原逻辑任务与授权边界；不是重新提交新 task。人类问答仍要求 human 权限，不允许调度器代答。
- 不承诺任意外部副作用 exactly-once；列出本地进程启动窗口与未知执行的可恢复处理。

## 仓库、权限与产物

- 使用逻辑仓库 ID/别名及节点本机路径映射，主控无需挂载目标设备路径。用户选择 node 时只能访问该主体允许的节点/仓库组合。
- 各节点预先配置可信仓库。提交固定 base commit 和有效任务规范摘要；节点验证该 commit 在本地可用、仓库绑定一致。缺少基线时返回明确错误，不默默换成远端 HEAD。
- 如实现 fetch，来源只能是管理员预配置可信 remote，不能执行任务输入的任意 URL/命令；首版允许要求管理员预先同步固定 commit，并在文档准确说明。
- 保留独立工作树、沙箱、只读审阅 mutation tripwire、命令验收、人类验收及联合审阅语义。远端执行为正常 ATO 任务，不绕过既有 runner 协议。
- 节点通信凭据与用户入口凭据分离；URL 与凭据只由管理员配置，禁止通过提交参数形成任意 URL 请求/路径访问。验证服务端身份、TLS 与请求范围，拒绝跨节点/跨仓库 ID 混用，响应与日志不泄露密钥。
- 输出固定基线、目标节点、执行编号、提交/产品指纹、检查与审阅证据。查询 diff/reviews/trace/inbox 需要分页或既有大小上限，不仅返回一句“完成”。
- 至少支持读取改动及导出可校验的产物（例如受限 Git bundle 或 patch + manifest），明确如何在可信仓库导入。文件/下载 ID 不能成为任意文件读取入口。不自动合并、推送或覆盖主工作区。
- 节点能力真实报告平台和 agent 支持情况，不假设所有设备都是 macOS。现有 adapter 的平台限制继续显式报错，不通过降级权限伪装支持。

## 对外接口和运维

- 在集群模式下提供节点发现和指定 node 的提交/验证，CLI、REST 与 MCP 语义一致，schema 明确必要参数。单机旧参数和旧任务继续可用。
- cluster 与 node 启动/配置入口必须实际可运行，不能只有未接线的类、SQL 或模拟接口。数据库初始化/迁移需显式管理命令，非每次查询隐式迁移。
- 联合审阅参数、read/control/human 权限和请求大小边界在集群入口保持一致。执行节点定期采样，主控展示节点心跳与观测时间。RPC 失联保留未知执行与容量。 [Observer 执行策略](observer-execution-policy.md)
- 同集群跨入口的 list/status/stop/resume/证据读取使用共享 ID 和共享操作记录。针对不同 worker 节点的任务不会因入口机器目录不同而失败。
- 明确数据库 HA 是外部运维责任，多主控本身不能消除单实例数据库故障点；不默认创建生产 HA 基础设施。
- 新增最小部署示例：两个主控、一个共享 PostgreSQL、两个执行节点、不同仓库路径映射，不含真实密钥/IP。描述就绪、断线、重连和人工排障步骤。

## 实现顺序

1. 对照代码细化协议、状态机、迁移与兼容方案，保持本文同步。
2. 实现可选 PostgreSQL 存储、事务租约/幂等及可恢复派发记录。
3. 实现执行节点协议、持久去重/控制权校验和现有 runner 桥接。
4. 接入多实例调度器、CLI/API/MCP、远端证据与产物读取。
5. 编写合成隔离测试、部署例子和实现报告，静态审查所有入口与异常路径；不执行测试。

这些是同一个完整实现任务的阶段，不能只完成设计或协议骨架就报告首版完成。真实阻塞需报告剩余项，不以 TODO/no-op 假装完成。

## 待用户通知执行的验收矩阵

编写但本轮不执行测试：单机兼容；两个主控竞争同一任务；跨入口 request_id 去重和冲突；主控在发送前/发送后确认前/结果落库前退出；旧主控延迟请求；节点重启后的去重与运行对账；数据库断连；网络分区但 worker 继续；停止与迟到派发/恢复竞态；不同本地仓库路径和缺失 commit；节点/仓库越权；凭据泄露与任意 URL/路径拒绝；联合审阅证据读取；产物完整性与导入说明。

测试使用临时 ATO_HOME/CODEX_HOME、合成 provider 和临时 PostgreSQL（后续测试时显式准备），不连接用户正在运行的任务、服务或真实 provider。模拟测试不能冒充真实 PostgreSQL 并发或跨设备验收。

交付报告逐项映射要求、实现文件、已做静态审查、未执行测试、已知限制、数据库迁移与回滚路径。未经验证不宣称生产可用。

## 首版已落实的工程选择（静态交付，未运行验证）

- 协议 v1 使用管理员配置的认证 HTTP(S)；节点直接查询 PostgreSQL 验证当前任务租约/epoch/控制版本，实际 Popen 前再次复核。本机 flock 与持久 SQLite journal 处理数据库/OS 不可原子提交窗口；未知启动不自动重放。
- 集群 task_id 与 node local_task_id 显式分离；submit/resume 的 command_id 同时是 execution_id。原 worker/检查/联合审阅/问答/清理流程在节点运行。
- 入口使用独立 `ato cluster` 命令与 ClusterService；多个 scheduler 竞争任务级租约；节点服务为 `ato node serve`。独立 schema v1 由 `cluster init` 显式初始化，策略维护由全体任务静止时的 `cluster configure` 显式 CAS 更新。
- 原始 spec 要求完整固定 commit，节点冻结有效规范并复核；不实现 fetch。无仓库挂载需求，无跨节点迁移。
- 产物采用完整 binary patch + SHA-256 manifest，最大 4 MiB、按块读取；保留分页审阅和原 diff/trace 边界，另加 inbox/commands/list 分页及单独 human 验收。
- [部署模板](../examples/cluster/README.md) 包含两主控、共享 PostgreSQL、两节点和不同路径映射。所有测试代码和部署命令均待后续明确授权执行，未声明已通过运行验收。

## Runtime drain and handover

Cluster schema 5 adds explicitly migrated drain state and scheduler witnesses.
Use a configured maintenance principal with `ato cluster runtime-status`
and `ato cluster runtime-drain --mode drain --request-id KEY`. Existing
controller leases reconcile node journal and run identities during drain.
New dispatch waits. STOP and human reconciliation remain available. Treat
disconnected nodes, unknown effects, and mismatched protocol or process
identities as outstanding work. See [upgrade boundaries and procedures](runtime-reliability.md).
