# agent-task-orchestrator 中文文档

[English documentation](../README.md)

[安装与快速开始](../../README.zh-CN.md)提供当前 Go 版本的安装步骤和运行入口。运行及验收以相应版本的接口、源码和隔离夹具为准。

[发行说明与历史归档](../releases/README.md)保留版本记录和历史资料。

## 运行与部署

- [单控制面隔离验收及实机复验](single-control-verification.md) · [旧库迁移与回退](single-control-migration.md)
- [ATO 系统架构与父子任务执行图](architecture-and-workers.md)
- [CLI 与任务规范](../cli-and-spec.md)
- [用 `check_files` 保护验收文件](../verification-integrity.md)
- [父子任务合同](../parent-child-tasks.md)
- [继任任务操作](successor.md)
- [Worker 交付与宿主验收](host-validation-handoff.md)
- [宿主 Git 收尾](host-git-finalization.md)
- [远端交付回执](../go/remote-delivery.md)
- [运行可靠性](../runtime-reliability.md)
- [Observer 执行策略](../observer-execution-policy.md)
- [Go 操作手册](../go/operator/README.md)
- [Go 发行、升级与回滚](go/operator/go-release.md)
- [服务部署](deployment-hardening.md)
- [配置热加载](../config-reload.md)
- [同机 HTTP 监听](../colocated-http.md)
- [HTTP 观测](../observability.md)
- [MCP 和 HTTP API](../mcp-api.md)
- [MCP 控制器接入](../mcp-controller.md)
- [节点权威代理](../node-authority-proxy.md)
- [Ubuntu 沙箱](../ubuntu.md)
- [macOS guest 测试](../macos-guest-test.md)
- [DSH worker](dsh-worker.md)
- [ACP reviewer](../acpx-reviewer.md)
- [Workers 与 reviewers](../workers.md)

## 项目协作与工作台

- [执行工作台](go/execution-workbench.md)
- [通知模式与完成通知时效](notification-modes.md)
- [任务简报、变更与事件证据](../task-brief.md)
- [原始目标与验收证据](../task-goals.md)
- [任务历史、替代与归档](../task-history.md)
- [工作台部署](workbench-self-hosting.md)
- [普通任务与项目协作](go/task-workspaces.md)
- [任务协作](../task-collaboration.md)
- [任务表面](task-surface.md)
- [外部调度、交付与历史记录](trigger-vcs.md)
- [Multica 协作交付](multica-collaboration-delivery.md)
- [事项工作台](issue-workbench.md)
- [飞书接入](feishu-webhook.md)
- [GitHub 集成](github-integration.md)
- [看板通知](go/board-notifications.md)
- [团队工作流](go/team-workflow.md)
- [项目核心](go/project-core.md)
- [项目资源](go/project-resources.md)

## 执行证据

- [交付边界](go/delivery.md)
- [待办](go/action-items.md)
- [决定回执](go/decision-receipts.md)
- [Run 时间线](../go/run-timeline.md)
- [Run 环境](go/run-environment.md)
- [父任务进度](go/parent-progress-and-validation.md)

## 开发

- [开发与测试](../development.md)
- [ATO 任务规划、交接与交付设计 · Noodle 与 Cursor Plugins](noodle-cursor-plugins.md)
  - [导出工单与预检样例](noodle-cursor-plugins.md#导出工单的任务图) · [27 项建议对照](noodle-cursor-plugins.md#两个专题如何合并) · [分期与决策](noodle-cursor-plugins.md#建议先做什么)
  - [Noodle 参考设计专题](noodle-practices.md) · [Cursor Plugins 参考设计专题](cursor-plugins-practices.md) · [提前交接技术设计](cursor-plugins/handoff.md)
- [从 Super-agent 与 Orca 看 ATO 如何跟进任务、交接和验收](super-agent-practices.md)
- [返工时核对 Worker 上下文与交接材料](go/execution-workbench.md#worker-上下文)
- [ATO 任务执行与交付改进方案](ato-execution-improvements.md) · [从 LobeHub 吸收什么](ato-execution-improvements.md#从-lobehub-吸收什么)
- [应用边界](../architecture-boundaries.md)
- [ATO 演进总纲（v2.12–v3.x）](roadmap-v3.md)
