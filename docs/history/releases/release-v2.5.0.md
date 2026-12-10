# ATO v2.5.0

本版以 Go CLI 和 webhook 为主要交付入口。源码安装按 go.mod 使用 Go 1.27.4 和 Git；现有实例升级还需要 jq。通过同一个版本的安装脚本与源码标签固定安装：

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.5.0/install.sh \
  | ATO_INSTALL_REF=refs/tags/v2.5.0 sh
```

- 运行中的材料支持撤回和替代，保留材料修订、原生确认与产物覆盖的独立回执。
- 多个有权限的等待方可观察同一次已登记宿主检查。父任务提供验收详情、执行进展和回执查询。
- 本机任务支持记录前台交付、按所属工作流归档终态工作树和恢复 Git 状态。
- 服务端和节点统一使用 Go Node v2；旧 Python 运行时和 Node v1 入口已经移除。已有集群升级需按运行手册协调 controller、scheduler 和各执行节点的版本。
- 已安装实例通过旧 CLI 检查活动任务、排空并停服务后再切换版本。已有 worker 仍在工作时，安装器报告忙碌，待完成后可以重试。版本目录、数据库迁移和生产服务部署分别操作。

[安装、服务范围与恢复步骤](../../../packaging/go/README.md) · [升级和集群维护](../../go/operator/go-release.md)
