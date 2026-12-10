# ATO Go 四项跨端能力独立复审

**REVIEW_ACCEPTED**

复审对象为第 1 代集成提交 `86010ca6acf8d751de9916afcc794be37a3ab656`。当前工作树基线、集成提交与时间线整改产物 `63ad8dd8cd9cf2c9c89e27ac6a6358fbf44636c5` 的 Git tree 均为 `f3f33093af04b4da60a79903a51949dead27a384`。复用同树的本机公开入口、合成节点与独立负例结果，上一代发现的 SQLite 两种恢复顺序问题已复验关闭。本轮 worker 在 Linux 容器内实际通过同树的三项 PostgreSQL 检查，独立 Darwin 宿主也通过三项。本次验收覆盖四项能力的隔离复审范围。 [升级计划](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/reference-upgrade-plan.md) · [Go 交付说明](../../go/delivery.md)

## 公开入口与行为证据

使用 Go 1.27.4、临时 HOME、ATO_HOME、CODEX_HOME、私有构建缓存与合成 Git、SQLite、节点和执行器。构建 `cmd/ato` 后，实际二进制的 `ato system initialize --target local --confirm` 返回 SQLite task schema 6 和 parent schema 3。`ato inbox --aggregate` 返回 `items`，原 `ato inbox` 返回 `requests`。默认 Git 启动器的缓存写入被沙箱拒绝，影响了两个 worktree 绑定用例。改用同机 Xcode 工具链的 Git 二进制后，两项通过。

在带两个待答事项与合成 DSH 样本的临时账本上，用构建的 CLI 分进程翻页、答复并以发生实例读回同一回执。回执隐去答案，答复前的待办游标返回 `STALE_REQUEST`，刷新后只剩另一条待答。两个 CLI 进程间续读时间线保持来源和水位，`project evidence --section execution` 可从该来源读到 DSH 包装器见证及 `released` 清理状态。

| 能力 | 本代复核结果 |
| --- | --- |
| UP-09 跨设备待办 | `TestActionItems` 通过。本机 CLI `ato inbox --aggregate`、`GET /api/v1/action-items` 与 MCP `ato_action_items` 均可达。核对授权先于计数和分页，未授权节点未被健康探测，越权目标无条目或来源缺口。合成控制面断连时保留发生实例、观测时间和来源缺口，恢复后重读权威检查点。不同 run 的验收与历史检查点保留各自绑定。 [待办夹具](../../../internal/integrationtests/action_items_test.go) |
| UP-05 跨 Agent 人工回执 | `TestDecisionReceipt` 的本机问答、Git 产物、父成员代次和节点 journal 子项通过。经 REST `answer`、`accept`、MCP `ato_answer`、`ato_decision_receipt` 及 CLI `ato decision-receipt` 核对。同一发生实例异内容竞答仅一个落账，原内容重放保留首个操作者、入口和时间。竞答子项独立重复八次。仅读主体提交和读回执均为 `FORBIDDEN`，他任务发生实例为 `NOT_FOUND`。旧代次迟答被拒，已落账历史仍可读，旧问题 ID 仍可答复。通知及 transport ACK 本身不产生业务回执，公开 trace 无答案及操作者字段。 [回执夹具](../../../internal/integrationtests/decision_receipt_test.go) |
| UP-02 可续读 run 时间线 | `TestRunTimeline` 通过。CLI `ato project evidence`、REST `trace`、`evidence` 和 MCP `ato_trace`、`ato_evidence` 按授权 run 联通。旧默认保留最近 200 条，旧数字游标形状保留。版本化页固定水位，窗口外事件靠 checkpoint 续读，窗外点查成功，错 run 或他任务事件为 `NOT_FOUND`。节点断连返回缺口且游标不推进。库重启、备份回退、文件替换与两种来源轮换顺序均通过。 [时间线夹具](../../../internal/integrationtests/run_timeline_test.go) |
| UP-11A 实际执行环境证据 | `TestRunEnvironment` 通过。经 `status` 和 `evidence --section execution` 核对冻结声明、已登记进程启动参数、Codex 协议回应和 DSH 外层包装器见证。集群过滤错 run 或错节点实例样本。旧 run 无样本显示 `unavailable`，已登记但未采样显示 `not_sampled`。STOP、恢复与清理由 PID 出生身份和账本事件关联，PID 复用或不确定时不误报清理。公开证据隐藏原生会话 ID、凭据、私有路径及完整 argv。 [执行环境夹具](../../../internal/integrationtests/run_environment_test.go) |
| 四项联通 | `TestReferenceCrossAgent/local_readback_and_retained_run` 通过。CLI 聚合定位待答，模拟 Codex 的 MCP 主体提交，模拟 DSH 读取同一回执，再刷新待办。REST 游标可在 MCP 续读，执行环境引用在 CLI 与 MCP 一致。当前 run 切换后历史引用仍可查，伪造来源及跨任务 run 被拒绝。 [跨端夹具](../../../internal/integrationtests/reference_cross_agent_test.go) |

## SQLite 恢复复现与独立负例

1. 在临时 SQLite 中种入两个任务及至少三条同 run 事件。从 REST `GET /api/v1/tasks/{task_id}/trace?trace_version=1&run_id={run_id}&limit=1` 保存首屏 `next_cursor`，再读至 `checkpoint_cursor`。用 `VACUUM INTO` 备份，随后追加事件。
2. 关闭账本，原路径写回备份，保留 `.timeline-cursor-key`，移除 `.timeline-key`，重开服务。分别做两次独立恢复，一次先由客户端 A 用旧游标续读，一次先由客户端 B 用自己的凭据打开新首屏。
3. 以同一有权主体经 MCP `ato_evidence` 重放两个旧游标。两种顺序均返回空页、`resync_required=true`、`gap.reason=source_changed`，无生命周期、运行环境引用或可推进游标。先续读时来源可为空，新首屏出现后旧游标返回新来源，新游标仍可读到与备份一致的事件 ID 和类型。
4. 独立探针分别翻转 nonce、密文和末尾认证标签中的一个字节位，并测试额外 Base64 补位。两种旧游标均得到 `USAGE`。同一游标在另一主体、任务或显式 run 下得到 `FORBIDDEN`。撤去仓库授权时得到 `NOT_FOUND`。在源文件缺失和重建后均检查拒绝行为。两个私有 sidecar 均核对为 32 字节的 `0600` 普通文件。

恢复顺序可由 `TestRunTimeline/in_place_restore_with_key_rotation` 复现。独立探针以临时 Go overlay 在本代源码上跑三轮，另覆盖 checkpoint、REST 至 MCP 切换、分段篡改和仓库撤权。整改将来源标识密钥与游标认证密钥分开，在验证游标和调用范围后给有权旧游标返回恢复响应。升级沿用旧来源密钥认证已签发的游标，普通重启保持连续。存量单密钥安装需在首次恢复前先打开一个版本化页。 [恢复操作](../../go/run-timeline.md) · [认证与来源读路径](../../../internal/storage/sqlite/run_timeline.go#L83) · [密钥安装](../../../internal/storage/sqlite/run_timeline_cursor.go#L108)

用临时 overlay 将两个时间线实现文件置为 `777957b` 版本，另构建旧 CLI。旧 CLI 实际签发游标且只生成来源密钥。本代 CLI 第一次读该游标时保持原来源和水位，补建认证密钥。此后移除来源密钥，由本代 CLI 先打开新首屏，旧 CLI 签发的游标仍得到 `source_changed`。

## PostgreSQL 按产物核对

| PostgreSQL 行为用例 | 第 0 代 `777957bcfe827d03fd4e31d0862404249c2b8228` 独立临时 PG | 第 1 代本轮 worker Linux ARM64 | 第 1 代独立 Darwin 宿主 |
| --- | --- | --- | --- |
| `TestPostgresActionItems`，控制器启动与 PG 检查点 | PASS | PASS 0.59s | PASS 3.55s |
| `TestDecisionReceipt/cluster_node_and_pg`，丢响应对账与验收 | PASS | PASS 0.64s | PASS 1.37s |
| `TestReferenceCrossAgent/two_nodes_partition_and_human_decision`，两节点分区、恢复与人工决策 | PASS | PASS 0.82s | PASS 2.92s |

本轮 worker 先在同一 shell 环境用 `check_worker_test_env.py unix loopback darwin-pg-ipc` 预检。Unix socket 和 loopback 可用，Darwin 的 System V 共享内存被沙箱拒绝，报 `macOS sandbox denies ipc-sysv-shm before initdb`。本轮 PostgreSQL 验收使用指定的预置容器与容器私有 IPC。 [预检实现](../../../internal/testfixture/postgres/preflight.go) · [临时 PG 夹具](../../../internal/integrationtests/postgres_test.go#L23)

本轮 worker 实际执行的命令如下，`start -a` 启动并附着到既有容器，待其退出后读取状态。

```sh
/opt/homebrew/bin/docker --host unix:///Users/aias/.colima/default/docker.sock start -a ato-review-86010ca-g9glkp
/opt/homebrew/bin/docker --host unix:///Users/aias/.colima/default/docker.sock inspect --format '{{.State.ExitCode}}' ato-review-86010ca-g9glkp
```

`start -a` 输出了表中本轮 worker 三项 PASS 和末行 `PASS`，无 `SKIP` 或 `FAIL`，命令退出码为 0。`inspect` 输出 `0`。实跑输出还给出 Git 2.39.5、PostgreSQL 15.19 和 `/opt/review.test` 的 SHA256 `f40e0ae1f501da852bddf13c1c2e410d884d4c15f36cc7eb95a62619f5ab329a`，与交接固定值一致。交接标明该二进制由同树源码以 `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go test -mod=readonly -c ./internal/integrationtests` 构建。容器按交接配置使用非 root、只读根目录、私有 tmpfs 和 IPC、临时 Git 与 PG15，无网络或宿主 bind mount。 [宿主容器准备记录](/Volumes/data/.codex/tasks/ref-g1-pgworker.g9GlKP/container-preflight.log)

独立 Darwin 宿主的同树 JSON 测试日志有三项各自的 `pass` 和包级 `pass`，无 `skip` 或 `fail`，运行元数据的退出码为 0。 [宿主测试日志](/Volumes/data/.codex/tasks/ato-go-dev-repair-ac2fea27/go/logs/ref-g1-review-86010ca-20261130-223353.log) · [宿主运行元数据](/Volumes/data/.codex/tasks/ato-go-dev-repair-ac2fea27/go/logs/ref-g1-review-86010ca-20261130-223353.json)

第 0 代临时 PG 日志仅对应第 0 代产物。 [旧代测试日志](/Volumes/data/.codex/tasks/ato-go-dev-repair-ac2fea27/go/logs/review-g0-pg-777957b-20261130.log)

## 重跑命令与实机边界

在临时 HOME、ATO_HOME、CODEX_HOME 下运行，使用本地 Go 1.27.4、Git、私有构建缓存和只读依赖缓存。第二组需在 PATH 提供 `initdb` 和 `pg_ctl`，并在支持 System V 共享内存的隔离环境运行。夹具自行初始化私有实例并关闭 TCP。

```sh
ATO_INTEGRATION_GIT=1 go test -count=1 -v -run '^Test(ActionItems|DecisionReceipt|RunTimeline|RunEnvironment|ReferenceCrossAgent)$' ./internal/integrationtests
ATO_INTEGRATION_GIT=1 ATO_INTEGRATION_POSTGRES=1 go test -count=1 -v -run '^Test(PostgresActionItems|DecisionReceipt|ReferenceCrossAgent)$/^(cluster_node_and_pg|two_nodes_partition_and_human_decision)$' ./internal/integrationtests
python3.12 scripts/run_tests.py
```

另以 `ATO_INTEGRATION_GIT=1 go test -count=1 ./...` 运行全树离线 Go 检查，未在该轮 PATH 提供 PostgreSQL，适用的测试均通过。

本轮 worker 在 APFS 的私有临时目录重跑 `python3.12 scripts/run_tests.py`，412 项均通过，退出码为 0。Git 启动器仍报告 `xcrun` 缓存写入被沙箱拒绝。上一代在外置 HFS+ 上失败的时间戳敏感用例 `test_patch_chunks_reuse_verified_file_and_detect_replacement` 本代在 APFS 通过。 [Python 夹具](../../../tests/test_stage0_batch3_cluster_workflows.py#L293)

合成 Codex app-server 和 DSH 包装器覆盖启动配置、协议采样和清理证据的绑定。Codex socket 和 Basic Memory 字段观测实际传入的启动参数及识别到的配置项。真实 provider、真实跨设备网络、生产执行器的 Linux 沙箱约束、既有 owner 退场及发行切换仍待实机和用户最终人工验收。 [执行环境契约](../../go/run-environment.md) · [交付边界](../../go/delivery.md)
