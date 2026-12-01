# Raven 参考设计审查报告（修订版）

修订日期：2026-11-29。Cursor 独立初稿，主控依据固定源码与原设计反证修订；本版不冒称 Cursor 再审。任务 `task-ed9d1265c65f47c78795f369b5288efe`。

设计基线：`06cd326d6d812597689a616a31a8cb80d07f5d73`；ATO 源码：`d5f8b8f21072a46405f7778ddc0be8b6d7431cb7`；参考源码：`8a8c36db19b56fc4bfb2f77f90d50736db5e6148`。

本版替代初稿结论。保留 F 编号以追溯更正；[修订前报告](https://github.com/Aias00/agent-task-orchestrator/blob/662fc26ed74706f3d51c4521626f27d93dc76580/docs/reference-reviews/raven-cursor-review.md) 可按 Git 历史核对（本地提交尚未推送时，在任务分支历史读取）。

## 当前结论

保留有界运行证据关联、跨轮交接和人工经验评估方向。撤回“没有 request callback”的高等级意见；保留首轮适用范围、接口接线和 trace/timeline 分工的文档细化建议。

下列“现有代码缺口”与“原设计错误”分别评价；严重度仅针对保留的具体问题。撤回项不计入缺陷数量。所有结论为静态审查，不代表运行效果或部署验收。

## 逐项裁决

### F-001 · 撤回能力缺失归因；低风险范围澄清

**证据与反证。** [ato-design.md:5](https://github.com/Aias00/agent-task-orchestrator/blob/06cd326d6d812597689a616a31a8cb80d07f5d73/docs/raven-reference/ato-design.md#L5) 将外部记忆归其 owner；P2 明确人工通过已有 Basic Memory/skill CAS。ATO 源码无 BM 客户端不证明用户的外部工具不存在。

**影响与最小处置。** 矩阵加“宿主侧外部工具”即可。源码能力、操作者工具和未来自动化分列；不把已配置的共享工具改称仅未来目标。外部 CAS 的部署可靠性仍未在本报告验证。

### F-002 · 低风险契约澄清

**证据与反证。** [task_arguments.py:40](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/task_arguments.py#L40) 的 trace 是有界事件列表；[ato-design.md:9](https://github.com/Aias00/agent-task-orchestrator/blob/06cd326d6d812597689a616a31a8cb80d07f5d73/docs/raven-reference/ato-design.md#L9) 的 timeline 是 run 范围、有稳定页水位及跨证据引用的拟议聚合。

**影响与最小处置。** 实施前列字段差异并决定扩展 trace 或新增 section。保留旧 trace 兼容即可，不因名称相近强制弃用；新入口统一走 evidence_operation。

### F-003 · 撤回高等级事实错误；保留回调命名细化

**证据与反证。** [base.py:33](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/adapters/base.py#L33) 已有 runtime_event；[executor.py:493](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L493) 注入 Delivery.event；[codex_app_server.py:318](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/adapters/codex_app_server.py#L318) 转发；[runtime_live.py:100](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_live.py#L100) 在事务内校验并持久化。初稿仅看 on_activity，漏了此链。

**影响与最小处置。** 精确说明新增可选活动如何包装现有回调，区分控制事件与非权威观测。on_activity 维持节拍；新观测写失败不得阻塞 terminal/STOP。原文同事务要求针对可选记录的查重/配额/追加，不是将其与 dispatch 合并为一个事务。

### F-004 · 低风险首轮语义补充

**证据与反证。** [executor.py:481](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L481) 仅 resume 或 turn>1 build handoff。[ato-design.md:52](https://github.com/Aias00/agent-task-orchestrator/blob/06cd326d6d812597689a616a31a8cb80d07f5d73/docs/raven-reference/ato-design.md#L52) 场景为跨轮交接，未声称 initial 首轮已经有 envelope。

**影响与最小处置。** 明确 initial 首轮 not_applicable，或将首轮只读投影列为新增范围；不要把 turn、attempt 与 run.kind 混为一谈。首轮有合同不代表已经渲染完整 checks argv。

### F-005 · 低风险实施清单补充

**证据与反证。** [ato-design.md:56](https://github.com/Aias00/agent-task-orchestrator/blob/06cd326d6d812597689a616a31a8cb80d07f5d73/docs/raven-reference/ato-design.md#L56) 明说 handoff 为建议 section，亦可在 execution 下。[task_arguments.py:75](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/task_arguments.py#L75) 和 [interfaces.py:246](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/workflows/interfaces.py#L246) 是现有枚举/分派。

**影响与最小处置。** 选择独立 section 时列 schema、local、cluster 接线及旧节点降级；若扩展 execution，按该契约实现，不强制新增接口。

## 覆盖与建议矩阵

表中明确写明抽样或未重审的部分，不以存在链接代替完整调用链验证。ATO 自有契约没有上游等价项时，不强行构造双侧缺陷。

| 建议范围 | 双侧证据及覆盖界限 | 处置 |
| --- | --- | --- |
| P0 运行观测 | [build_span](https://github.com/EverMind-AI/Raven/blob/8a8c36db19b56fc4bfb2f77f90d50736db5e6148/raven/tracing/spans.py#L66) 有trace/span/parent身份，attempt分组另存；[dag_runner.py:166](https://github.com/EverMind-AI/Raven/blob/8a8c36db19b56fc4bfb2f77f90d50736db5e6148/raven/agent/subagent/dag_runner.py#L166) 的 stall watcher 仅通知、不 fail 节点；[runtime_live.py:100](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_live.py#L100) 与 [watchdog.py:249](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/watchdog.py#L249) 为 ATO 原生证据/观察边界。 | 保留只读关联；quiet不变成失败或自动换节点。完整 Raven tracing 管线未重审。 |
| P1 交接 | [CompactingHistoryBuilder.build](https://github.com/EverMind-AI/Raven/blob/8a8c36db19b56fc4bfb2f77f90d50736db5e6148/raven/context_engine/history/compacting/runtime.py#L276) 以session revision载入状态、计算预算与受保护消息；[runtime_handoff.py:23](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/runtime_handoff.py#L23)、[task_material.py:131](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/task_material.py#L131) 与 [ato-design.md:52](https://github.com/Aias00/agent-task-orchestrator/blob/06cd326d6d812597689a616a31a8cb80d07f5d73/docs/raven-reference/ato-design.md#L52)；Raven 上下文机制见 [raven-source.md](https://github.com/Aias00/agent-task-orchestrator/blob/06cd326d6d812597689a616a31a8cb80d07f5d73/docs/raven-reference/raven-source.md) 的固定链。 | 保留 fresh run、完整合同与覆盖；外侧压缩效果未独立验证，不以此证明恢复正确性。 |
| P2 候选及延期 | [ato-design.md:72](https://github.com/Aias00/agent-task-orchestrator/blob/06cd326d6d812597689a616a31a8cb80d07f5d73/docs/raven-reference/ato-design.md#L72) 将评估与应用分离；[LICENSE](https://github.com/EverMind-AI/Raven/blob/8a8c36db19b56fc4bfb2f77f90d50736db5e6148/LICENSE)。 | 不迁入生产 Evolver；Curator全链/供应商效果未验证，应用仍为独立授权动作。 |

## 后续验证与限制

后续隔离验收：initial/resume/turn2交接区别；新观测失败不阻塞STOP/结算；trace与timeline绑定一致；旧节点unsupported、迟到旧run仅历史；有界分页和缺口不产生执行效果。

上述为未来实现的验收方案，本轮未执行行为测试、构建、模型调用或真实服务探测。已检查的固定源码不能证明当前安装版本；未核对完整第三方仓库、全部许可证/依赖或所有跨节点失败时序。后续如扩展引用范围，应补该范围的独立证据。

实施继续保留冻结 spec、授权、独立宿主检查、review/human accept、STOP/PID 身份和 unknown 对账。Observer 周期采样不引入执行时限；可选观测不取得调度或验收权威。

修订只修改本报告，原设计保持原样。报告的内容修订、后续实施授权和 ATO 人工 accept 是不同动作；本轮不代用户记录人工接受，也不把初稿的自动检查回执当作本版重新验收。

## 补充更正

修正初稿版本范围：d5f8b8f 到 f1f74fc 的 ato/ 实际有6文件、220增24删，包含两个Codex适配器及CLI/cluster/server入口，并非仅 app_server。固定Raven稀疏clone可读取；初稿未使用clone不等于本机没有。
