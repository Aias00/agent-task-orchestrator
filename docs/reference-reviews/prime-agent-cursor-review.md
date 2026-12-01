# prime-agent 参考设计审查报告（修订版）

修订日期：2026-11-29。Cursor 独立初稿，主控依据固定源码与原设计反证修订；本版不冒称 Cursor 再审。任务 `task-9b2cfaa23fcd45599ab7771dccbf38de`。

设计基线：`f936da788b06b212df85851ebfd4ed9ae836922e`；ATO 源码：`a56573469b3941c542b9c48fa59f6cf5e97a74ec`；参考源码：`546aacfa3ed50e89bea6bd535909b74f2eb2d189`。

本版替代初稿结论。保留 F 编号以追溯更正；[修订前报告](https://github.com/Aias00/agent-task-orchestrator/blob/e3f0bd2acf36eaa147b439f0a2a88a7b0f94bd67/docs/reference-reviews/prime-agent-cursor-review.md) 可按 Git 历史核对（本地提交尚未推送时，在任务分支历史读取）。

## 当前结论

保留交接、证据适用性和集群一致性设计。没有确认高等级缺陷；可改进首轮范围、具体源码定位及接口接线清单，单一evaluator和同步复用已经在原设计中。

下列“现有代码缺口”与“原设计错误”分别评价；严重度仅针对保留的具体问题。撤回项不计入缺陷数量。所有结论为静态审查，不代表运行效果或部署验收。

## 逐项裁决

### F-001 · 低风险首轮范围澄清

**证据与反证。** [executor.py:481](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/executor.py#L481)仅resume或turn>1生成handoff；[contracts.md:5](https://github.com/Aias00/agent-task-orchestrator/blob/f936da788b06b212df85851ebfd4ed9ae836922e/docs/prime-agent-reference/contracts.md#L5)已声明接口为提议，:27给新增落点。

**影响与最小处置。** 明确initial首次是否只读展示not_applicable，场景R2是否为resume；如扩展首轮写入，单列范围和收益。不把拟议行为当错误现状描述。

### F-002 · 撤回双evaluator归因；保留字段分期建议

**证据与反证。** [contracts.md:45](https://github.com/Aias00/agent-task-orchestrator/blob/f936da788b06b212df85851ebfd4ed9ae836922e/docs/prime-agent-reference/contracts.md#L45)已指定criterion_evidence/approval_blocker复用原判定，:50明确同一evaluator。[evidence.py:25](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/evidence.py#L25)、[joint_review.py:298](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/joint_review.py#L298)为实际判定。

**影响与最小处置。** 环境见证无法取得时unknown，不为了填满schema运行新探针。实现可先做视图与失效原因，不另写一套eligibility权威。

### F-003 · 撤回重做输入管线的归因

**证据与反证。** [contracts.md:27](https://github.com/Aias00/agent-task-orchestrator/blob/f936da788b06b212df85851ebfd4ed9ae836922e/docs/prime-agent-reference/contracts.md#L27)已有同步复用，[delivery.md:84](https://github.com/Aias00/agent-task-orchestrator/blob/f936da788b06b212df85851ebfd4ed9ae836922e/docs/prime-agent-reference/delivery.md#L84)包C是字段及节点绑定对齐；[task_material.py:102](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_material.py#L102)已有synchronize。

**影响与最小处置。** 包C只增handoff/evidence语义与capability适配，但仍保留跨节点grant/epoch/映射责任；不能因存在同步函数就删除集群验收。

### F-004 · 低风险导航改进

**证据与反证。** [joint_review.py:281](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/joint_review.py#L281)为相关approved_group，approval_blocker在:298；[engine.py:433](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/engine.py#L433)为integrate，_settle在:441。

**影响与最小处置。** 报告使用精确符号定位。原设计相关调用点链接可更直接，未发现此偏移改变技术结论。

### F-005 · 撤回冒充现存API的归因

**证据与反证。** [contracts.md:5](https://github.com/Aias00/agent-task-orchestrator/blob/f936da788b06b212df85851ebfd4ed9ae836922e/docs/prime-agent-reference/contracts.md#L5)、:27明确handoff为建议section；[task_arguments.py:75](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_arguments.py#L75)是当前封闭枚举。

**影响与最小处置。** 新section实施时同步三入口/schema及旧节点降级，作为清单补充；没有要求现在就能调用。

### F-006 · 撤回attempt身份缺失；保留分支集成提醒

**证据与反证。** [runtime_handoff.py:42](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_handoff.py#L42)的facts.binding已有attempt；[executor.py:487](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/executor.py#L487)将facts持久化。[delivery.md:91](https://github.com/Aias00/agent-task-orchestrator/blob/f936da788b06b212df85851ebfd4ed9ae836922e/docs/prime-agent-reference/delivery.md#L91)已写9ffb100同名不同义的兼容。

**影响与最小处置。** 读取嵌套binding，不从顶层缺字段推断身份丢失；将来合分支时显式区分子类型并保留旧事件解释。

## 覆盖与建议矩阵

表中明确写明抽样或未重审的部分，不以存在链接代替完整调用链验证。ATO 自有契约没有上游等价项时，不强行构造双侧缺陷。

| 建议范围 | 双侧证据及覆盖界限 | 处置 |
| --- | --- | --- |
| P0交接 | [recent_state_anchor.rs](https://github.com/PrimeIntellect-ai/prime-agent/blob/546aacfa3ed50e89bea6bd535909b74f2eb2d189/crates/pa-core/src/session_engine/compact_session/recent_state_anchor.rs)为近期状态锚；[runtime_handoff.py:23](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_handoff.py#L23)为ATO事实交接。 | 保留fresh run及来源；不接管REPL或把摘要当执行证明。 |
| P0证据/P1集群 | [evidence.py:25](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/evidence.py#L25)、[task_material.py:102](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_material.py#L102)、[contracts.md:45](https://github.com/Aias00/agent-task-orchestrator/blob/f936da788b06b212df85851ebfd4ed9ae836922e/docs/prime-agent-reference/contracts.md#L45)。 | 保留原oracle与同步；Prime不提供ATO宿主验收等价物，此对照不适用而非缺证强凑。 |
| P2候选及延期 | [refine.rs:684](https://github.com/PrimeIntellect-ai/prime-agent/blob/546aacfa3ed50e89bea6bd535909b74f2eb2d189/crates/pa-core/src/session_engine/refine.rs#L684) 在应用前再检查条件；[delivery.md](https://github.com/Aias00/agent-task-orchestrator/blob/f936da788b06b212df85851ebfd4ed9ae836922e/docs/prime-agent-reference/delivery.md)保留独立评估/授权。 | 仅借鉴版本/应用边界；不迁入自动refine或生产晋升。 |

## 后续验证与限制

后续隔离验收：initial/resume/turn2；同receipt跨run不变成新执行；材料晚到阻止旧覆盖；新旧cluster字段兼容；历史同名handoff不误读；preview零探针/零副作用。

上述为未来实现的验收方案，本轮未执行行为测试、构建、模型调用或真实服务探测。已检查的固定源码不能证明当前安装版本；未核对完整第三方仓库、全部许可证/依赖或所有跨节点失败时序。后续如扩展引用范围，应补该范围的独立证据。

实施继续保留冻结 spec、授权、独立宿主检查、review/human accept、STOP/PID 身份和 unknown 对账。Observer 周期采样不引入执行时限；可选观测不取得调度或验收权威。

修订只修改本报告，原设计保持原样。报告的内容修订、后续实施授权和 ATO 人工 accept 是不同动作；本轮不代用户记录人工接受，也不把初稿的自动检查回执当作本版重新验收。
