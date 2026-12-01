# PentAGI 参考设计审查报告（修订版）

修订日期：2026-11-29。Cursor 独立初稿，主控依据固定源码与原设计反证修订；本版不冒称 Cursor 再审。任务 `task-8b9fd56e6f984643ab5921ac0322b2d3`。

设计基线：`bb75b94776f854eaebedea49878176ce30f974c7`；ATO 源码：`a56573469b3941c542b9c48fa59f6cf5e97a74ec`；参考源码：`cffed9485aa1cca70762cd08a57ac62a80406258`。

本版替代初稿结论。保留 F 编号以追溯更正；[修订前报告](https://github.com/Aias00/agent-task-orchestrator/blob/0dfc25179b9a3f173ae92b04657b3d91eae9f77e/docs/reference-reviews/pentagi-cursor-review.md) 可按 Git 历史核对（本地提交尚未推送时，在任务分支历史读取）。

## 当前结论

保留原设计的证据关联和受限观测方向。主要可细化点是回调通道兼容与基线措辞；原文已经要求协议核对、分阶段写入和资源按需启用，没有确认中高等级设计缺陷。

下列“现有代码缺口”与“原设计错误”分别评价；严重度仅针对保留的具体问题。撤回项不计入缺陷数量。所有结论为静态审查，不代表运行效果或部署验收。

## 逐项裁决

### F-001 · 低风险分析时点措辞

**证据与反证。** 主文档描述分析时worktree HEAD为a565734；文档交付后HEAD为bb75b94属正常。固定源码链接仍指a565734。

**影响与最小处置。** 写“ATO分析基线”比“本worktree HEAD”更持久；无需让设计自引用最终提交，不将时间差当源码证据错误。

### F-002 · 低风险回调接口细化

**证据与反证。** [base.py:33](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/adapters/base.py#L33)已有on_activity与runtime_event；[runtime_control.py:32](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/runtime_control.py#L32)前者只是无参节流touch。[contracts.md:9](https://github.com/Aias00/agent-task-orchestrator/blob/bb75b94776f854eaebedea49878176ce30f974c7/docs/pentagi-reference/contracts.md#L9)拟新增的是类型化活动。

**影响与最小处置。** 明确复用/包装或新sink的理由、参数兼容及失败隔离。不强制把心跳回调改成同步写库，也不把新增类型化能力说成完全缺少钩子。

### F-003 · 撤回协议前置遗漏

**证据与反证。** [contracts.md:9](https://github.com/Aias00/agent-task-orchestrator/blob/bb75b94776f854eaebedea49878176ce30f974c7/docs/pentagi-reference/contracts.md#L9)已写本机确认、稳定item ID、先核对协议版本、缺信号unsupported；[acceptance.md:38](https://github.com/Aias00/agent-task-orchestrator/blob/bb75b94776f854eaebedea49878176ce30f974c7/docs/pentagi-reference/acceptance.md#L38)包B要求单独授权协议验收。[codex_app_server.py:107](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/adapters/codex_app_server.py#L107)仅有当前受限解析。

**影响与最小处置。** 保留白名单及默认降级；新tool观测仍待实现，原文未承诺当前已完整支持。

### F-004 · 撤回读写分层遗漏

**证据与反证。** [acceptance.md:9](https://github.com/Aias00/agent-task-orchestrator/blob/bb75b94776f854eaebedea49878176ce30f974c7/docs/pentagi-reference/acceptance.md#L9)先只读再显式迁移，:37–38分A/B；[contracts.md:17](https://github.com/Aias00/agent-task-orchestrator/blob/bb75b94776f854eaebedea49878176ce30f974c7/docs/pentagi-reference/contracts.md#L17)允许只读先交付、写入另启。

**影响与最小处置。** 可加交叉链接，不能把可共存的两阶段要求列为矛盾。新kind不自动意味着任意schema兼容，需核对旧读者。

### F-005 · 撤回立即构建容器状态机的归因

**证据与反证。** [contracts.md:45](https://github.com/Aias00/agent-task-orchestrator/blob/bb75b94776f854eaebedea49878176ce30f974c7/docs/pentagi-reference/contracts.md#L45)后按需讨论外部资源并允许仅进程回执；[acceptance.md:40](https://github.com/Aias00/agent-task-orchestrator/blob/bb75b94776f854eaebedea49878176ce30f974c7/docs/pentagi-reference/acceptance.md#L40)包D是按实际需求，资源管理者另包。

**影响与最小处置。** 保持进程/PID及已有sandbox优先，无可证明外部资源身份时不实现容器态或部署新服务。

## 覆盖与建议矩阵

表中明确写明抽样或未重审的部分，不以存在链接代替完整调用链验证。ATO 自有契约没有上游等价项时，不强行构造双侧缺陷。

| 建议范围 | 双侧证据及覆盖界限 | 处置 |
| --- | --- | --- |
| P0关联与P1监督 | [performer.go:323](https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/providers/performer.go#L323)可因重复工具硬中止；[watchdog.py:249](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/watchdog.py#L249)、[codex_app_server.py:107](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/adapters/codex_app_server.py#L107)是ATO观测边界。 | 只吸收结构化证据；禁止引入按工具计数自动中止。 |
| P1资源回执 | [NewDockerClient](https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/docker/client.go#L133) 使用环境daemon并区分worker socket配置；这不证明隔离强度。[executor.go:282](https://github.com/vxcontrol/pentagi/blob/cffed9485aa1cca70762cd08a57ac62a80406258/backend/pkg/tools/executor.go#L282)显示工具执行入口；[process.py:197](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/process.py#L197)沿PID身份清理。 | 执行边界不同，资源按需；Docker隔离、外部资源全生命周期未运行验证。 |
| P2经验及适用性 | [contracts.md:61](https://github.com/Aias00/agent-task-orchestrator/blob/bb75b94776f854eaebedea49878176ce30f974c7/docs/pentagi-reference/contracts.md#L61)后与[evidence.py:25](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/evidence.py#L25)。 | 先诊断和引用，保留独立门禁；不复制Graphiti/向量库或自动缓存passed。 |

## 后续验证与限制

后续隔离验收：A只读零写入扩张；B固定协议白名单、无稳定ID时unsupported；可选事件失败不阻塞STOP；无受管外部资源时只显示原进程回执；部署版本与源码基线分开。

上述为未来实现的验收方案，本轮未执行行为测试、构建、模型调用或真实服务探测。已检查的固定源码不能证明当前安装版本；未核对完整第三方仓库、全部许可证/依赖或所有跨节点失败时序。后续如扩展引用范围，应补该范围的独立证据。

实施继续保留冻结 spec、授权、独立宿主检查、review/human accept、STOP/PID 身份和 unknown 对账。Observer 周期采样不引入执行时限；可选观测不取得调度或验收权威。

修订只修改本报告，原设计保持原样。报告的内容修订、后续实施授权和 ATO 人工 accept 是不同动作；本轮不代用户记录人工接受，也不把初稿的自动检查回执当作本版重新验收。

## 补充更正

删除初稿指向不存在F-007的交叉引用。PentAGI固定clone可读，worker未用本地tree只是其取证方式，不能当本机不存在源码的事实。
