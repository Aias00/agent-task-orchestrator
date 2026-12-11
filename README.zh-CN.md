# agent-task-orchestrator

[English](README.md) · [中文文档](docs/zh/README.md)

ATO 可派发任务给本地或远程 Agent，并记录运行、产物和验收证据。

## 安装

在 Apple Silicon macOS、Linux amd64 或 Linux arm64 上，安装器默认下载并验证最新稳定发行包。安装预编译发行包无需 Go 工具链。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/main/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
ato --version
ato system initialize --target local --confirm
ato web
```

使用 `--version X.Y.Z` 指定版本，使用 `--from-source` 从源码安装。已有服务升级见[升级与回滚手册](docs/zh/go/operator/go-release.md)。
