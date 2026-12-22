# ATO v2.10.0

## 保护验收脚本和测试文件

本地 Git 任务可以用 `check_files` 指定验收依赖的文件。例如，要求 Worker 修改实现时保留原有的验收脚本和测试数据，可以在任务规格中加入以下字段。

```json
{
  "check_files": ["scripts/acceptance.sh", "tests/fixtures/orders.json"]
}
```

ATO 从基线提交读取这些文件，在执行检查和交付时核对内容与可执行权限，并把清单摘要写入验收回执。保护范围限于选中的文件。省略 `check_files` 时，已有任务沿用原有行为。

## 定位需要重建的子任务

父任务最终验收未通过时，运行 `ato status PARENT_ID --overview` 查看失败原因、相关验收条件和可能受影响的子任务。确认问题来自某个子任务后，用 `ato resume PARENT_ID --child-task-id CHILD_ID` 重建该任务及其下游，保留无关分支的产物。若只是执行环境异常，修复环境后可用 `ato project recheck PARENT_ID` 复验集成结果。

## 通知与升级

- 单机任务发往原 Codex 会话的普通完成通知默认保留 24 小时。Observer 恢复运行时会合并过期未发送的通知，减少重复提醒。可用 `completion_notification_ttl_hours` 调整时效。失败、阻塞、提问和待人工验收的通知仍按原规则投递。
- macOS 节点支持通过 `exec-env` 包装器升级。修复了 Bash 5 下旧服务已恢复却仍报告回滚失败、保留升级锁的问题。
- 管理页面的导航栏和浏览器标签页使用统一的项目标识。

## 安装与升级

提供 macOS arm64、Linux amd64 和 Linux arm64 安装包及 SHA-256 校验清单。已使用环境包装器启动的 macOS 节点，请先按[节点升级说明](https://github.com/Aias00/agent-task-orchestrator/blob/v2.10.0/docs/zh/go/operator/go-release.md#通过环境包装器升级-macos-节点)核对服务配置。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.10.0/install.sh \
  | sh -s -- --version 2.10.0
```

[验收文件保护](https://github.com/Aias00/agent-task-orchestrator/blob/v2.10.0/docs/verification-integrity.md) · [父子任务](https://github.com/Aias00/agent-task-orchestrator/blob/v2.10.0/docs/parent-child-tasks.md) · [通知设置](https://github.com/Aias00/agent-task-orchestrator/blob/v2.10.0/docs/zh/notification-modes.md) · [完整变更](https://github.com/Aias00/agent-task-orchestrator/compare/v2.9.1...v2.10.0)
