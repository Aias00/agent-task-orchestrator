# DeepSeek Harness worker

将 [配置示例](../dsh-worker-settings.example.json) 的 `dsh_worker` 合入执行端的
`$ATO_HOME/v2/settings.json`。standalone、服务端和集群节点都读取各自的本地设置。
集群控制器通过节点能力发现可用模式和模型别名。由部署方在各节点配置自己的安装路径，
同一任务仍沿用 ATO 的仓库绑定、固定基线和节点选择规则。

## 安装与模型

- `executable` 指向由 DSH 源码 `e8f7b93a34` 构建的 `@deepseek-ai/dsh` 的
  JavaScript 入口 `lib/bin.js`。`node` 指向 Node 24.9.0 或以上版本的可执行文件。
  两者均使用管理员维护的绝对路径。CLI、headless 和 base 包的版本必须是
  `0.2.2-rc.2`。把入口及依赖安装在 worktree 和运行目录之外，Linux 上避开
  私有挂载会覆盖的 `/run` 和 `/tmp`。
- 在 ATO 服务环境中提供 `api_key_env` 引用的 provider 凭据。变量名使用
  `DEEPSEEK_API_KEY` 或以 `ATO_DSH_PROVIDER_` 开头且以 `KEY` 结尾的名称。
  `base_url` 默认为公开的 DeepSeek Anthropic Messages 端点，可改为提供该协议的
  HTTPS 网关。私有 CA 可用 `ca_file` 指定 PEM 文件的绝对路径。
- 首版使用 DSH 的原生 `deepseek-official` API-key provider。部署方配置后端实际提供的
  模型 ID，再将其映射到任务可用的别名。ATO 优先用 `agent.model`，其次用兼容字段
  `worker_contract.model`，最后用节点的 `default_model`。尝试记录中的
  `worker_finished` 事件包含实际 provider、model、DSH 版本及读到的 session ID。

## 权限与节点验收

配置任一节点后，`ato agent doctor --probe-versions` 报告本地 CLI、Node、协议版本、
各 sandbox 模式以及安装指纹。`ato agent doctor --probe-dsh-provider workspace-write`
或 `--probe-dsh-provider read-only` 显式执行一次真实模型调用，要求模型用 DSH 的
读取工具读取临时工作目录中的随机值。普通 doctor、任务准入和集群心跳均只做本地探测。

Linux 使用 ATO 的 bwrap 和强制执行的 AppArmor。节点须加载本仓库版本的
`ato-agent-v1`，DSH 的 sandbox 启动检查会核对对进程环境文件的读取拒绝。macOS
使用 Seatbelt。同一 macOS 登录账户下，DSH 对用户目录、挂载卷和用户临时目录的
文件内容读取受外层策略限制。允许读取当前工作树、专用运行目录、DSH 安装包、Node
可执行文件、当前 overlay 及配置的 CA 文件。把主控意图和控制凭据放在工作树、
运行目录及安装包之外的受限目录。Linux 使用专有 worker 系统账户隔离主控凭据。
可使用无敏感内容的哨兵文件检查读取边界。DSH 自带的文件策略主要限制写入。

发布前在目标节点分别验收申报的模式。至少验证真实 provider、文件工具、允许及拒绝
的写入、Git 元数据保护、主控哨兵读取拒绝、STOP 和超时后的进程回收。模型读探针
仅证明一次沙箱内的读取和 provider 调用。完成整套节点验收后，由部署方将 doctor
报告的指纹填进对应 `verified_modes`，例如
`"verified_modes": {"workspace-write": "<fingerprint>"}`。安装、模型配置或约束相关
源码发生变化时重新验收。空映射会拒绝所有 DSH 调度。

## 任务契约与产物

在任务的 `worker_contract` 里设置 `"agent": {"kind": "dsh", "model": "flash"}`，
并选择节点已验收的 `workspace-write` 或 `read-only`。DSH 使用远端 provider，
无法在 `permissions.network_access = false` 下运行。父任务可混用已有 worker，
子项按自己的执行节点校验。集成与最终 verifier 沿用 ATO 的产品和检查链。

ATO 在每次 attempt 初始化空的专用 `DSH_HOME`，基于随安装提供的 headless profile，
并在启动的最后一层应用 ATO 生成的固定 overlay。任务通过 stdin 传递，包含结果
JSON schema。文件工具在进程内运行，保留 DSH 原生的权限 preset 服务和文件检查。
团队、子代理、MCP、Web、用户技能和模型可调用的 shell 工具均禁用。此版本的 DSH
shell 可创建独立进程组。命令验收交给 ATO 的 acceptance checks。DSH 自身会读取
启动目录的 `.env`，因此 ATO 拒绝从含根级 `.env` 的 worktree 启动 DSH。

合规的 stdout 首条为 `session`，最后一条为同 ID 的 `final`，进程须退出 0 且
`reason.kind` 为 `completed`。ATO 校验完整 `final.text` 的 JSON。中间事件和原始
stderr 不写入 ATO 日志，trace 保留校验通过的结果、固定错误码及有界诊断。重试和 resume 使用新
会话，继承 ATO worktree、检查反馈和人工答复。任务完成仍取决于独立检查和配置的
review。已在 macOS 上核对的 DSH 与 Codex 双向流程见 [Workers and reviewers](../workers.md#verified-dsh-and-codex)。
