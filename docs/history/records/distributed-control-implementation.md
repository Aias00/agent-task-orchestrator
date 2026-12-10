# 跨设备 worker 与分布式主控首版实现交付

Historical design or implementation record. The current execution contract is described in the [Observer execution policy](../../observer-execution-policy.md).

**Historical record.** The separate workflow commands, routes, tools and IDs shown here have been retired. Use the [current parent task contract](../../parent-child-tasks.md). Results below apply to the revisions recorded here.

后续实现：跨设备 workflow 已另行补充代码与隔离测试源码，见 [实现交付报告](cross-device-workflow-implementation.md)。该后续改造尚未运行测试；本文既有验证结果不覆盖它。

后续状态（2026-11-28）：已合并本地 main，完成联合版本的 225 项核心/服务测试、27 项 PostgreSQL 集群测试及实际 HTTP/stdio 检查，见[合并验证记录](combined-validation.md)。下文“未执行”描述原实现交付时状态；真实多设备/provider/生产部署仍未验证。

状态：2026-11-28，**代码、文档及合成测试代码已实现，待用户通知执行测试**。本报告中的“静态审查”指源码/调用链/SQL/协议审查，不代表 PostgreSQL、进程竞态、TLS、SDK、真实设备或 provider 已通过验证。本轮没有运行测试、构建、数据库初始化、部署、真实 provider；没有修改真实任务、凭据、白名单或现有服务。

目标来源：[已确认设计](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/distributed-control.md)。首版所有 worker、独立检查、单 reviewer 或联合 reviewer 均留在用户明确指定的同一执行节点。网络仅需可达的管理员配置 HTTP(S) 服务和可用 PostgreSQL；没有 Tailscale 依赖。

## 实现和验收映射

| 验收项 | 接线与实现文件 | 当前证据 / 后续验证 |
| --- | --- | --- |
| design-contract | 本文、`distributed-control.md`、`examples/cluster/` | 对照协议、状态归属、异常窗口、兼容/迁移/回滚静态审查；实际运维验证未执行 |
| cluster-control | `ato/cluster/store.py`、`scheduler.py`、`config.py` | 独立 PostgreSQL schema v1，事务幂等、任务租约/epoch、容量、持久命令与接管对账；并发/断连测试代码已写，未执行 |
| remote-execution | `ato/cluster/node.py`、`journal.py`、`transport.py`、`entrypoints.py`，`ato/executor.py` 的 `on_prepared` 钩子 | 节点 HTTP 服务、持久去重、实际派发前控制权复核、固定基线、原 runner、停止/恢复；未运行任何 provider |
| public-interfaces | `ato/cli.py`、`ato/cluster/service.py`、`ato/server/http.py`、`mcp.py`、`artifacts.py` | CLI/REST/MCP 共用集群 schema 和权限，跨入口任务/命令查询、证据与分块产物；SDK/HTTP 测试未执行 |
| delivery-evidence | `tests/test_cluster_contract.py`、`tests/cluster/`、`scripts/run_cluster_tests.py`、本文与部署模板 | 隔离测试代码及无密钥示例；不是执行日志，不宣称生产可用 |

入口调用链是 `CLI / REST / MCP → ClusterService → PostgreSQL`；多个独立 `Scheduler → NodeClient → NodeService → 原 executor / Store`。节点也直连 PostgreSQL 验证控制权。主控不启动远端 OS 进程，不需要挂载节点仓库，也不使用入口本机 SQLite 查找公共 task_id。

## 数据归属与协议 v1

独立命名空间 `ato_cluster`，一个数据库/schema 对应一个 cluster_id。`meta` 固定 schema 版本和策略摘要；`nodes` 保存注册容量、仓库别名、绑定、持久实例身份、能力及数据库时间心跳；`tasks` 保存公共 ID、目标节点、仓库别名、固定 commit、原始/冻结规范、规范摘要、显式 local_task_id、期望状态、租约、epoch、控制版本、容量预留和最近快照；`commands` 保存持久命令/执行编号及结果；`requests` 保存共享请求幂等回执。

执行节点本机继续使用原有 `ato.db`，另加 `v2/cluster-node/node-journal.db`（SQLite journal v1）。后者保存实例 ID、命令摘要、准备/派发记录、实际 run_id、旧 run_id、结果及本地控制版本。SQLite 及工作树不共享到网络盘。journal 与工作树必须一起持久保存。journal 同时固定 cluster_id/node_id，不能把同一 home 静默切到另一集群；每次节点准入/对账记录已验证的 epoch/控制版本，拒绝低于本机历史的回滚权威。

内部唯一端点为 `POST /node/v1/rpc`，Bearer 使用该节点独立通信凭据。请求结构：

```json
{
  "protocol": 1,
  "cluster_id": "example-cluster",
  "node_id": "worker-a",
  "operation": "apply",
  "arguments": {
    "task_id": "task-<32 hex>",
    "command_id": "command-<32 hex>",
    "owner_id": "controller-<32 hex>",
    "epoch": 1
  }
}
```

允许的内部操作为 `health`、`validate`、`reconcile`、`apply`、`evidence`。`apply` 不接受调用者携带的 spec、动作、文件路径、URL 或人类答案：只接受共享记录的命令 ID，节点从权威数据库取动作与参数。首次出现的高 epoch 不构成授权。响应带 `protocol/cluster_id/node_id` 及既有 `ok/data/error` envelope；节点身份、版本、内容类型、响应体上限都由客户端核对。禁止重定向和继承 HTTP proxy；HTTPS 验证服务器证书/hostname，可配置私有 CA。HTTP 必须在节点配置中显式 `allow_http`，不提供密码学服务器身份，应仅用于管理员保护的本机/可信隧道链路。

用户凭据、节点凭据与数据库凭据分开。已配置的集群主体可以读取、控制和维护任务，任务访问仍检查 `(node_id, repo_alias)` 配对及适用的所有者规则。集群的 `scopes` 可省略，旧配置中的 `read`、`control`、`maintain` 兼容保留。原来只有 `read` 的凭据也可以停止任务、清理符合条件的工作树以及暂停整个集群接单。人工答复、验收和执行状态裁定仍需显式配置 `human`。数据库服务账号及执行节点 OS 管理员属于可信基础设施，不把数据库直接开放给普通用户。节点专用 home 不用于普通本机任务；直接使用本机 CLI 改动集群任务属于带外管理员操作，不受集群配额协调，不能用于常规恢复。集群快照 next_step 使用集群提示，原 runner 的本机提示单独标作 node_next_step。worker 子进程不继承集群/入口凭据或 DSN 环境变量。

## 租约、fencing 与失败窗口

1. `claim` 在事务中使用 `FOR UPDATE SKIP LOCKED` 竞争一条任务；使用 `clock_timestamp()` 判断过期，并原子增加 epoch。不同任务可由不同主控同时处理。调度器每轮对账后释放租约；崩溃遗留租约在到期后可接管。续租要求 owner、epoch 相同且尚未到期，不能复活旧租约。
2. 共享幂等键是 `(cluster_id, principal, operation, request_id)`，摘要绑定调用参数（包括节点/仓库、完整原始 spec）。同键同参返回同一个初始回执；同键异参冲突。跨入口重放先查共享 journal，不重新解析 HEAD，不依赖节点在线。初始回执不是最终结果，最终结果查 `status.commands`。
3. submit 的任务、local_task_id、容量预留、命令/执行编号、初始回执在同一事务提交。resume 使用同一逻辑 task_id 和节点，分配新的执行 command_id/本地 run，不改原始 spec/授权；只可明确覆盖 timeout。若 STOP 发生在首次本地准备之前，恢复仍使用同一 local_task_id 和冻结规范，创建 kind=resume 的首次本地 run；已有孤立工作树的冲突不会被自动覆盖。节点行锁串行化容量增加；未知执行占着原预留，不能因超时/断网释放。所有新提交/恢复都要求新鲜节点心跳与数据库可用。
4. 节点先获取本机 task flock，再锁 PostgreSQL task 行，核对集群/节点/实例/仓库、当前 owner/epoch/数据库到期时间、持久命令和主体权限。它在本地 journal 同步落盘 reservation，再调用原 runner。`on_prepared` 在 run 创建后、实际 `Popen` 前再次查询同一事务中的当前有效租约/控制版本，再同步写入 run_id。不能只信传入的数字。
5. 正常派发期间 PostgreSQL 行锁保留到本机效果及回执落盘之后，因此并发接管/STOP 按数据库锁排序。数据库连接中途丢失时，OS 操作无法与 PostgreSQL 原子提交；本机 flock 仍把旧的已准入操作和后续 STOP 串行化。本机 reservation/receipt 使接管者只能恢复同一编号，不能重复 `Popen`。
6. **竞态边界明确**：租约是操作准入许可，不会在到期瞬间撤回已准入的 OS 操作。最终数据库复核与 `Popen` 之间仍存在不可消除的跨系统窗口；此处采取不重放、保留未知、串行 STOP 的保守策略，不宣称任意外部副作用 exactly-once。旧 RPC 若尚未准入则会被拒绝；已准入的运行允许在主控切换期间继续。
7. 节点对已记录结果重放原回执；对有本地 reservation 但没有结果的启动，只查询原本地 task/run。只有 run 已结算或 PID 出生标识证实仍在运行才能自动补齐确认。没有充分证据时返回 `REQUEST_UNRESOLVED`，不重发 worker prompt、不换设备、不另起执行编号。
8. 主控总是先 `reconcile` 原本地任务，再尝试持久命令。发送前退出由新主控发送原命令；节点已执行但确认丢失由节点 journal 补齐；节点已提交共享确认但响应丢失不会被主控覆写成未知。连接失败没有“任务已停”的含义。

数据库事务设连接/锁/语句/事务空闲上限；预备工作超过有效租约会在 `on_prepared` 关闭派发，并留下待停止/诊断的预备 run。轮询不需要本机 Observer 作为跨主机一致性机制。节点心跳线程只发布能力/就绪事实，不替用户回答、不自动重跑未知执行。

## 状态与停止/恢复

| 共享状态/记录 | 含义和允许动作 |
| --- | --- |
| `queued` / command `pending` | 意图已持久化；尚不能说远端运行已开始 |
| `dispatch_unknown` | RPC/效果确认未知；保留 ID、节点和容量，对账同一命令 |
| `reconciling` | 节点不可达或本地执行状态未证实；保留最近 snapshot/observed_at |
| `running`、`blocked`、`waiting_input`、`completed` | 来自节点 runner 最近观察；不是当前连通性证明，完整检查/审阅仍在 snapshot 与证据接口 |
| `stop_requested` + `desired=stop` | STOP 意图已持久化；直到节点确认与进程空闲事实分别成立才可说已停 |
| `stopped` + execution `idle/verified=true` | 原执行清理/未启动已得到节点确认，才可释放容量和考虑 resume |
| command `acknowledged` / `failed` | 节点命令效果已知；worker 成败仍看对应 run/snapshot |
| command `superseded` | 旧控制意图被 STOP 替换；不代表它从未执行，原本地 run 仍需查询/停止 |

STOP 在 task 行事务中提升 control_version、持久化 desired=stop，并取代尚未确认的 submit/resume/旧 STOP。节点优先执行 STOP。旧提交/恢复消息在节点查到 superseded 或版本不匹配时不能迟到启动。若已进入本机派发窗口，STOP 等待本机锁再按原 PID 出生标识清理进程组；请求确认与运行退出各自展示。恢复必须先有已知空闲快照，且没有未决命令或未答问题。无法确认清理仍保留原流程的 `CLEANUP_BLOCKED` 等原因。

人类问答通过持久 `answer` 命令转到原 `inbox.record_answer`，只允许 human 主体。单独的 `accept` 命令将明确人类验收绑定到当前完成产品/证据摘要；它不替代独立检查或审阅、不自动 resume。重复相同答复/验收可对账，冲突答复沿用原语义。

## 固定仓库与原 runner

集群 submit/validate 要求完整 40 或 64 位 Git commit；不接受 HEAD、分支名、外部 URL 或任意本机路径。节点在预配置本机仓库中验证对象存在且解析结果相同，然后复用 `normalize_inline_spec` 冻结完整规范（含 reviewer design_docs 的基线内容摘要）。共享记录存放节点产生的固定文档和摘要，执行前在同一映射重新核对。主控完全不解析节点路径。首版不 fetch，管理员提前同步可信仓库。

节点执行真实 `executor.submit_normalized/resume/request_stop`；原工作树隔离、worker sandbox 默认 workspace-write、独立检查、guardrails、只读 reviewer mutation tripwire、联合审阅成员与逐成员 timeout、PID-reuse-safe 清理均保留。本次在 submit/resume 增加默认不启用的 `on_prepared` 钩子，并允许内部首次本地准备记录为 resume run（处理派发前 STOP）；默认本机调用不改变参数要求、规范摘要或数据库格式。

能力发现调用原 `doctor_all(probe_versions=False)`，报告平台/架构、可找到的 agent、sandbox 限制；不把“找到可执行文件”说成 provider 验证成功。Claude/Cursor/Pi/AGY 的 macOS sandbox 限制继续生效；Linux 不降级权限伪装支持。

## 对外接口与产物

- 本机仍用 `ato run/status/...`、`ato serve`、`ato mcp --stdio` 和原参数。集群使用独立 `ato cluster ...`，节点用 `ato node serve`。集群 CLI 每个操作的参数由同一 manifest 生成，spec 参数是本地 JSON 文件，其内部 repo 是逻辑别名；`--node` 在 submit/validate 必填。CLI/stdio 的 principal 取管理员 `stdio_principal`。
- `ato cluster init` 显式初始化 schema v1；查询/服务启动不自动迁移 PostgreSQL。`serve`、`mcp`、`scheduler`、`node serve` 均已有实际启动路径，API 与 scheduler 是可分别监督的进程。依赖在 `.[cluster]`，普通单机无需 psycopg/MCP。
- 集群 REST/MCP 复用既有认证、Host/Origin、请求体、重复参数及幂等头边界，活动 schema 动态声明节点参数和新增工具。共同提供 repositories/nodes/validate/submit/list/status/diff/reviews/trace/stop/resume/inbox/answer/accept/artifact/artifact_read。
- `list` 默认扫描最多 100 条，并给出 next_cursor；权限过滤后的空页仍可能有 next_cursor，调用者应继续。`status.commands` 分页（默认 20）；snapshot 中保留原 run/check/review/pending/product/acceptance。`--check-history` 可请求节点新鲜检查历史，节点不可达时返回共享快照并标 remote_error、snapshot_source，observed_at 仍是共享观察时间。
- reviews 沿用逐组/成员/section 的原分页；trace 保持最多 200 events；diff 保持最多 200 files / 256 KiB 展示 patch；inbox 使用 cursor/limit。节点响应最多 8 MiB，超限返回明确错误，不静默称证据完整。
- `artifact` 仅导出已证实 idle 的工作树：持本机任务/工作树锁，用临时 Git index 产生包含 binary/untracked 的完整 `git diff --binary --full-index` patch，不修改用户 index、HEAD 或分支，不自动提交/合并/推送。超过 4 MiB 拒绝导出，不交付截断产物。沿用忽略文件及 `.codex/tasks`/shared_env_links 排除；不导出未跟踪的嵌套仓库内容或子模块工作目录。
- manifest 记录集群/本地 task、节点、别名、固定基线、源 commit、目标 Git tree、spec/product/fingerprint、run、排除项、验收及 patch 大小/SHA-256；artifact_id 是 canonical manifest SHA-256。当前导出指纹与历史记录产品不匹配时明确标记 recorded_product_matches=false，不把旧人工验收附到新内容上。`artifact_read` 每次返回最多 192 KiB base64、chunk_sha256、完整 manifest 和 next_offset，按任务和 64 位 hex ID 寻址，不能传文件路径/URL。

在可信仓库导入：先保存 manifest，按 offset 依次读取全部 chunk；核对 manifest 的 canonical JSON SHA-256、每个 chunk SHA-256、拼接 patch 长度和 SHA-256；检查 task/node/repo/base/spec 符合预期。canonical JSON 是 UTF-8，键排序，紧凑分隔符 `,`/`:`，非 ASCII 不转义，不允许 NaN。确认仓库具有同一 base_commit，在**新的干净工作树/分支**签出该 commit，再由用户显式执行 `git apply --index --binary <patch-file>`；空 patch 无需 apply。`git write-tree` 必须与 manifest.target_tree 相同。审查 diff 后自行决定提交，不覆盖主工作区。hash 提供传输/内容校验，信任来源仍依赖已认证的节点和管理员配置。

## 初始化、策略变更与回滚

首次 `cluster init` 是 schema 0→1；重复相同 cluster_id/版本/policy 的初始化幂等。版本不符报 `CLUSTER_SCHEMA_MISMATCH`，不同策略报 `BINDING_CHANGED`，不会抹掉历史。节点本机 journal 仅接受 v0/v1，SQLite 原 Store 的升级流程保持原状。本轮没有执行这些命令。

显式策略维护命令：

```sh
ato cluster configure --config /path/to/new-control.json \
  --expected-policy-sha256 <previous-policy-sha256> --confirm
```

仅在没有容量预留、有效任务租约或未决命令时允许；配置 CAS 必须匹配旧摘要。所有正常事务持共享 PostgreSQL 策略 advisory lock，维护事务取排他锁，避免旧策略事务跨越更新。可以轮换凭据/URL/grants、调整容量、添加新节点；不能删除已有节点/仓库历史或重绑定已固定仓库/实例。已绑定节点的仓库集合不在线扩展，需后续明确迁移。更新后心跳过期、旧策略入口失败关闭，按新配置重启节点和控制端；没有做隐式配置修改或真实凭据轮换。

建议先停止入口接纳新意图，正常停止/完成并对账活动任务，再停止 schedulers；备份 PostgreSQL 全部 cluster schema，以及每个节点同一时点的 SQLite/journal/worktree。恢复绝不能只回滚 PostgreSQL 的旧意图而丢失节点去重记录。恢复后先隔离新派发、核对原执行，再放行。数据库 HA 是外部责任，多主控不解决数据库单点。

代码回滚到单机版本：停止集群入口/scheduler/node 控制服务，先确认远端 worker 是否仍在运行（关服务不等于停止 worker）。保留共享表与所有节点本地证据，不自动删除/导入。旧单机 SQLite 任务照常使用原入口；集群公共 ID 不迁入旧本机 Store，也不得交给旧入口猜测解析。历史集群查询需要此版兼容读取器。恢复集群时必须使用相容 schema/协议与同一持久节点身份。

## 测试代码与未执行验证

已做只解析文本的 Python 3.12 AST、JSON/TOML 语法检查和 Git diff 空白审查；没有导入运行项目模块、生成 bytecode 或执行测试。源码审查重点包括入口调用链、SQL 锁序、实际 Popen 前复核、STOP 抢占、journal 断点、共享确认丢回复、权限、固定基线及产物哈希。

本轮仅编写，**下面全部未运行**：

| 测试代码 | 覆盖意图 |
| --- | --- |
| `tests/test_cluster_contract.py` | 无第三方驱动的配置/节点仓库授权、credential 分离、URL 限制、schema/CLI、journal 持久去重、本机互斥 |
| `tests/cluster/test_control.py` | 真实临时 PostgreSQL 的双主控竞争、epoch/续租、跨入口幂等和容量并发、发送前退出/丢回复/结果落库失败、节点重启去重、Popen 未知、STOP 与迟到 submit/resume、数据库断连、网络分区、权限/基线、指定设备/联合审阅桥接、策略维护 |
| `tests/cluster/test_evidence.py` | 完整 binary/untracked patch、分块摘要/篡改/越权/跨任务 ID、在第二个合成仓库导入及 tree 核对、人类问答/验收、MCP 成员 timeout |
| `tests/cluster/test_interfaces.py` | 同一共享库的两个 REST/MCP SDK 入口、发现 schema、幂等和状态/STOP、请求大小、节点协议身份及独立凭据 |
| 现有 `tests/` 和 `tests/server/` | 单机兼容、已有独立检查/审阅/清理回归；本轮未执行 |

以后得到通知后，原核心/服务套件入口仍为 `python3.12 scripts/run_tests.py --server`。新增 `python3.12 scripts/run_cluster_tests.py` 只会用本地 initdb/pg_ctl 在私有临时目录创建 Unix socket PostgreSQL 和临时 ATO_HOME/CODEX_HOME，拒绝任意已有 DSN，不自动安装依赖。节点 runner 派发用 synthetic fixture 捕获，不调用 provider。测试脚本本身也尚未执行。

这些代码不是多台真实设备/TLS/真实进程断电的通过证据。后续仍需执行 SQL/schema 与并发测试、完整单机回归、真实 HTTP/TLS/证书/重定向边界、断电/fsync/数据库故障切换与独立跨设备接管验证。真实 provider 验证和部署须另有明确授权。

## 已知首版限制

- 指定节点、整任务同机；无自动负载分配、工作树跨设备迁移或 reviewer 跨设备拆分。
- 不 fetch；不自动创建 PostgreSQL、服务账号、HA、证书、网络或服务监督。Windows 节点不支持现有 POSIX flock/process-group 模型。
- 本机进程启动与数据库提交不能原子化；少数崩溃窗口保守停在 unknown，需原节点显式 STOP/人工诊断。journal 丢失、克隆实例或仓库重绑定拒绝自动接管。
- 数据库不可用时已有 worker 可继续，远端新控制操作（含 STOP）不能验证，需恢复数据库或由操作员本地处置。
- artifact 最大 4 MiB，只支持现存 idle 工作树；不含 submodule 工作目录、ignored untracked 内容和排除目录。保留导出文件，不自动 GC；需要管理员制定保留策略。未提供自动合并/推送。
- 集群没有把已有本机任务自动注册进共享库，也不唤醒原生 Codex/AGY 会话；从集群入口提交的任务按 API-origin 运行，Q&A 从集群 inbox 读取。
- 策略更新要求全体任务静止；不提供不停机重绑定节点目录或滚动 schema 升级。schema v1 后续迁移必须新增显式步骤。
- 实现尚未经过运行验证，不能称已通过完整验收或可用于生产。
