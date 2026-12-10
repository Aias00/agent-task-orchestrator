# 历史文档

这些材料保留当时的基线、审查和设计提案。现行操作以[文档索引](../README.md)和源码为准。

集成报告正文里的 `docs/go/reports/...` 是当时工作树里的路径，用来标明那次审查读过的文件，不是现在的位置。

## 发行说明

- [v2.7.1](releases/release-v2.7.1.md)
- [v2.7.0](releases/release-v2.7.0.md)
- [v2.6.3](releases/release-v2.6.3.md)
- [v2.6.2](releases/release-v2.6.2.md)
- [v2.6.1](releases/release-v2.6.1.md)
- [v2.6.0](releases/release-v2.6.0.md)
- [v2.5.0](releases/release-v2.5.0.md)
- [v2.4.0](releases/release-v2.4.0.md)

## Go 集成报告

原 `docs/go/reports/`。

- [集成](reports/integration.md) · [预审](reports/integration-preaudit.md) · [closure](reports/closure.md) · [审查全文](reports/audit.md)
- 分路：[bootstrap](reports/bootstrap.md)、[core](reports/core.md)、[surface](reports/surface.md)、[transport](reports/transport.md)、[storage](reports/storage.md)、[runtime](reports/runtime.md)、[reliability](reports/reliability.md)、[observer](reports/observer.md)、[platform](reports/platform.md)、[presentation](reports/presentation.md)、[providers](reports/providers.md)、[distributed](reports/distributed.md)、[capabilities](reports/capabilities.md)、[packaging](reports/packaging-assist.md)
- 接口与剩余项：[manifest admission](reports/manifest-admission.md)、[interface R2](reports/interface-r2.md)、[interface R3](reports/interface-r3.md)、[reference review](reports/reference-next-review.md)、[DTO remainder](reports/dto-metrics-remainder.md)、[scenario remainder](reports/scenario-remainder.md)

## 审查与风险

- [静态审查摘要](audits/audit.md)
- [审查处置](audits/audit-resolution.md)
- [集成风险](audits/risk-register.md)

## 计划与参考设计

- [Go 集成实现状态](plans/implementation.md)（对照 v2.4.0）
- [编排优化清单](plans/orchestration-repair-backlog.md)
- [编排核心参考设计](plans/orchestration-core-reference-design.md)
- [Dori / Dim 参考设计](plans/dori-dim-reference-design.md)

当时未收进本仓库、仍指固定提交的计划：

- [执行工作台（Circle 基线）与任务协调改造总计划](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/plane-workbench-plan.md)
- [Go 执行状态与工作台接口设计](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/go/execution-workbench-design.md)
- [ATO 任务协作与飞书连续会话方案](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/task-coordination-plan.md)
- [Go 架构改造计划](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/go-rearchitecture-plan.md)
- [参考升级计划](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/reference-upgrade-plan.md)
- [早期统一入口契约](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/ato-unified-contract.md)
- [历史同仓接续设计](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/ato-same-repo-followups.md)

## 实现与资格记录

文首标明 historical record 的实现报告，以及 2026-11-27 的资格记录。

- [父子任务实现](records/parent-child-tasks-implementation.md)
- [分布式控制实现](records/distributed-control-implementation.md)
- [合并验证](records/combined-validation.md)
- [多 worker](records/multi-worker-implementation.md)
- [跨设备 workflow](records/cross-device-workflow-implementation.md)
- [联合审阅](records/joint-review-implementation.md)
- [已确认缺口](records/confirmed-fixes-implementation.md)
- [业务瘦身](records/business-slimming-implementation.md)
- [代码瘦身](records/code-slimming.md)
- [MCP/API 资格](records/mcp-api-validation.md)
- [MCP 控制器资格](records/mcp-controller-validation.md)
- [Codex MCP 资格](records/codex-mcp-validation.md)
