# ATO v2.6.0

- 执行工作台采用 Circle 看板和双栏任务详情。默认按等待中、执行中、校验中、待处理、已结束五列展示任务，空列保留，也可切换到父任务泳道查看依赖和并发。
- 在 macOS 和 Linux 上运行 `ato web` 可用默认浏览器打开工作台。SSH 会话可用 `ato web --print-url` 获取地址；远程部署可通过 `ATO_WORKBENCH_URL` 配置完整入口。
- 任务可按步骤声明执行能力，将需要主机环境的检查交给执行主机，再将回执登记为同一任务的新输入，供 worker 核对。
- Observer 分别记录 Git 差异与进程活动。工作台可打开观测缺口明细，查看缺失来源、最近观测时间及关联任务。

## 安装与升级

GitHub Release 提供 Apple Silicon macOS、Linux amd64 和 Linux arm64 发行包，以及归档和 MANIFEST 的 SHA-256 校验清单。源码安装可固定到本版标签：

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.6.0/install.sh \
  | ATO_INSTALL_REF=refs/tags/v2.6.0 sh
```

从 v2.5.0 升级现有实例时，请先核对活动任务并备份任务库；涉及 schema 迁移时按运行手册执行。[二进制安装与旧版本迁移](https://github.com/Aias00/agent-task-orchestrator/blob/v2.6.0/packaging/go/README.md) · [服务升级与回滚](https://github.com/Aias00/agent-task-orchestrator/blob/v2.6.0/docs/go/operator/go-release.md)
