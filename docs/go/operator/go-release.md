# Go 发行、升级与回滚

以下步骤用于已授权的维护窗口。由操作者选择机器并记录平台、数据兼容和演练结果。

## 安装与隔离验证入口

按 [发行与安装](../../../packaging/go/README.md) 提供的可信清单 SHA256 和不可覆盖的版本目录安装。下文的 `$GO_ATO` 是该版本的绝对可执行路径，`$PY_ATO` 是原 owner 的绝对 CLI 路径。保留原二进制、服务配置和实际使用的状态路径。先在独立绝对路径的 `ATO_HOME` 与 `CODEX_HOME` 使用 Go，确认这些环境变量与服务管理器传入的值一致，再评估现有部署。

基线 `version`（等价 `--version`）在打开库之前输出 `ato <version>`。源码默认值是 `2.4.0-go-dev`，正式包装脚本通过 `-X` 为 `internal/transport/host.Version` 注入发布版本。多个开发构建可能显示同一版本，另外记录二进制 SHA256 及发布提交。普通入口包括 `list`、`status` 和 `system runtime-status`，共用正常 Bootstrap 并打开读写 Store。停写前的只读观察使用一致性快照或经核验的只读工具。Go `agent doctor --probe-versions` 运行本地可执行文件的版本探测。

## 选择机器与现有运行者

先为每个实际角色填表。至少选一个 macOS arm64 和一个受支持的 Linux 节点验证跨设备部署。控制端可与执行端同机，表中仍各占一行。PG 库和配置策略应在所有控制端一致，节点 SQLite、worktree、provider home 留在各自主机。

| 设备与账号 | 当前服务与可执行路径 | 实际状态与归属 | 目标与回退路径 |
| --- | --- | --- | --- |
| 每个 controller/API/scheduler | 启动器、PID/birth、旧二进制、控制配置及 MCP 客户端选中的入口 | PG 实例/逻辑库、cluster ID、schema、policy digest、scheduler owner | Go 绝对路径、原 Python 或上一 Go 路径、原配置副本 |
| 每个 node/Observer | launchd/systemd/人工启动、PID/birth、节点配置、唯一通知 owner | `ATO_HOME`、`CODEX_HOME`、任务/父库和 journal 路径、node ID/instance、仓库 root/key、容量 | 同一实例对应的 Go 二进制、服务管理单元与原启动配置 |
| 每个 standalone/显式其他 `ATO_HOME` | CLI、stdio、父调度或 Observer 的真实启动入口 | 本机状态目录、DB 布局、活动任务和通知队列 | 继续由其原运行者管理，或按独立维护窗口切换 |

- 从进程管理配置查绝对可执行文件、argv、工作目录和两个 HOME，包括 MCP 客户端的子进程环境。shell 的 `command -v ato` 只用于辨认该 shell 的默认命令。macOS 查所选账户 GUI 域的 LaunchAgent，Linux 查服务账号实际用的用户或系统单元。记录身份和路径时只提取必要字段。
- 核对存量 Python 集群的 PG schema、策略摘要、绑定及节点 journal。固定同一逻辑数据库及主机仓库映射，核对各仓库均存在该任务的完整 base commit。使用各自版本的 `version`、`cluster runtime-status`、`cluster nodes`，按原节点操作入口核对本地 `system runtime-status`。CLI 主控用其配置选定的 `stdio_principal`。全局 runtime 查询和 drain 使用具有 `maintain` 权限的操作员配置，普通控制端保留其原授权。
- 有显式其他 `ATO_HOME` 的进程，使用其实际维护者、原有二进制和该 HOME 配对。例如 `env ATO_HOME="$OTHER_ATO_HOME" CODEX_HOME="$OTHER_CODEX_HOME" "$ORIGINAL_ATO" system runtime-status`。先确定原进程是谁，再决定是否纳入切换。跨多个 HOME 的任务号、锁和通知 owner 按各库核对。Go 节点本机镜像的业务操作经所属 controller 完成。
- 切换前在目标宿主核对新二进制架构、Git、实际 worker/reviewer 路径和本地沙箱。macOS 需要原生 libproc 进程身份；Linux 按目标架构验证 pidfd 与进程组清理，DSH 节点验证 bwrap 和强制执行的 AppArmor。挂载点、配置、工作目录和日志目标均使用服务账号能访问的绝对路径。

## 维护入口与数据门槛

| 对象 | 基线接口和限制 |
| --- | --- |
| 新的本地状态 | `"$GO_ATO" system initialize --target local --confirm` 分别初始化任务、请求日志及父任务库。仅用于新根目录或经盘点的部分初始化恢复。 |
| 新的节点状态 | `"$GO_ATO" system initialize --target node --confirm` 增加节点 journal。两个 HOME 均须显式为绝对路径。 |
| 本地任务库 | `"$GO_ATO" system migrate --target local --confirm` 显式升级至 schema 6。跨版本要求持久 drain 和维护/Observer 锁。已到 6 时返回当前版本，不能据此证明数据兼容。 |
| 本地通知 schema 退回 | `"$GO_ATO" system rollback --target local --confirm` 执行 6 → 5。维护事务隔离 pending/claimed，删除旧插入处理 trigger，保留额外列与送达证据。该入口处理本地 schema，旧版本能否安全接管须单独验证。 |
| 父任务库 | `"$GO_ATO" system migrate --target parent --confirm` 执行 2 → 3，`system rollback --target parent --confirm` 执行 3 → 2，变更 active 索引。该事务以父库 schema 锁为界，操作员另行停止父调度器及其他 writer。 |
| PG 集群 | `"$GO_ATO" cluster migrate --config "$CONTROLLER_CONFIG" --confirm` 显式迁至 PG schema 5。使用配置绑定的集群及策略，迁移事务使用 advisory lock 和 quiescence 检查。新库使用 `cluster init --config "$CONTROLLER_CONFIG"`。同 schema 5 回退可使用下文预检入口。 |
| 传输请求日志及节点 journal | 请求库 `transport-requests.db` 当前要求 user_version 0 且存在 requests 表；节点 `cluster-node/node-journal.db` 为 schema 1。没有独立 migrate/rollback 目标，必须验证既有请求回执和节点命令的兼容性。 |

通常任务库为 `$ATO_HOME/v2/ato.db`。若该文件不存在且检测到 `$ATO_HOME/tasks.db`，Go 改用旧布局。父库同目录，以任务库去扩展名加 `-workflows.db` 命名。核对实际解析路径，尤其是两套布局并存、曾有不同工作目录或配置文件的部署。Go 通用入口要求任务库 schema 6 和可打开的传输请求库，可能还会打开现有父库。各库的初始化和独立维护均可能部分完成。遇到错误时保留现场，核对每个库的实际版本与事务结果，再决定能否重试。

本地 schema 5 通过 `"$GO_ATO" system drain-legacy --target local --confirm` 建立持久 drain。该命令校验现有库版本，在维护锁和 SQLite 写事务中登记 drain，不迁移 schema。先确认旧 writer 支持 drain；不支持的旧 writer 须先停写。随后依照下节盘点未决执行并停止剩余 writer，再运行迁移。

## 停写与接管顺序

1. 固定切换范围及旧、新版本、数据库位置、配置、节点身份和回退对象。暂停上游提交、定时触发及新分配，保留旧 owner 处理已开始的工作。兼容库上用所属版本的 `system drain --mode drain` 阻止新的执行 admission，记录 `system runtime-status` 等证据。集群先冻结新分配。可用所属版本的持久 cluster drain 阻止新准入，保留旧 owner 完成或对账在途工作，最终按步骤 3 停止旧 scheduler。
2. 盘点 executor、worker、reviewer、check、父子/final、租约和容量、原生会话、未决 input/dispatch、Git ref/发布以及 Observer 通知意图与回执。活跃执行留给旧 owner 完成，或经授权走旧 owner 的 `stop` 并确认持久结果、进程身份与组清理。Observer 心跳过期和 lease 到期不能证明已清理。人工等待必须保留 question、answer/accept、输入 revision 及 receipt 关联。unknown 必须保留原任务、run、命令、绑定与回执，只有掌握原执行处置证据时才经确认走 `recover <task-id> --run-id <run> --recovery-token <token> --evidence-sha256 <digest>` 等对应版本的人工对账入口。新版本若缺少对应恢复或审批能力，该状态留给旧 owner 处置，或暂停切换。禁止换 ID、重投或释放仍未确认的容量。
3. 确认已 drain 和对账后，用原部署方式停入口、scheduler、node 服务与剩余 executor，禁用自动重启。最后停止旧 Observer，避免旧 writer 离场期间丢失已有处置链。Go 有 `system observer-stop` 和 `system observer-status`，Python v2.4.0 用 `system observer-stop` 及 `system runtime-status`。按同一 HOME 和库路径核实旧 PID/birth、进程组与锁，确认发送 owner 已退出。部分 Go 服务可启动 Observer，例如 `node serve`，因此这些服务也要等到获得发送权才启动。
4. 在停写窗口取得 SQLite 一致性备份，覆盖任务、父库、传输请求日志和节点 journal。使用一致性备份接口或经核实停写后处理 WAL，不能只复制活动库的主文件。按需保存 PG 一致性备份、配置和任务态/回执清单，并保留 worktree、产物及受控运行证据的引用与权限。执行必要的显式维护步骤，逐库记录版本、结果、失败点与回退条件。若部分成功，保持停写，继续使用同一份当前数据完成处置。
5. 在隔离快照先核对任务、回执、不确定执行、人工等待和历史 workflow 产物。正式切换期间保持集群 intake 和 scheduler 关闭。在同一维护窗口把 controller 与所有 execution node 一起升级到 Go v2。各库按上面的独立维护步骤处置，保留原节点 journal 与实例。只在旧 Observer 确认退出、投递账本对清后启用指定的新发送 owner。
6. 在集群仍停派发时启动新版节点和控制入口。逐一核对 PostgreSQL 节点清单中的固定实例、仓库绑定、切换后的新鲜心跳和显式 `protocol=2`，并核对运行角色与健康。节点如处于本地 drain，在保持集群派发暂停的前提下开放本地 admission，再核对 ready 见证。节点缺席、协议不符、心跳陈旧或实例不符时保持停派发并对账。typed v2 拒绝协议值不符的请求，旧 Node URL 由服务入口拒绝。
7. 全部节点 v2 心跳与执行 owner 确认后，按原控制器配置解除集群 drain，然后恢复 scheduler 和外部提交。独立的本机父任务调度继续使用 `ato-go system parent-scheduler`，入口服务、父调度和 Observer 使用同一实际 ATO_HOME 和各自的进程锁。

操作员配置中的 principal 须覆盖全部节点与仓库。为排空和开放分别预留请求键，遇到响应丢失时重用相同键和参数。

```sh
"$CURRENT_ATO" cluster runtime-drain --config "$CURRENT_CONFIG" --mode drain --request-id "$DRAIN_KEY"
"$CURRENT_ATO" cluster runtime-status --config "$CURRENT_CONFIG"
"$GO_ATO" cluster runtime-status --config "$CONTROLLER_CONFIG"
"$GO_ATO" cluster nodes --config "$CONTROLLER_CONFIG"
"$GO_ATO" cluster runtime-drain --config "$CONTROLLER_CONFIG" --mode open --request-id "$OPEN_KEY"
```

最后一行仅在第 6 步通过后执行。Go `cluster nodes` 检查 ready 和 heartbeat，节点 wire 与 pinned instance 另外从受控的 v2 health 回复及 PG 节点行核对。对授权维护者，可在只读 PG 会话保存以下投影作为证据。将 `heartbeat` 与本次服务启动时间比较。全局 `node_protocol` 只是 controller 声明。

```sql
SELECT node_id, instance_id, heartbeat, repositories,
       capabilities->>'protocol' AS protocol,
       capabilities->'runtime'->>'version' AS runtime_version,
       capabilities->>'ato_runtime_ready' AS runtime_ready
FROM ato_cluster.nodes ORDER BY node_id;
```

升级范围遵循 2026-11-30 的同批直升决定。混部、旧 Node RPC、v1 字段等价和跨协议差分已撤出。Node journal schema 1 与 PostgreSQL/SQLite 中保留的任务历史仍需要独立数据验收。同一活跃 PG authority 继续由一种 controller 实现调度。

## 回退

二进制安装失败与数据库切换失败分别处置。旧版本只有在能解释且安全写入**当前**数据、配置、协议、归属和回执后才可重新接管；先重复 drain、停止自动重启、确认新 writer 及新 Observer 退出，再按真实路径决定是否需要显式 schema 回退。Go 的 local 6 → 5 仅供支持 5 的目标版本使用，Python v2.4.0 本身要求 6。父库退回 2 前也须核对目标 writer 对索引和父任务状态的要求。PG 或节点/请求日志无已验证降级路径时，保持停写并使用已证明可读的诊断入口，待兼容修复和对账方案明确。

备份用于隔离核验和事故取证。禁止用切换前备份覆盖已经推进的新库后恢复发送或重放任务、副作用、发布与原生输入。保留当前库，按原 operation ID、外部回执和见证对账；无法确认的效果继续保留 unknown。只有所有写入与已发生效果在目标 owner 下仍一致、且原 owner 确认退出，才能重开发送和执行。

### PG schema 路径

| 源 → 目标 | 维护接口与限制 |
| --- | --- |
| 1–4 → 5 | `cluster migrate --config … --confirm`。检查策略、租约、容量与未决命令，且保留旧记录。 |
| 5 → 5，Go → Python v2.4.0 | 停写后运行 `cluster rollback-check --config … --target-schema 5 --confirm`。要求 PG 持久 drain，拒绝未结算的任务、命令、租约、slot、unknown，以及含父任务历史的库。成功状态 `pg_preflight_passed` 仅覆盖 PG 状态预检。节点 SQLite、进程、Git、回执和客户端兼容需要单独核对。 |
| 5 → 1–4 或其他版本 | 预检拒绝。两端均没有这些目标的 PG 降级契约。保留现有 PG 数据和版本。 |

按故障发生点决定恢复动作。

- **尚未取得写入权**。保持排空，退出新版服务并确认其子进程与 Observer。恢复所选角色的原绝对路径、环境和配置，检查原 owner 能否读取当前数据，取得恢复后的新鲜心跳再开放准入。
- **已写入当前库**。但凡新任务、节点命令、回执、发布或通知有推进，先用当前数据在隔离副本验证目标版本。整批恢复相同协议的 controller 和 node。PG 预检成功后仍须核对节点 SQLite、journal、请求日志和通知账本。PG 预检拒绝时保留当前 Go 数据与命令证据，保持排空等兼容修复。
- **登录后缺卷、身份或心跳不符**。保持调度冻结。恢复已记录的挂载、服务环境及同一节点实例，再重新核对。以不同数据根启动会造出新身份并被既有 PG 绑定拒绝。

按已选角色的服务管理范围操作。macOS 维护时用 `launchctl bootout "gui/$(id -u)/$LABEL"` 卸下选定角色，恢复时以原 GUI 账号对核准的 plist 执行 `launchctl bootstrap "gui/$(id -u)" "$PLIST"`。Linux 用户单元用 `systemctl --user stop "$UNIT"`，变更单元后运行 `systemctl --user daemon-reload`，再运行 `systemctl --user start "$UNIT"`。系统单元在其原管理范围内操作。原单位和候选单位分开时，先确认原停止、自动重启与独立 Observer 都退出，再启候选。以上操作按节点、控制入口、scheduler 的接管顺序逐项执行。

## macOS 登录恢复

先在经选择的 Mac 用户会话完成一次手动启动验证。若任务状态位于数据卷，LaunchAgent 的包装脚本与 stdout/stderr 路径放在登录时可访问的系统卷上。配置 `ProgramArguments` 为独立参数，`EnvironmentVariables` 包含绝对 `ATO_HOME`、`CODEX_HOME` 和最小所需 PATH，凭据沿用原私有注入。工作目录也须在等待挂载时可访问。持续角色可用 `RunAtLoad`、`KeepAlive` 和 `ThrottleInterval`，维护时先按角色停用原自动重启。节点的 Go Observer 可由 `node serve` 启动。standalone 的 Observer 可用前台 `system observer-serve` 独立托管。父调度用前台 `system parent-scheduler`，集群 scheduler 使用单独的角色。

对于节点 ATO_HOME 在直接挂载的数据卷上，从受控版本安装 [卷启动检查脚本](../../../scripts/ato_macos_volume_gate.sh)。由操作者在已核对的卷根建立唯一的非秘密标记文件 `.ato-volume-id`，内容与启动参数一致。以下参数对应一条 node LaunchAgent 的前台命令。

```sh
/absolute/boot-disk/bin/ato_macos_volume_gate.sh /Volumes/ATOData volume-marker-v1 \
  /Volumes/ATOData/node-a/v2/ato.db -- /absolute/releases/ato-go node serve \
  --config /absolute/config/node-a.json --host 127.0.0.1 --port 8775
```

省略 `--` 及后续角色参数可在服务账号下单独检查现有路径。脚本检查设备号、卷标记、Go 实际选择的状态库布局和现有 CODEX_HOME。等待挂载返回 75，搭配服务重启节流。先用前台命令验证服务账号能通过检查并读取实际状态。临时将检查命令的卷参数指向测试空目录，必须返回 75 且无状态创建。

实机测试由用户选择登录账号和窗口。先在排空状态记录旧 PID/birth、持久实例、最后一条可识别任务和未决回执。确认旧 owner 已退出，再用选定服务定义恢复。针对正常登录及数据卷延迟出现各执行一轮，记录以下见证。

1. 在实际 GUI 域查询 `launchctl print "gui/$(id -u)/$LABEL"`。只记录 label、运行状态、PID 和退出码等必要字段。检查缺卷期间无 listener/observer 启动，卷出现在约定挂载点后同一 LaunchAgent 自动进入运行态。
2. 核对由服务环境解析的两个 HOME、数据库、node ID/instance、仓库绑定，以及新的 PID/birth。检查 `system observer-status` 的进程身份与新鲜 heartbeat，并确认唯一发送 owner。对节点再保存 controller 所见的 v2 heartbeat 与经鉴权 health。对 standalone 父调度确认同一父库的排队 checkpoint 可以继续推进。
3. 比较登录前后同一任务、run、generation、命令和通知回执。对旧 unknown 沿原绑定对账，保留原容量和审计记录直到有确证。空载检查通过后，获准开放并提交一项经授权的独立验收任务，按实际内容检查产物。

## DSH 与 Codex 双向派工验收

在获准的 macOS/Linux 两个选定节点上，用专用测试仓库和同一完整 base commit。Codex 与 DSH 主控连接实际 Go `/mcp`，各自使用绑定到目标节点/仓库的最小 `read`、`control` principal。DSH 主控按 [DSH 主控配置](../../../skills/ato/references/dsh-controller.md) 保存每个 mutation 的精确参数和请求键。独立的人类验收保留单独的 `human` principal。

| 方向 | 操作与见证 |
| --- | --- |
| Codex 主控 → DSH worker | 先在选定执行节点完成资格验证，用 Go `agent doctor --probe-versions` 核对安装指纹、模式、模型和凭据引用。通过实际 MCP discovery、validate、submit 提交 DSH 子项，网络策略须允许该 DSH provider。检查 worker/provider/model、执行节点和运行记录，并用独立命令验证约定文件内容。[DSH 节点资格](../../dsh-worker.md) |
| DSH 主控 → Codex worker | 在 DSH 发现到的 Go MCP 工具上提交 Codex 子项，确认目标节点的实际 sandbox 与模型。调用 status/evidence，读取真实 check、diff 和产物引用。用相同请求键和参数模拟提交回执丢失，必须还原原 task ID 和成员 ID，检查只有一次启动。 |
| 两节点父任务 | 给每个 child 明确的 `execution_node_id`，为父规范设置 `integration_node_id` 和 `final_node_id`。跨节点依赖在下游先检查上游文件，再写各自批准产物。让 final 在指定机器核对组合内容。记录各阶段 task/run、generation、node instance、host check 与产品证据。 |

记录两方向实际通过的平台和角色。若申请将 DSH 用作 Linux worker，须实际完成其 Linux 资格与实任务。仅有工具发现、安装诊断或 synthetic worker 返回完成，验收仍待实机结果。

## 可重复的隔离演练

在能启动普通本地进程并开放回环 TCP 与私有 Unix socket 的宿主执行。使用已构建的候选二进制、上一 Go v2 二进制和本机 PostgreSQL 工具。

```sh
GO_ATO="$TMPDIR/ato-cutover-candidate"
go build -o "$GO_ATO" ./cmd/ato
python3.12 scripts/rehearse_go_cutover.py --ato "$GO_ATO" \
  --previous-ato "$PREVIOUS_GO_ATO" --pg-bin "$PG_BIN" \
  >"$TMPDIR/ato-cutover.json" 2>"$TMPDIR/ato-cutover.stderr"
```

为 `TMPDIR` 选择私有、可写且路径足够短的目录，以容纳 PG 的 Unix socket。`PREVIOUS_GO_ATO` 指向已核对提交与摘要的上一 Go v2 产物，`PG_BIN` 指向本机 `initdb`、`postgres`、`pg_isready` 和 `psql` 所在的绝对路径。

脚本用 Python schema 与策略生成私有 PG 初始状态，并使用 Python 存储入口创建两套节点状态与已结算的 journal 回执。候选节点启动后检查 typed v2、原实例和新心跳，再用上一 Go 二进制启动同一数据库与本机状态，随后切回候选。切回后执行排空拒绝、开放、跨节点父任务与 final 检查、重放及有父任务历史时的 Python PG 回退拒绝。脚本使用临时 HOME、合成 worker、独立 Git 仓库和关闭通知的配置。完整通过时应退出 0，输出包含 `"cutover": "passed"` 的 JSON，并记录每个成员的 checkpoint、run、generation、节点 PID/birth 与实例、命令与独立检查回执、产物绑定。父任务进入失败终态时，脚本向 stderr 输出成员见证后再清理夹具。

若 `edge-a` 的 run 已完成且独立检查通过，先对照 checkpoint 的 `observed_product_id`。缺失时核对产物投影的 run attempt，Go 从同一已结算 run 恢复该字段。若已有 `observed_product_id` 而 `artifact` 仍为空，检查 bundle 导出及 `binding` 的规范 JSON。离线用旧实现分别复现了这两个检查点的 `INVALID_EVIDENCE`。离线 bundle 回归还覆盖 JSONB 重排后的导入、回执和错误代次拒绝。

`--prepare-only` 生成离线夹具，并用候选 Go 进程验证本机父任务的预览、重放、子任务与 final 独立检查。当前 worker 的 Darwin IPC 预检、回环 TCP 和 Unix socket bind 均被沙箱拒绝。完整双节点进程演练待宿主使用上面的命令重跑。Mac 登录、挂载、Linux 运行和真实 DSH/Codex 双向派工均保留为实机验收项。

```sh
ATO_INTEGRATION_GIT=1 go test ./internal/cluster -run '^TestBundleTransferPreservesBinding$' -count=1
python3.12 scripts/rehearse_go_cutover.py --ato "$GO_ATO" --prepare-only
```
