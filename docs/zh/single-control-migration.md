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
2. 依原部署方式停止旧入口、调度器、节点执行和 Observer，禁用自动重启。确认原进程已退出，租约已释放，台账和 Git 工作目录无运行中的写入。迁移进程不会替操作者停进程。保持旧系统停写直至选定回退或开始使用候选。
3. 用绝对路径执行命令。核对清单的 `source_sha256`、`source` 中的表计数和 SHA-256、`mappings` 中的旧 ID、新 ID 和归属。处理全部 `blockers` 再迁移。SQLite 以只读文件方式取主库和 WAL，在私有副本上运行完整性和外键检查；PostgreSQL 在只读可重复读事务内查询。清单不展开任务正文、输入、凭证或日志。

   ```sh
   ato system control-migration inspect --plan /srv/ato/migration-plan.json
   ato system control-migration migrate --plan /srv/ato/migration-plan.json --offline --expect SOURCE_SHA256
   ato system control-migration verify --plan /srv/ato/migration-plan.json --offline
   ```

4. 保留候选目录的 `migration.json`。SQLite 完成核账后原子发布目录。若复制中断，可在同一源摘要下重新执行。PostgreSQL 先生成可核验归档再执行单事务还原，`prepared` 表示可用同一计划继续。如果目标已部分完成或客户端丢失返回，重试会先对照原摘要核账，只接续同一候选。现有目录或不同台账摘要会阻止覆盖。
5. 切换前，逐项对照旧地址映射、父子关系、历史 Run ID、权限、待办、验收证据和 worktree 引用，并演练一次下面的回退门禁。部署的配置或服务切换仍由维护人执行。桌面启动时只选候选 `data`，独立 SQLite 只把控制端的 `sqlite_path` 指向候选库，PostgreSQL 只把控制端指向候选数据库。保留现有账号、授权配置及入口地址。桌面导入把原 admission drain 移交给新控制端。启动候选后，用普通 `list`、`status TASK_ID` 和工作台核对授权结果，再按原维护流程开放接单。

旧的 `SOURCE:TASK_ID` 和带 `source` 的工作台详情地址解析到已核对的任务，再走当前授权。工作台保留原地址选择的运行和问题实例。旧地址答复仍须指定问题实例，验收仍须指定决定实例或完整产物绑定。未知旧地址保持拒绝。旧的带键请求保留收据和键占用，归档、替代、入口轨迹和失败通知静音仍可在候选中查询。单机迁移中若旧请求和新命令的信封不兼容，同一个键会返回请求冲突并保留原任务，避免再次派发。

## 回退与有新写入时的处理

```sh
ato system control-migration rollback --plan /srv/ato/migration-plan.json --offline
```

保持两端停写再调用。返回 `rollback_ready` 才表示旧源和候选仍与清单一致，可以将原二进制、配置和数据路径一并切回，并确认只有原调度器恢复。此命令只认证回退点，候选、源库和归档都保留。

如果任一库摘要变化，回退门禁会拒绝切换。新的输入、人工答复、控制或派单收据、通知回执和数据库内记录的读取也可能使摘要变化。保留两端和节点证据，按任务 ID、请求键、Run ID 和表摘要核对差异。继续在候选修复，或在维护窗口完成显式记录迁移和核账后再改入口。恢复原备份会丢失候选独有写入，不能用来绕过门禁。所有生产停写、切换、恢复和旧库清理均由获准的维护人执行。

[单控制面验收与发布边界](single-control-plane.md)
