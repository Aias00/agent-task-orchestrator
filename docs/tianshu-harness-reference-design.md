# Tianshu-harness 源码分析与 ATO 参考设计

优先吸收三件事。第一，把 ATO 已冻结的任务契约完整带到每次已授权的启动、续办和修复，同时让材料来源和覆盖状态可核对。第二，把 Observer 观察到的进程活动、实际变化和验收进展分别显示，避免控制器将输出、静默或断连误判成推进、停机或失败。第三，把产物、验证、审阅和人工验收的证据绑定统一显示，版本或输入变化时标明哪些证据已经失效。

| 优先级 | 取舍 | 预期增量 |
| --- | --- | --- |
| P0 | 完整契约投影，接在现有 spec、`task_material` 和 `runtime_handoff` 上 | 控制者能看到当前 run 按哪份目标、授权和验收启动，哪些补充材料仍待覆盖 |
| P0 | Observer 增加有证据来源的进展解释 | 读操作和长推理可保持安静，真实状态变化可追溯，断连保留不确定性 |
| P1 | 汇总现有交付证据与失效原因，记录已授权执行的版本和环境来源 | 能判断哪些回执与当前产物相关，减少重复派发和过度背书 |
| P2，择机 | 通过 Basic Memory 和 skills 整理复盘候选 | 积累经评估且可撤回的项目经验 |
| 不建议 | 全套 CVM hooks、星域和打分，按静默停机，运行时自行提交或启动测试，跨任务复用通过结果，自管 provider 前缀与原生会话 | 前三项需要内核工具控制权或改变 ATO 权限边界，后两项缺少可证实的绑定或可控的协议接口 |

## 阅读索引

1. [固定源码证据与能力矩阵](tianshu-harness-reference/source-analysis.md)追踪两侧入口、决策、执行、落盘、恢复和交付，核对 README 与 release 的版本语义。
2. [契约、观测与验收证据](tianshu-harness-reference/design.md)给出落点、字段、状态、权威性、幂等、故障边界及经验复用。
3. [实施顺序、兼容性与验收](tianshu-harness-reference/rollout.md)给出依赖图、退出条件、端到端场景、负例和自审覆盖表。

## 基线与证据口径

- 参考源码固定为 Tianshu-harness `2d0b22e0b3554686e1e4131f8bdc568ef768e060`。工作树干净，缺失跟踪文件列表为空，Git 对象连通性检查通过。提交说明为 v3.37.4 stable rev45，`package.json` 为 3.37.4。浅克隆只提供当前树，历史发布契约由固定树内的发布说明与公开发布记录补证。以固定提交和源码行为判定当前机制。 [固定源码树](https://github.com/huiliyi37/Tianshu-harness/tree/2d0b22e0b3554686e1e4131f8bdc568ef768e060) · [package.json](https://github.com/huiliyi37/Tianshu-harness/blob/2d0b22e0b3554686e1e4131f8bdc568ef768e060/package.json#L1-L8)
- ATO 固定为 `d5f8b8f21072a46405f7778ddc0be8b6d7431cb7`。该树包含五项运行可靠性、可选 native Codex app-server 及 `observer_only`。`9ffb100f1f9ed9a80b9b3b5e03991f70bedaeb8d` 不是此基线祖先，交接和宿主验证重叠点列为未来集成前的复核项。运行中服务、节点、adapter 和已安装 skill 的实际版本均待单独核实。 [ATO 基线](https://github.com/Aias00/agent-task-orchestrator/tree/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7) · [独立交接提交](https://github.com/Aias00/agent-task-orchestrator/commit/9ffb100f1f9ed9a80b9b3b5e03991f70bedaeb8d)
- “源码事实”指固定树中可追踪的分支和调用。“发布说明”指作者记录的版本契约。“宣传或作者实测”保留原口径。“设计推断”及“待验证”给出可复核的判断。此交付基于只读源码分析和文档静态检查，未运行任何一侧代码、测试、基准或 provider。实施与行为验证分别等待授权。
- 本轮使用共享工作约定中已确认的测试授权偏好。未来验收表只描述用例，冻结任务里原有验收要求继续作为完成条件。判断是否可执行验证时仍须核对本次明确授权。 [共享工作约定](memory://shared/preferences/working-agreements)
