# 单控制面隔离验收记录

本页按[冻结验收矩阵](single-control-plane.md#冻结验收矩阵)记录候选代码的验证范围。只在临时目录、合成历史和回环节点上执行。生产迁移、合并、发布、部署与 A10 分别登记。

## 复现条件与命令

从待验收检出的根目录运行。准备仓库要求的 Go、Git、Node 与离线依赖缓存。测试使用独立的 HOME、ATO_HOME、Git 仓库、执行日志、临时工作树和合成账号。保留运行器提供的缓存与临时目录。离线 Worker 和 Reviewer 只产生夹具文件及反馈。调度、启动门禁、宿主命令、验收、租约、Git 集成、节点日志和回环 RPC 都走实际执行路径。

```sh
sh scripts/check_core_dependencies.sh
node scripts/check_tracked_artifacts.mjs
node scripts/check_doc_links.mjs
ATO_INTEGRATION_POSTGRES=0 sh scripts/run_go_tests.sh -v -run '^TestSingleControlRehearsal$' -- ./internal/testkit/integrationtests
```

完整矩阵由具备本机 IPC 能力的独立执行宿主运行。把匹配的 `initdb`、`pg_ctl`、`pg_dump`、`pg_restore` 加入 PATH。测试启动临时 PostgreSQL，使用私有 Unix socket，关闭 TCP，并为迁移副本使用独立库名。每轮保存命令、候选提交、执行平台、存储类型、完整退出码和详细输出。检查 `empty-desktop`、`legacy-desktop`、`sqlite`、`postgres` 及各自的子项，出现 FAIL、SKIP 或缺少预期分支时继续核查。

```sh
ATO_INTEGRATION_POSTGRES=1 sh scripts/run_go_tests.sh -v -run '^TestSingleControlRehearsal$' -- ./internal/testkit/integrationtests
```

[主演练](../../internal/testkit/integrationtests/single_control_rehearsal_test.go)逐行读取控制库任务。对每次独立接单检查一条已确认的提交命令，用节点实例、控制代次和命令版本定位执行日志，再核对任务、运行、实际子进程、宿主检查退出码和回执。对照看板、CLI、REST 和 MCP 返回的同一组 ID。

两种部署的放置条件各自复现。

- `empty-desktop` 的首条 `run` 在空目录自动登记进程内节点。登记 `west` 后，在两端在线时用工作台省略执行节点接单。随后另测远端断连时 CLI 的默认放置。
- `sqlite/two-sites`、`postgres/two-sites` 使用独立控制端。每种存储在同一库中先登记 `local`，首单结算后才登记 `west`。两端都走带节点凭据的 TLS RPC，`local` 是其中一个授权端点。省略节点的普通 POST 返回 `USAGE`，紧接着查控制库为零行。首单、断连时的新单和两端人工决定任务均用配置里的 `stdio_principal` 经 CLI 提交。REST 用相同账号、节点、规范和请求键重放普通单。待办按具体任务读取，跨节点待办通过聚合入口核对。

在隔离目录重现独立控制端的普通单时，将 `demo` 换成已授权别名，把示例规范的 `base_ref` 固定到两端可读取的同一完整提交。先按[独立控制端部署步骤](../sqlite-controller.md#separately-configured-host)配置账号和节点清单。下面两份规范和请求键各自独立，重放时沿用原参数及请求键。

```sh
ato run --config controller.json --node local --repo @demo --spec first.json --request-id rehearsal-first
ato run --config controller.json --node west --repo @demo --spec second.json --request-id rehearsal-west
ato list --config controller.json
ato status TASK_ID --config controller.json
```

## 生产调用点

普通 CLI 通过 [Bootstrap](../../internal/transport/host/bootstrap.go) 打开当前安装，[OpenLocalController](../../internal/transport/host/embedded.go) 绑定本机和入站节点。独立配置的控制主机通过 [NewClusterGateway](../../internal/transport/host/cluster_gateway.go) 暴露同一组操作。测试把真实网关接到 [HTTP 服务](../../internal/transport/http/server.go)，让 REST、MCP 和工作台共享授权。任务从 [Submit](../../internal/controlplane/cluster/service.go) 进入控制库，由[调度器](../../internal/controlplane/cluster/scheduler.go)持租约投递，执行节点写入命令日志。迁移走 [ControlMigration](../../internal/transport/host/control_migration.go)。

## 逐项核验

以下位置均为 `TestSingleControlRehearsal` 的子项。用 `-v` 输出中的任务 ID 连接各行。日志中的 `receipt` 在执行行表示宿主检查凭据，在人工决定行表示业务回执。每次演练使用新 ID，跨次比较以绑定关系和断言结果为准。

| 项目 | 操作及观察位置 | 本次隔离结果 |
| --- | --- | --- |
| A1 | `empty-desktop` 在空 HOME 通过 `run --foreground` 启动并重开宿主。查节点清单和首条 `task=… node=local`，比对启动回包、检查执行和重启后的 `status`。 | SQLite 自动登记一个本机实例，重启后任务、运行、检查凭据相符。 |
| A2 | 同一子项通过 `nodes configure --file` 登记 `west`，重开原控制文件并接收心跳。用普通 `run --node west` 派单，核对原任务与新增任务。 | 本机实例和原回执保留。控制库两行，默认工作台同一会话返回两张对应卡片。 |
| A3 | `empty-desktop`、`two-sites` 核对 `task/instance/command/epoch/run/receipt`。重放请求，拒绝旧租约结算，核对控制命令和节点日志。两端 `decisions-*` 检查成员和最终产物。 | 本机和回环任务各有一条业务记录、一个提交命令和一次已认领执行。节点旧请求台账的 submit 计数为零。西侧成员经本机集成，最终验收绑定当前产物。 |
| A4 | 独立控制端用同一账号检查 `list`、单条分页、详情和检查回执。桌面撤权窗口用同一账号的 `status TASK_ID --config FILE`、REST、MCP 和原工作台会话重查。 | 任务、放置、运行及宿主回执一致。撤权后 REST、MCP 列表和看板只保留本机行，四个入口均拒绝远端详情并保留本机证据。桌面无配置 CLI 使用主机操作者身份。 |
| A5 | 登录 `/workbench/board/`，用同一 Cookie 筛选 `west` 并刷新深链。桌面两个节点在线、权限齐全时，经同一会话 `POST /workbench/api/v1/board/tasks`，只传仓库别名和规范，再清除筛选。 | 筛选后的默认提交在 `local` 完成。控制库、节点日志、运行和宿主回执与工作台一致。工作流详情返回父、子及最终运行。检查覆盖发布包及会话 API，浏览器操作由 A10 留证。 |
| A6 | 从测试进程和子进程环境移除来源变量，使用空配置目录和未包含 `task_sources` 的账号重复上述操作。 | 使用裸 ID 读取和控制。默认看板返回原生标识。部署配置只包含本部署的授权节点。 |
| A7 | `decisions-local`、`decisions-west` 分别进行输入、退修、恢复、复验、人工验收。查 `human task` 和 `accepted` 行。[决定与通知](../../internal/testkit/integrationtests/single_control_decisions_test.go) | 人工答复、投递去重、失效决定与原产物绑定均受检。CLI 和同一会话回读的发生实例、运行、操作者和回执一致。 |
| A8 | `two-sites` 中让 `west` 的 TLS RPC 在执行中返回 HTTP 503，检查 REST 的 `cluster_snapshot` 和执行核验状态。显式提交到仍在线的 `local`，拿到宿主检查回执后才恢复 `west`。 | 重连后再查两端的命令、运行和检查。新单保留断连期间取得的回执，原远程单只有一次启动。桌面另核对显式指定离线节点时提交失败。 |
| A9 | `legacy-desktop` 与每个后端的 `history` 使用[历史夹具](../../internal/testkit/integrationtests/single_control_migration_test.go)，离线核账、取消重试、验证、回退并注入冲突。查 `desktop source=` 和 `controller source=` 两行。 | 桌面 10 项映射，5 条普通任务，4 条工作流记录。SQLite 控制端的两项映射归属同一任务。两类样本验证成功，停写回退门禁通过。注入冲突后回退被拒。PG 结果待宿主。 |

## 实际结果和证据位置

本轮在 macOS 隔离工作树中运行 `ATO_INTEGRATION_POSTGRES=0 sh scripts/run_go_tests.sh -v -run '^TestSingleControl(Rehearsal|Decisions|Workbench)$' -- ./internal/testkit/integrationtests`，退出码 0。三个顶层用例和所有选中子项均通过。主演练用时 68.61s。以下是同轮详细输出中的合成样本。宿主重跑时，以该轮日志的 ID、检查回执和命令代次核对。临时目录由测试清理。

| 子项 | 任务 ID | 运行 ID | 宿主检查 receipt_id 前 12 位 |
| --- | --- | --- | --- |
| `empty-desktop` 本机 | `task-6232179aa96f4663a5233daab7966dbe` | `run-ea867db2b8e14667854cea02a38d8f2e` | `022a9ac40f5c` |
| 同库 `west` | `task-0f15bb57baed4bc5b3234564bad00f56` | `run-432a48c77d714631a17d8ec5e091839e` | `8cd61e86a162` |
| 原会话筛选后提交 | `task-64c4c362deca43019c1663c4f1038924` | `run-75e6acf69ec94045ba5495b7cee6ea66` | `ad94b8b30fb1` |
| 独立控制端，`west` 断连时的 `local` | `task-7a28fbb4c5f94867864ed781305e6bea` | `run-e25413cf8e10439ead7dd7df5d167918` | `58cd7fd2e250` |
| 同一独立控制端，恢复后的 `west` | `task-010754406fa14b11843f6d119114bc96` | `run-f2292dff73a342b8871c59c337fae554` | `88ee7097d188` |

本轮 `decisions-local` 的人工决定绑定 `task-696152a1e3f949e282cd72a024e8102f`。`decisions-west` 的远程成员为 `task-b9e229ebd08b5e7b8564406d1f86671c`，父任务为 `task-1391f5fb610c46f08255012e0c6de490`，验收绑定的产物为 `product-0546a0d5acbf2e42c7184e1a5593b2ef730d491e1e54563ebd2b236eefcb9de5`。SQLite 控制端记录 `state=verified rollback=rollback_ready`，旧桌面记录 `retry=verified rollback=rollback_ready`。

macOS 沙箱的 `darwin-pg-ipc` 预检报告系统拒绝 PostgreSQL 所需的共享内存，尚无本轮临时 PostgreSQL 通过记录。执行宿主必须提供对应的 `postgres/two-sites`、两端决定、`postgres/history` 以及顶层用例回执。

## 桌面兼容性验证

全新内嵌安装和原有安装都支持受信本机 CLI 对本机独立 Git 任务执行接续、排队和精确重试。前驱与新任务须在同一仓库和本机执行实例。原有队列仍由原调度器处理，清点步骤见[离线迁移手册](single-control-migration.md)。

- `TestSuccessorDetachedCLI` 验证接续预览、提交、回执查询和重复提交。
- `TestEmbeddedLocalLinks` 验证 `--retry-from-*` 的运行及提交证据、双向关联、请求重放和冲突。
- `TestEmbeddedQueueRestart` 和 `TestEmbeddedQueueResume` 验证 `--after` 的等待原因、同仓顺序、取消、手动恢复和调度器重启。等待期间不占执行槽位。
- `TestSingleControlRehearsal/empty-desktop` 验证 `list --config` 使用指定账号，撤权后不再列出受限任务。带 `cluster_id` 的配置仍选择对应控制端。

这些用例使用隔离环境。实机切换和历史数据迁移仍需分别核验。

## 历史、发布和回退

现有安装继续按原绑定打开。切换前按[离线迁移手册](single-control-migration.md)从一致副本建立独立候选，记录源摘要、映射、阻塞项、运行和命令收据。审核原库及节点日志的归属，核对历史链接、人员授权、待办和产物摘要。保持两端停写，通过回退门禁后才能恢复原绑定。任一方已有新写入，先保留两端的差异和执行证据，逐项核账后再由维护人确定恢复点。

旧的 `cluster` 命令和部署的 `--config` 继续使用指定控制库。带来源的旧地址依赖历史映射和现行授权。跨独立部署查询的兼容配置与本次扩容各有用途。[兼容边界](../unified-sources.md) · [节点接入与故障恢复](../sqlite-controller.md)

## A10 主控实机复验，待授权和实机核验

1. 主控获得明确的维护、派单和数据范围授权后，记录获准部署、原服务入口、账号授权、当前版本、候选提交、二进制摘要、控制库身份、两个真实节点的实例和回退点。核对停写窗口及新写入的保全方法。
2. 从原 CLI、REST、MCP 和原工作台地址核对授权历史样本、未决决定及深链。刷新页面、翻页和切换节点过滤。逐条核对数据库归属和可见范围，记录权限撤销后的复查结果。
3. 使用获准的真实仓库和测试合同，分别在本机和指定远程节点接单，记录请求键、任务及运行 ID、节点实例、派发命令、执行日志、宿主检查与人工验收回执。核对跨节点成员、验收产物和通知去重。
4. 在获准的故障窗口复验断连恢复、重试和接管。对比切换前后的调度进程、旧接单日志增量和控制库命令数，确认原调度已退役。控制库不可用时核对入口拒绝接单及恢复后的原 ID。任务出现未决效果时保留节点日志供对账。
5. 由主控归档脱敏证据及结论，分别记录代码验收、合并、发布、部署、A10 签认。当前交付限隔离演练。实机任务、生产迁移、切流和清理均待另行授权。
