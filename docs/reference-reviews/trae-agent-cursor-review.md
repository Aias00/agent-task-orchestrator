# trae-agent 参考设计审查报告（修订版）

修订日期：2026-11-29。Cursor 独立初稿，主控依据固定源码与原设计反证修订；本版不冒称 Cursor 再审。任务 `task-aa43e2fbb03e41f69f1d96205bed9752`。

设计基线：`c8cb173ae9eb4ccf4553a5777baefe995a39393c`；ATO 源码：`a56573469b3941c542b9c48fa59f6cf5e97a74ec`；参考源码：`e839e559ac61bdd0e057c375dd1dee391fee797d`。

本版替代初稿结论。保留 F 编号以追溯更正；[修订前报告](https://github.com/Aias00/agent-task-orchestrator/blob/4fbc367a1fa28120f59f7a274df6f70be9cd339a/docs/reference-reviews/trae-agent-cursor-review.md) 可按 Git 历史核对（本地提交尚未推送时，在任务分支历史读取）。

## 当前结论

保留只读进展与可选工具观测设计。采纳phase/reason派生约束及事件命名映射两项低风险细化；不采纳未经论证的SHA256替HMAC或同步数据库写入方案。

下列“现有代码缺口”与“原设计错误”分别评价；严重度仅针对保留的具体问题。撤回项不计入缺陷数量。所有结论为静态审查，不代表运行效果或部署验收。

## 逐项裁决

### F-001 · 低风险接口不变量补充

**证据与反证。** [design.md:11](https://github.com/Aias00/agent-task-orchestrator/blob/c8cb173ae9eb4ccf4553a5777baefe995a39393c/docs/trae-agent-reference/design.md#L11)已要求同一纯投影和动作引用explain；[task_status.py:44](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_status.py#L44)提供权威phase/reason。

**影响与最小处置。** 实现时明确progress.phase/reason优先由explain或其共享事实函数派生；新增展示细分需映射到既有phase，不能独立按日志推导控制动作。

### F-002 · 撤回窗口处理遗漏

**证据与反证。** [store.py:1562](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/store.py#L1562)默认200条事件；但[design.md:17](https://github.com/Aias00/agent-task-orchestrator/blob/c8cb173ae9eb4ccf4553a5777baefe995a39393c/docs/trae-agent-reference/design.md#L17)已要求超窗按run/event精确读取、授权绑定及固定页水位。

**影响与最小处置。** 可补明确200边界和超窗样例，不能再列为缺设计。超出默认查询窗口不等于数据库事件被删除。

### F-003 · 暂不采纳简化替代；取舍待证

**证据与反证。** [design.md:33](https://github.com/Aias00/agent-task-orchestrator/blob/c8cb173ae9eb4ccf4553a5777baefe995a39393c/docs/trae-agent-reference/design.md#L33)的进程内随机HMAC保护低熵原生ID，不新增持久密钥；:35/:38以有界队列隔离采集和控制。[store.py](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/store.py)的同步事务可能等待。

**影响与最小处置。** 普通SHA256未证明相同不可猜性；inline写库未证明STOP/terminal不被阻塞。可减少字段/采样量，但不能取消已明确的隐私与非阻塞要求。保持P1默认关闭，替代设计先证明等价约束。

### F-004 · 低风险命名映射补充

**证据与反证。** [design.md:5](https://github.com/Aias00/agent-task-orchestrator/blob/c8cb173ae9eb4ccf4553a5777baefe995a39393c/docs/trae-agent-reference/design.md#L5)及场景使用tool_lifecycle_v1，:31存储kind是native_tool_observation且detail.version=1。

**影响与最小处置。** 明确前者为外部契约版本名、后者为内部event kind，或统一命名；避免读写实现各解释一种版本。尚无运行接口缺陷。

### F-005 · 撤回版本前置遗漏；清单可重复提示

**证据与反证。** [rollout.md:45](https://github.com/Aias00/agent-task-orchestrator/blob/c8cb173ae9eb4ccf4553a5777baefe995a39393c/docs/trae-agent-reference/rollout.md#L45)已要求夹具更新到目标版本后覆盖MCP排除；固定ATO与main的adapter启动参数不同。

**影响与最小处置。** 在包B依赖表再链接该前置，避免直接沿用旧fixture；不把未跑真实provider测试说成已验证。

## 覆盖与建议矩阵

表中明确写明抽样或未重审的部分，不以存在链接代替完整调用链验证。ATO 自有契约没有上游等价项时，不强行构造双侧缺陷。

| 建议范围 | 双侧证据及覆盖界限 | 处置 |
| --- | --- | --- |
| P0进展 | [base_agent.py:147](https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/agent/base_agent.py#L147)记录迭代与工具处理；[task_status.py:44](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_status.py#L44)、[executor.py:1078](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/executor.py#L1078)表达ATO阶段与验收。 | 借鉴结构化事实，不以模型task_done替代宿主验收。 |
| P1工具观测 | [mcp_tool.py:48](https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/tools/mcp_tool.py#L48)的isError路径及[base.py](https://github.com/bytedance/trae-agent/blob/e839e559ac61bdd0e057c375dd1dee391fee797d/trae_agent/tools/base.py)；[codex_app_server.py:107](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/adapters/codex_app_server.py#L107)校验原生身份。 | 保留失败/结果/原生终态分离；本轮只静态取证，未运行MCP或provider。 |
| 隔离与延期 | [design.md:33](https://github.com/Aias00/agent-task-orchestrator/blob/c8cb173ae9eb4ccf4553a5777baefe995a39393c/docs/trae-agent-reference/design.md#L33)、[rollout.md:45](https://github.com/Aias00/agent-task-orchestrator/blob/c8cb173ae9eb4ccf4553a5777baefe995a39393c/docs/trae-agent-reference/rollout.md#L45)。 | 默认关闭，先本地合成协议样本；不引入Trae工具执行器或默认遥测。 |

## 后续验证与限制

后续隔离验收：progress/explain同快照一致；超过200事件的引用可授权定位；外部契约与event kind映射固定；低熵ID不公开；数据库争用/队列满/STOP时采集可丢样但控制不等写入。

上述为未来实现的验收方案，本轮未执行行为测试、构建、模型调用或真实服务探测。已检查的固定源码不能证明当前安装版本；未核对完整第三方仓库、全部许可证/依赖或所有跨节点失败时序。后续如扩展引用范围，应补该范围的独立证据。

实施继续保留冻结 spec、授权、独立宿主检查、review/human accept、STOP/PID 身份和 unknown 对账。Observer 周期采样不引入执行时限；可选观测不取得调度或验收权威。

修订只修改本报告，原设计保持原样。报告的内容修订、后续实施授权和 ATO 人工 accept 是不同动作；本轮不代用户记录人工接受，也不把初稿的自动检查回执当作本版重新验收。
