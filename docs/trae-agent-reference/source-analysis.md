# 固定源码分析

[返回结论与能力矩阵](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/trae-agent-reference-design.md)

## Trae Agent 从入口到结束

1. **入口与执行域。** `pyproject.toml` 将 `trae-cli` 指向 `trae_agent.cli:main`。Click 的 `run` 采纳位置参数或 `--file`，解析配置，创建 console 与 `Agent`，确定绝对工作目录。宿主模式直接切 cwd。有 Docker 配置时，`BaseAgent` 将 Bash、编辑与 JSON 编辑交给 `DockerToolExecutor`，其余仍走原 `ToolExecutor`。模型客户端由宿主 Python 构造。CLI 可选 image、Dockerfile、镜像归档或已有容器，容器清理还受 `docker_keep` 控制。容器执行和线程并发本身没有形成租约、容量或跨设备授权。 [入口声明][t-entry] · [`cli.run`][t-run] · [`BaseAgent.__init__`][t-init] · [`DockerToolExecutor`][t-docker]
2. **装配。** `Agent.__init__` 只有 `TraeAgent` 类型，默认构造 trajectory 并把 recorder 注入 agent 和 provider。 `Agent.run` 调用 `new_task`，把 system prompt、项目路径、issue 放入初始消息，启动记录，按允许列表发现 MCP 工具，再运行 console 和 agent。MCP 用 stdio client → 初始化 session → 列出工具 → 包装为 `MCPTool`。配置含远端字段，连接实现对 `http_url` 和 `url` 抛未实现错误，`tcp` 没有连接分支。发现异常清理后跳过服务器，后续任务仍可运行。 [`Agent.__init__/run`][t-agent] · [`TraeAgent.new_task/discover_mcp_tools`][t-new] · [`MCPClient.connect_and_discover`][t-mcp]
3. **决策与工具。** `BaseAgent.execute_task` 以 `step_number=1` 开始。 `_run_llm_step` 同步调用 `LLMClient.chat`，累加 usage，先判完成，再通过 `_tool_call_handler` 顺序或并行执行模型指定的一批工具。 `LLMClient` 根据 provider 选具体实现，固定枚举为 OpenAI、Anthropic、Azure、Ollama、OpenRouter、Doubao 和 Google。各实现负责消息/工具 schema、SDK 调用、响应归一化和会话历史，OpenAI-compatible 基类复用部分 provider 的序列化。固定提交的 `OpenAIClient` 把 `function_call_output`（含 `call_id`）放回 `message_history`，可区分工具结果回填与事后轨迹持久化。工具名注册和参数 schema 是另一层，OpenAI 严格 schema 的 nullable/required 规则及 Anthropic 内建工具 schema 在各自接口处理。宿主并行路径用 `asyncio.gather`，返回列表按输入排列，修改同一工作树的两个调用没有通用事务或副作用去重。Docker executor 的 parallel 分支实际委托同一串行路径。结果作为 tool-result 消息回下一步。 [`BaseAgent` 决策][t-loop] · [工具返回与反思][t-handler] · [`LLMClient`][t-llm] · [OpenAI 响应与历史][t-openai] · [OpenAI-compatible][t-compatible] · [Docker 路由][t-docker] · [Anthropic][t-anthropic] · [`ToolExecutor`][t-tool]
4. **工具失败、provider 退避和上下文。** 找不到工具、工具抛异常或非零 `error_code` 会生成带 `call_id` 的失败结果，通常仍继续供模型决策。具体适配存在差异，例如 `MCPTool.execute` 的 `isError` 分支只设 `error`，默认 `error_code=0`，宿主 `ToolExecutor` 据此可能标为成功。基类可追加失败反思，TraeAgent 覆盖为 `None`，依赖工具结果本身。Bash 有 120 秒命令等待与重启提示。 `retry_with` 对同步 API 调用捕获任意 `Exception`，最多初次加 `max_retries` 次，固定区间随机睡 3–30 秒并打印异常和堆栈，未按 429/凭据错误/Retry-After 分类。它包住模型请求，工具执行在其后，不能据此推导带副作用工具可以重试。provider 历史通常拼入下一轮增量，`reuse_history=False` 用于替换历史。源码未见 token 阈值驱动的任务上下文压缩、保真检查或 checkpoint。交互反复使用同一 Agent，`new_task` 重建初始消息、清空 recorder 数组，却没有调用 provider 的 `set_chat_history`，因此也不能把每个输入当成已证明隔离的新会话。 [`ToolExecResult` 与执行器][t-tool] · [`MCPTool.execute`][t-mcp-tool] · [Bash][t-bash] · [`retry_with`][t-retry] · [历史拼接][t-compatible] · [`TraeAgent.reflect_on_result/new_task`][t-patch]
5. **终止与产物。** TraeAgent 覆盖通用文本完成判断，以响应含名为 `task_done` 的调用为完成意向。它在工具分派之前短路，同一响应中其他工具也不会执行。工具定义的“先验证”是描述提示，实际 `execute` 仅返回字符串，通常没有相应 tool result。默认无 `must_patch` 时直接通过。启用时仅要求按测试路径/名称启发式过滤后的 `git diff` 非空，不运行独立测试。默认 `git diff` 也不能表示所有工作树状态。有 `base_commit` 时取 base 到 HEAD 的差异。执行返回后先 finalize trajectory 再写可选 patch，其中写的是原 diff。因而 trajectory success、文件写出成功、补丁正确和独立测试通过是四件事。CLI 的 `run` 忽略返回的 `AgentExecution`，非异常完成也不能靠退出码区分 agent success。Rich 的交互执行路径也可在未检查结果时打印成功。 [`_run_llm_step`][t-loop] · [`task_done` 工具][t-done-tool] · [diff、过滤与完成判断][t-patch] · [CLI 返回][t-run] · [Rich 交互][t-rich]
6. **异常、无进展与通知。** 没有完成信号或工具时发下一轮提示，到 `max_steps` 仍未完成则标 ERROR。没有基于重复失败签名的提前终止机制。步骤异常设 `execution.agent_state=ERROR`、`step.error`，但 `_finalize_step` 统一把 step state 改为 COMPLETED。应读取 error 和运行级状态。主路径会关闭工具、清理 MCP，按选项停容器，KeyboardInterrupt 提示部分记录。清理调用与启动、取消、异常边界不同，源码不能推出任意中断后必有 final record 或可重启续跑。固定 Git 树的 `server/` 只含 `Readme.md`，其中 FastAPI 并发、JSON streaming 和部分重放属于设想。交互 Simple/Rich 是进程内 UI，提供 help/status/clear/exit。无持久任务 API、接续日志、通知 outbox、STOP 对账或人类验收链。路线图里的多 agent 也没有接到产品主循环。 [循环、收尾与步骤错误][t-loop] · [Simple/Rich 入口][t-interactive] · [固定 server 目录][t-server-tree] · [server 设想][t-server] · [路线图][t-road]

## Lakeview 和原始轨迹的对齐程度

**摘要输入。** `LakeView._agent_step_str` 只取模型回复正文、工具名和调用参数。它不读 `step.tool_results`、宿主测试结果、stderr、`step.error` 或证据回执。有 `task_done` 的响应甚至可能描述尚未执行的同批工具。 `create_lakeview_step` 先让模型生成 task/details，再选八类标签之一或多个。温度设 0.1，`reuse_history=False`。前者最多 1+10 次格式尝试，后者最多 10 次，理论上每次还可能触发 provider 内重试。标签输入有 300,000 字符的历史 guard，代码能取 `self.steps`，但固定树未见给该列表追加的调用，且取前一步的条件是长度大于 1。格式长度是提示约束，历史和标签均不能当可靠证据。标签正则无匹配时直接取首项存在抛出异常的路径。配置中若 agent 和 Lakeview 引用同一 model 别名，模型对象直接共享，温度就地改动可串扰主 agent。 [`LakeView`][t-lake] · [`Config.create`][t-config]

**调度与故障。** `SimpleCLIConsole.update_status` 先打印步骤，再对已完成/错误步骤用 `asyncio.create_task` 创建摘要任务。同步 SDK 和退避睡眠仍在同一事件循环，能影响共享循环的调度。终局 `SimpleCLIConsole.start` 逐个 await 摘要任务，`Agent.run` 又等待 console。由调用链可推断，延迟可以延后最终 CLI 返回，未捕获的摘要异常可在执行结束、轨迹及 patch 落盘之后传播到 CLI。未测时延。Rich console 的状态更新只落 Textual 日志和 usage，未见它调 `create_lakeview_step`。所以启用配置不代表两种 console 有相同行为。console 的步骤历史只按 step_number 建键，Simple 交互复用对象时，先前同编号的 printed/summary 也可能遮蔽后一个任务的显示。 [Simple 调度及等待][t-simple] · [Rich 状态更新][t-rich-status] · [console 步骤 map][t-console] · [`Agent.run`][t-agent] · [同步 provider 调用][t-retry]

**原始轨迹。** `start_recording`、每次成功解析的 provider 交互、每次步骤 finalize、`finalize_recording` 都触发保存。两条列表各自有意义。 [`TrajectoryRecorder`][t-rec] · [provider 记录位置][t-anthropic] · [`_record_handler`][t-handler]

| 层级 | 持久字段 | 可用关联与局限 |
| --- | --- | --- |
| 全局 | task、start/end、provider/model、max_steps、success/final_result、execution_time | 默认文件名使用本地时间到秒，路径可自选。没有全局 run ID/version、spec/product digest、环境和依赖快照。同路径或同秒并发可能覆盖文件 |
| `llm_interactions[]` | 时间戳、provider/model、序列化输入、response 文本/模型/finish reason/usage/工具调用、可用工具名 | provider 通常传本轮新增 `messages`，不必然等于线上完整 prompt。请求重试/失败没有独立事件 |
| `agent_steps[]` | step_number、时间戳、state、llm_messages、response、tool_calls、tool_results、reflection、error | 传入 `_record_handler` 的 messages 通常是本轮生成给下一轮的 tool results/提示，不能当本轮 provider 输入。最终 state 可能覆盖 ERROR。结果靠 `call_id`、可选 provider id 关联，缺逐工具起止、调用者和数值退出码 |
| 工具 | 调用记录是 `call_id/name/arguments/id`。结果是 `call_id/success/result/error/id` | 原始参数和结果可含仓库源码、凭据、环境输出、个人数据。没看到统一脱敏、大小配额、权限收紧或留存策略 |

`update_lakeview(step_number, …)` 会在同一个 JSON 的步骤上写 `lakeview_summary`，但固定树只找到定义。Simple console 输出另用 step number 显示，手工可按进程内编号对应，缺持久关联和摘要证据范围。 `save_trajectory` 持有内存数组且每次直接打开目标文件重写 JSON，只打印写入异常，无追加日志的崩溃原子性、校验或版本恢复。长跑有累计写放大，重启或重复交互不保证保留所有历史。适合事后人工诊断，源码没有读取 trajectory 来安全重放工具、恢复进程或继续未完成副作用的入口。 [`update_lakeview/save_trajectory`][t-rec] · [Simple 摘要渲染][t-simple-render] · [重放设想][t-server]

## 配置、评估和许可

**配置。** 模块加载调用 `load_dotenv`，Click 先找 YAML，缺失时可回退同名 legacy JSON。legacy 路径在启用 Lakeview 时复用 main model 对象。`Config.create` 对 YAML 使用 `safe_load`，将 `model_providers`、`models`、`agents` 和 `lakeview` 的名字转对象。 `resolve_config_value` 的实现对接了 env 的字段按 CLI > 非空 env > 配置取值，与 README 所写的 CLI > 配置 > env 不同。main agent 的 API key/base URL 用 provider 名生成 env 键，model/max_steps 不走这两个 env 入口。交互 Click 的 max_steps 缺省 20 会作为 CLI 值传入。解析 YAML 需要存在 provider/model/agent 段，`ModelProvider.api_key` 是构造字段，单靠 env 不会替代完整配置。 `Config.resolve_config_values` 显式应用在 main agent model 上。独立 Lakeview 配置没有等价统一解析，别名共享又可能联动。 `--api-key`、明文 YAML/JSON、.env 和自定 base URL 各有泄漏或串用面，`show_config` 仍打印 key 首尾片段，忽略配置文件入 Git 无法保护进程参数、控制台和轨迹。 [CLI 配置与 dotenv][t-cli-config] · [配置解析][t-config] · [legacy 解析][t-config-legacy] · [interactive 选项][t-interactive] · [`show_config`][t-show] · [上游 README][t-readme]

**可控实验变量。** 产品循环可通过配置改变 provider/model/base URL、采样参数、token 参数、tools 列表、串并行、`max_retries` 和 `max_steps`，另有 Lakeview model 与开关。各 provider 实际传参要分别核对，例如 Anthropic 有专用内建 tool schema，配置有字段不代表所有 provider 兑现同一语义。单元源码中用 mock 替换 `BaseAgent` 所构造的 `LLMClient`、git diff、Click 装配与 SDK 构造，适合验证输入与状态判定。未见统一的可恢复实验轨迹。 [配置对象][t-config] · [示例配置][t-example] · [模型客户端][t-anthropic] · [Agent 夹具][t-tests] · [CLI 夹具][t-cli-tests]

**benchmark 分界。** `BenchmarkEvaluation` 选择数据集/instance、工作目录、Trae 配置、Docker 准备与实验环境、run ID、并行数、外部 harness 路径，以及 expr/eval/e2e。准备镜像后按 instance 启动 CLI，挂载题目、补丁和轨迹输出。`get_all_preds` 收集现有 patch 文件成 predictions，`run_eval` 调用 benchmark harness 做前处理、执行和后处理。这是独立于 `task_done` 的评估程序。patch selection 另外消费候选文件，可选候选数、组大小、并行数或投票，包含独立选择 agent 和沙箱。它未接入普通 `Agent.run`。可控变量不等于确定性，provider 实现、依赖、数据集/镜像版本和容器环境仍会影响重现。例如复用构建归档的条件是三个 tar 文件存在，predictions 也按文件存在读取，不核验同一次构建、运行或 patch 的内容哈希。上游 README 的 research-friendly 是定位，论文与 benchmark 宣传数字是作者结果，本轮没有重跑或比对结果。 [实验入口与流水线][t-eval] · [归档复用][t-eval-prepare] · [benchmark 注册][t-eval-utils] · [候选选择入口][t-selector] · [上游评估说明][t-eval-doc] · [上游 README][t-readme]

**来源与许可。** Git 固定树的根目录 `LICENSE` 是 MIT，版权为 ByteDance Ltd. and/or its affiliates 2025，复制或分发实质部分须保留声明。按固定树文件名查到的独立许可文件只有根 `LICENSE`，但源码内有第三方 notice。 `tools/bash_tool.py`、`edit_tool.py`、`run.py`、`sequential_thinking_tool.py` 文件头有 Anthropic 版权与 MIT 标识。`TraeAgent.remove_patches_to_tests` 附 Aider 来源、作者和 Apache-2.0 链接。本文仅提炼机制，未移植代码、prompt、夹具、二进制或候选补丁。若后续真要移植，须按具体文件、依赖和分发物重核对应版权、许可和 notice，包含 Aider 段的来源义务。 [固定树][t-tree] · [根 LICENSE][t-license] · [Bash][t-bash] · [文件编辑工具][t-edit-notice] · [工具运行入口][t-run-notice] · [Sequential Thinking][t-thinking-notice] · [第三方 Aider 声明][t-aider]

## ATO 的权威执行链

1. **授权与记录。** CLI 和 REST/MCP 共享任务参数及 normalizer，`local_application.submit` 进入 `executor.submit_normalized`。REST/MCP 先作 principal scope、仓库绑定和环境筛选再回放 receipt。`RequestJournal.perform` 持久登记请求意向，有 exact key/arguments 绑定，未知意向保留。父子和 final acceptance 走 `workflows.interfaces` → `Engine`，冻结 DAG placement、spec、依赖输入与产品授权。本地由 SQLite/锁实现，集群 PostgreSQL 管任务租约、调度及 command intent，执行节点的 node journal 绑定 run/fence。观察请求读原绑定节点，失败保留未知。 [架构][a-architecture] · [本地应用][a-local] · [请求日志][a-journal] · [DAG tick][a-dag] · [集群节点][a-node] · [工作流 fence][a-wfnode]
2. **运行与可信终态。** `execute_run` 独占 claim，运行 owner PID 与启动身份相关联。`_execute_claimed_run` 冻结 `task_material` 快照、组装已授权 prompt 与有界 handoff，经 dispatch fence 调用 `WorkerRequest` adapter。batch 校验结构化返回及退出状态。可选 Codex app-server 匹配 fresh thread/turn，分开 terminal 和最终结构化输出，托管工具/权限请求不自动放行。 `runtime_live` 的 live-input 投递与 ack 有单独的 run/attempt/grant 关联。模型声称完成、工具完成、原生终态和传输上程序已退出互不替代。 [`execute_run`][a-exec] · [adapter 契约][a-adapter] · [native 收包和结果][a-native] · [live inputs][a-live] · [task collaboration][a-collab]
3. **落盘、复原与验收。** `runtime_failure.classify` / `Failure.safe_to_retry` 已把类别、phase、执行与副作用确定性分开，显式 pre_execution 且二者均无才进入瞬时错误重试。dispatch open 缺可信结果或 input ack 未确认要保留未知。`runtime_recovery.record` 绑定同一 run/token 和人工证据 hash，核对 STOP 后的本地清理，resume 是另一操作。worker 有效返回后的宿主命令在固定 worktree 验证，写 attempt 与产物绑定的 receipts。guardrails、read-only review 的 mutation tripwire 与绑定产品/配置的 verdict、fresh input revision、人工验收都经独立 gate。独立任务可选 host Git finalization，父子由 DAG 验证并发布/整合产物，再按冻结图运行 final checks/review。独立任务的宿主任务可以先 completed，人工标准的回执随后单独记录。DAG 在配置 manual criterion 时按产品、run、generation、manifest digest 核对后才从 awaiting_acceptance 到 passed。旧证据只有明确的绑定条件才能参与判定。 [可靠性文档][a-reliability] · [失败和恢复][a-failure] [恢复入口][a-recover] · [`product.run_checks`][a-product] · [review][a-review] · [`Store.settle_owned_run`][a-settle] · [产物证据][a-evidence] · [DAG product][a-dagprod] · [DAG 人工 gate][a-dag-manual] · [standalone 人工回执][a-standalone-manual]
4. **STOP、观测、通知。** `request_stop` 先记 STOP，按 ACP/native/grace 处理和 PID birth 验证进程组。Observer 调度 Watchdog 有界采样，用匹配的 owner/子进程、阶段、最新活动和产物变化等生成带来源的观测。native 静默、Observer 停机和节点不可达不能证明执行停止。观察独立于完成、失败、问题的通知。`observer.dispatch_pending` 按来源策略出队，能验证的发送才有对应 receipt，parent completion/Watchdog 的不确定投递保留 unknown。AGY-origin 被记录为 unsupported。单回环方案由 Apache 经 Unix sockets 复用入口，保留各角色服务环境、授权、请求路径和故障边界。 [STOP][a-stop] · [PID identity][a-process] · [Observer 策略][a-policy] · [Watchdog][a-watch] · [通知][a-observer] · [单回环配置][a-http]

[t-tree]: https://github.com/bytedance/trae-agent/tree/e839e559ac61bdd0e057c375dd1dee391fee797d
[t-entry]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/pyproject.toml#L44-L45
[t-run]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/cli.py#L262-L411
[t-init]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/agent/base_agent.py#L29-L96
[t-docker]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/tools/docker_tool_executor.py
[t-agent]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/agent/agent.py#L14-L100
[t-new]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/agent/trae_agent.py#L65-L153
[t-mcp]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/mcp_client.py#L39-L104
[t-loop]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/agent/base_agent.py#L147-L244
[t-handler]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/agent/base_agent.py#L301-L352
[t-llm]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/llm_clients/llm_client.py#L15-L85
[t-openai]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/llm_clients/openai_client.py#L62-L209
[t-compatible]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/llm_clients/openai_compatible_base.py#L65-L215
[t-anthropic]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/llm_clients/anthropic_client.py#L57-L153
[t-tool]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/tools/base.py
[t-mcp-tool]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/tools/mcp_tool.py#L48-L58
[t-bash]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/tools/bash_tool.py
[t-edit-notice]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/tools/edit_tool.py#L1-L3
[t-run-notice]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/tools/run.py#L1-L3
[t-thinking-notice]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/tools/sequential_thinking_tool.py#L1-L3
[t-retry]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/llm_clients/retry_utils.py#L13-L55
[t-done-tool]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/tools/task_done_tool.py
[t-patch]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/agent/trae_agent.py#L155-L249
[t-aider]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/agent/trae_agent.py#L199-L209
[t-rich]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/cli/rich_console.py#L147-L201
[t-rich-status]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/cli/rich_console.py#L300-L320
[t-interactive]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/cli.py#L414-L611
[t-server-tree]: https://github.com/bytedance/trae-agent/tree/e839e559ac61bdd0e057c375dd1dee391fee797d/server
[t-server]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/server/Readme.md
[t-road]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/docs/roadmap.md
[t-lake]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/lake_view.py#L78-L209
[t-console]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/cli/cli_console.py#L51-L66
[t-simple]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/cli/simple_console.py#L40-L120
[t-simple-render]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/cli/simple_console.py#L222-L240
[t-rec]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/trajectory_recorder.py
[t-config-legacy]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/config.py#L324-L391
[t-config]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/config.py
[t-cli-config]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/cli.py#L23-L51
[t-show]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/cli.py#L679-L703
[t-example]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_config.yaml.example
[t-tests]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/tests/agent/test_trae_agent.py
[t-cli-tests]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/tests/test_cli.py
[t-eval]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/evaluation/run_evaluation.py#L213-L470
[t-eval-prepare]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/evaluation/run_evaluation.py#L140-L169
[t-eval-utils]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/evaluation/utils.py#L169-L276
[t-selector]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/evaluation/patch_selection/selector.py
[t-eval-doc]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/evaluation/README.md
[t-readme]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/README.md
[t-license]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/LICENSE
[a-architecture]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/architecture.md
[a-local]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/local_application.py
[a-journal]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/request_journal.py#L62
[a-dag]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/engine.py#L297
[a-node]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/cluster/node.py#L189
[a-wfnode]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/cluster/workflow_node.py#L109-L168
[a-exec]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/executor.py#L332-L765
[a-adapter]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/adapters/base.py#L20-L143
[a-native]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/adapters/codex_app_server.py
[a-live]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_live.py#L68-L146
[a-collab]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/task-collaboration.md
[a-reliability]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/runtime-reliability.md
[a-failure]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_failure.py#L21-L129
[a-recover]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_recovery.py#L11
[a-product]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/product.py#L356-L434
[a-review]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/reviewer.py#L122
[a-settle]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/store.py#L689
[a-evidence]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/evidence.py#L10-L58
[a-dag-manual]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/engine.py#L179-L195
[a-standalone-manual]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/cli-and-spec.md#L225-L240
[a-dagprod]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/products.py#L38-L125
[a-stop]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/executor.py#L769-L819
[a-process]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/process.py#L193-L274
[a-policy]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/observer-execution-policy.md
[a-watch]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/watchdog.py#L107
[a-observer]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/observer.py#L18-L97
[a-http]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/colocated-http.md
