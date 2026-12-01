# CowAgent 参考设计审查报告（修订版）

修订日期：2026-11-29。Cursor 独立初稿，主控依据固定源码与原设计反证修订；本版不冒称 Cursor 再审。任务 `task-0ce3225b3b7c45a7a87872ca7faee3e6`。

设计基线：`c4f055eadd6bde3ed2a97dc716798c053aeb3275`；ATO 源码：`a56573469b3941c542b9c48fa59f6cf5e97a74ec`；参考源码：`817e6dc4701f12dae85c22e2929a7e7026faed1f`。

本版替代初稿结论。保留 F 编号以追溯更正；[修订前报告](https://github.com/Aias00/agent-task-orchestrator/blob/f20a5248c5fe392f7dccf9e1dc9dcecf543bfcf5/docs/reference-reviews/cowagent-cursor-review.md) 可按 Git 历史核对（本地提交尚未推送时，在任务分支历史读取）。

## 当前结论

保留trace分页与普通通知持久投递设计。确认一项需要补入兼容说明的细节：evidence trace接受cursor/limit却丢弃参数。其余意见主要重述原方案或误解原有分期。

下列“现有代码缺口”与“原设计错误”分别评价；严重度仅针对保留的具体问题。撤回项不计入缺陷数量。所有结论为静态审查，不代表运行效果或部署验收。

## 逐项裁决

### F-001 · 中：确认参数语义缺口，静态证据

**证据与反证。** [task_arguments.py:75](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_arguments.py#L75)允许evidence cursor/limit；[interfaces.py:246](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/interfaces.py#L246)将trace参数白名单设空；[service.py:193](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/server/service.py#L193)调用默认200条的[store.py:1562](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/store.py#L1562)。

**影响与最小处置。** 当客户端传cursor/limit或任务超过200事件时，会反复得到默认窗口而非预期分页；原design已知无cursor，但可补“接受后忽略”。实现分页或显式拒绝不支持参数，写入兼容/负控矩阵。早期事件仍在库中，本报告未行为复现。

### F-002 · 现有代码缺口确认；撤回高等级设计错误

**证据与反证。** [observer.py:67](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/observer.py#L67)仅parent/watchdog durable，[inbox.py:22](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/inbox.py#L22)为question入队；[design.md:29](https://github.com/Aias00/agent-task-orchestrator/blob/c4f055eadd6bde3ed2a97dc716798c053aeb3275/docs/cowagent-reference/design.md#L29)已经要求扩展当前直接发送的kind。

**影响与最小处置。** 补completion/failure/question逐kind清单和原目标守卫，不将此重复归为方案遗漏。发送后崩溃保留unknown，迟回只结算同一attempt。

### F-003 · 撤回双围栏归因；保留存储取舍

**证据与反证。** [store.py:1514](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/store.py#L1514) begin清claim token；[design.md:32](https://github.com/Aias00/agent-task-orchestrator/blob/c4f055eadd6bde3ed2a97dc716798c053aeb3275/docs/cowagent-reference/design.md#L32)拟议同事务notice_send_intent保存token/target摘要为结果CAS服务，原文已复用Store/Observer。

**影响与最小处置。** 附属事件或可空列均需同事务绑定原notice；选择较小表示但不能删掉attempt、target和结果CAS证据。该元数据不成为第二发送权威。

### F-004 · 撤回父回执分页未披露的判断

**证据与反证。** [design.md:15](https://github.com/Aias00/agent-task-orchestrator/blob/c4f055eadd6bde3ed2a97dc716798c053aeb3275/docs/cowagent-reference/design.md#L15)、:21明确保留父capture/read_receipts/acknowledge及cursor；[collaboration.py:101](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/collaboration.py#L101)已实现。

**影响与最小处置。** 可用现状表区分父receipt与standalone trace，未发现必须重建父分页的设计要求。

### F-005 · 撤回首包全链实施归因

**证据与反证。** [design.md:45](https://github.com/Aias00/agent-task-orchestrator/blob/c4f055eadd6bde3ed2a97dc716798c053aeb3275/docs/cowagent-reference/design.md#L45)默认候选/读取，[acceptance.md:22](https://github.com/Aias00/agent-task-orchestrator/blob/c4f055eadd6bde3ed2a97dc716798c053aeb3275/docs/cowagent-reference/acceptance.md#L22)先候选与人工流程再独立应用试点。当前reviewer=null仅是本审查配置。

**影响与最小处置。** 保留后续应用/CAS验收设计，不因本任务未配置reviewer删除未来评估门；首包无权自动启动模型或写skill。

## 覆盖与建议矩阵

表中明确写明抽样或未重审的部分，不以存在链接代替完整调用链验证。ATO 自有契约没有上游等价项时，不强行构造双侧缺陷。

| 建议范围 | 双侧证据及覆盖界限 | 处置 |
| --- | --- | --- |
| P0a分页 | [channel.py:1322](https://github.com/zhayujie/CowAgent/blob/817e6dc4701f12dae85c22e2929a7e7026faed1f/channel/web/core/channel.py#L1322)的每连接cursor及:1369的resync_required；[interfaces.py:246](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/interfaces.py#L246)、[store.py:1562](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/store.py#L1562)。 | 借鉴失效显式化；不将SSE会话时限变成ATO任务时限。 |
| P0b通知 | [chat_channel.py:506](https://github.com/zhayujie/CowAgent/blob/817e6dc4701f12dae85c22e2929a7e7026faed1f/channel/chat_channel.py#L506)的发送重试与[observer.py:67](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/observer.py#L67)不是同类送达保证。 | 扩展ATO持久栅栏；不以外部retry次数证明exactly-once。 |
| P1来源/候选/活动 | [StepWriter](https://github.com/zhayujie/CowAgent/blob/817e6dc4701f12dae85c22e2929a7e7026faed1f/agent/protocol/step_writer.py#L19) 按消息身份记录，[evolution允许工具](https://github.com/zhayujie/CowAgent/blob/817e6dc4701f12dae85c22e2929a7e7026faed1f/agent/evolution/executor.py#L39) 允许读写已批准制品；这些不等于ATO验收授权。[design.md:45](https://github.com/Aias00/agent-task-orchestrator/blob/c4f055eadd6bde3ed2a97dc716798c053aeb3275/docs/cowagent-reference/design.md#L45)、[task_material.py:21](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_material.py#L21)、[runtime_handoff.py:23](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_handoff.py#L23)。 | 保留原分期；CowAgent演进/插件全链未独立重审，不据此批准运行或移植。 |
| P2 | [acceptance.md](https://github.com/Aias00/agent-task-orchestrator/blob/c4f055eadd6bde3ed2a97dc716798c053aeb3275/docs/cowagent-reference/acceptance.md)。 | 周期触发和证据复用按原计划后置，不新增常驻调度/记忆系统。 |

## 后续验证与限制

后续隔离验收：250条事件下带/不带cursor、limit的明确响应，旧页重读与过期游标；父收据保持原行为；每种通知begin/send/receipt故障点；候选只读不得触发模型或应用。

上述为未来实现的验收方案，本轮未执行行为测试、构建、模型调用或真实服务探测。已检查的固定源码不能证明当前安装版本；未核对完整第三方仓库、全部许可证/依赖或所有跨节点失败时序。后续如扩展引用范围，应补该范围的独立证据。

实施继续保留冻结 spec、授权、独立宿主检查、review/human accept、STOP/PID 身份和 unknown 对账。Observer 周期采样不引入执行时限；可选观测不取得调度或验收权威。

修订只修改本报告，原设计保持原样。报告的内容修订、后续实施授权和 ATO 人工 accept 是不同动作；本轮不代用户记录人工接受，也不把初稿的自动检查回执当作本版重新验收。
