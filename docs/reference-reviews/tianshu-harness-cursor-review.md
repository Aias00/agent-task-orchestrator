# Tianshu-harness 参考设计审查报告（修订版）

修订日期：2026-11-29。Cursor 独立初稿，主控依据固定源码与原设计反证修订；本版不冒称 Cursor 再审。任务 `task-cc08287e552e4236b9746294702a5f04`。

设计基线：`2ed441536306e95d07f3e2d074a4d7a9a646d1e5`；ATO 源码：`d5f8b8f21072a46405f7778ddc0be8b6d7431cb7`；参考源码：`2d0b22e0b3554686e1e4131f8bdc568ef768e060`。

本版替代初稿结论。保留 F 编号以追溯更正；[修订前报告](https://github.com/Aias00/agent-task-orchestrator/blob/4a70902022c6e47c8b4057300b92ce55fad884dd/docs/reference-reviews/tianshu-harness-cursor-review.md) 可按 Git 历史核对（本地提交尚未推送时，在任务分支历史读取）。

## 当前结论

保留完整冻结合同投影、分项进展解释和证据来源设计。最有价值的修订是显式 checks 字段及现状措辞；多条“重复建设”意见已被原文排除，不采纳改变 progressing 默认含义的建议。

下列“现有代码缺口”与“原设计错误”分别评价；严重度仅针对保留的具体问题。撤回项不计入缺陷数量。所有结论为静态审查，不代表运行效果或部署验收。

## 逐项裁决

### F-001 · 现有代码缺口确认；降为低风险设计细化

**证据与反证。** [executor.py:46](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L46) 仅渲染验收 id/kind/description；[design.md:23](https://github.com/Aias00/agent-task-orchestrator/blob/2ed441536306e95d07f3e2d074a4d7a9a646d1e5/docs/tianshu-harness-reference/design.md#L23) 已要求全部 criterion/command参数，:25 要求原文 acceptance。[task-contract.ts:336](https://github.com/huiliyi37/Tianshu-harness/blob/2d0b22e0b3554686e1e4131f8bdc568ef768e060/src/context/task-contract.ts#L336) 的 anchor 只保留最多两项 success，不能作为完整合同范本。

**影响与最小处置。** criterion 含 checks 且描述省略 argv 时，现有 prompt 无法证明传入命令。建议显式写 checks 结构及 hash 输入，按角色权限显示；不再声称原P0未考虑此修复。读到命令不构成执行授权。

### F-002 · 撤回双事件即双权威的判断；低风险关联细化

**证据与反证。** [task_material.py:144](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/task_material.py#L144) 的 task_input_offer 只在revision非零时保存 prepared_for_adapter，不是native_input_offered。[design.md:27](https://github.com/Aias00/agent-task-orchestrator/blob/2ed441536306e95d07f3e2d074a4d7a9a646d1e5/docs/tianshu-harness-reference/design.md#L27) 指定dispatch绑定持久点，:28分别定义offer/ack/coverage。

**影响与最小处置。** 保留材料语义和revision=0的派发覆盖。可加dispatch引用及崩溃夹缝表，不能简单删除offer或将材料准备当授权发送。

### F-003 · 低风险字段映射；原方案已有方向

**证据与反证。** [design.md:27](https://github.com/Aias00/agent-task-orchestrator/blob/2ed441536306e95d07f3e2d074a4d7a9a646d1e5/docs/tianshu-harness-reference/design.md#L27) 已允许现有事件序号作定位符；[runtime_failure.py:110](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_failure.py#L110) 使用事件ID查询未决派发。

**影响与最小处置。** 明确dispatch_seq是否为事件ID别名，区分worker/check及安全重试。不能因基线无新字段而认定拟议身份缺失。

### F-004 · 撤回新增平行围栏的归因

**证据与反证。** [runtime_failure.py:92](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_failure.py#L92) 已有verification_dispatch；[design.md:81](https://github.com/Aias00/agent-task-orchestrator/blob/2ed441536306e95d07f3e2d074a4d7a9a646d1e5/docs/tianshu-harness-reference/design.md#L81) 明确将check_binding放现有事件detail，原criterion receipt仍为结算权威。

**影响与最小处置。** 实施可点名verification_dispatch_open/resolved，不另起intent系统；这已是原方案要求。

### F-005 · 合并到F-001；不重复计数

**证据与反证。** [source-analysis.md:60](https://github.com/Aias00/agent-task-orchestrator/blob/2ed441536306e95d07f3e2d074a4d7a9a646d1e5/docs/tianshu-harness-reference/source-analysis.md#L60)、:70的“齐全/已具备”容易混合冻结权威与完整传递，依据仍是 [executor.py:46](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L46)。

**影响与最小处置。** 措辞改为冻结能力已具备、可核对传递仍需补充。作为F-001的一项文档改进。

### F-006 · 撤回共享投影遗漏

**证据与反证。** [design.md:19](https://github.com/Aias00/agent-task-orchestrator/blob/2ed441536306e95d07f3e2d074a4d7a9a646d1e5/docs/tianshu-harness-reference/design.md#L19)、:80要求task_status_view/task_evidence调用同一纯投影；[executor.py:1078](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L1078) 已有证据集合。

**影响与最小处置。** 实现只抽取共享视图，避免复制判定。没有确认当前设计建立第二套状态权威。

### F-007 · 不采纳缺少兼容论证的改义建议

**证据与反证。** [watchdog.py:169](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/watchdog.py#L169) 的hash包含checks/activity等；[design.md:52](https://github.com/Aias00/agent-task-orchestrator/blob/2ed441536306e95d07f3e2d074a4d7a9a646d1e5/docs/tianshu-harness-reference/design.md#L52) 后已拆activity/work_change/milestones并保留旧公共字段。

**影响与最小处置。** progressing仅看文件变化会改变只读任务和验收阶段的解释。保持旧含义，补分项解释；失败check只是新收据而非验收前进。任何改义需单独验证消费者兼容。

### F-008 · 取证限制；不是设计缺陷

**证据与反证。** worker不可访问memory://不能证明外部资料不存在。[design.md:89](https://github.com/Aias00/agent-task-orchestrator/blob/2ed441536306e95d07f3e2d074a4d7a9a646d1e5/docs/tianshu-harness-reference/design.md#L89) 后明确现有Basic Memory由其owner管理。

**影响与最小处置。** 外部历史资料标范围/日期与可见性；不可读内容不作本次源码事实。主控已核对共享约定，但不因此声称所有历史资料均验证。

## 覆盖与建议矩阵

表中明确写明抽样或未重审的部分，不以存在链接代替完整调用链验证。ATO 自有契约没有上游等价项时，不强行构造双侧缺陷。

| 建议范围 | 双侧证据及覆盖界限 | 处置 |
| --- | --- | --- |
| A 完整合同 | [task-contract.ts:336](https://github.com/huiliyi37/Tianshu-harness/blob/2d0b22e0b3554686e1e4131f8bdc568ef768e060/src/context/task-contract.ts#L336) 对照 [executor.py:28](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L28)、[task_material.py:131](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/task_material.py#L131)。 | 保留完整冻结投影，不采用对话抽取权威覆盖spec。 |
| B 观察 | [turn-perception.ts:109](https://github.com/huiliyi37/Tianshu-harness/blob/2d0b22e0b3554686e1e4131f8bdc568ef768e060/src/agent/turn-perception.ts#L109) 为参考感知机制；[watchdog.py:169](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/watchdog.py#L169)、:321为ATO采样/reducer。 | 保留分项解释；参考感知仅机制抽样，拒绝静默kill和自动steer。 |
| C/D 证据与候选 | [design.md:80](https://github.com/Aias00/agent-task-orchestrator/blob/2ed441536306e95d07f3e2d074a4d7a9a646d1e5/docs/tianshu-harness-reference/design.md#L80)、[runtime_failure.py:92](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_failure.py#L92)、[evidence.py:25](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/evidence.py#L25)。 | 扩展已有围栏和receipt；外侧验证全链/记忆效果未重审，P2不引入自动写全局配置。 |

## 后续验证与限制

后续隔离验收：description省略argv时投影仍绑定checks；revision0/非0派发均可定位；offer后崩溃不等于已发送；旧run缺证据不补造；quiet检查、只读研究与文件变化分别显示，不改变原任务控制行为。

上述为未来实现的验收方案，本轮未执行行为测试、构建、模型调用或真实服务探测。已检查的固定源码不能证明当前安装版本；未核对完整第三方仓库、全部许可证/依赖或所有跨节点失败时序。后续如扩展引用范围，应补该范围的独立证据。

实施继续保留冻结 spec、授权、独立宿主检查、review/human accept、STOP/PID 身份和 unknown 对账。Observer 周期采样不引入执行时限；可选观测不取得调度或验收权威。

修订只修改本报告，原设计保持原样。报告的内容修订、后续实施授权和 ATO 人工 accept 是不同动作；本轮不代用户记录人工接受，也不把初稿的自动检查回执当作本版重新验收。
