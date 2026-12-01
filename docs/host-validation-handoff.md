# Worker 交付与宿主验收

适用于本仓库的 Go 执行器及 v2.4.0 Python 兼容运行时的共同交付边界。Worker 在隔离工作树交付实现，并在其获准的环境里执行必要的验证。结构化结果的 `completed` 和空 `blocker` 表示实现交付。用 `summary` 记录实际运行的验证，用 `next_step` 记录尚待执行的宿主阶段。实现缺失时返回 `blocked`，需要人决定时返回 `needs_input`。

执行宿主按冻结规范检查 guardrail、执行 command criteria，并在配置了 reviewer 时进行独立只读审阅。对每条命令核对 argv、工作树、运行环境和对当前产物的适用性。集群在绑定节点执行。父任务和最终验收沿用 DAG 的冻结 placement、依赖与产物授权。[CLI 与规范](cli-and-spec.md) · [父子任务合同](parent-child-tasks.md)

## 查看宿主结果

- 在当前 task 和 run 上从 status 和 trace 读执行阶段，在检查历史读 host check 回执和错误。用 `criterion_evidence` 核对证据是否适用于当前产品、run 与冻结条件。检查失败、无可用执行文件、宿主拒绝和产品变化应以对应的回执及诊断判断。
- 审阅结果应核对 reviewer 配置、运行、产品和只读变更探针。对 STOP 或未决执行先核对进程清理与原请求记录。[运行对账](go/operator/recover-unknown.md)
- 完成条件包含人工验收时，由有权限的操作者提交决定。是否由宿主提交任务分支取决于独立任务冻结的 `commit_on_completion`。[宿主 Git 收尾](host-git-finalization.md)

## 复检旧实现

从任务所属的权威读回冻结规范、原始 check argv、运行历史、固定 base 和完整实现差异。将旧 worker 对其环境的诊断与宿主实际回执分别核对。当前产品、运行和权限满足复检条件时，使用[对应权威的复检入口](cli-and-spec.md)。已有待结算 Git intent 使用原恢复入口，保留既有检查和审阅见证。

本仓库的 Python 兼容运行时在独立任务的 validate 预览中返回 `host_validation`，列出执行宿主负责的命令检查、审阅、Git 收尾和人工条件。旧 worker 已完成实现但缺少结构化交付见证时，先核对对应 run 和工作树，再用 `ato project recheck TASK_ID --implementation-product PRODUCT_ID` 对已检查的当前产物发起完整复检。该入口适用于关闭宿主 Git 收尾的任务。产物变化会返回 `PRODUCT_CHANGED`。
