# Trae Agent 对 ATO 的参考设计

**P0 先做可追溯的阶段摘要和 adapter 契约验收。** 用 ATO 已落盘的运行、失败、产物、宿主检查、review、人工验收和输入回执确定性生成摘要。用户可以从“当前为何停在这里”追到一次具体操作，也能看出哪些事实暂缺。为现有 adapter 补协议样本和故障注入，优先验证终态归属和副作用不确定性。

**P1 按实际排障需求补原生工具轨迹。** 从经过版本核对的 Codex app-server 事件选取有排障价值的结构化事实。普通 batch 继续提供宿主粒度的轨迹。ATO 已有失败分类、退避和人工对账，增量是把诊断关联到准确的 run、attempt 和操作证据，以及做跨入口一致的读取。

**P2 有具体需求再做材料索引和经验评估。** 复用 `task_material`、快照、handoff 和现有 Basic Memory/skills。材料摘要只能辅助查找，覆盖状态和验收仍由现有证据决定。

值得借鉴的是 Trae Agent 对工作步骤的可读展示、会话与工具结果的结构化关联，以及实验输入和结果判定的独立接口。明确不建议复制模型循环、控制台 UI、全量 trajectory、模型摘要等待、按工具日志自动派发子任务、`task_done` 放行、步数转时限或基于日志重跑工具。ATO 继续调用外部 CLI，运行时内部能力由 adapter 的可证能力决定。

## 阅读导航

- [双侧固定源码、调用链与证据边界](trae-agent-reference/source-analysis.md)
- [阶段摘要、失败轨迹、adapter 夹具与上下文契约](trae-agent-reference/design.md)
- [迁移、实施包、端到端场景与验收](trae-agent-reference/rollout.md)

## 研究范围

固定参考为 Trae Agent `e839e559ac61bdd0e057c375dd1dee391fee797d`。固定 ATO 为 `a56573469b3941c542b9c48fa59f6cf5e97a74ec`。开工时 worktree HEAD 与本地 `main` 同值。本轮固定基线不随分支移动。观察策略、可靠性与单回环 HTTP 已进入这个源码基线。运行中的 CLI/executor、Observer、REST/MCP、集群控制、scheduler、node 和代理监听的实际版本未核对，没有部署事实可引用。上线前须通过相应运行身份和节点能力证明单独核对。本文仅交付静态分析与设计，没有实现、行为测试、benchmark、真实 provider 调用或部署。 [Trae Agent 固定树][trae-tree] · [ATO 固定基线][ato-tree] · [ATO 运行身份与维护][a-runtime] · [单回环 HTTP][a-http] · [版本交叉影响](trae-agent-reference/rollout.md#迁移与回滚)

下文“已具备”等级评估的是 **固定 ATO 源码**。“源码事实”来自可定位的调用路径，“推断”描述由该路径导出的可能行为，“上游说明”指 README、路线图或实验文档的主张。运行可靠性、时延、成本和覆盖率均未实测。

## 能力差距矩阵

| 参考机制及证据 | ATO 对应与等级 | 增量及决策 |
| --- | --- | --- |
| [`Agent.run` → `BaseAgent.execute_task` → provider/tool][t-loop]，Python 内持有模型和工具循环 | [`execute_run` / adapter][a-exec]，外部 CLI 加宿主检查、review、状态提交。**不适用** | 保持现有边界，CLI 内部步骤在原生协议可见时作为观测信号 |
| [Lakeview `create_lakeview_step`][t-lake] 从模型文本和工具参数生成描述与标签 | [`stage`、`task_status.explain`][a-status]、Observer 样本、checks、input 和 review 回执。**部分具备** | P0 将已知事实、观察时间和回执链接接成阶段摘要，模型生成延期 |
| [`TrajectoryRecorder`][t-rec] 双层 JSON 记录，按 `call_id` 辅助串联 | [`Store.list_events`][a-store]、[runtime/usage/incidents][a-usage]、[native 通知][a-native]。**部分具备** | P0 在已有轨迹补证据定位。P1 仅保留受支持原生工具的窄生命周期，明确稀疏和留存边界 |
| [`task_done` / `must_patch`][t-done]，模型信号加可选非空 diff | [宿主检查与产物][a-product]、[标准证据][a-evidence]、[review][a-review]、DAG 产物授权和人工验收。**已具备更强约束** | 只给每类信号清楚标名。工具测试通过可解释过程，不能补齐宿主或人工验收 |
| [`ToolExecutor`][t-tool] 错误结果回模型，[provider 重试][t-retry] | [`runtime_failure`][a-failure]、[结构化恢复][a-recover]、[`failure_progress`][a-exec]。**已具备**宿主分类与有证据重试，**部分具备**原生工具错误 | 测试失败/拒绝/未知分界，关联已有 incident 和同一操作的轨迹。工具失败只观测，禁止扩大宿主 retry 分类 |
| provider 持有历史，[内循环步数/无响应提示][t-loop]，源码未见持久压缩 | [`task_material`][a-material]、[`runtime_handoff`][a-handoff]、[Observer 策略][a-obs]。**部分具备**上下文来源的可解释性 | P2 仅索引可选材料和已知证据。原生上下文压缩归 runtime。静默和步数均不驱动外层 STOP |
| [provider → model → agent / Lakeview 配置][t-config]，YAML/env/CLI 合成 | [`spec`][a-spec]、[`config`][a-config]、[`server.service`][a-service]。**已具备**任务配置和服务凭据边界 | P0 夹具追踪非秘密的有效配置来源和版本。沿用 ATO 解析与策略，省去 YAML 和新的凭据入口 |
| [`interactive`][t-cli] 同进程任务。[server][t-server] 只含计划 | ATO [CLI、REST、MCP][a-arch]，支持[单回环路由][a-http]及[跨节点权限、任务放置][a-cluster]。**已具备** | 复用任务读取操作和节点协议，汇报不可达。无需新 server、后台摘要进程或通知通道 |
| [`BenchmarkEvaluation`][t-eval]、[mock 夹具][t-tests]、patch selection | ATO 已有注入 runner、[合成协议流][a-fixture]与[隔离测试][a-tests]。**部分具备**统一的 adapter 样本契约 | P0 补版本化样本、差分变体和可观察结果矩阵。研究比较和产品授权走各自证据路径 |
| [server Roadmap][t-server] 设想重放，[路线图][t-road]设想协作 | [DAG engine][a-dag]、[任务/命令日志与代次 fence][a-cluster]。**已具备**持久编排与受控恢复，轨迹副作用重放**不适用** | 仅离线重放投影和协议夹具，请求重投复用已有 receipt。原生子 agent 默认只是观测实体 |

[trae-tree]: https://github.com/bytedance/trae-agent/tree/e839e559ac61bdd0e057c375dd1dee391fee797d
[ato-tree]: https://github.com/Aias00/agent-task-orchestrator/tree/a56573469b3941c542b9c48fa59f6cf5e97a74ec
[t-loop]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/agent/base_agent.py#L147-L244
[t-lake]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/lake_view.py#L177-L209
[t-rec]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/trajectory_recorder.py#L54-L261
[t-done]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/agent/trae_agent.py#L228-L249
[t-tool]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/tools/base.py#L182-L244
[t-retry]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/llm_clients/retry_utils.py#L13-L55
[t-config]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/utils/config.py#L206-L322
[t-cli]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/cli.py#L440-L611
[t-server]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/server/Readme.md
[t-eval]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/evaluation/run_evaluation.py#L272-L375
[t-tests]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/tests/agent/test_trae_agent.py#L30-L108
[t-road]: https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/docs/roadmap.md
[a-arch]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/architecture.md
[a-runtime]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/runtime-reliability.md
[a-obs]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/observer-execution-policy.md
[a-http]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/colocated-http.md
[a-exec]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/executor.py#L332-L765
[a-status]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_status.py#L44
[a-store]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/store.py#L1551-L1574
[a-usage]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_usage.py#L99-L156
[a-native]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/adapters/codex_app_server.py#L107-L155
[a-product]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/product.py#L356-L434
[a-evidence]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/evidence.py#L25-L58
[a-review]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/reviewer.py#L122
[a-failure]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_failure.py#L21-L129
[a-recover]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_recovery.py#L11
[a-material]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_material.py#L102-L187
[a-handoff]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_handoff.py#L19
[a-spec]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/spec.py
[a-config]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/config.py
[a-service]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/server/service.py
[a-cluster]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/cluster/workflow_node.py#L109-L168
[a-dag]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/engine.py#L297
[a-fixture]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/tests/fixtures/codex_native_rpc.py
[a-tests]: https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/tests/test_runtime_reliability.py
