# Persona 参考设计审查报告（修订版）

修订日期：2026-11-29。Cursor 独立初稿，主控依据固定源码与原设计反证修订；本版不冒称 Cursor 再审。任务 `task-6d8616a579cb45a2adf965676892a767`。

设计基线：`55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f`；ATO 源码：`a56573469b3941c542b9c48fa59f6cf5e97a74ec`；参考源码：`76a2a9c10f11a2c81771babd1d43e143b570ab50`。

本版替代初稿结论。保留 F 编号以追溯更正；[修订前报告](https://github.com/Aias00/agent-task-orchestrator/blob/87d3657a0968b1954331c6427c390e3c43ca1ba9/docs/reference-reviews/persona-cursor-review.md) 可按 Git 历史核对（本地提交尚未推送时，在任务分支历史读取）。

## 当前结论

保留跨任务授权聚合、发生实例答复和通知对账设计。原报告混淆了现状与目标，也未区分单用户operator和远程principal；本次撤回无证据的越权归因。

下列“现有代码缺口”与“原设计错误”分别评价；严重度仅针对保留的具体问题。撤回项不计入缺陷数量。所有结论为静态审查，不代表运行效果或部署验收。

## 逐项裁决

### F-001 · 现有通知缺口确认；撤回高等级设计错误

**证据与反证。** [observer.py:67](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/observer.py#L67) 只有parent/watchdog走durable；[inbox.py:22](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/inbox.py#L22)创建question通知。[ato-design.md:17](https://github.com/Aias00/agent-task-orchestrator/blob/55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f/docs/persona-reference/ato-design.md#L17)已明确现状，:47描述扩展目标。

**影响与最小处置。** question等普通通知的崩溃窗口需要修复，原方案已经覆盖。可增加kind→现状→目标→故障验收矩阵，不能据目标语句声称设计认为当前已实现。

### F-002 · 撤回历史资料不存在的判断；保留可移植性限制

**证据与反证。** [ato-design.md:49](https://github.com/Aias00/agent-task-orchestrator/blob/55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f/docs/persona-reference/ato-design.md#L49) 明确引用的是历史运行记录，不代表当前部署。主控已核对共享笔记中runtime_seal早退、修复b44c3b5及证据来源；这不是本轮运行复现。

**影响与最小处置。** 外部记忆继续标历史/日期/来源，公开交付可附脱敏摘要，不能因资料不在Git删除事实依据。历史故障与当前parent代次校验不是同一代码条件。

### F-003 · 撤回集群聚合被写成已实现的归因

**证据与反证。** [ato-design.md:33](https://github.com/Aias00/agent-task-orchestrator/blob/55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f/docs/persona-reference/ato-design.md#L33) 已提出新增PG版本化索引和同步；[service.py:186](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/cluster/service.py#L186) 当前是任务级读取。

**影响与最小处置。** 可补现有接口/待建聚合表。聚合跨节点的来源、水位、失联和授权仍属包C，不因local先交付而删掉cluster一致性工作。

### F-004 · 撤回未证实的越权发现；保留威胁模型要求

**证据与反证。** [inbox.py:1](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/inbox.py#L1) 声明Single-user；[ato-design.md:15](https://github.com/Aias00/agent-task-orchestrator/blob/55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f/docs/persona-reference/ato-design.md#L15)和:40明确本地受信operator与REST/MCP principal不同，且共享OS用户不是设备级真人证明。

**影响与最小处置。** 只有明确受限主体可越过其权限范围才构成安全缺陷。保留远程分页前鉴权及worker隔离要求；不强制把本地operator当HTTP principal，也不因无principal字段废弃全局本地读取。

### F-005 · 低风险存储取舍；分层已明确

**证据与反证。** [ato-design.md:41](https://github.com/Aias00/agent-task-orchestrator/blob/55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f/docs/persona-reference/ato-design.md#L41) 已区分业务同事务答复凭证和外层Journal；[store.py:1456](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/store.py#L1456)、[request_journal.py:62](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/request_journal.py#L62)分别是业务与传输路径。

**影响与最小处置。** 先映射现有questions字段和transport回执，再确定可空列/附属记录。不能把两个不同作用域的幂等键直接合并，跨库响应丢失从业务凭证恢复。

### F-006 · 低风险字段映射建议

**证据与反证。** [task_material.py:53](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_material.py#L53)已有actor/source/request/revision/hash；[ato-design.md:91](https://github.com/Aias00/agent-task-orchestrator/blob/55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f/docs/persona-reference/ato-design.md#L91)后提出既有材料上的provenance扩展。

**影响与最小处置。** 首期复用已有字段，只补缺失的来源版本/校验见证，缺证据unknown。新增引用不获得原始文档读取或全局记忆写权限。

## 覆盖与建议矩阵

表中明确写明抽样或未重审的部分，不以存在链接代替完整调用链验证。ATO 自有契约没有上游等价项时，不强行构造双侧缺陷。

| 建议范围 | 双侧证据及覆盖界限 | 处置 |
| --- | --- | --- |
| P0发生实例/答复 | [codexask.go:764](https://github.com/nwverse/persona/blob/76a2a9c10f11a2c81771babd1d43e143b570ab50/server/internal/node/codexask.go#L764) 用id+createdAt核对发生实例；[store.py:1456](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/store.py#L1456)为ATO现有答复幂等。 | 保留版本绑定；参考原生终端输入不替代ATO answer/accept/resume权限。 |
| P0聚合/通知 | [eventlog.go:150](https://github.com/nwverse/persona/blob/76a2a9c10f11a2c81771babd1d43e143b570ab50/server/internal/hub/eventlog.go#L150) 对失效续流回快照；[observer.py:67](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/observer.py#L67)和[collaboration.py:101](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/workflows/collaboration.py#L101)分别是通知与父回执。 | 保留独立状态；不以呈现/ACK证明真人同意。Hub全端推送未运行验证。 |
| P1/P2 | [runtimeFor](https://github.com/nwverse/persona/blob/76a2a9c10f11a2c81771babd1d43e143b570ab50/server/internal/node/runtimes_calls.go#L47) 区分runtime归属、away读取与claim拒绝；[ato-design.md](https://github.com/Aias00/agent-task-orchestrator/blob/55c69281d5f9980d5c1ee0376bbdfaf6d6294e9f/docs/persona-reference/ato-design.md)中的能力/来源契约，[task_status.py:44](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_status.py#L44)及[task_material.py:53](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/ato/task_material.py#L53)。 | 按现有接口扩展；Persona KB/连接器全链仅沿原分析对照，未作为新增确认事实。 |

## 后续验证与限制

后续隔离验收：逐kind发送崩溃不重发；同occurrence竞答与迟到旧卡拒绝；远程受限principal分页前过滤；本地operator不宣称设备级人证；集群queued与节点recorded分开，读取不自动resume。

上述为未来实现的验收方案，本轮未执行行为测试、构建、模型调用或真实服务探测。已检查的固定源码不能证明当前安装版本；未核对完整第三方仓库、全部许可证/依赖或所有跨节点失败时序。后续如扩展引用范围，应补该范围的独立证据。

实施继续保留冻结 spec、授权、独立宿主检查、review/human accept、STOP/PID 身份和 unknown 对账。Observer 周期采样不引入执行时限；可选观测不取得调度或验收权威。

修订只修改本报告，原设计保持原样。报告的内容修订、后续实施授权和 ATO 人工 accept 是不同动作；本轮不代用户记录人工接受，也不把初稿的自动检查回执当作本版重新验收。

## 补充更正

历史来源：memory://shared/projects/agent-task-orchestrator/observer-cross-release-notification-loss-20261126（主控已读，非公开Git制品）；其修复提交b44c3b5仅为历史定位，本轮未复现或部署。
