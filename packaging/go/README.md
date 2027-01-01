# ATO Go 发行与并存安装

本目录包含构建器 `release.sh`、资产发布器 `release-assets.sh`、安装器 `install.sh` 和共用校验逻辑 `common.sh`。使用同一可信 checkout 中的脚本。每个发行包同时包含主命令 `ato-go`（`./cmd/ato`）和消息网关 `ato-webhook`（`./cmd/ato-webhook`）。

## 选择构建目标

| 目标 | 构建宿主 | 工具链与运行条件 |
| --- | --- | --- |
| `darwin/arm64` | Apple Silicon macOS 原生 arm64 | Go 1.27.4、Xcode Command Line Tools / clang、cgo 和目标系统的 libproc。进程身份和信号所需接口及 macOS 最低版本待实机验证。 |
| `linux/amd64` | Linux amd64 或 arm64 | Go 1.27.4，`CGO_ENABLED=0`，`GOAMD64=v1`。部署前须验证内核的进程身份和 pidfd 信号能力。 |
| `linux/arm64` | Linux arm64 或 amd64 | Go 1.27.4，`CGO_ENABLED=0`，`GOARM64=v8.0`。部署前须验证内核的进程身份和 pidfd 信号能力。 |

这是脚本允许的候选矩阵。Linux 允许在两种 Linux 架构间交叉构建。macOS 仅原生构建，`darwin/amd64`、Rosetta 下的 x86_64 环境、Windows 及其他组合会被拒绝。Darwin 无 cgo 实现返回进程身份未知，发行器始终启用原生实现。

## 生成发行目录

在受信任的构建环境，以 Bash、Git、Go、tar 和平台 SHA256 工具运行。准备可用的 Go 模块缓存，或为构建授权依赖获取；`go.mod` 和 `go.sum` 来自指定提交。使用实际授权的版本和完整提交，版本格式为 `X.Y.Z` 或 `X.Y.Z-rc.N`。

```sh
packaging/go/release.sh "$VERSION" "$SOURCE_REPO" "$SOURCE_COMMIT" "$TARGET" "$NEW_BUNDLE"
```

`SOURCE_REPO` 是可信 Git 工作树的绝对规范根路径。发行器从完整的 40 位提交 SHA 导出编译输入，忽略工作树未提交内容，将显式发布版本注入 Go 入口和宿主运行时声明，生成一个新发行目录。发布者负责记录获准的版本、提交和目标对应关系并公布清单 SHA256。脚本输出 SHA256，发布渠道的真实性须另行保证。

发行目录包含两个二进制、项目许可、`THIRD-PARTY-NOTICES.txt`、`MANIFEST`，以及 Linux 的两份 AppArmor profile 源文件。声明文件覆盖目标平台上两个二进制的模块依赖并集及 Circle 工作台的许可。`ato-go` 嵌入所选提交的 Circle 发布目录，支持直接启用同源工作台。打包与部署可使用已构建的静态包。SQLite/PG SQL 与 Node bridge/path guard 已嵌入二进制。Linux profile 由操作员按部署要求配置。发布者可将目录封装用于传输，安装器读取放在可信目录里的固定文件集合。Go CLI 仍按能力需要 Git、provider CLI、Node、沙箱工具和用户自定义验收命令。签名、公证、依赖许可完整性审阅和实机资格须在正式发行前完成。 [工作台灰度与回退](../../docs/zh/go/operator/go-release.md#执行工作台灰度与回退)

## 安装与升级二进制

```sh
packaging/go/install.sh "$VERSION" "$TRUSTED_MANIFEST_SHA256" "$BUNDLE" "$NEW_PREFIX"
```

从受信任的发布记录取得目标版本和清单 SHA256，再交给安装器。版本、宿主平台、构建属性、清单和每个发行文件的字节都必须匹配。缺少可信摘要、版本不匹配、平台未知或摘要错误均会失败。安装器无需 Go、Python、网络或 sudo，使用 Bash、平台 SHA256 工具与基本文件工具。

使用调用者拥有的现存私有目录作为新前缀的父目录，例如 `$HOME/.local/ato-go`。路径使用绝对规范路径，允许 ASCII 字母、数字、空格及 `_ . - /`。祖先必须是真实目录，归 root 或当前用户所有，且禁止组和其他用户写入。以受信任的用户和 ACL 配置维护这些目录。`NEW_PREFIX` 必须尚不存在。发行器和安装器在父目录中使用共享锁 `.ato-go-publish.lock` 串行化同一父目录下的并发发布（兼容大小写不敏感文件系统如 macOS APFS），安装器先在同父目录内校验全部文件并将两个二进制设为 `0755`，再以一次目录重命名发布完整前缀。操作期间由脚本独占新前缀。若中断后留下 `.ato-go-stage.*` 或 `.ato-go-publish.lock`，先确认发布进程已退出，再清理残留或改用新的前缀。仅含 `ato-go` 的旧包继续使用其发行版本对应的安装器。

通过 `"$NEW_PREFIX/ato-go"` 直接调用主命令，通过 `"$NEW_PREFIX/ato-webhook" serve --config FILE` 启动消息网关。独立前缀可保留多个 Go 发行版本。系统命令、PATH、服务、AppArmor 配置和数据库均由独立操作处理。参见 [部署加固](../../docs/zh/deployment-hardening.md) 和 [升级与回滚](../../docs/zh/go/operator/go-release.md)。

### 切换正在使用的本机安装

在仓库根目录运行 `sh ./install.sh` 会下载、验证并切换最新稳定发行包。使用 `--version X.Y.Z` 固定版本，或用 `--from-source` 本地编译。安装器会恢复升级前的任务准入状态。已有安装需要 Bash、jq、可执行的旧 CLI 和正确的 `HOME`、`ATO_HOME`。在二进制安装器的四个参数后追加 `--activate "$HOME/.local/bin"` 可同时切换稳定启动路径。单独调用已核验前缀内的切换器也可以重试：

```sh
bash "$NEW_PREFIX/activate.sh" "$NEW_PREFIX/ato-go" "$NEW_PREFIX/ato-webhook" "$HOME/.local/bin"
```

macOS 用户可以保持固定启动路径和本机签名身份。首次安装或切换时加 `--macos-local-sign`，后续在同一个启动目录直接运行普通升级。旧版本回退使用当前切换器和经核验的旧二进制。[本机签名与恢复](macos-local-sign.md#中文)

兼容的本机升级无需等待正在执行的任务。安装器短暂暂停新任务和后续 DAG 阶段的派发，切换启动程序、服务和 Observer，再恢复原准入状态。已经启动的运行由原执行器继续完成。恢复派发后，新运行使用新版。用 `ato system runtime-status` 可分别查看当前程序和各运行的版本。

安装器核对任务和运行 ID、执行器 PID 和启动身份、库版本、交接协议及执行策略。切换期间允许任务正常结束。如果执行器被替换、归属不明、停服可能终止执行器，或仍有待处理命令、未经核实的未决事项，安装器会报告原因并中止切换。Linux 上尤其要注意 systemd 停服时可能同时终止同一控制组内的执行器。

安装器会在预检前检查当前用户的 SQLite 库及其 WAL、SHM 文件，自动收紧备份恢复时多出的组或其他用户权限。需要变更库版本时必须停写。安装器先在隔离副本上演练，再在停写后的最终备份副本上复验。单机任务库从 schema 7 或 8 升至 9，已有的配套工作流库随后迁至 schema 4。没有工作流库的实例不会因升级新建该库。节点与集群按各自的维护流程交接。

停写备份按原版本保存在 `$ATO_HOME/upgrade-backups/schema7.*/source` 或 `$ATO_HOME/upgrade-backups/schema8.*/source`。任务库和工作流库分别提交。只有确认任务库仍是原版本时，安装器才会在迁移失败后恢复旧程序。确认已升至 9 时，安装器保留新版，按需重试尚未确认的工作流库迁移，再恢复服务和原有准入状态。版本无法核实或恢复失败时，保留升级锁和备份，按下文的恢复步骤核对现场。

已有人工逐项核实的历史未决事项时，首次使用以下参数交给安装器。安装器会保存清单路径和经独立核对的摘要。后续普通升级会对当前事实重新校验摘要并逐项比对；新出现的未决事项仍须核实。

```sh
sh ./install.sh --closeout "$CLOSEOUT_FILE" --closeout-sha256 "$CLOSEOUT_SHA256"
```

清单使用 `recorded_at`（RFC 3339）、同目录的 `evidence_file`、`evidence_sha256` 和 `items`。每项包含 `operator_disposition: "closed_after_review"` 和 `task_id`。

- 本机未决请求填写 `operation`、`key_sha256`、`arguments_sha256` 和 `ato_journal_state: "unresolved"`。原请求必须属于 `@local`，在 `recorded_at` 当时或之前创建，且仍无结果。清单须覆盖请求日志中的全部未完成记录。
- 运行记录填写当前 `run_id` 和 `ato_disposition`。已完成任务可使用 `EXECUTION_UNKNOWN` 或 `CLEANUP_BLOCKED`，已停止任务可使用 `stopped_after_reconciliation`，后者须有时间匹配且引用同一证据摘要的对账事件。

父任务无需全部完成或停止。等待评审或人工输入的父任务可以保持原状态。使用历史清单时，活动运行适用相同的兼容性核验。已结算运行遗留的子进程和复核后的记录变化仍会阻止升级。通过预检后，`runtime-status` 仍显示留存的原始记录。


macOS 会检查当前账号的 LaunchAgent。已确认属于同一实例的 job 如果固定到当前旧发行文件，安装器会把它改为稳定的 `ato` 或 `ato-webhook` 入口。对于可识别的字面量 `exec` 包装脚本，只给该 job 写入专用副本。无关的 shell job 会跳过。原先应常驻的服务会重试启动，并核对进程及监听端口或 Unix socket；按需 job 可以回到等待状态。若 macOS 拒绝服务进程访问仓库卷，仍须由用户在系统中授权。

#### 通过环境包装器启动的 macOS 节点

对当前 GUI 域中已加载、正在运行的用户 LaunchAgent，使用 `--launch-agent` 指定 plist，再用 `--env-wrapper` 声明受信任的包装器绝对路径。该作业须配置 `RunAtLoad=true`、`KeepAlive=true` 或非空的 `KeepAlive` 字典。支持的 `ProgramArguments` 顺序为 `EXEC CONFIG ATO node serve ...`，前三项均为绝对路径。如果 plist 另有 `Program`，它也必须指向 `EXEC`。已加载作业与磁盘 plist 的工作目录须一致。如果无法核对 `WorkingDirectory`，先在维护窗口按预期定义重载并验证节点就绪。

探测在核对过的工作目录中通过 `env -i` 运行包装器，仅传入 `HOME` 和有值的 `ATO_HOME`、`CODEX_HOME`，分别取已加载作业与预期重载时的值。包装器读取自己的私有配置、注入凭据，并用与正常启动时相同的设置 exec 探测命令。安装器将探测生成的三个路径与安装环境核对。

当前配置的探测只反映新启动进程的环境。确认正在运行的节点所用的 `HOME` 和 `CODEX_HOME` 与当前包装器配置一致后，传入 `--confirm-wrapper-homes`。如果节点启动后改过这些路径，或无法确认一致，先在维护窗口按预期配置重载该作业并验证节点就绪，再传入此参数。

```sh
ATO_HOME="$NODE_STATE" CODEX_HOME="$NODE_CODEX_HOME" sh ./install.sh \
    --bin-dir "$NODE_BIN" --launch-agent "$NODE_PLIST" --env-wrapper "$EXEC_ENV" \
    --confirm-wrapper-homes
```

用拥有该 LaunchAgent 的账号运行，确保服务和安装环境中的 `HOME`、`ATO_HOME`、`CODEX_HOME` 使用相同的绝对路径。稳定启动目录中的 `ato` 如已存在，须与 plist 中的旧程序指向同一文件。直接从不可变发行目录运行的节点可用新的专用启动目录。源码安装、离线安装的 `--activate BIN_DIR` 和直接调用 `activate.sh` 均接受相同的服务参数。后续升级继续传入该声明。可结合 `--macos-local-sign` 使用现有本机签名流程。

先按节点维护手册暂停新分配、确认在途工作已处理且本地数据兼容。由一位操作者在启动定义和配置稳定的窗口执行升级。安装器用 `lsof` 核对当前 PID 的程序及所持有的节点服务锁，以确认它实际使用的 `ATO_HOME`。随后通过 `system runtime-status` 和 `system upgrade-preflight` 检查本地状态，升级和兼容回退期间保留节点原有的本地准入状态。

安装器备份旧二进制及需修改的 plist，停服后将第三个参数改到稳定的 `ato`，保留包装器、私有配置路径和所有角色参数。重载后核对稳定 PID、实际程序、状态目录和监听。候选启动失败时，兼容回退恢复旧启动路径，复用启动重试和就绪检查。若作业无 PID、服务锁无法核实或当前配置与运行实例不符，先在维护窗口核实 `lsof` 访问权限，并按预期配置重载和核对节点，再重新运行安装器。

包装器依赖 launchd 提供的 `PATH` 或其他变量才能通过探测时，请手工切换。在维护窗口用 `packaging/go/install.sh VERSION MANIFEST_SHA256 BUNDLE NEW_PREFIX` 校验并安装到独立前缀。备份 plist 和旧二进制，按原部署方式停服，将第三个参数改为新前缀下的 `ato-go`，保留原工作目录、服务环境和包装器配置。重载后核对节点实例、监听和心跳。若启动失败，在满足兼容回退条件时恢复原定义和旧程序。 [升级与回滚](../../docs/zh/go/operator/go-release.md#通过环境包装器升级-macos-节点)

#### 其他服务与恢复

Linux 会检查当前 systemd 用户管理器的活动 unit，核对直接启动的可执行文件和环境。可用 `--launch-agent /绝对路径/job.plist` 或 `--user-unit name.service` 追加检查。多个实例共享启动路径、影响 ATO 的动态脚本以及 systemd 的 `EnvironmentFile` 或执行环境覆盖需要先明确实际归属。系统级服务、其他账号、容器和集群按运行手册切换。 [升级与回滚](../../docs/zh/go/operator/go-release.md)

Linux 有旧启动文件或状态时会主动查询 systemd 用户总线。总线不可用时，先恢复查询能力。独立核实当前账号没有运行或待自动重启的服务使用这些启动路径后，可以传 `--no-services` 记录这项确认。查询成功时切换器仍检查已发现的服务。没有旧启动文件、状态或显式服务的首次安装可在无总线环境进行。

源码安装和带 `skills.tar` 的离线安装可加 `--skills-dir DIR`。离线安装在 `--activate BIN_DIR` 后指定该选项。切换器在关闭准入前暂存控制器的 templates 和 scripts，升级时清理旧包的 SKILL.md 和 references，保留其他用户文件。目标与源是同一目录时沿用该目录。

升级锁和备份位于 `BIN_DIR/.ato-upgrade.lock`。同 schema 切换失败，或确认迁移事务尚未提交时，安装器会尝试恢复旧启动文件、服务和准入状态。迁移已提交时，安装器会用新版重试服务启动、Observer 和准入恢复，并保留当前数据。涉及 skill 时，`actions` 记录其独立备份锁的位置。若强制终止、候选已接收工作或恢复过程中无法确认停稳，保留锁与备份。恢复不完整时，先核对实时 schema、准入、PID 和两份启动文件。schema 已推进时继续修复新版服务。旧启动文件是相对软链接时，从原安装位置核实链接目标。待两份文件的版本与服务实例都确认后，再恢复原准入并清理锁。

### 从已发布的 v2.5.0 或旧 Python 发行迁移

v2.5.0 的历史 GitHub Release 没有 Go 二进制资产，GitHub 生成的源代码归档可用于审计旧版本。直接执行该标签的 `install.sh` 并带 `--editable`、`--venv-dir` 或 `--server` 会进入旧 Python 安装器。它会改写 venv、Python 包和启动文件，其路径没有 Go 切换器的排空、停服和回滚。历史标签的默认 Go 路径也随标签固定。传 `ATO_INSTALL_REF=v2.5.0` 会选用该标签的构建和切换代码。

受维护的 Go 源码入口会拒绝这些旧参数。先用原部署的绝对命令路径识别是 Python 启动脚本还是 Go 二进制，盘点原服务、venv、状态目录和启动配置。已有兼容 Go 库的 v2.5.0 用户可使用受维护分支或新标签的安装入口，在同一 `ATO_HOME` 执行上面的切换。Python 用户先按[停写、备份和 schema 迁移步骤](../../docs/zh/go/operator/go-release.md#停写与接管顺序)用旧 owner 排空并停服，保留原 venv、两套启动定义和一致性备份。将新版 Go 安装到独立前缀，使用副本验证兼容与显式迁移，再切换服务定义并按原准入状态恢复。旧实现接管前需要确认其能解释当前数据。

## 维护者发布未来版本

构建和发布共用 [.github/workflows/release-go.yml](../../.github/workflows/release-go.yml)。在待发布提交已进入目标分支、工作流也已进入默认分支之后，创建获准的新 `vX.Y.Z` 或 `vX.Y.Z-rc.N` 标签。选择该标签手动运行工作流，并传入标签解析出的完整提交 SHA：

```sh
TAG=vX.Y.Z
SOURCE=$(git rev-parse "$TAG^{commit}")
gh workflow run release-go.yml --ref "$TAG" -f source_commit="$SOURCE"
```

每个构建 job 核对事件 ref、事件 SHA、实际 checkout 和标签解析，然后从同一提交导出源码。macOS job 使用 Apple Silicon 原生 cgo，Linux 在 amd64 runner 上构建两种架构。全部三个 job 成功后，发布 job 重新核对清单、目标、提交、版本、许可文件和每个文件的 SHA256。每个目标的 `ato-go-VERSION-OS-ARCH.tar.gz` 包含两个可执行文件、切换脚本、清单、许可和 `skills.tar`，Linux 包还包含 AppArmor profile。发布记录有三份归档、`SHA256SUMS` 和 `MANIFEST-SHA256SUMS`。RC 标签对应预发行版。

发布先创建有标签与提交标记的草稿，只上传缺少的文件。五项资产全部由 GitHub 返回并通过摘要核对后，工作流再次确认远端标签指向原提交，再发布草稿。已有资产与预期 byte-for-byte 一致时可重用，已有完整发行重跑成功。构建或校验失败时，修复后重跑同一次工作流。上传中断时优先重跑失败的发布 job，沿用原构建产物。草稿包含冲突资产、已公开发行缺资产或标签已变化时，发布 job 会报错，须由维护者核对原草稿和运行记录。历史发行与历史标签保留原样。

## 从 GitHub Release 安装

从可信的发行记录取得目标归档、归档摘要和清单摘要，使用与标签对应的 `packaging/go/install.sh`。以下以 Apple Silicon 为例；Linux 根据 `uname -m` 选择 `linux-amd64`（`x86_64`）或 `linux-arm64`（`aarch64`）。

```sh
ASSET="ato-go-$VERSION-darwin-arm64"
awk -v name="$ASSET.tar.gz" '$2 == name' SHA256SUMS | shasum -a 256 -c -
mkdir "$BUNDLE"
tar -xzf "$ASSET.tar.gz" -C "$BUNDLE"
MANIFEST_SHA=$(awk -v name="$ASSET/MANIFEST" '$2 == name {print $1}' MANIFEST-SHA256SUMS)
bash packaging/go/install.sh "$VERSION" "$MANIFEST_SHA" "$BUNDLE" "$NEW_PREFIX"
```

在 Linux 上可用 `sha256sum -c -` 核对归档。在进入下一条命令前确认归档摘要检查成功。选择受信任父目录下的绝对路径作为 `BUNDLE` 和 `NEW_PREFIX`，再按前面的激活步骤切换。已安装的独立前缀核验完好时，可以直接重试 `activate.sh`。

### 交接演练记录

2026-12-02 在 Darwin arm64 worker 上使用了临时 HOME、ATO_HOME、CODEX_HOME 和模拟服务管理器。可在执行宿主复查以下用例：

| 检查 | 可复查结果 |
| --- | --- |
| `TestRuntimeStatusIncludesUnsettledLedgers` | 真实 Go CLI 读取合成 SQLite 库。无活动 run 时仍看到未确认的 dispatch、未完成的 transport request 和节点命令。对账完成后回到显式空清单，原有 drain 标志保持。 |
| `bash packaging/go/tests/upgrade.sh` | 活动、未决、空旧清单无法补证、查询失败和状态目录冲突均在停服前退出。有可复查空清单、无服务首次安装和同实例自动/显式停启均能完成。 |
| 同一升级脚本的故障注入 | 在两个文件替换前后、Observer 调用、LaunchAgent 停启和 skill 重命名处发送 TERM。正常回滚检查旧二进制对、原始软链接、skill、Observer 和准入。候选进程未能停稳或重开准入后出现新工作时保留恢复锁。 |
| 同一升级脚本的就绪与 skill 用例 | 加载成功但进程始终缺席或 PID 不断变化时恢复旧版，合法按需 job 可恢复等待。skill 暂存失败、替换失败、同源和保留用户文件都有断言。 |
| `bash packaging/go/tests/release.sh` | 在合成 Git 标签运行正式的 ref、collect、plan、publish 步骤。检查三份命名、归档的固定成员、权限和两套摘要。模拟缺包、提交不符、内容损坏、上传中断、草稿资产冲突、标签变化、补传和已发布重跑。模拟请求日志核对失败时没有发布调用。 |

worker 的 `go vet ./...` 以及隔离 runner 中新增 CLI 回归和 `TestOperationMatrixLocalCLI` 的带 Git race 检查通过。冻结的全量 race 由 ATO 宿主独立执行。

三目标真实构建和上传尚待 GitHub runner 验证。worker 直接调用原生构建入口时，macOS 沙箱限制了 `sysctl hw.optional.arm64`。实际 launchd/systemd 行为、目标架构二进制与安装 smoke test 需使用目标 OS 上的合成服务账户实测。宿主 PostgreSQL 测试需要 SysV 共享内存，worker 自检通过了 Unix socket 和 loopback。发布演练使用无凭据的本地 GitHub CLI fixture。

### 恢复执行节点的本地准入

执行节点升级前，先从控制端暂停调度，核对节点上没有在途运行、未决命令和未对账效果。停用节点服务和 Observer，备份任务、工作流、请求和节点日志库。在该节点原有的 `ATO_HOME` 和 `CODEX_HOME` 环境中执行维护。版本 7 或 8 的任务库先执行 `system drain-legacy --target local --confirm`，随后依次执行 `system migrate --target local --confirm` 和 `system migrate --target parent --confirm`。

仅在升级前该节点允许准入时，使用新版本执行 `system reopen-node --target node --confirm`。该命令要求节点服务和 Observer 已退出，并检查节点日志、在途执行、升级预检及可写工作流库版本。确认结果中的 `Draining` 为 `false` 后再启动节点。此命令不改变控制端的调度状态。核对所有节点的新心跳后，按维护前状态恢复控制端准入。
