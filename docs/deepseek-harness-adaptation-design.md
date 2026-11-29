# DeepSeek Harness 接入 ATO 的设计草案

基线为 ATO `9abd60c`、DeepSeek Harness（DSH）源码 `e8f7b93a34`（`0.2.2-rc.2`）和本机安装包 `0.2.1-rc.2`。用户已授权实施，是否验证、验证范围和使用哪些机器由用户另行决定。

## 实施与验证进展（2026-11-29）

Mac mini 已完成 Codex 主控与 DSH worker、DSH 主控与 Codex worker 两种方向的实机验证。两次任务均通过独立文件内容检查。下文保留设计阶段的接口与验收计划；当前部署步骤见 [DSH worker 配置](dsh-worker.md) 和 [DSH 主控配置](../skills/ato/references/dsh-controller.md)。

## 两个角色如何协作

| 角色 | 运行位置 | 职责和交付 |
| --- | --- | --- |
| DSH 主控 | 用户使用 DSH 的设备 | 接收目标，确定子任务、依赖和验收条件，通过 MCP 提交给 ATO。查询进度和证据，向用户转达阻塞。可以调度已有 Codex worker。 |
| ATO | 当前获授权的单机服务或集群 | 持久化任务与操作意图，校验节点能力，建立 worktree，管理 STOP、重试、集成与最终验收。主控断线后仍可从同一 ATO 服务查询。 |
| DSH worker | ATO 指定的 macOS 或 Linux 节点 | 在单个 attempt 内读取任务、按授权修改 worktree、返回结构化结果。提交产物、独立检查、review 和父任务完成判定沿用 ATO。也可由现有 Codex 主控派发。 |

首版交付两个可独立启用的入口。DSH reviewer 和把完成消息主动投递回原 DSH 会话留作后续扩展。主控恢复时主动查询任务，可以直接覆盖首版的查进度和验收场景。

## 主控接入

1. 用专用主控 profile 加载 DSH 自带的 `@deepseek-ai/dsh-mcp-client`。本机 standalone 可用 stdio，连接已部署的单机或跨设备服务时使用其 Streamable HTTP 端点。以下是主控 profile 内要插入的插件条目示意，URL 和 credential 引用由部署提供。

   ```yaml
   - id: mcp-ato
     name: '@deepseek-ai/dsh-mcp-client'
     config:
       serverName: ato
       transport: streamable-http
       url: https://ato.example.com/mcp
       expandTemplates: true
       headers:
         Authorization: 'Bearer ${credential:ATO_CONTROLLER_TOKEN}'
   ```

   本机 stdio 条目使用 `transport: stdio`、ATO 可执行文件的绝对路径和 `args: [mcp, --stdio, --config, /absolute/path/to/server.json]`，由主机配置确定 `stdio_principal`。主控使用已有的 `read`、`control` 权限。人工答复与人工验收通过独立的人类身份办理。
2. 建立连接后发现实际工具与 schema。以 `serverName: ato` 为例，`ato_submit` 的 DSH 名称为 `mcp__ato__ato_submit`。先枚举获授权的仓库，再 validate、submit。父任务沿用 `children`、`depends_on`、`max_parallel`；父、子及启用的 reviewer 显式指定各自超时。跨设备任务指定各节点都有的完整基线提交、每个子项的 `execution_node_id` 及父任务的集成和最终验收节点。
3. 主控在发送变更操作前，将服务标识、principal、操作、原始参数和新 `request_id` 原子持久化到 worker 无法读取的位置。可复用已有主控侧意图存储；主控模板须提供实际可恢复的存储路径与写入步骤。收到回执后记录 task ID。断线后使用同一服务、身份、参数和 key 对账，再查询新状态。`REQUEST_UNRESOLVED` 转入主机核查，保留原意图。
4. 报告状态时区分已受理、子任务完成、父任务完成。检查当前 generation 对应的集成产物、最终 verifier 的 checks、review 和人工验收记录。父任务 STOP 从父 ID 发起，收到回执后复查子进程清理；显示人工问题时保留所属子任务 ID，答复和 resume 是两个操作。

主控交付物为 profile patch 示例、DSH 的 ATO 操作指引和恢复演练。沿用 [ATO 主控契约](../skills/ato/references/controller.md) 及 [父子任务协议](parent-child-tasks.md)，接入时以运行中服务发现的 schema 为准。

## Worker 调用和结果契约

任务用 `worker_contract.agent.kind = "dsh"` 选择执行端。首版建议锁定上述 `0.2.2-rc.2` 源码对应的构建，通过节点验收后才声明支持。两份发行物有会影响判断的实际差异：

| 检查项 | 本机安装包 0.2.1-rc.2 | 源码 0.2.2-rc.2 |
| --- | --- | --- |
| headless 终止记录 | `final.text`，结束原因反映在进程退出码 | `final.sessionId`、`final.reason`、`final.text`，另有进程退出码 |
| headless 权限参数 | 该版启动解析器提供 `--json` 和 `--session-id`，未提供右列两项权限参数 | 提供 `--permission-mode` 和 `--approval-policy` |

ATO 在节点解析受信任的 `dsh` 绝对路径和所需 Node runtime。以任务 worktree 为 cwd，以 stdin 送入任务及 `WORKER_RESULT_SCHEMA`，使用 argv 数组启动：

```text
dsh --profile headless --json --permission-mode workspace-write --approval-policy never -
```

只读任务选择匹配且已验收的 `read-only` preset。自主运行的工具权限由 preset 定义，`never` 禁用交互审批。每次 attempt 新建会话，重试或 resume 时通过 ATO 已记录的工作树状态、检查反馈和人工答复续办。

- 按行解析 stdout 的 NDJSON。首条 `session` 记录本次会话标识，末条且唯一的 `final` 必须对应同一标识。进程正常退出、退出码为 0、`reason.kind == "completed"` 后，严格解析 `final.text` 的完整 JSON 对象，复用 `validate_worker_result` 校验 `status`、`summary`、`blocker`、`next_step`。只认这一路结果；中途出现的工具输出或助手文本可以含有形似结果的 JSON。
- `completed` 进入 ATO 既有检查，`blocked` 和 `needs_input` 交由既有 worker 状态机处理。退出非零、协议不匹配、缺失或重复终止记录、输出截断分别保留诊断。STOP、超时和进程树清理失败优先于结果解析。
- ATO 当前通用子进程只保留有限的输出前缀。DSH 的终止记录位于流尾部，详细工具事件可能先占满上限。为通用运行器加可选的逐行消费入口，保留原有超时、停止与清理语义；限制单行与终止记录大小，持续排空 stdout/stderr，仅留必要的脱敏诊断、会话 ID 与结果。验收须覆盖中间事件总量超过现有 8 MiB 捕获上限且末行有效的任务。
- 模型通过 DSH 的 `agent-default-model` 配置选择 provider/model。节点提供已配置的 DSH 默认值与允许的模型映射，任务显式指定的 `agent.model` 使用同一映射解析，无法解析时在派发前报错。沿用现有 spec 对兼容模型字段的处理，记录实际 provider/model 供核对。Codex 的 `gpt-6.2-sol` 默认值只用于 Codex。DSH 主控的模型由主控自己的 profile 选择。

协议依据为 DSH 仓库的 `packages/bundle/headless/src/{startup,index,json-stream}.ts` 与 `packages/bundle/base/cordis.patch.yml`。本机安装包依据为 `@deepseek-ai/dsh-headless/lib/{startup,index}.js` 及同目录的 `json-stream-*.js`。部分测试素材含有 `result.output`，上述两个 headless 实现均实际写出 `final.text`。

## 执行环境与节点准入

- worker 使用 ATO 管理的专用 `DSH_HOME` 和每次运行独立的可写会话目录，从受信任模板初始化。DSH 配置合成顺序为 bundle、profile patch、home patch、最后是显式启动 overlay。固定模板及模型配置来源，任务只能指定已注册模型名。worker profile 仅启用完成任务所需的工具，排除 ATO MCP、团队派单、子 agent 和跨任务记忆。仅传入所需的运行环境和节点 provider 凭据引用，任务、日志及回执中均不放密钥。
- 复用 ATO 的 `run_sandboxed` 进程生命周期。macOS 使用 Seatbelt，Linux 使用 bwrap + 强制执行的 AppArmor。按节点映射工作树、私有运行目录、Node/DSH 依赖、CA 与 DNS，保护 Git 元数据。DSH 内层工具执行要在真实外层中验收；如两层无法组合，该模式保持不可调度，记录具体失败点。
- 当前 macOS 通用策略主要限制写入，Linux 基础挂载可只读暴露宿主路径。仅清理环境变量或改 `DSH_HOME` 无法隔离磁盘上的控制凭据。建议节点使用独立 worker 系统账户，并将主控意图和凭据置于该账户无权读取的位置；同账户部署须补充并验证读取隔离。用无敏感内容的哨兵文件验证隔离。
- `ato agent doctor` 区分二进制可见、协议版本匹配、指定 sandbox 可用和实际 provider 调用成功。节点心跳只报告已确认的本地能力，普通探测不触发模型请求。首版采用远端 provider，显式 `network_access=false` 时不接收 DSH 任务。已知版本的探测可按可执行文件身份与配置摘要缓存，升级后重新准入。
- `9abd60c` 的 Linux 启动路径已为 `aa-exec` 切换保留所需的 procfs 写入。如用户选择 Linux 联验，在指定节点上记录版本、AppArmor enforcement、task ID 与验收产物。

## 实现拆分与依赖

| 工作项 | 主要改动 | 依赖 |
| --- | --- | --- |
| A · DSH 主控 | 在 `skills/ato/templates/` 提供 DSH 配置，在主控指引补充发现、意图落盘与断线恢复。先调已有 Codex worker。 | 可独立开始 |
| B · DSH worker | 在 `ato/adapters/` 实现 headless adapter、流解析与 sandbox 接线；更新 `ato/config.py`、`ato/spec.py`、dispatcher、doctor、MCP spec schema 与 `ato/executor.py` 模型选择。 | 可与 A 并行 |
| C · 集群准入与联验 | 接入 `ato/cluster/node.py` 能力上报、`workflow_spec.py` 子项准入及单任务准入，准备与主机无关的任务说明。 | 准入联调依赖 B，组合验收依赖 A、B |

## 验收条件

| 场景 | 可判定的通过条件 |
| --- | --- |
| DSH 主控 → ATO → Codex | 从主控提交最小改动并查到实际 diff 和独立检查结果；模拟提交回执丢失，重连并以原 key 恢复，同一操作只获得一个任务 ID。 |
| 现有主控 → ATO → DSH | 用户选定的节点各完成一次修改与独立检查，记录实际 worker kind/model、会话和产物。每个声明的只读模式均验证越权写入被拒。 |
| 失败、人工输入与隔离 | 旧构建或不支持的模式在 admission 阶段拒绝；中途伪结果、错误 session、缺失 final、非零退出均不能进入成功分支；长输出可正常结算。STOP、超时后子进程已回收。真实人工答复后可 resume；worker 读不到主控哨兵文件，也无法发现主控工具。 |
| DSH 主控 → ATO → DSH 跨设备 | 若选择此场景，两个子任务在用户选定的不同节点从相同固定提交并行执行，分别产出可区分的修改。指定节点集成后，最终 verifier 对同时包含两项修改的当前产物运行独立检查。核对父、子、最终任务的 ID、节点、generation、集成 commit 与最终状态。 |

以上为可选的后续验收场景，实施任务本身只交付改动。
