# ATO Go 发行与并存安装

本目录包含发行器 `release.sh`、安装器 `install.sh` 和共用校验逻辑 `common.sh`。三个文件置于同一可信目录。脚本适用于后续单独授权的发行窗口，当前交付只经过源码检查。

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

发行目录包含 `ato-go`、项目许可、目标依赖许可和声明、`MANIFEST`，以及 Linux 的两份 AppArmor profile 源文件。SQLite/PG SQL 与 Node bridge/path guard 已嵌入二进制。Linux profile 供操作员在另行获准后配置。发布者可将目录另行封装用于传输，安装器读取已经放在可信目录里的固定文件集合。Go CLI 仍按能力需要 Git、provider CLI、Node、沙箱工具和用户自定义验收命令。签名、公证、依赖许可完整性审阅和实机资格须在正式发行前完成。

## 安装与升级二进制

```sh
packaging/go/install.sh "$VERSION" "$TRUSTED_MANIFEST_SHA256" "$BUNDLE" "$NEW_PREFIX"
```

从受信任的发布记录取得目标版本和清单 SHA256，再交给安装器。版本、宿主平台、构建属性、清单和每个发行文件的字节都必须匹配。缺少可信摘要、版本不匹配、平台未知或摘要错误均会失败。安装器无需 Go、Python、网络或 sudo，使用 Bash、平台 SHA256 工具与基本文件工具。

使用调用者拥有的现存私有目录作为新前缀的父目录，例如 `$HOME/.local/ato-go`。路径使用绝对规范路径，允许 ASCII 字母、数字、空格及 `_ . - /`。祖先必须是真实目录，归 root 或当前用户所有，且禁止组和其他用户写入。以受信任的用户和 ACL 配置维护这些目录。`NEW_PREFIX` 必须尚不存在。并发调用只能有一个占用同一目录，发布过程将 `MANIFEST` 放在最后。掉电或 SIGKILL 后若留下不完整目录，先检查并在可信路径下人工处置，再选择新前缀。

通过 `"$NEW_PREFIX/ato-go"` 直接调用。独立前缀可保留多个发行版本和原 Python `ato`。安装器只写新前缀及同父目录的临时 staging，系统命令、PATH、服务、AppArmor 配置和数据库均由独立操作处理。状态切换见 [升级与回滚](../../docs/go/operator/go-release.md)。
