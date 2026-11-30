# Go 发行、升级与回滚

本文对应集成基线 `d8856fe12844ffb71b958c79e284d3ae7a6660ff`。以下为授权维护窗口使用的接口和条件。平台、数据兼容和演练结果由最终发行记录确认。

## 安装与隔离验证入口

按 [发行与安装](../../../packaging/go/README.md) 提供的可信清单 SHA256 和不可覆盖的版本目录安装。下文的 `$GO_ATO` 是该版本的绝对可执行路径，`$PY_ATO` 是原 owner 的绝对 CLI 路径。保留原二进制、服务配置和实际使用的状态路径。先在独立绝对路径的 `ATO_HOME` 与 `CODEX_HOME` 使用 Go，确认这些环境变量与服务管理器传入的值一致，再评估现有部署。

基线 `version`（等价 `--version`）在打开库之前输出 `ato <version>`。普通入口包括 `list`、`status` 和 `system runtime-status`，当前共用正常 Bootstrap 并打开读写 Store。需要无写入观察时，使用离线一致性快照或经核验的只读工具。单独的 `agent doctor` 支持 `--probe-versions`，执行探测须纳入该窗口授权。

## 维护入口与数据门槛

| 对象 | 基线接口和限制 |
| --- | --- |
| 新的本地状态 | `"$GO_ATO" system initialize --target local --confirm` 分别初始化任务、请求日志及父任务库。仅用于新根目录或经盘点的部分初始化恢复。 |
| 新的节点状态 | `"$GO_ATO" system initialize --target node --confirm` 增加节点 journal。两个 HOME 均须显式为绝对路径。 |
| 本地任务库 | `"$GO_ATO" system migrate --target local --confirm` 显式升级至 schema 6。跨版本要求持久 drain 和维护/Observer 锁。已到 6 时返回当前版本，不能据此证明数据兼容。 |
| 本地通知 schema 退回 | `"$GO_ATO" system rollback --target local --confirm` 执行 6 → 5。维护事务隔离 pending/claimed，删除旧插入处理 trigger，保留额外列与送达证据。该入口处理本地 schema，旧版本能否安全接管须单独验证。 |
| 父任务库 | `"$GO_ATO" system migrate --target parent --confirm` 执行 2 → 3，`system rollback --target parent --confirm` 执行 3 → 2，变更 active 索引。该事务以父库 schema 锁为界，操作员另行停止父调度器及其他 writer。 |
| PG 集群 | `"$GO_ATO" cluster migrate --config "$CONTROLLER_CONFIG" --confirm` 显式迁至 PG schema 5。使用配置绑定的集群及策略，迁移事务使用 advisory lock 和 quiescence 检查。新库使用 `cluster init --config "$CONTROLLER_CONFIG"`。当前 Go CLI 无 PG 降级入口。 |
| 传输请求日志及节点 journal | 请求库 `transport-requests.db` 当前要求 user_version 0 且存在 requests 表；节点 `cluster-node/node-journal.db` 为 schema 1。没有独立 migrate/rollback 目标，必须验证既有请求回执和节点命令的兼容性。 |

通常任务库为 `$ATO_HOME/v2/ato.db`。若该文件不存在且检测到 `$ATO_HOME/tasks.db`，Go 改用旧布局。父库同目录，以任务库去扩展名加 `-workflows.db` 命名。核对实际解析路径，尤其是两套布局并存、曾有不同工作目录或配置文件的部署。Go 通用入口要求任务库 schema 6 和可打开的传输请求库，可能还会打开现有父库。各库的初始化和独立维护均可能部分完成。遇到错误时保留现场，核对每个库的实际版本与事务结果，再决定能否重试。

旧 schema 5 无法通过当前 Go Bootstrap 进入 `system drain`。如果库已经存在有效 drain 记录，显式 Go 维护入口可尝试迁移。否则在维护窗口先由与源 schema 匹配、已经验证的旧 owner 工具建立持久 drain。Python v2.4.0 具有 `system notification-schema --mode upgrade`，同样要求已有 drain，且普通 Store 要求 schema 6。源版本缺少兼容的 drain 路径时暂停，待批准的维护工具补齐该入口。禁止通过直接写版本号、手工写入 drain 行或删锁跨越门槛。

## 停写与接管顺序

1. 固定切换范围及旧、新版本、数据库位置、配置、节点身份和回退对象。暂停上游提交、定时触发及新分配，保留旧 owner 处理已开始的工作。兼容库上用所属版本的 `system drain --mode drain` 阻止新的执行 admission，记录 `system runtime-status` 等证据。集群还需暂停 controller scheduler 和节点新分配。
2. 盘点 executor、worker、reviewer、check、父子/final、租约和容量、原生会话、未决 input/dispatch、Git ref/发布以及 Observer 通知意图与回执。活跃执行留给旧 owner 完成，或经授权走旧 owner 的 `stop` 并确认持久结果、进程身份与组清理。Observer 心跳过期和 lease 到期不能证明已清理。人工等待必须保留 question、answer/accept、输入 revision 及 receipt 关联。unknown 必须保留原任务、run、命令、绑定与回执，只有掌握原执行处置证据时才经确认走 `recover <task-id> --run-id <run> --recovery-token <token> --evidence-sha256 <digest>` 等对应版本的人工对账入口。新版本若缺少对应恢复或审批能力，该状态留给旧 owner 处置，或暂停切换。禁止换 ID、重投或释放仍未确认的容量。
3. 确认已 drain 和对账后，用原部署方式停入口、scheduler、node 服务与剩余 executor，禁用自动重启。最后停止旧 Observer，避免旧 writer 离场期间丢失已有处置链。Go 有 `system observer-stop` 和 `system observer-status`，Python v2.4.0 用 `system observer-stop` 及 `system runtime-status`。按同一 HOME 和库路径核实旧 PID/birth、进程组与锁，确认发送 owner 已退出。部分 Go 服务可启动 Observer，例如 `node serve`，因此这些服务也要等到获得发送权才启动。
4. 在停写窗口取得 SQLite 一致性备份，覆盖任务、父库、传输请求日志和节点 journal。使用一致性备份接口或经核实停写后处理 WAL，不能只复制活动库的主文件。按需保存 PG 一致性备份、配置和任务态/回执清单，并保留 worktree、产物及受控运行证据的引用与权限。执行必要的显式维护步骤，逐库记录版本、结果、失败点与回退条件。若部分成功，保持停写，继续使用同一份当前数据完成处置。
5. 在隔离快照先核对历史摘要、任务、回执、未知与人工等待、角色及协议矩阵。正式切换先保持 drain，核对配置与 authority 后，启动经授权的新角色。只有旧 Observer 已退出且通知账本已对清，才启用新发送 owner。Go 可用 `system observer-start`，也须考虑角色自动启用行为。确认归属和恢复能力后以 `system drain --mode open` 恢复本地执行 admission，再恢复外部提交/调度。节点逐台 drain 与验证，集群控制层统一维护。基线 node CLI 有可选 `node serve --config … --node-v1` 适配与默认 v2 RPC，协议存在本身不能证明 Python/Go 的双向兼容。

## 回退

二进制安装失败与数据库切换失败分别处置。旧版本只有在能解释且安全写入**当前**数据、配置、协议、归属和回执后才可重新接管；先重复 drain、停止自动重启、确认新 writer 及新 Observer 退出，再按真实路径决定是否需要显式 schema 回退。Go 的 local 6 → 5 仅供支持 5 的目标版本使用，Python v2.4.0 本身要求 6。父库退回 2 前也须核对目标 writer 对索引和父任务状态的要求。PG 或节点/请求日志无已验证降级路径时，保持停写并使用已证明可读的诊断入口，待兼容修复和对账方案明确。

备份用于隔离核验和事故取证。禁止用切换前备份覆盖已经推进的新库后恢复发送或重放任务、副作用、发布与原生输入。保留当前库，按原 operation ID、外部回执和见证对账；无法确认的效果继续保留 unknown。只有所有写入与已发生效果在目标 owner 下仍一致、且原 owner 确认退出，才能重开发送和执行。
