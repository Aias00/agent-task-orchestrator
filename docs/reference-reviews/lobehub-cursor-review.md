# LobeHub 参考设计审查报告（修订版）

修订日期：2026-11-29。Cursor 独立初稿，主控依据固定源码与原设计反证修订；本版不冒称 Cursor 再审。任务 `task-7ee2839c9e764692921f51ae20067ed9`。

设计基线：`988becc9978128b041134f29dd4936852d0beec2`；ATO 源码：`d5f8b8f21072a46405f7778ddc0be8b6d7431cb7`；参考源码：`1a918627564baeb4a349228acc877e36059fbc4d`。

本版替代初稿结论。保留 F 编号以追溯更正；[修订前报告](https://github.com/Aias00/agent-task-orchestrator/blob/1a475f6327b105fa678d48927486801ef98c34bd/docs/reference-reviews/lobehub-cursor-review.md) 可按 Git 历史核对（本地提交尚未推送时，在任务分支历史读取）。

## 当前结论

原设计的增量方向可保留。本次未确认阻断或高等级设计缺陷；原六项主要是已明确的实现约束。实施前可补充字段映射，保持旧接口和影子模式语义。

下列“现有代码缺口”与“原设计错误”分别评价；严重度仅针对保留的具体问题。撤回项不计入缺陷数量。所有结论为静态审查，不代表运行效果或部署验收。

## 逐项裁决

### F-001 · 撤回高等级缺陷；保留低风险接口细化

**证据与反证。** 原 [control.md:7](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/control.md#L7) 已要求复用 task_status.explain 和纯 gate，:9 指定 child_view。[interfaces.py:28](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/interfaces.py#L28) 当前 blocked_by 是 task ID 列表。新增详细解释不等于新建判定权威。

**影响与最小处置。** 触发风险是实施时改变旧字段类型或另写 gate。保持 blocked_by 字符串列表；详细原因用可选子对象或新增字段，明确由同一 gate 产生。不采纳初稿直接把旧列表元素改为对象的建议。

### F-002 · 撤回重复建设归因；保留低风险映射建议

**证据与反证。** [runtime.md:59](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/runtime.md#L59) 已写现有 events 表、限定新 kind 索引、老行保留及 runtime_live 同源投影。runtime_events_v1 是 [delivery.md:57](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/delivery.md#L57) 中的开关名。[runtime_live.py:100](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_live.py#L100) 已持久化 native 输入事实。

**影响与最小处置。** 新增观测接线时列旧 native_*、host checks 与新 envelope 的映射，注明来源和去重边界。映射不得改写历史事件、重复发送输入或接管结算。

### F-003 · 撤回阶段混淆；不采纳弱化闭合证明的建议

**证据与反证。** [evidence.md:9](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/evidence.md#L9) 明确 P0 全量执行、P1 显式启用才跳过；[delivery.md:86](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/delivery.md#L86) 分别列两包，:103 明确 shadow 三项均执行。[product.py:374](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/product.py#L374) 当前执行冻结 command criteria。

**影响与最小处置。** 可按阶段细分采集字段成本，不能仅凭单命令或声明 closed_scope 跳过检查；仍需原设计的宿主输入闭合证明。纠正初稿“A1 shadow 仅 API/package 重跑”：该预期只适用于启用受限复用之后。

### F-004 · 撤回来源绑定遗漏

**证据与反证。** [product.py:423](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/product.py#L423) 的 receipt 哈希不含 run/attempt；但 [evidence.md:18](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/evidence.md#L18) 已明确以 checks 行对应的 task/run/attempt/criterion 和 evidence_id 区分执行，示例亦带来源。

**影响与最小处置。** 保留既有组合身份。receipt_id 只作业务摘要引用，不当全局执行指纹；无需为本条重做设计。

### F-005 · 撤回另建能力系统归因

**证据与反证。** [runtime.md:63](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/runtime.md#L63) 已点名 doctor_all、node.capabilities/require_node_adapter。[node.py:29](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/cluster/node.py#L29) 已区分 installed 与 provider_verified=None。

**影响与最小处置。** 实现清单可补旧字段到 declared/diagnosed/verified 的映射；查询不能触发模型探测，旧 witness 不能跨版本继承。

### F-006 · 撤回共享入口遗漏；低风险清单补充

**证据与反证。** [delivery.md:7](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/delivery.md#L7) 已指定 task_arguments.OPERATIONS 和 workflows.interfaces，:89 列跨传输接线。[interfaces.py:246](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/interfaces.py#L246) 是现有 evidence 分派点。

**影响与最小处置。** 把具体 evidence_operation、枚举和 cluster 路由写入实施清单。verification_plan 是提议，当前未实现并不构成设计错误。

## 覆盖与建议矩阵

表中明确写明抽样或未重审的部分，不以存在链接代替完整调用链验证。ATO 自有契约没有上游等价项时，不强行构造双侧缺陷。

| 建议范围 | 双侧证据及覆盖界限 | 处置 |
| --- | --- | --- |
| P0-A / P1-A 验收证据 | [carryForward.ts:48](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/apps/server/src/services/verify/carryForward.ts#L48) 保留 carriedFrom，且包含 waived 分支；[product.py:374](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/product.py#L374)、[evidence.py:25](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/evidence.py#L25) 为 ATO 宿主检查及适用性。 | 保留；禁止照搬 waiver 或无闭合证明的跨产品 passed。 |
| P0-C / P1-C 依赖解释 | [index.ts:14](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/apps/server/src/services/taskGraph/index.ts#L14) 把 canceled 当满足；[interfaces.py:28](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/interfaces.py#L28) 与 [engine.py:125](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/engine.py#L125) 以 ATO 产品/依赖为准。 | 保留共享 gate；不采用 canceled 满足产品边。 |
| P0-B/D、P1-B/D | [MessagesEngine处理序列](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/packages/context-engine/src/engine/messages/MessagesEngine.ts#L299) 先过滤占位、截历史再装配system；ATO完整冻结合同不可照此任意裁掉。[runtime.md:59](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/runtime.md#L59) 和 [delivery.md:7](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/delivery.md#L7) 已复用事件/入口；[types.ts](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/packages/heterogeneous-agents/src/types.ts) 为异构事件对照。 | 保留原方案；异构全链、上下文装配和经验应用仅契约核对，未完整独立追链。 |
| 许可证与后置项 | [LICENSE:1](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/LICENSE#L1) 为 Community License；[control.md:16](https://github.com/Aias00/agent-task-orchestrator/blob/988becc9978128b041134f29dd4936852d0beec2/docs/lobehub-reference/control.md#L16) 的反向通道为后置设计。 | 仅机制参考；本轮没有复制实现或批准迁入运行时。 |

## 后续验证与限制

后续隔离验收：旧 blocked_by 消费者不变；同快照 explain/preview 同 gate 且零写入；shadow 三项全执行，启用且证明闭合后才减少调用；缺 profile、旧证据或环境不明回退原授权下全检。

上述为未来实现的验收方案，本轮未执行行为测试、构建、模型调用或真实服务探测。已检查的固定源码不能证明当前安装版本；未核对完整第三方仓库、全部许可证/依赖或所有跨节点失败时序。后续如扩展引用范围，应补该范围的独立证据。

实施继续保留冻结 spec、授权、独立宿主检查、review/human accept、STOP/PID 身份和 unknown 对账。Observer 周期采样不引入执行时限；可选观测不取得调度或验收权威。

修订只修改本报告，原设计保持原样。报告的内容修订、后续实施授权和 ATO 人工 accept 是不同动作；本轮不代用户记录人工接受，也不把初稿的自动检查回执当作本版重新验收。
