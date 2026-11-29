# Worker 交付与宿主验收

Worker 在任务工作树内完成实现，并执行其环境内获准的必要验证。`completed` 加空
`blocker` 表示实现已交付。用 `summary` 记录实际执行的验证和环境限制，用
`next_step` 留下待执行的宿主阶段。冻结命令依赖 loopback、Unix socket 或嵌套沙箱
时，worker 可以在实现完成后交给宿主。代码已知失败、缺材料、worker 自身权限不足
以致交付不完整时，保留 `blocked`；需要用户决定时使用 `needs_input`。ATO 不解析
blocker 字符串来推定实现已经完成。

CLI、REST、MCP 和集群独立任务沿用四字段结果、冻结规格和请求日志。现有结果的字段
形状及旧 run 记录可照常读取。新版执行器在确认交付且 worker 子进程已清理后记录
`worker_handoff`。宿主先检查 guardrails，再执行冻结的 `command` argv 并绑定
检查前后的产物指纹。命令使用实际执行宿主的进程环境和任务工作树，清除继承的
ATO 控制、数据库和常见凭据环境变量及已知别名值。宿主命令仍具备该宿主的 OS
权限，控制者须逐条授权命令的实际效果，包含间接调用。离线测试授权只覆盖冻结
操作，不能用来读取生产凭据、访问真实网络或数据库。

检查通过后，宿主按配置调度独立只读 reviewer。现有只读能力、mutation tripwire、
run/配置/产物绑定、面板成员完整性和 ACP 清理门禁继续生效。worker 不启动其他
代理、替换 reviewer、放宽权限或写 Git 元数据。仅当独立任务冻结了
`commit_on_completion: true` 时，既有宿主 Git 状态机才在验证后处理任务分支。
待收尾的任务用 `resume` 接回已有 Git intent，保留原检查和审阅。
集群的检查、审阅和 Git 收尾在绑定节点上执行，控制机使用节点回执。DAG 继续由
父任务授权和调度各子任务与最终验收节点，发布走原有产物协议。见 [宿主 Git 提交收尾](host-git-finalization.md)。

## 查看阶段与诊断

独立任务验证预览的 `host_validation` 列出宿主命令、配置的 reviewer、Git 开关和
人工验收项。集群预览还返回执行节点。Reviewer 的 `declared` 表示 ATO 有该 adapter
声明，`static_state` 和 `static_error` 描述执行宿主上 executable、launcher 和
沙箱的静态要求。即使静态要求满足，`provider_state` 也仍是 `unverified`。预览
不会调用模型、查询登录状态、试跑套接字或嵌套沙箱。真正的只读运行要求由 reviewer
adapter 在获准的审阅阶段执行。

| 回执 | 含义 |
| --- | --- |
| `worker_started`、`worker_finished`、`worker_handoff` | 分别记录实现阶段开始、worker 返回、ATO 接收实现声明 |
| `host_checks_started`、`checks_finished`、`check_history` | 绑定检查轮次及产物。每条冻结命令按顺序执行，STOP 或清理失败可以中止。环境拒绝仍保存失败回执 |
| `HOST_CHECK_ENVIRONMENT_BLOCKED` | 宿主实际启动得到权限拒绝，或失败输出包含明确的 sandbox/socket 系统拒绝。不会为此重新派 worker |
| `HOST_CHECK_EXECUTABLE_UNAVAILABLE` | 宿主启动冻结 argv 时报告命令缺失或不可执行格式 |
| `CHECKS_FAILED`、检查的 `PROCESS_ERROR` 或 `TIMEOUT` | 普通失败使用原修复计数。检查超时保留独立回执 |
| `host_review_started`、`review_failed`、审阅历史 | 阶段预检和实际结果分开记录。Claude 缺失是 `EXECUTABLE_UNAVAILABLE`，启动 syscall 失败可呈现 `REVIEW_LAUNCH_FAILED`，登录错误由实际响应标为 `AUTH_BLOCKED` |
| `PRODUCT_CHANGED`、`GUARDRAIL_VIOLATION`、`MUTATION_VIOLATION` | 产物漂移、声明的 guardrail 或只读 tripwire 失败。读对应的检查或审阅回执 |
| `STOPPED`、`CLEANUP_BLOCKED`、`ACPX_DELIVERY_UNKNOWN` | 核对执行进程身份及 ACP 清理。存在未知结果时先对账 |
| `host_finalization`、`acceptance` | 宿主 Git intent 与独立的人工验收。检查通过或 reviewer 批准不会自动记录人工决定 |

## 恢复旧的本地独立任务

以下步骤适用于部署新逻辑后的授权执行宿主。示例是
`task-34b4422f609d4eed91a9cd96ffb14cbd`（tetherd）。旧 worker 声称无法运行宿主
阶段，且已知 `checks=[]`，所以当前没有宿主通过凭据。它的陈述也无法证实 Claude
在宿主上的状态。这里的步骤没有在原任务上执行。

1. 在原任务所属的 ATO 状态目录和工作树使用已升级的 CLI。读取
   `ato status TASK_ID --check-history`、`ato project trace TASK_ID`、
   `ato project diff TASK_ID --stat` 和完整实现差异。核对没有活动或未知 run、
   未清理子进程、待回答问题、未决 ACP 请求或仍有效的人工 STOP。结合原 worker
   回执、文件内容、未跟踪文件和冻结目标，确认实现已交付且只有宿主阶段待补。
2. 从主控已保留的原提交规格核对原授权、三个冻结命令的完整 argv、离线范围、
   冻结 base 和任务摘要。用同一份保存的规格做只读 `validate` 并比对
   `spec_sha256`；若原 `base_ref` 是已移动的符号引用，可在验证副本中使用原
   冻结 commit。核对 `ato agent binding TASK_ID` 中当前配置仍为原 Claude
   reviewer、`fresh_only`、900 秒，且 `commit_on_completion` 未启用。
   `allowed_kinds` 不会自动触发替换。独立确认原授权允许执行配置的审阅，且三个
   冻结命令均不需要访问真实网络、生产服务、DB 或凭据。证据不足时保留现场。
3. 记录核对过的 `current_product_id`，由有权执行原冻结命令及审阅的操作者显式运行
   `ato project recheck TASK_ID --implementation-product PRODUCT_ID`。这个本地
   CLI 入口要求最近的实现 run 是已结算、已清理的旧 worker block，原冻结规格、
   reviewer、base、分支和所检视的产物匹配。它写入新 run 的
   `implementation_confirmed`，保留旧 block 和请求 ID。随后走完整冻结命令和
   配置的 reviewer。现有实现不会触发新的实现 worker，旧任务也不会获得 Git
   提交授权。
4. 再读状态、检查历史、审阅和 trace，核对新 run 绑定同一产物，再按原流程处理人工
   验收。如果宿主实际失败，解决返回的限制后，由操作者再次明确发起复检。产物
   改变时重新核对。保有新版 `worker_handoff` 的本地任务可用普通 `project recheck`
   复检。需要补实现时用正式 `resume`；集群和 DAG 分别用原节点和父任务控制入口，
   不对其本地镜像运行 standalone 复检。

新逻辑需要部署到实际执行 ATO 的环境后才生效。该路径保留真实失败与未知回执，
无须手工改写状态数据库，也不承诺原任务的宿主检查或 Claude 审阅能通过。

## 验证

交付时仅做 Python AST、JSON/TOML 文本解析和 `git diff --check`。隔离回归源码涵盖
worker 阶段交付、完整宿主检查、真实失败、Claude 预检及运行差异、STOP/未知执行、
产物变更、旧回执和执行节点。获准执行行为测试后，可运行
`python3.12 scripts/run_tests.py` 及 `python3.12 scripts/run_cluster_tests.py`，
后者使用隔离 PostgreSQL 和节点 fixture。
