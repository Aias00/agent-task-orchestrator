# ATO Go 发行与并存安装

本目录包含发行器 `release.sh`、安装器 `install.sh` 和共用校验逻辑 `common.sh`。三个文件置于同一可信目录。每个发行包同时包含主命令 `ato-go`（`./cmd/ato`）和消息网关 `ato-webhook`（`./cmd/ato-webhook`）。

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

发行目录包含两个二进制、项目许可、`THIRD-PARTY-NOTICES.txt`、`MANIFEST`，以及 Linux 的两份 AppArmor profile 源文件。声明文件覆盖目标平台上两个二进制的模块依赖并集。SQLite/PG SQL 与 Node bridge/path guard 已嵌入二进制。Linux profile 由操作员按部署要求配置。发布者可将目录封装用于传输，安装器读取放在可信目录里的固定文件集合。Go CLI 仍按能力需要 Git、provider CLI、Node、沙箱工具和用户自定义验收命令。签名、公证、依赖许可完整性审阅和实机资格须在正式发行前完成。

## 安装与升级二进制

```sh
packaging/go/install.sh "$VERSION" "$TRUSTED_MANIFEST_SHA256" "$BUNDLE" "$NEW_PREFIX"
```

从受信任的发布记录取得目标版本和清单 SHA256，再交给安装器。版本、宿主平台、构建属性、清单和每个发行文件的字节都必须匹配。缺少可信摘要、版本不匹配、平台未知或摘要错误均会失败。安装器无需 Go、Python、网络或 sudo，使用 Bash、平台 SHA256 工具与基本文件工具。

使用调用者拥有的现存私有目录作为新前缀的父目录，例如 `$HOME/.local/ato-go`。路径使用绝对规范路径，允许 ASCII 字母、数字、空格及 `_ . - /`。祖先必须是真实目录，归 root 或当前用户所有，且禁止组和其他用户写入。以受信任的用户和 ACL 配置维护这些目录。`NEW_PREFIX` 必须尚不存在。发行器和安装器在父目录中使用共享锁 `.ato-go-publish.lock` 串行化同一父目录下的并发发布（兼容大小写不敏感文件系统如 macOS APFS），安装器先在同父目录内校验全部文件并将两个二进制设为 `0755`，再以一次目录重命名发布完整前缀。操作期间由脚本独占新前缀。若中断后留下 `.ato-go-stage.*` 或 `.ato-go-publish.lock`，先确认发布进程已退出，再清理残留或改用新的前缀。仅含 `ato-go` 的旧包继续使用其发行版本对应的安装器。

通过 `"$NEW_PREFIX/ato-go"` 直接调用主命令，通过 `"$NEW_PREFIX/ato-webhook" serve --config FILE` 启动消息网关。独立前缀可保留多个发行版本和原 Python `ato`。系统命令、PATH、服务、AppArmor 配置和数据库均由独立操作处理。参见 [部署加固](../../docs/deployment-hardening.md) 和 [升级与回滚](../../docs/go/operator/go-release.md)。

### v2.5.0 切换正在使用的本机安装

从源码运行根目录的 `sh ./install.sh` 会先编译两个新程序，再升级当前用户安装。已有安装需要 Bash、jq、可执行的旧 CLI 以及正确的 `HOME`、`ATO_HOME`。安装已核验的二进制包时，可在原四个参数后追加 `--activate "$HOME/.local/bin"`。只给四个参数仍只生成并存目录。已生成的目录可直接重试切换：

```sh
bash "$NEW_PREFIX/activate.sh" "$NEW_PREFIX/ato-go" "$NEW_PREFIX/ato-webhook" "$HOME/.local/bin"
```

切换器先核对旧 runtime 的工作清单。有正在执行或尚需对账的工作时，它退出并报告原因。空闲时它保存原 drain 状态、关闭准入、再次核对，停止本次选中的用户服务和当前实例的 Observer，核实停稳后替换两个启动文件。最后它用新版核对状态，重启原先已加载的服务并恢复原有准入状态。升级只操作本次选定的启动文件和服务，不删除任务库、工作树、配置或旧版本目录。

默认识别当前 macOS 用户 LaunchAgents 中直接引用所选启动路径的任务，以及 Linux 当前用户总线中直接执行该启动路径的活动 systemd 用户服务。使用自定义包装脚本的同实例服务须逐项追加 `--launch-agent /绝对路径/同实例.plist` 或 `--user-unit name.service`；包装脚本必须经过本次切换的稳定启动路径。先盘点服务的状态目录，确保所有选中的服务属于同一实例。固定旧发行目录的服务要先卸载并修改其配置。系统级服务、其他服务账号、容器和集群多节点按[运行手册](../../docs/go/operator/go-release.md)排空与停写，再逐实例切换。数据库迁移保持显式。

升级锁和临时备份位于 `BIN_DIR/.ato-upgrade.lock`。普通失败时脚本撤销已完成的交换和服务变更；若中断或恢复失败，保留备份，核实实例、服务及 drain 后再人工恢复。可重试已经核验过的版本目录，无需重新生成包。
