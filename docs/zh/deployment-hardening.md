# ATO Go 部署加固

先用独立来源提供的清单 SHA-256 校验发行包。将同一包中的 `ato-go` 和 `ato-webhook` 安装到版本目录。服务示例中的 `/opt/ato/release` 指向选定版本。安装器创建私有前缀。将该前缀用于系统服务时，由管理员控制版本目录并授予服务账号所需的目录遍历、二进制读取和执行权限。升级前按实际部署盘点 schema、执行 owner 和未决回执。[发行与安装](../../packaging/go/README.md) · [升级与回滚](go/operator/go-release.md)

## 单机

- 为本地任务服务预置专用账号及本地持久化的 `ATO_HOME` 和 `CODEX_HOME`，目录权限设为 `0700`。新状态用服务账号及相同环境运行 `ato-go system initialize --target local --confirm`。已有状态按当前 schema 选择维护入口。为服务配置固定的 Git、provider CLI、沙箱工具路径和管理员控制的仓库映射。
- 通过 systemd 的 [ato-serve.service](../../examples/deploy/systemd/ato-serve.service) 或 launchd 的 [com.ato.serve.plist](../../examples/deploy/launchd/com.ato.serve.plist) 监听 `127.0.0.1:8787`。远程客户端经 TLS 反代访问，后端 `allowed_hosts` 和 `allowed_origins` 与实际入口一致。分别为自动提交、人工处置和只读客户端授予所需仓库与 scopes。转发 Authorization，同时从代理日志和诊断导出中排除认证头。[本地服务配置](../server-config.example.json)
- Observer 使用 `ato-go system observer-serve`，与本地服务共用状态目录和运行身份。macOS 可使用 [com.ato.observer.plist](../../examples/deploy/launchd/com.ato.observer.plist)。接管前核对旧 Observer 已退出，每个状态目录只保留一个监督入口。本机父任务需要单独监督 `ato-go system parent-scheduler`。节点服务会启动自己的 Observer。[Observer 执行策略](../observer-execution-policy.md)
- 外部调度器及 Git 集成使用授权的任务 API，切换步骤见 [外部调度与历史交付](trigger-vcs.md)。消息网关使用 [ato-webhook.service](../../examples/deploy/systemd/ato-webhook.service) 或 [com.ato.webhook.plist](../../examples/deploy/launchd/com.ato.webhook.plist)，使用独立服务账号和路由。将 `state_dir` 放在服务的持久目录下，如 Linux 的 `/var/lib/ato-webhook/state` 或 macOS 的 `/private/var/lib/ato-webhook/state`。将 standalone 的 `ato_url` 设为 `http://127.0.0.1:8787` 或对应的 HTTPS origin，将其 bearer 限定到网关所需的任务、仓库和操作。[消息网关](feishu-webhook.md)
- systemd 环境文件由 root 所有，权限 `0600`，按服务分别注入所需变量。launchd 示例作为系统 LaunchDaemon 运行。先创建 plist 中的账号、组和工作目录。在 macOS 上构建 `launchd-exec-env` 时必须启用 CGO（默认 `CGO_ENABLED=1`），以便通过 OpenDirectory 解析 `_ato` 和 `_ato-webhook` 服务账号。运行 `CGO_ENABLED=1 go build -o launchd-exec-env ./examples/deploy/launchd/exec-env`，并将产物安装到 `/opt/ato/deploy/launchd-exec-env`（`root:wheel 0755`）。[凭据启动器](../../examples/deploy/launchd/exec-env/main_darwin.go)
- LaunchDaemon 环境文件由 `root:wheel` 所有并设为 `0600`（服务账号 `_ato` 及其拉起的 worker/验收命令均无权读取该文件），采用纯 `KEY=VALUE` 键值语法（不做 shell 求值）。启动器以 root 读取环境文件，通过 `initgroups` 初始化目标服务账号的附加组，再降权并执行目标服务。Observer 无需敏感环境变量，直接以 `_ato` 运行，可在 plist 的 `EnvironmentVariables` 设置受信任的 `PATH` 和 `ATO_QUEUE_BIN`。为日志设置受限访问和轮转。配置 JSON、TLS 私钥及其父目录由管理员控制，并授予对应服务账号所需的读取和遍历权限。可在部署主机执行 `systemd-analyze verify` 或 `plutil -lint` 后再加载模板，并检查认证后的健康状态与日志。
- 为有 worker 的服务先核对所选沙箱与 helper。仅在其用到的 provider 和沙箱均支持时启用 `NoNewPrivileges=true`。计划重启前暂停新执行，核对活跃进程、待处理工作和回执，再按升级手册切换。systemd 停止服务时会处理同一服务 cgroup 内的子进程。

## 同机 Unix socket 和反代

- 仍以独立服务账号和进程运行 standalone、cluster API 和 execution node，分离本地任务与节点状态。将各监听命令的 TCP/TLS 参数整体替换为 `--uds /run/ato/<role>/http.sock`，角色目录名依次为 `standalone`、`cluster`、`node`。macOS 选用安全的绝对真实路径，例如 `/private/var/ato/<role>/http.sock`。
- 开机时创建由管理员控制的 socket 父目录。每个角色子目录由该服务账号持有，使用反代组、模式 `2710`。只有服务和反代需要访问时，保留 socket `0660` 及私有锁文件的边界。密钥、配置和持久状态放在各自目录。用受控 Host/Origin 列表校验入口，代理原样传递 Host 和 Authorization，仅把精确的 ATO 路径映射到相应后端。只有同机调用者或受信隧道使用回环 HTTP，远端入口使用 TLS。
- 先核对反代配置，再分别验证 standalone `/health`、cluster `/cluster/health` 和已认证的 node RPC。只有所有控制进程都能从同一回环地址访问该节点时，才在节点注册项中使用回环代理 URL 与显式 `allow_http`。更改已固定的节点 URL 需要在 drain 后执行 `cluster configure`。[同机反代配置及回退](../colocated-http.md)

## 多主机集群

- 每台控制主机分别监督 API 和 scheduler，二者连接同一 PostgreSQL 权威库并加载同一策略、注册表和 token 集。通过 [cluster API 单元](../../examples/deploy/systemd/ato-cluster-serve.service) 和 [scheduler 单元](../../examples/deploy/systemd/ato-cluster-scheduler.service) 运行。将示例回环监听地址改为受防火墙保护的私网地址，或由可信 TLS 入口转发。端口、证书 SAN、CA、注册 URL 和 Host 列表应与实际路由一致。
- 每台执行主机使用 [node 单元](../../examples/deploy/systemd/ato-node-serve.service)，用同一服务环境执行 `ato-go system initialize --target node --confirm` 初始化新节点。节点 ID、持久局部状态和仓库映射固定且唯一。节点只持有自己的 RPC token 和节点 DSN。节点 HTTPS 端口仅开放给控制主机。控制主机校验节点 TLS 证书和主机名。远程 PG DSN 使用 `sslmode=verify-full` 与受信 CA。
- 若消息网关访问集群，使用在根路径下提供 `/api/v1/` 的独立集群 API origin，以及对应的服务主体。`ato_url` 只接受 origin，使用 `/cluster` 前缀的反代部署可为网关单独配置一个直接映射到 cluster API 的虚拟主机。
- 启动后核对已认证的控制端健康状态、节点实例绑定、仓库和新鲜心跳，确认 ready、可用容量与协议版本，再开始派发。断连时保留原任务 ID、请求键、节点 journal 和租约，对账后再继续。安排独立的 PostgreSQL 备份及恢复演练，并保留节点本地状态与 Git 发布证据。[集群示例与故障处置](../../examples/cluster/README.md)

## PostgreSQL 最小权限

在专用数据库中使用三个独立登录角色。由 DBA 单独配置身份验证和 `pg_hba.conf`，限制各角色到所需数据库及主机，避免角色互相继承。

| 角色 | 权限与用途 |
| --- | --- |
| `ato_migrator` | 拥有 ATO schema 与对象，执行显式 init、migrate、策略 configure 和协作库维护。凭据只在维护窗口提供。 |
| `ato_controller` | 控制端和 scheduler 的运行期 DML。可更新 drain 字段，并通过受限数据库函数热重载 Codex 通知目标和工具配置。节点及仓库授权、版本和 DDL 仍由迁移角色管理。 |
| `ato_node` | 只访问节点绑定和心跳、任务和输入、命令、父任务租约及保留位、生命周期流验证所需的显式表。可读取策略以验证绑定，写入范围由列权限限定。协作 schema 及 `collab_*` 表、meta 写入和 DDL 均不授予节点。 |

1. 在新库中，以 DBA 的连接运行角色模板的 bootstrap 分支。下面用 libpq 服务名举例，连接配置及认证资料由 DBA 单独提供。

   ```sh
   PGSERVICE=ato-admin psql -v bootstrap=1 -f examples/deploy/postgres/least-privilege-roles.sql
   ```

2. 在维护进程中，将控制端 `dsn_env` 所指的环境变量设为 migrator DSN，用同一策略和 token 集初始化。现有库先核对对象归属，将 ATO schema、表和序列交由 migrator 管理，再在维护窗口按版本执行 `cluster migrate --confirm`。使用与发布二进制匹配的源码文件预建生命周期表，因为运行期启动会检查这些表并在缺失时尝试创建。启用项目协作时执行最后一条命令完成显式项目迁移。

   ```sh
   ato-go cluster init --config /etc/ato/control.json
   PGSERVICE=ato-migrator psql -1 -v ON_ERROR_STOP=1 -f internal/storage/postgres/lifecycle.sql
   ato-go cluster project-migrate --config /etc/ato/control.json --confirm
   ```

3. 以 DBA 身份同库重跑模板，应用运行期授权。每次 schema 升级或启用协作库后重审并重跑该步骤，再开启运行期服务。

   ```sh
   PGSERVICE=ato-admin psql -f examples/deploy/postgres/least-privilege-roles.sql
   ```

控制端通知目标或工具配置变化时，更新同一份配置并向各控制端和 scheduler 发送 SIGHUP。现有数据库由迁移角色执行 `cluster migrate --confirm` 安装重载函数，再按上一步授予控制端执行权限。

4. 在预生产分别验证控制端健康、调度与协作操作，以及节点绑定、心跳、任务回执、父任务栅栏和生命周期查询。核对 `ato_node` 的 schema CREATE、协作 USAGE 和 meta UPDATE 权限均为 false，并确认控制端只有指定的 meta 更新列。节点授权的隔离单位是表和列，同一角色仍可访问授予表中的所有行。将节点及数据库网络置于受控信任边界，每个主机的数据库凭据独立管理。

[角色与 ACL 模板](../../examples/deploy/postgres/least-privilege-roles.sql)

## SQLite 在线备份与恢复

以可读取 SQLite 文件及 WAL 的服务账号运行脚本。将备份目标放在受信任的独立存储上并限制访问。备份主机需要 `sqlite3` 命令行工具和支持 SQLite WAL 的本地源文件系统。

```sh
examples/deploy/backup-sqlite.sh "$ATO_HOME" "$BACKUP_DEST"
examples/deploy/backup-sqlite.sh "$ATO_HOME" "$BACKUP_DEST" --webhook-state "$WEBHOOK_STATE"
```

脚本读取 `SOURCE_ATO_HOME/v2/ato.db`，并备份该目录里已有的 `ato-collaboration.db`、`ato-requests.db`、`transport-requests.db`。传入 `--webhook-state` 时，该目录须有 `webhook.sqlite3`。每个数据库通过 SQLite 在线备份接口取得包含已提交 WAL 内容的一致快照：对 WAL 模式的 ATO 数据库保持 WAL 头并执行 `wal_checkpoint(TRUNCATE)` 刷净侧文件，使恢复后的单文件直接满足 ATO 写入时的 WAL 校验；对 `webhook.sqlite3` 保持 `DELETE` 模式。完成完整性检查后，脚本发布一个 UTC 时间戳命名的 `0700` 目录，其中包含独立数据库文件和 `SHA256SUMS`。脚本输出该目录的路径。

- 在线运行时，各库快照可能来自不同时间点。需要可恢复的跨库检查点时暂停入口与 scheduler，等待受影响的 executor、Observer 和 webhook 消费者停写，再运行备份。全量恢复还需在同一窗口对父任务库 `ato-workflows.db` 和节点 `cluster-node/node-journal.db` 执行独立的 SQLite `.backup`，保留原有相对路径。并行保留持久工作树、产物、受控配置和 provider 状态。旧 `tasks.db` 布局按实际路径单独备份。
- 在同一检查点备份默认 v2 布局的 `$ATO_HOME/v2/task-workspaces/` 和 `$ATO_HOME/v2/worktree-archives/`。仍使用旧 `$ATO_HOME/tasks.db` 布局的安装备份 `$ATO_HOME/task-workspaces/` 和 `$ATO_HOME/worktree-archives/`。同一检查点还需保留各仓库 Git 公共目录中的 `ato-worktree-archives/`（通常为 `.git/ato-worktree-archives/`）、`refs/ato/worktree-archives/*` 引用及 Git 对象库。恢复时按任务绑定保留原路径，并一并恢复仓库的归档元数据、引用和对象。[工作树归档与恢复](../go/operator/worktree-archive.md)
- 在备份目录验证摘要。Linux 用 `sha256sum -c SHA256SUMS`，macOS 用 `shasum -a 256 -c SHA256SUMS`。把匹配的文件放入全新的隔离恢复目录，主库及其侧库放在 `RESTORE_ATO_HOME/v2`，消息库放在配置指定的独立恢复 `state_dir`。恢复目录使用 `0700`，文件使用 `0600`，归对应服务账号所有。留存当前数据库、同名 WAL/SHM 和回执供对账。恢复目录从备份中的独立数据库文件开始，SQLite 在启动时自行创建所需的 WAL 与 SHM。
- 在隔离环境对每个文件运行 `PRAGMA integrity_check` 并核对 schema、任务和输入进度、幂等回执、待发消息与未决外部效果。生产恢复前停止所有对应 writer，并核对恢复点之后已经发生的运行、Git 发布和供应商回复。确认原执行和投递 owner 退出且外部效果已对账后，再切换状态路径和恢复接入。[升级与回滚](go/operator/go-release.md)

## Wave 2 已落地能力

- **远程集群 ProjectResources RPC**。执行节点通过认证后的 `/node/v2/rpc` 承载远程资源捕获及历史环境状态查询和清理，控制端按节点授权、仓库范围、版本与摘要一致校验。
- **零停机配置和凭据重载**。`ato serve` 与 `ato cluster serve` 支持 `SIGHUP` 热重载配置与 `token_file` 凭据，通过 `auth.ConfigStore` 原子切换新策略，在途请求继续固定在进入时的配置快照，轮换后旧 bearer 与无状态 HMAC 浏览器会话立即失效。[零停机配置重载](../config-reload.md)
- **控制端代理节点授权**。`ato cluster serve` 自动挂载 `/controller/v1/node-authority`，按每节点独立 bearer token 和任务/工作流放置校验范围，以短时受限栅栏会话代理 PostgreSQL 事务；执行节点可将 `node.json` 的 `dsn_env` 切换为 `controller_url`，实现零数据库凭据运行，同时保留 `dsn_env` 兼容迁移路径。[控制端代理节点授权](../node-authority-proxy.md)
- **按项目协作锁**。协作库通过 `ScopedProjectRepository` 将写锁从全局 `collab_meta` 缩小到项目维度（PostgreSQL 按项目 ID 排序获取事务级 `pg_advisory_xact_lock`，仅跨项目/全局操作保留全局锁），保留同项目内顺序、幂等回执与跨项目绑定重校验。[按项目协作写锁](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/collaboration-locking.md)
