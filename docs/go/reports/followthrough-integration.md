# Go 切换后续集成验收

基线 `c3bdc04`，集成头 `2cc7f35`。维护命令、升级与回退演练、操作矩阵、跨 agent 父通知分别来自固定产物 `426a0ae`、`5a48400`、`d90db21`、`719750e`。

首轮 Go 全量测试在旧矩阵的维护命令拒绝断言处 panic。已改为通过当前 REST 路由检查集群授权与本机入口隔离。Node v2 对已结算的维护命令重放同一 journal 回执，并校验 PG 回执的一致性，避免重新写入任务快照。用同一份合成配置验证，Python v2.4.0 加入 `dsh_session_id` 后返回 `INVALID_SERVER_CONFIG`，PG 回退预检已纳入该条件。[Python 配置入口](../../../ato/cluster/config.py)

## 通过

| 范围 | 独立复跑入口与见证 |
| --- | --- |
| Go 全量、race、vet | `ATO_INTEGRATION_GIT=1 go test -count=1 ./...`、`ATO_INTEGRATION_GIT=1 go test -race -count=1 ./...`、`go vet ./...`。PG 和 Python 对照分别由下列入口启用。 |
| Node v2 维护、控制重放、状态 | `ATO_INTEGRATION_GIT=1 go test -count=3 -run 'Test(NodeV2MaintenanceEffectsAndReplay\|ClusterMaintenanceTransportScope\|StatusMergesOnlyBoundPublicExecutionEvidence\|RemoteFinalRecheckUsesFrozenDispatch\|OfflineUnknownOnlyReconciles)$' ./internal/integrationtests ./internal/cluster`。使用真实临时 Git、SQLite、合成 launcher 与内存 HTTP。覆盖脏 checkout 保留、开放问题拒绝重验、错误实例、STOP 围栏、成功和失败回执重放、unknown 只对账，以及错误 run 或 generation 的投影拒绝。 |
| 跨 agent 父通知 | `go test -count=3 -run 'Test(DSHParentInboxSurvivesOutageAndRequiresRegisteredMCPIdentity\|AuthorityParentNoticeRoutesWithoutMemberAndUnknownIsNeverRetried)$' ./internal/integrationtests ./internal/observer`。覆盖注册的 MCP 身份、重开后通知可读、换代与 STOP、静音与伪造拒绝，以及合成队列回执未知时不重发。 |
| 本机演练、历史 journal 与 Git bundle | `go build -o "$GO_ATO" ./cmd/ato`，`python3.12 scripts/rehearse_go_cutover.py --ato "$GO_ATO" --prepare-only`，`ATO_INTEGRATION_GIT=1 go test -count=3 -run '^TestBundleTransferPreservesBinding$' ./internal/cluster`。两份合成历史节点 journal 保留既有回执。本机父任务的 child 与 final 均完成独立内容检查。Git bundle 复跑覆盖重排后的绑定与错误代次拒绝。 |
| Mac 卷未挂载 | 对同一设备号的临时普通目录运行 `scripts/ato_macos_volume_gate.sh "$FIXTURE_ROOT" fixture "$ATO_HOME/v2/ato.db" -- /usr/bin/touch "$FIXTURE_ROOT/side-effect"`。临时 `ATO_HOME` 与 `CODEX_HOME` 独立。退出 75，未创建状态库或执行标记文件。 |

全量矩阵复跑使用 `python3.12 scripts/run_operation_matrix.py --postgres-bin "$PG_BIN" --log "$FIXTURE_ROOT/matrix.log"`。126 行中，9 行通过全部已登记断言，103 行部分通过，10 行验证到 Go/Python 差异，4 行完全受阻。去重后 234 项通过，43 项因私有 socket 权限受阻，失败 0 项。维护、状态、重放、bundle 和父通知相关 15 行已登记本轮结果。[操作矩阵](../operation-matrix.json)

## 失败与宿主复跑

临时 PG 与完整双节点演练已尝试。macOS worker 拒绝 `ipc-sysv-shm`、私有 Unix socket 和回环 TCP bind。PG 用例在 `initdb` 前退出，双节点脚本在监听探测时退出。PG 权威上的维护、跨 agent 通知和回退断言，以及双节点真实进程链，仍待具备这些权限的宿主使用合成夹具复跑。

Python 基线 `python3.12 scripts/run_tests.py` 共执行 415 项，408 项通过，6 项 Unix listener 错误，1 项旧 artifact 断言失败。两类结果均在 `c3bdc04` 专项复现。旧 Python artifact 用例在外置卷同秒覆写时读到相同的 inode、长度、mtime 与 ctime，未发现内容变化。用短私有本机 `TMPDIR` 运行 `python3.12 -m unittest discover -s tests -p test_stage0_batch3_cluster_workflows.py -k test_patch_chunks_reuse_verified_file_and_detect_replacement -v` 通过。Go 读取块时重新校验完整 patch 摘要。[Python artifact](../../../ato/cluster/artifacts.py) · [Go artifact](../../../internal/gitops/artifact.go)

```sh
PATH="$PG_BIN:$PATH" ATO_INTEGRATION_POSTGRES=1 ATO_INTEGRATION_GIT=1 \
  go test -count=1 ./internal/integrationtests ./internal/storage/postgres
PATH="$PG_BIN:$PATH" python3.12 scripts/run_cluster_tests.py
python3.12 scripts/rehearse_go_cutover.py --ato "$GO_ATO" \
  --previous-ato "$PREVIOUS_GO_ATO" --pg-bin "$PG_BIN"
```

本轮使用 Go 1.27.4、Xcode clang/SDK、私有 Go 缓存与临时 `HOME`、`ATO_HOME`、`CODEX_HOME`。复跑时将 Go SDK 和带 `.[cluster]` 依赖的 Python 3.12 放入 PATH，传入 `GOCACHE`、`GOMODCACHE`、`GOTMPDIR` 的私有路径，并设置 `GOPROXY=off`、`GOSUMDB=off`、`GOTOOLCHAIN=local`。PG 演练需要路径短的私有 `TMPDIR`。 `PG_BIN` 指向已提供的 PostgreSQL 工具，`PREVIOUS_GO_ATO` 使用从 `c3bdc04` 构建的独立 Go v2 二进制。

## 仅实机待验

用户选择的 Mac 登录或延迟挂载、实际 Linux 节点和跨设备切换、真实 Codex ↔ DSH 会话与 provider，按[发行手册](../operator/go-release.md)采证。
