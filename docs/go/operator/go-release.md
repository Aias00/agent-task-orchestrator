# Go 发行、升级与回滚

本文描述本轮 Go 集成源码中的维护入口。以下为授权维护窗口使用的接口和条件。平台、数据兼容和演练结果由最终发行记录确认。

## 安装与隔离验证入口

按 [发行与安装](../../../packaging/go/README.md) 提供的可信清单 SHA256 和不可覆盖的版本目录安装。下文的 `$GO_ATO` 是该版本的绝对可执行路径，`$PY_ATO` 是原 owner 的绝对 CLI 路径。保留原二进制、服务配置和实际使用的状态路径。先在独立绝对路径的 `ATO_HOME` 与 `CODEX_HOME` 使用 Go，确认这些环境变量与服务管理器传入的值一致，再评估现有部署。

为每个候选产物记录编译提交和二进制 SHA-256。同一开发版本号可对应多个构建。

基线 `version`（等价 `--version`）在打开库之前输出 `ato <version>`。v2.5.0 源码默认值是 `2.5.0`，正式包装脚本通过 `-X` 为 `internal/transport/host.Version` 注入该 Go 产物的版本。Python `2.4.0` 同时保留自己的版本和运行 owner。普通入口包括 `list`、`status` 和 `system runtime-status`，当前共用正常 Bootstrap 并打开读写 Store。需要无写入观察时，使用离线一致性快照或经核验的只读工具。单独的 `agent doctor` 支持 `--probe-versions`，执行探测须纳入该窗口授权。

## 盘点机器、状态与运行角色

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

Go 选中带 `codex-package.json` 的 standalone Codex Worker 时，`agent doctor` 和任务准入会核对该包的布局、Code Mode helper、exec-server 和资源路径。实际 worker 启动前再次检查选中的组件。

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

升级范围遵循 2026-11-30 的同批直升决定。混部、旧 Node RPC、v1 字段等价和跨协议差分已撤出。Node journal schema 1 与 PostgreSQL/SQLite 中保留的任务历史仍需要独立数据验收。同一活跃 PG authority 继续由一种 controller 实现调度。

## 回退

二进制安装失败与数据库切换失败分别处置。旧版本只有在能解释且安全写入**当前**数据、配置、协议、归属和回执后才可重新接管；先重复 drain、停止自动重启、确认新 writer 及新 Observer 退出，再按真实路径决定是否需要显式 schema 回退。Go 的 local 6 → 5 仅供支持 5 的目标版本使用，Python v2.4.0 本身要求 6。父库退回 2 前也须核对目标 writer 对索引和父任务状态的要求。PG 或节点/请求日志无已验证降级路径时，保持停写并使用已证明可读的诊断入口，待兼容修复和对账方案明确。

备份用于隔离核验和事故取证。禁止用切换前备份覆盖已经推进的新库后恢复发送或重放任务、副作用、发布与原生输入。保留当前库，按原 operation ID、外部回执和见证对账；无法确认的效果继续保留 unknown。只有所有写入与已发生效果在目标 owner 下仍一致、且原 owner 确认退出，才能重开发送和执行。

### PG schema 路径

| 源 → 目标 | 维护接口与限制 |
| --- | --- |
| 1–4 → 5 | `cluster migrate --config … --confirm`。检查策略、租约、容量与未决命令，且保留旧记录。 |
| 5 → 5，Go → Python v2.4.0 | 停写后运行 `cluster rollback-check --config … --target-schema 5 --confirm`。要求 PG 持久 drain，拒绝未结算的任务、命令、租约、slot、unknown，以及有父任务历史或固定策略含 DSH 会话注册的库。成功状态 `pg_preflight_passed` 仅覆盖 PG 状态预检。节点 SQLite、进程、Git、回执和客户端兼容需要单独核对。 |
| 5 → 1–4 或其他版本 | 预检拒绝。两端均没有这些目标的 PG 降级契约。保留现有 PG 数据和版本。 |

升级后按故障发生点决定恢复动作。

- 新版尚未写入时，保持排空并确认候选进程及 Observer 退出。用原绝对路径、环境和配置核对当前数据后，再要求原 owner 报告新鲜心跳。
- 新版已更新任务、回执、发布或投递时，使用当前数据的隔离副本验证回退目标。controller 和执行节点成批恢复至同一协议。PG 预检后逐项核对 SQLite、journal、请求日志和通知账本。
- 登录后缺卷、实例或心跳不符时，保持停派发，恢复原挂载和服务环境后再核对。空的状态根会产生不同的节点身份。

## macOS 登录恢复

对系统卷上的 LaunchAgent 填写绝对的可执行文件、工作目录、日志路径、`ATO_HOME` 和 `CODEX_HOME`，并沿用服务账号的私有凭据注入。采用 [launchd 部署说明](../../deployment-hardening.md) 的角色对应服务定义。

如果状态位于外置卷，登录服务须等到预期卷和实际状态库存在才启动。可将 [卷启动检查脚本](../../../scripts/ato_macos_volume_gate.sh) 安装在登录时已可访问的系统卷上，并在目标卷根建立包含约定非秘密标记的 `.ato-volume-id`。以下参数可用作 LaunchAgent 的前台命令。

```sh
/absolute/bin/ato_macos_volume_gate.sh /Volumes/ATOData volume-marker-v1 \
  /Volumes/ATOData/node-a/v2/ato.db -- /absolute/releases/ato-go node serve \
  --config /absolute/config/node-a.json --host 127.0.0.1 --port 8775
```

省略 `--` 和角色参数可先核对路径。卷未挂载、标记不符或状态库不可用时返回 75，适用于带重启节流的 LaunchAgent。脚本只检查现有路径，也识别 Go 仍会选用的旧 `tasks.db` 布局。

先测试正常登录，再测试延迟挂载。核对两轮中实际使用的状态库、node ID、instance、仓库绑定、PID/birth、v2 心跳和唯一发送 owner。缺卷时检查未启动 listener 或 Observer。恢复后用原 task、run 和命令标识读回切换前的回执。

## 跨主控派工验收

在选定节点上使用合成 Git 仓库的同一个完整 base commit。分别从 Codex 发给 DSH worker、从 DSH 发给 Codex worker。按 [DSH 主控配置](../../../skills/ato/references/dsh-controller.md) 检查 MCP discovery、validate、submit 和同请求键重放，再核对目标节点、实际 provider、独立检查及产物内容。跨节点父任务明确指定子任务节点、集成节点和最终验收节点，并验证最终验收读取各成员被冻结的产物。真实 DSH worker 需要完成 [节点资格核验](../../dsh-worker.md)。

父异常投递另做测试。Codex 队列投递使用能在本机验证原生线程的 CLI 提交，`SubmissionOrigin` 在 `CODEX_HOME` 下核对线程索引和 rollout。普通 MCP 提交不会绑定本机 Codex 线程。DSH 使用已经注册的 MCP principal，以同一身份回读父异常。核对 STOP、换代和撤权，并确认不确定发送留在原意图中。 [来源验证](../../../internal/transport/host/codex_session.go) · [DSH 回读用例](../../../internal/integrationtests/dsh_notice_test.go)

## 隔离演练

从仓库根目录运行。使用私有且足够短的 `TMPDIR`、已核对的上一 Go Node v2 产物及可启动临时 PostgreSQL 的宿主。先用 `--prepare-only` 核对本机父任务预览、重放和独立检查，再演练控制器和两个节点切换。

```sh
GO_ATO="$TMPDIR/ato-cutover-candidate"
go build -o "$GO_ATO" ./cmd/ato
python3.12 -B scripts/rehearse_go_cutover.py --ato "$GO_ATO" --prepare-only
python3.12 -B scripts/rehearse_go_cutover.py --ato "$GO_ATO" \
  --previous-ato "$PREVIOUS_GO_ATO" --pg-bin "$PG_BIN"
```

脚本在临时状态根使用合成 worker、Git 与 PostgreSQL，核对保留的节点实例和既有 journal，检查新版与上一 Go 版的切换、排空和再开放、跨节点产物与 final、原键重放及有父历史时的 Python PG 回退拒绝。若成员完成却缺少可消费的产物，先核对同一已结算 run 的 `observed_product_id`，再检查 bundle 的绑定和内容摘要。 [演练脚本](../../../scripts/rehearse_go_cutover.py)

Python v2.4.0 的控制器配置无法读取 Go 专用的 `dsh_session_id` 字段，应在隔离副本把当前固定策略及配置也交给回退目标核验。实际设备、登录恢复、宿主沙箱和供应商连接由各自部署窗口验收。[Python v2.4.0 配置校验](../../../ato/cluster/config.py)
