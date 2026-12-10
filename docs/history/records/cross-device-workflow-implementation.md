# 跨设备 workflow 实现交付

Historical design or implementation record. The current execution contract is described in the [Observer execution policy](../../observer-execution-policy.md).

**Historical record.** The separate workflow commands, routes, tools and IDs shown here have been retired. Use the [current parent task contract](../../parent-child-tasks.md). Results below apply to the revisions recorded here.

## 合并当前 main 的兼容调整（2026-11-28）

与 main 的 workflow 控制修复（915a6ab）及运行时重构（bfbc1ff）合并时，保留本机有限启动重试、控制事务、停止轮询和状态增量保存。PostgreSQL store 接入 `serialized` 保存参数及停止查询；远端 resume/accept 使用共享数据库中的 epoch 校验与原子状态提交，不进入本机 SQLite 控制事务。节点镜像同步当前 SQLite v2 的 status 与 child membership 索引，daemon 的轻量候选查询包含镜像标记，继续禁止本机调度镜像。保留远端 integrate/input-tree 钩子、容量不足等待和网络未知占位。

补充并发 STOP 与恢复计划竞争、镜像索引/调度标记的回归源码，未执行测试。以下原实现报告中的“单机 SQLite schema 不改”指相对于任务基线；合并后的 main 沿用已有 SQLite v2 journal。此次仅合并源码，未迁移数据库或部署服务。

2026-11-28，基线 `ccb4ab925fa40eb353093369aa2c0bef8534c673`。本报告是代码、测试源码和静态审查交付，**没有运行单测、集成、冒烟、测试构建、服务或真实 provider，没有部署或修改生产数据库**。双机实际执行、SQL 运行语义、传输和故障恢复仍待通知验证；不能把下述实现描述当成测试通过或生产验收。

设计见 [cross-device-workflow.md](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/cross-device-workflow.md)。本机注册由主控独立负责，本任务未读取节点私密配置、执行 SSH、改路由、凭据或白名单，未合并 main、push 或发版。

## 已接通的链路

`CLI / REST / MCP → ClusterService → PostgreSQL workflow / command / capacity → WorkflowScheduler → RemoteBackend → 已认证 NodeService → 本机单 worker executor / workflow runner → Git bundle → 下游输入集成 → 显式集成节点 → 显式最终验收节点`。

| 范围 | 代码与行为 |
| --- | --- |
| 冻结规范 | `ato/cluster/workflow_spec.py`：逐节点规范化，固定完整初始 commit，白名单 repo alias，每节点 `node_id`，必填 `integration_node_id` / `final_node_id`，冻结实际 root/key、能力、父授权与 timeout。主控不解析节点文件路径，不选择任意 URL、不回落本机 |
| 共享编排 | `workflow_store.py`：PostgreSQL workflow 状态、稳定 UUID5 子 task 身份、generation、lease/fence、STOP epoch、容量槽、幂等控制命令。节点行按 ID 排序锁定，随后 workflow 行；旧单任务和 workflow 共用 capacity 统计 |
| 调度和恢复 | `workflow_scheduler.py`、`workflow_backend.py`：原 DAG 状态机接远端 backend；已提交的准备/派发意图按原身份对账；控制恢复核对冻结 epoch/generation，避免重复重建；命令和执行状态分别展示 |
| 节点执行 | `workflow_node.py`：节点逐次验证共享权威、owner grant、目标 binding 和 fence；复用 `NodeJournal.record_fence`、本机 task flock、`LocalBackend`、原 executor、原 runner 的持久一次启动门。worker 环境剥离 DSN/入口凭据 |
| 精确传输 | `workflow_products.py`：完整 Git bundle，保留共同祖先；绑定 workflow/spec/task/run/generation/product/input hash，受限分块、checksum、隔离 bare quarantine、closure/tree/parents/fsck 校验，再发布专用 ref |
| 最终验收 | 显式集成节点独立工作树；可在另一个节点做最终验收。最终 checkout 使用集成 commit，checks/review/guardrails 的 diff base 为父初始 commit；最终 runner 不调用生成 provider。最终 tree 不等于输入 tree 会失效 |
| 控制入口 | cluster CLI 分组和旧下划线命令别名、动态 REST/OpenAPI、官方 MCP registry 共用 manifest，均有实际 service 分支；新增 workflow human answer；状态命令分页、单节点证据及联合审阅分页 |
| 迁移 | `ClusterStore.migrate()` / `ato cluster migrate --confirm`：显式 schema v1→v2；正常 ready、serve、scheduler、node 不迁移。单机 SQLite schema 不改 |

原本机 Engine 仅增加存储注入、输入集成与 tree 查询钩子，以及网络不确定状态保留；默认仍走本机 SQLite/backend。集群运行时不持有主控本机 task Store。节点的本机 workflow 镜像只供 runner 读取启动和停止信息以及 child membership；本机 lease/daemon 明确拒绝调度镜像。它不是分布式锁，也不会把其他节点任务派发到本机。

## 状态、并发与故障边界

- DAG 所有节点均必需；依赖只有 `passed` 的精确 artifact 才能进入输入。`completed` 文本不足以通过：节点检查 settled run/outcome、当前 fingerprint、全部 command receipts/hash、review 配置/回执、未决问题及清理状态。
- 全局 `max_parallel` 是每个 workflow 的 DAG 并发限额；每个物理节点的 `capacity` 跨所有 workflow 与旧单任务共享。最终阶段保守预留集成和最终验收两个节点的槽（同机时只有一个）。未知执行不因 lease、heartbeat 或 RPC 超时释放槽。已持久确认结算并释放过槽的产物后来暂时不可读，不会凭空重新占用节点执行槽；它仍不能作为当前已通过依赖派发。重建/失效保留已有活动槽，已结算后代不会凭空占新执行槽。
- workflow lease 使用数据库时间，期限为 `max(120, cluster.lease_seconds)`，每个远端操作及调度读对账前续租。每个有副作用的 RPC 在节点持 task 本机锁、数据库父行锁并重新验证 owner/fence/epoch；实际 Popen 前再验证。租约过期不能撤销已经准入的 OS 效果，旧 RPC 尚未准入则拒绝。未确认返回不会创建替代 task/run。
- SQLite task、镜像、一次启动标记和 PostgreSQL 不存在跨系统原子提交。run 创建后丢回执复用 active run；runner 的 `workflow-started` 排他文件和锁阻止重复 provider。标记已存在但无法证实活进程时保留 unknown，须明确 STOP/清理后恢复，不能换新 run 绕过。
- STOP 先在 PostgreSQL 独立事务持久化并增加 epoch，再异步传播。清理未确认时仍为 stopping/unknown；节点不在线时不能声称已停止。原 PID 出生身份与进程组清理保留。
- 普通 resume 沿冻结契约恢复，不能覆盖子 timeout。显式选择已通过/失效节点重建自身、后代和最终节点；旧 run/工作树/ref/manifest 留在 history，验收先作废。上限仍为每节点 16 次 generation 变化。
- 控制命令 pending→executing→acknowledged/failed/unknown。控制器丢失时恢复同一命令：resume 按原 epoch/generation 识别已保存重建或已清除 STOP，不再次增加 generation；accept/answer/resolve 按原产物/问题/提交对账。新的 STOP 可取代未决 resume。acknowledged 只表示控制意图处理，实际 worker/清理结果需看节点状态。
- 数据库不可用时已有本机 worker 可继续，新的派发/远端控制关闭。无自动跨节点迁移、无自动降级数据库、无分布式共享文件系统假设。网络仅需已配置的认证 HTTP(S)，Tailscale 不是依赖。

## 产物和输入边界

单 bundle 最大 **32 MiB**，每块 **192 KiB**；新增 commit closure 最多 4096 个，新增对象声明大小合计最多 128 MiB。源导出通过有期限的管道限制读取量；接收按 offset 幂等追加，重复块必须相同，缺块不能发布。manifest 是 canonical JSON SHA-256；每块和完整 bundle 各自核对 hash。

bundle 以初始 base 为排除边界，保留其后的实际 commits、merge parents、trees 和 blobs；导入前要求所有 prerequisite 都是本机初始 base 的祖先。quarantine 仅使用白名单本机仓库对象作为 alternates；核对目标 tree、直接 parents、完整新增 commit 集合、base ancestry，再 `git fsck --strict`。只从这个受控本机 quarantine fetch 精确已验证 ref，引用发布原子化；Git 对象写入先于 ref，崩溃遗留未引用对象不能冒充可消费产品。

源 bundle 必须等于 PostgreSQL 当前已通过依赖 artifact 中登记的 bundle；不得指定任意 repo、文件路径、URL、manifest、refspec 或另一个任务的 artifact。下游启动还会复核所有依赖与冻结输入一致。final 的集成 bundle 只允许作为该 workflow 的最终输入。旧 generation、撤销验收、未完整导入或损坏对象拒绝派发。

下游和最终集成仍用 ancestry-preserving Git merge，最大 heads 去重，处理 diamond 的共同祖先。冲突保留工作树和双方 commit；resolve 验证干净工作树、无 MERGE_HEAD、指定 HEAD 包含父初始 base 和冲突双方。resolve 不等于验收，后续 checks/review/manual 仍必须通过。

内容规模超限会失败关闭，不截断后继续。没有 artifact/history GC；须给 PostgreSQL、节点 bundle/cache、worktrees 和 Git objects 配置磁盘空间/配额。Git 操作的 OS 资源隔离与恶意 Git pack 压缩炸弹资格测试尚未执行；输入来自受信任的认证节点，普通用户不能上传任意 bundle。

## 接口与权限

CLI：`ato cluster workflow validate|submit|list|status|evidence|stop|resume|resolve|accept|answer`。同样保留 `ato cluster workflow_submit` 等 manifest 原名。每次使用显式 `--config`，身份来自管理员配置的 stdio principal；不从当前 Codex 会话推断权限。

| 操作 | REST | MCP | scope |
| --- | --- | --- | --- |
| validate / submit / list | `/api/v1/workflows/validate`、`/api/v1/workflows` | `ato_workflow_validate/submit/list` | control / control / read |
| status | GET `/api/v1/workflows/{workflow_id}` | `ato_workflow_status` | read |
| evidence | GET `/api/v1/workflows/{workflow_id}/nodes/{node_id}/evidence` | `ato_workflow_evidence` | read |
| stop / resume / resolve | POST `/api/v1/workflows/{workflow_id}/{operation}` | `ato_workflow_stop/resume/resolve` | control |
| accept | POST `/api/v1/workflows/{workflow_id}/accept` | `ato_workflow_accept` | human |
| answer | POST `/api/v1/workflows/{workflow_id}/nodes/{node_id}/questions/{question_id}/answer` | `ato_workflow_answer` | human |

写入需要 REST `Idempotency-Key` / MCP、CLI `request_id`。submit 及控制返回异步 receipt，REST 202；status.commands 用 `command_cursor/command_limit` 分页读取执行结果。相同 key/参数返回原 receipt，参数变化冲突。不可把 receipt 当 worker 已启动或已验收。

workflow owner 必须一致；单独 human 主体可在拥有 workflow **全部节点与 alias 配对 grant** 时读取并处理。read/control 不能替 human；只有 repo grant 不能冒充 owner。普通 cluster task API 不识别 workflow child，节点本机普通变更入口受 mirror membership 限制。

`evidence --section manifest` 提供 `input_sha256`、物理 execution/integration node、generation、run、artifact 与冲突工作树；`integration_worktree_relative_to_ato_home` 给出相对于所选集成节点专用 ATO_HOME 的路径，可在绝对路径脱敏时定位工作树。不要对可能已脱敏的 manifest 重新计算作为验收输入。manual accept 必填 `product_id`、`run_id`、`generation`、`input_sha256` 和明确 evidence，执行时再检查当前输入与 run。human receipt 保存 actor、product/run 和 evidence hash；旧 run 同树也不能承接旧验收。问题从 execution.pending 读取，再使用 workflow answer，不自动答复、批准或恢复。

## 升级、最小权限与回滚

以下都是**供主控后续显式部署的说明，本轮未执行**：

1. 停止入口接纳新任务；用当前版本 STOP/完成所有旧任务并确认 idle/verified，不能用“服务已停”替代 worker 退出证据。停止所有 schedulers、控制服务和节点服务，保留运行证据。备份完整 PostgreSQL schema 和每节点同一时点的 SQLite/journal/runtime/worktrees/Git refs。
2. 在所有控制端和节点安装一致的新代码及 `.[cluster]` 依赖。准备好两个节点同名 repo alias、相同完整初始 commit、独立持久 ATO_HOME/CODEX_HOME、现有认证/证书和必要 adapter；本机注册由主控处理。本任务不提供真实配置/凭据，也不自动修改白名单。
3. 用 schema owner 的维护配置显式执行 `ato cluster migrate --config /path/to/admin.json --confirm`。事务持维护排他锁，核对 cluster/policy、v1/v2 版本与旧任务空闲；创建 workflows/workflow_slots/workflow_commands 并更新 meta.version=2。新空库仍使用显式 `cluster init`。普通服务启动发现版本不匹配即拒绝，不自动升级。
4. 给运行角色授予新表权限，再按节点→控制服务→scheduler 顺序启动。至少一个 `ato cluster scheduler` 必须长期运行；REST/MCP 只受理/读取，不假装自己有后台 scheduler。迁移后单任务 API/身份不变，本机 workflow 不需要 PostgreSQL。
5. 重连 MCP 并重新发现 schema。能力发现只说明 adapter 可找到及宿主限制，不代表真实 provider、双机网络或业务验收已通过。

服务账户属于受信任基础设施；普通 API 用户不获得数据库凭据。可采用如下职责分离，不给 runtime `CREATE/DROP/ALTER`、超级用户或 schema owner：

| 角色 | 必要权限（schema `ato_cluster`） |
| --- | --- |
| 维护 owner | 显式 init/migrate/configure、备份和授权；运行时不使用此账号 |
| controller + scheduler | schema USAGE；meta SELECT；nodes SELECT/UPDATE（容量行锁）；tasks、commands、requests、workflows、workflow_commands SELECT/INSERT/UPDATE；workflow_slots SELECT/INSERT/DELETE；commands_seq、workflow_commands_seq 的 USAGE/SELECT |
| node | schema USAGE；meta/workflows/workflow_slots/workflow_commands SELECT；nodes SELECT/UPDATE；tasks/commands SELECT/UPDATE。独立本机目录写权限，不能给 worker 继承 DB/节点凭据 |

PostgreSQL `SELECT ... FOR UPDATE` 也需要对应表 UPDATE 权限，因此 node 还需 **workflows UPDATE** 以取得 fencing 行锁；代码不让 node 修改 workflow 状态。若需要数据库层强制每节点行隔离/仅锁不写，可在后续引入安全定义函数或独立 DB role/RLS，本版依赖受信任节点服务和应用权限检查，不声称已实现 RLS。

回滚不能把 meta.version 手动改回 1 后让旧主控忽略 workflow 容量。先用新版停止并对账全部 workflow/旧任务，暂停所有入口、scheduler/node，保留一致备份和去重标记；旧二进制不支持 schema v2。回退应恢复完整的停机前 v1 数据与对应节点证据，且保证不会重放已启动的 provider；若无法证明一致性，保留新版只读证据并暂停新派发。无自动 downgrade、破坏性清表或自动滚动混跑支持。

## 双机示例及待通知命令

`examples/cluster/workflow-two-devices.json`（当时路径） 使用 `repo=agent-task-orchestrator`，固定基线 ccb4ab9 的完整 commit：alpha 在 `aiass-mac-mini`，beta 在 `macbook-pro-m4`，gamma 在 mini，join 在 M4；alpha→beta/gamma→join 是跨机 diamond。集成在 mini、最终检查/审阅在 M4。父检查 timeout=120，子 worker=900，join reviewer=300，父 reviewer=600；父额外需要 human。示例中的检查与 provider 只有获得后续运行通知才执行，JSON 文件自身不授予本次运行权限。

```sh
# 待通知、完成部署后才运行；配置路径由主控提供。
ato cluster workflow validate --config /path/to/control.json --repo agent-task-orchestrator --spec examples/cluster/workflow-two-devices.json
ato cluster workflow submit --config /path/to/control.json --repo agent-task-orchestrator --spec examples/cluster/workflow-two-devices.json --request-id two-device-diamond-v1
ato cluster workflow status --config /path/to/control.json --workflow-id WORKFLOW_ID --command-limit 20
ato cluster workflow evidence --config /path/to/control.json --workflow-id WORKFLOW_ID --node-id __final__ --section manifest
ato cluster workflow evidence --config /path/to/control.json --workflow-id WORKFLOW_ID --node-id __final__ --section reviews --review-section groups --limit 20
ato cluster workflow stop --config /path/to/control.json --workflow-id WORKFLOW_ID --request-id stop-v1
ato cluster workflow resume --config /path/to/control.json --workflow-id WORKFLOW_ID --node-id alpha --request-id rebuild-alpha-v1
# 在 evidence 指示的集成节点工作树完成明确的人工冲突提交后：
ato cluster workflow resolve --config /path/to/control.json --workflow-id WORKFLOW_ID --node-id join --commit FULL_COMMIT --request-id resolve-v1
# 从当前 manifest 读取下面四个精确字段；human 配置独立于 control。
ato cluster workflow accept --config /path/to/human.json --workflow-id WORKFLOW_ID --node-id __final__ --product-id PRODUCT_ID --run-id RUN_ID --generation 0 --input-sha256 INPUT_SHA256 --evidence '实际人工验收记录' --request-id acceptance-v1
ato cluster workflow answer --config /path/to/human.json --workflow-id WORKFLOW_ID --node-id alpha --question-id REQUEST_ID --answer '用户实际答复' --request-id answer-v1
```

待用户通知后，先运行隔离回归（不得用生产 DSN）：

```sh
python3.12 scripts/run_tests.py --server
python3.12 scripts/run_cluster_tests.py
```

cluster launcher 只接受其自身临时 PostgreSQL Unix socket/marker；fixture 使用临时 ATO_HOME/CODEX_HOME、两份合成 Git clone、内存 transport 和 synthetic worker/reviewer。真实双机/TLS、重启/断电/数据库 HA、真实 provider、负载与长时磁盘压力仍需另行授权和现场验证。

## 静态审查与未执行测试源码

`tests/cluster/test_cross_device_workflow.py` 新增纵向用例：两节点同时准入/global/node capacity、join 内容、diamond 共同祖先、固定 commit/timeout/授权负控、跨 owner/repo/node 隔离、提交重放、两主控竞争/旧 fence、启动丢回执和同 run 一次执行、unknown 占位、STOP/迟到请求、generation 历史及验收失效、manual、伪 completed、坏块/tree/不完整导入、旧 generation bundle、控制崩溃对账、停止后的 human 答复、精确 run 的公开 human 验收、跨父 workflow 容量竞争、镜像拒绝本机调度、冲突 resolve、最终检查/审阅修改拒绝、父完整 review diff 和显式迁移。`test_cluster_contract.py` 增加 CLI/schema 兼容约束；`tests/cluster/test_interfaces.py` 更新实际已接通的发现能力与无本机回落断言。**这些用例全部未执行。**

静态核对路径：

- schema→CLI 参数→ClusterService 分支→PostgreSQL enqueue→WorkflowScheduler 控制 dispatch→NodeService 协议分支均可逐项追踪；没有只注册工具而缺 service 分支。
- remote backend 不构造主控本机 Store、不执行主控 Git；Git 位于配置 node 的 workflow_node/products。正常 `serve/health/scheduler/node` 没有调用 migrate。
- PostgreSQL save 锁序为 nodes→workflow，node RPC 为本机 task lock→workflow；node `_binding` 不持节点 UPDATE 行锁，避免反向锁序。STOP 不持 node capacity 锁。进程锁只限同机 task。
- 所有 remote provider 路径最终经过 LocalBackend 的稳定 run 和 runner 排他标记；final 用原无生成 worker 的检查路径。网络错误/未知回执保留状态和槽。
- 依赖只接受数据库登记的 passed artifact；导入未发布的 ref 不会进入 integrate；final artifact tree 与完整输入 tree 比较。manual 验收含 run/generation/input 前置条件。
- 本机操作 schema 不增加 node 字段；旧集群单任务与新 workflow 仅共享节点容量统计；节点本机镜像被本机 lease/driver 拒绝调度。

本轮允许的证据仅为 Python AST、JSON、TOML 文本解析，以及 `git diff --check` 和人工源码审查。最终静态记录：90 个 Python 源码/测试文件 AST、8 个示例 JSON 和 1 个 TOML 解析成功；新增跨设备测试文件定义 31 个测试方法，均未执行；`git diff --check` 无空白错误。提交信息以本任务 Git 提交为准。没有模块导入、bytecode 编译、测试运行或服务启动；不存在可引用的本轮行为测试通过记录。
