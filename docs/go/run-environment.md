# Run environment evidence

本机和集群的 `status` 在 `execution_evidence.execution_environment` 返回当前绑定 run 的环境证据。`evidence --section execution` 在同一授权范围返回顶层 `execution_environment`。集群读取使用节点实例、run 和成员代次核对。字段缺失表示该读入口没有可匹配的来源。

- `declared` 来自冻结任务。`policy_sha256` 校验公开声明，包括 sandbox 模式、网络开关和额外可写根目录数量。
- `worker_attempts[].launch` 记录已登记子进程对应的启动配置。Codex 的 `local_proxy_allowlist` 来自实际传入的启动参数。其他情况为 `unsampled`。Basic Memory 状态来自 Codex 配置中已识别的 server 名及对应启动覆盖。DSH 版本来自同轮安装预检。
- `worker_attempts[].witness` 记录进程启动后的协议证据。Codex app-server 使用通过校验的 `thread/start` 回复，版本取同一会话的 `initialize` 回复中可识别的版本。DSH 使用通过校验的外层包装器内 session 帧。缺少可核实版本时省略版本字段。
- `sampling_status` 在缺少版本化记录时为 `unavailable`。当前执行器已登记但尚无进程样本时为 `not_sampled`。具有进程组样本时为 `sampled`。
- `process_groups` 用账本事件 ID 关联同一 run 的进程登记和清理回执。只有已结算 run 的每个登记进程组都有退出或缺席见证，且账本无待清理子进程时，`cleanup` 才为 `released`。PID 重用单独记录。恢复操作仅检查保留的进程身份，其回执见 `recovery_observation`。

合成套件 `TestRunEnvironment` 覆盖协议、进程、STOP、恢复、本机读入口和集群绑定。实际 provider 与操作系统沙箱的现场验证由用户选择。
