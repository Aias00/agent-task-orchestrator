# ATO v2.9.1

## macOS 升级时复用本机签名

如果 ATO 后台服务需要访问外置盘，升级后 macOS 可能再次请求访问权限。现在可以为 `ato` 和 `ato-webhook` 启用本机签名，在同一安装目录升级时保留各自的程序标识和签名身份。无需付费 Apple 开发者账号。

在 Apple Silicon Mac 上，首次启用时运行以下命令。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.9.1/install.sh \
  | sh -s -- --version 2.9.1 --macos-local-sign
```

- 后续在同一目录正常升级即可。请让 LaunchAgent 使用该目录下的固定启动路径。首次以新身份运行时，macOS 可能请求访问可移动宗卷，后续是否提示由系统决定。
- 安装器只对暂存副本签名，保留原始发行文件和校验清单。签名或校验失败时，安装器会在停服前退出。
- 请妥善备份签名记录、专用钥匙串及对应的用户钥匙串密码项。回退时使用新版激活器和已核验的旧版二进制，旧激活器可能覆盖本机签名。

## 常规安装

未启用本机签名的 macOS 用户和 Linux 用户可继续使用原来的安装方式。提供 macOS arm64、Linux amd64 和 Linux arm64 安装包及两份 SHA-256 校验清单。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.9.1/install.sh \
  | sh -s -- --version 2.9.1
```

[本机签名与恢复](https://github.com/Aias00/agent-task-orchestrator/blob/v2.9.1/packaging/go/macos-local-sign.md#中文) · [升级与回滚](https://github.com/Aias00/agent-task-orchestrator/blob/v2.9.1/docs/zh/go/operator/go-release.md) · [完整变更](https://github.com/Aias00/agent-task-orchestrator/compare/v2.9.0...v2.9.1)
