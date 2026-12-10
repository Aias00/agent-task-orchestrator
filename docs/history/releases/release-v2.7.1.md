# ATO v2.7.1

- 新建替代任务时，可用 `--retry-from-task` 和 `--retry-from-run` 指定前序运行。新旧任务的 `ato status` 都能查看关联，每个任务保留自己的运行历史。
- 同一轮故障处置中，如果相同接收方已经收到同一提供方、模型和故障原因的通知，后续重试可合并重复推送。Pi 批处理支持识别模型不存在、HTTP 502 和 TLS 握手时连接重置。原因变化或证据不足时仍会通知。
- 用 `ato system notification-policy --task-id "$TASK_ID" --mute-failures` 可静音单个任务的失败通知。使用 `--unmute-failures` 恢复通知。
- 工作台独立任务详情按所选运行展示验收结果、回执和产物提交，同时展示 worktree 处置状态。外部交付记录标明来源和已知观测时间。

## 安装与升级

发行包支持 Apple Silicon macOS、Linux amd64 和 Linux arm64，并提供 SHA-256 校验清单。

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.7.1/install.sh \
  | ATO_INSTALL_REF=refs/tags/v2.7.1 sh
```

[升级与回滚手册](https://github.com/Aias00/agent-task-orchestrator/blob/v2.7.1/docs/go/operator/go-release.md)
