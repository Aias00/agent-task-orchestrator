# QwenPaw 参考设计审查报告（修订版）

修订日期：2026-11-29。Cursor 独立初稿，主控依据固定源码与原设计反证修订；本版不冒称 Cursor 再审。任务 `task-b269d3ab4f1142a0919749fa346ef07d`。

设计基线：`045cab27160a1eaa21231da5212f06d1d3f43a7d`；ATO 源码：`d5f8b8f21072a46405f7778ddc0be8b6d7431cb7`；参考源码：`0853f0cad2ad76e7b96bb87ec9afe4e2a77e727b`。

本版替代初稿结论。保留 F 编号以追溯更正；[修订前报告](https://github.com/Aias00/agent-task-orchestrator/blob/0b5160ab03353446f8725bf02b9e82ccf4a50e85/docs/reference-reviews/qwenpaw-cursor-review.md) 可按 Git 历史核对（本地提交尚未推送时，在任务分支历史读取）。

## 当前结论

保留 P0 只读投影、P1a 通知修复及 P1b 来源交接方向。通知缺口由静态源码确认，原方案已识别；主要新增价值是精确负控和字段映射，不应把既有缺口重复列为设计错误。

下列“现有代码缺口”与“原设计错误”分别评价；严重度仅针对保留的具体问题。撤回项不计入缺陷数量。所有结论为静态审查，不代表运行效果或部署验收。

## 逐项裁决

### F-001 · 现有代码缺口确认；原方案已覆盖

**证据与反证。** [observer.py:67](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/observer.py#L67) 仅 parent_task_completion/watchdog 走 claim/begin。[ato-design.md:13](https://github.com/Aias00/agent-task-orchestrator/blob/045cab27160a1eaa21231da5212f06d1d3f43a7d/docs/qwenpaw-reference/ato-design.md#L13) 和 §3 已明确普通通知窗口。[shared_response_driver.py:912](https://github.com/agentscope-ai/QwenPaw/blob/0853f0cad2ad76e7b96bb87ec9afe4e2a77e727b/src/qwenpaw/channel_protocol/shared_response_driver.py#L912) 在平台调用前 checkpoint unknown intent。

**影响与最小处置。** 普通 completion/failure/question 在发送后记账前崩溃存在不确定性。P1a 保留既有 origin/target、mute 和问题状态守卫，逐 kind 验收；不扩大通知对象或补发历史。

### F-002 · 现有代码缺口确认；补充中等级验收细节

**证据与反证。** [codex_notify.py:90](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/codex_notify.py#L90) 在退出 0 但无合法回执时返回 True,None；[observer.py:86](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/observer.py#L86) 的普通路径会写 sent。[ato-design.md:46](https://github.com/Aias00/agent-task-orchestrator/blob/045cab27160a1eaa21231da5212f06d1d3f43a7d/docs/qwenpaw-reference/ato-design.md#L46) 已要求缺回执保持 unknown。

**影响与最小处置。** 将 (True,None,空错误) 写为明确负控。无可信回执不得 sent；与发送前 durable intent、匹配目标和结果 CAS 一起收口。仅改 if 无法消除崩溃窗口。未调用真实队列，不推断现场已经发生误报。

### F-003 · 撤回从零重建状态层的归因；低风险澄清

**证据与反证。** [ato-design.md:29](https://github.com/Aias00/agent-task-orchestrator/blob/045cab27160a1eaa21231da5212f06d1d3f43a7d/docs/qwenpaw-reference/ato-design.md#L29) 已写基线有绝大部分证据，最小方案按已有字段只读投影。[executor.py:1078](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L1078) 提供 status；[projections.py:1](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/projections.py#L1) 主要是列表/元数据投影。

**影响与最小处置。** 补已有字段/新增元数据映射，区分 task_status_view 与 projections 的职责。不得新建第二状态权威，也无需把原文已有复用要求再列成遗漏。

### F-004 · 确认缺少结果 CAS；撤回未证明的并发故障

**证据与反证。** [store.py:1492](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/store.py#L1492) 只选 pending/过期 claimed，begin 清 token 写 unknown，update 仅按 ID；[observer.py:185](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/observer.py#L185) 有实例锁。[ato-design.md:46](https://github.com/Aias00/agent-task-orchestrator/blob/045cab27160a1eaa21231da5212f06d1d3f43a7d/docs/qwenpaw-reference/ato-design.md#L46) 已提出 attempt/binding/state CAS。

**影响与最小处置。** 保留 CAS 设计作为升级/多写者防护。正常 claim 不重领 unknown，不能声称该分支已出现迟回覆盖新 claim；并发场景需独立构造证据。

### F-005 · 低风险导航改进

**证据与反证。** [engine.py:118](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/engine.py#L118) 为 _reconcile 包装调用，[engine.py:125](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/engine.py#L125) 为 _reconcile_execution 定义。原链接标签是 Engine。

**影响与最小处置。** 指向定义更直接，但原链接未失效；不列行为缺陷。

### F-006 · 版本说明；不是缺陷

**证据与反证。** 固定 d5f8b8f 到 f1f74fc 的 observer/store/executor/task_material/runtime_live 无差异；其他 adapter/入口存在变更。依据 [observer.py:67](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/observer.py#L67) 的结论限定到固定源码。

**影响与最小处置。** 实施前按实际目标提交复核，不能把静态 main 比较说成服务已部署或通知实测。

## 覆盖与建议矩阵

表中明确写明抽样或未重审的部分，不以存在链接代替完整调用链验证。ATO 自有契约没有上游等价项时，不强行构造双侧缺陷。

| 建议范围 | 双侧证据及覆盖界限 | 处置 |
| --- | --- | --- |
| P0 / P1a 状态与通知 | [shared_response_driver.py:912](https://github.com/agentscope-ai/QwenPaw/blob/0853f0cad2ad76e7b96bb87ec9afe4e2a77e727b/src/qwenpaw/channel_protocol/shared_response_driver.py#L912) 的 intent/checkpoint/perform 与 :1225 的 unknown 归档；[observer.py:67](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/observer.py#L67)、[store.py:1503](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/store.py#L1503)。 | 保留意图/回执分离；不复制 channel manager 或释放 ATO unknown 占用。 |
| P1b 输入与交接 | [steer.py:98](https://github.com/agentscope-ai/QwenPaw/blob/0853f0cad2ad76e7b96bb87ec9afe4e2a77e727b/src/qwenpaw/runtime/steer.py#L98) 是参考注入边界；[task_material.py:131](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/task_material.py#L131)、[runtime_live.py:100](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_live.py#L100) 区分 snapshot/ack/covered。 | 保留来源引用；QwenPaw 上下文处理不证明 ATO 产品覆盖。参考 steer 仅有限链路核对。 |
| P2/P3 与延期 | [ato-design.md:79](https://github.com/Aias00/agent-task-orchestrator/blob/045cab27160a1eaa21231da5212f06d1d3f43a7d/docs/qwenpaw-reference/ato-design.md#L79) 后为能力/经验建议；[LICENSE](https://github.com/agentscope-ai/QwenPaw/blob/0853f0cad2ad76e7b96bb87ec9afe4e2a77e727b/LICENSE)。 | 原框架保留；能力不触发 provider 探测，外部记忆按 owner/CAS，未验证运行效果。 |

## 后续验证与限制

后续隔离验收：各通知 kind 的 claim/send/receipt 崩溃点；exit0无ID及绑错目标不得 sent；unknown不得自动再发；迟回结果必须匹配 attempt/binding；同任务三入口只读字段一致。

上述为未来实现的验收方案，本轮未执行行为测试、构建、模型调用或真实服务探测。已检查的固定源码不能证明当前安装版本；未核对完整第三方仓库、全部许可证/依赖或所有跨节点失败时序。后续如扩展引用范围，应补该范围的独立证据。

实施继续保留冻结 spec、授权、独立宿主检查、review/human accept、STOP/PID 身份和 unknown 对账。Observer 周期采样不引入执行时限；可选观测不取得调度或验收权威。

修订只修改本报告，原设计保持原样。报告的内容修订、后续实施授权和 ATO 人工 accept 是不同动作；本轮不代用户记录人工接受，也不把初稿的自动检查回执当作本版重新验收。
