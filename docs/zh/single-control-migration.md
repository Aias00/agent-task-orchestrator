# 单控制面离线迁移与回退

`ato system control-migration` 读取历史台账，在独立目标中建立候选控制面并输出核账清单。命令不会切换监听地址、修改原配置或启动调度器。先在隔离副本上完成以下演练，再安排获准的生产维护窗口。

## 堆栈和备份

- 单机 SQLite 使用 `desktop`。候选目录的 `data` 可作为新的 `ATO_HOME`。旧任务、工作流、依赖、运行、输入和验收保留原 ID。本机执行台账转为同一控制面的节点证据，工作流侧车转为节点副本。
- 独立 SQLite 控制端使用 `sqlite` 和 `source.sqlite`。候选为 `controller.db`。已内嵌的 SQLite 控制端使用 `sqlite` 和 `source.home`，候选为 `data`。另外列出旧控制端已绑定的每个远端节点，保留节点原配置和执行证据目录。旧控制端及其节点继续使用原 cluster ID、节点 ID、实例和授权。
- PostgreSQL 控制端使用 `postgres`。预备一个不同数据库名的空目标库，具备还原原角色、对象、ACL 和序列所需的权限。使用和服务端版本兼容的 `pg_dump`、`pg_restore`。数据库 URL 通过计划指定的环境变量传入。URL 应明确用户、主机、端口、库名和 `sslmode`，本地 Unix socket 可用 URL 的 `host` 参数指定。工具归档 `ato_cluster` 和已有的 `ato_collaboration`，把 PG 归档保存在候选目录的 `controller.dump`。
- 保留原二进制、服务管理配置、数据库和节点台账的离线备份。按原位置保留 worktree、Git 元数据、工作区、运行日志和 artifact。数据库使用这些目录中的原始引用和历史证据。桌面及内嵌 SQLite 候选固定原执行根，私有复制 `settings.json`，并将两者的摘要纳入核账。缺失或变更时 `verify` 和 `rollback` 拒绝认证，执行根不匹配也会阻止启动。切换后只允许候选对这些目录执行任务。若存在符号链接路径，先在计划中改用已核对的真实绝对路径。

一次计划选取一个原始业务控制端和它的节点。节点副本须满足原控制端记录的放置、实例、任务关系与运行绑定。核账覆盖工作流当前检查点、历史代际及 PostgreSQL 中保留的 DAG 运行轨迹。成员当前代际的依赖凭据须唯一。同 ID 的独立任务、缺少节点台账、无法证实来源的记录会列为阻塞项。认领和改名需要先明确旧记录的归属，不能用版本升级来推断。需要合并两个独立旧控制端、改写冲突 ID 或转换 SQLite 和 PostgreSQL 存储时，单独核对方案。

原 `--after` 的任务如果仍排队且尚未建立运行，清点会报告 `queued_followup`。在原调度器完成其排队意图和运行核账后重新停写并清点。清点也会检查已结算运行的原生输入、评审投递和派发回执。原系统完成恢复并写入对应同一任务、运行及派发事件的对账回执后，可以重新清点。

遇到 `open_dispatch` 时，按任务和运行核对派发及其回执。即使 Worker 已返回结果且没有进入验证，也要核对 `runs` 的 PID、进程启动标识与 `runtime_run_owner`。有运行环境采样记录的运行应在采样前有唯一的执行者记录。身份冲突时保留原台账，从可信备份核对执行证据后再清点。

## 清点计划

单机示例中的 `id` 是既有旧链接使用的来源名，仅用于兼容映射。普通调用仍只接收任务 ID。

```json
{
  "version": 1,
  "source": {"kind": "desktop", "id": "desktop", "home": "/srv/ato/old"},
  "target": {"directory": "/srv/ato/migration-candidate"}
}
```

独立 SQLite 使用以下计划。

```json
{
  "version": 1,
  "source": {"kind": "sqlite", "id": "old-control", "sqlite": "/srv/ato/control/controller.db"},
  "nodes": [{"id": "old-edge", "home": "/srv/ato/edge"}],
  "target": {"directory": "/srv/ato/migration-candidate"}
}
```

节点台账可用保留目录结构的离线副本。每个节点条目的 `id` 是旧链接来源名，实际归属以节点日志里的 cluster、node、instance 和控制库冻结绑定为准。PostgreSQL 计划沿用节点清单，把 source 改成 `{"kind":"postgres","id":"old-control","dsn_env":"ATO_MIGRATION_SOURCE_DSN"}`，并在 target 加上 `"dsn_env":"ATO_MIGRATION_TARGET_DSN"`。每次重试继续指向同一专用目标库。

## 停写、演练及切换

1. 原系统仍运行时，可先对一致的备份执行 `inspect`。独立环境先重复全流程。正式清点前，先关闭旧入口的写请求，再按原版本使用 `ato system drain --mode drain` 或 `ato cluster runtime-drain --config OLD_CONFIG --mode drain`。用 `runtime-status`、命令及节点日志核对保留的租约、提交和停止等未决效果。保留人审待办、已记录输入与验收。尚未结清的运行、发布、派单和外部效果留在旧系统上对账，勿强改状态或重派。
2. 依原部署方式停止所有控制端、调度器、直连和代理执行节点、Observer 以及直接访问原库的 CLI、MCP 和维护作业，禁用自动重启。核对各服务的实际配置、环境变量名、目标库身份和连接方式，保存脱敏清单供切换及回退逐项签核。确认旧连接池已关闭，原进程已退出，租约已释放，台账和 Git 工作目录无运行中的写入。迁移进程不会替操作者停进程。保持旧系统停写直至选定回退或开始使用候选。
3. 用绝对路径执行命令。核对清单的 `source_sha256`、`source` 中的表计数和 SHA-256、`mappings` 中的旧 ID、新 ID 和归属。处理全部 `blockers` 再迁移。SQLite 以只读文件方式取主库和 WAL，在私有副本上运行完整性和外键检查；PostgreSQL 在只读可重复读事务内查询。清单不展开任务正文、输入、凭证或日志。

   ```sh
   ato system control-migration inspect --plan /srv/ato/migration-plan.json
   ato system control-migration migrate --plan /srv/ato/migration-plan.json --offline --expect SOURCE_SHA256
   ato system control-migration verify --plan /srv/ato/migration-plan.json --offline
   ```

4. 保留候选目录的 `migration.json`。SQLite 完成核账后原子发布目录。若复制中断，可在同一源摘要下重新执行。PostgreSQL 先生成可核验归档再执行单事务还原，`prepared` 表示可用同一计划继续。如果目标已部分完成或客户端丢失返回，重试会先对照原摘要核账，只接续同一候选。现有目录或不同台账摘要会阻止覆盖。
5. 切换前，逐项对照旧地址映射、父子关系、历史 Run ID、权限、待办、验收证据和 worktree 引用。两端停写时先演练下面的回退门禁。启动进程可能产生心跳、租约和读取记录，须在启动前保存核账结果。保留现有账号、授权、入口地址、节点实例和节点日志。由获准的维护人在接单关闭时按以下清单切换。

   - 桌面把 `ATO_HOME` 绑定到候选 `data`，保留原执行根和导入的 admission drain。独立 SQLite 将每个控制端及调度器配置中的 `sqlite_path` 统一指向候选文件。
   - PostgreSQL 逐台核对所有控制端、调度器、使用 `dsn_env` 的直连执行节点和其他直接连接者，包括独立运行的 CLI、MCP、Observer 和维护作业。按各自的服务环境和启动配置更新实际连接目标。逐项核对主机、端口、数据库名和 cluster ID，与计划的候选库一致。相同变量名可能在不同服务内取不同值。保留各角色的最小权限和 TLS 设置，核对表中只登记脱敏库身份。关闭旧连接池，检查旧库会话及自动重启配置。
   - 通过 `controller_url` 访问的代理节点在原地址仍指向同一控制端时可保留该地址。核对代理背后每个控制端的有效目标库，确认已全部切换后再启动这些节点。[节点两种连接方式](../node-authority-proxy.md)
6. 保持外部写入口和派单关闭。先启动指向候选的控制服务，再启动执行节点。核对候选库收到每个原有 node ID 和 instance 的新心跳、仓库及权限符合清单。核对源库没有新连接或写入，复查原摘要和命令数。用普通 `list`、`status TASK_ID` 和工作台比对历史可见性，确认调度器的有效连接也指向候选后再按维护流程恢复调度和接单。心跳缺失、实例变化或旧库有增量时保持停单，停止相关写入并核账。

旧的 `SOURCE:TASK_ID` 和带 `source` 的工作台详情地址解析到已核对的任务，再走当前授权。工作台保留原地址选择的运行和问题实例。旧地址答复仍须指定问题实例，验收仍须指定决定实例或完整产物绑定。未知旧地址保持拒绝。旧的带键请求保留收据和键占用，归档、替代、入口轨迹和失败通知静音仍可在候选中查询。单机迁移中若旧请求和新命令的信封不兼容，同一个键会返回请求冲突并保留原任务，避免再次派发。

## 回退与有新写入时的处理

```sh
ato system control-migration rollback --plan /srv/ato/migration-plan.json --offline
```

回退前再次关闭接单，排空并停止两侧所有控制端、调度器、直连和代理节点及其他直接连接者，关闭连接池并暂停自动重启。保持两端停写再调用。返回 `rollback_ready` 才表示旧源和候选仍与清单一致。此命令只认证回退点，候选、源库和归档都保留。

通过门禁后将原二进制、配置和数据路径一并切回。逐项复核每个控制端、调度器、直连节点和其他直接连接者的实际目标库。SQLite 核对原文件绝对路径与实例，PostgreSQL 在各自服务环境中核对 `dsn_env` 解析出的主机、端口、数据库名和 cluster ID。代理节点可沿用原 `controller_url`，核对其后端全数回到源库。保持接单关闭，先启动原控制端和节点，确认原库收到各原实例的新心跳，候选库无新增写入且无遗留连接，核对历史样本后仅恢复原调度器及原入口。

如果任一库摘要变化，回退门禁会拒绝切换。节点绑定、心跳、新的输入、人工答复、控制或派单收据、通知回执和数据库内记录的读取都可能使摘要变化。保留两端和节点证据，按任务 ID、请求键、Run ID 和表摘要核对差异。继续在候选修复，或在维护窗口完成显式记录迁移和核账后再改入口。恢复原备份会丢失候选独有写入，不能用来绕过门禁。所有生产停写、切换、恢复和旧库清理均由获准的维护人执行。

[单控制面验收与发布边界](single-control-plane.md) · [隔离演练记录与主控复验清单](single-control-verification.md)
