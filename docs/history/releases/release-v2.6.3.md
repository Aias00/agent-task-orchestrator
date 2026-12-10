# ATO v2.6.3

- 修复 macOS 安装器解析 LaunchAgent 列表时遇到 `(pe)` 和 `(jt)` 状态标记而退出的问题。
- 修复 macOS 应用登录项没有公开启动程序路径，或使用应用包内 `Contents/…` 相对路径时，安装器错误中止 plist 来源核对的问题。
- 已在 Apple Silicon Mac 上使用隔离任务库验证源码安装器，成功完成服务盘点和激活。

## 安装与升级

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.6.3/install.sh \
  | ATO_INSTALL_REF=refs/tags/v2.6.3 sh
```

发行包支持 Apple Silicon macOS、Linux amd64 和 Linux arm64。升级与回滚见[运维手册](../../go/operator/go-release.md)。
