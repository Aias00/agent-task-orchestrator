# ATO v2.10.1

## 升级建议

已使用 v2.10.0 的用户可以跳过本次升级。本版主要精简测试代码，任务执行、验收、发布和恢复流程保持不变，无需调整配置或迁移数据库。

## 测试维护

- 将 Git 集成测试的开关检查和 SQLite 测试数据的准备步骤提取为共用函数，减少重复代码。
- 精简需要手工改写数据库、构造无效内部枚举或同时叠加多种异常的测试组合。保留跨轮回执重放、发布重试、中断恢复和旧版兼容测试，以及发布状态的性质测试和 Go Fuzzing。

## 安装

提供 macOS arm64、Linux amd64 和 Linux arm64 安装包及 SHA-256 校验清单。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.10.1/install.sh \
  | sh -s -- --version 2.10.1
```

[升级与回滚](https://github.com/Aias00/agent-task-orchestrator/blob/v2.10.1/docs/zh/go/operator/go-release.md) · [完整变更](https://github.com/Aias00/agent-task-orchestrator/compare/v2.10.0...v2.10.1)
