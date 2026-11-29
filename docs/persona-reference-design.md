# Persona 对 ATO 的能力完善参考设计

**优先做统一待办和送达回执，其次做跨设备状态解释。** 主控应能从一个入口找到获授权的任务问题、人工验收和需要人工调和的异常，并在两台设备上看到同一个待办及最新可执行动作。复用 ATO 的问题记录、DAG 回执、通知队列和运行证据。Persona 的交互发生实例、离线恢复后重新确认目标、能力按操作声明这三点最值得借鉴。

| 优先级 | 建议 | 交付价值 |
| --- | --- | --- |
| P0 | 统一待办投影、同一问题的答复回执、通知去重与重启对账 | 手机和桌面能回到同一问题，主控能解释待答、已记录、已呈现、未确认和已验收 |
| P1 | 在现有状态解释补齐来源、身份、代次、读写能力与已知时间 | 看见同一 ATO Task 时，能分辨同一执行、同一原生会话、历史记录和下一轮接续 |
| P2 | 在任务材料和交接补齐外部来源与覆盖证据，按需引入受审的知识变更候选 | 原目标可追溯，复用经验有明确适用条件，旧证据能被正确判为失效 |
| 延后或拒绝 | 全端客户端、终端远控、跨引擎切换、Persona 接入、统一 runtime 计划/权限审批代理、连接器市场和新记忆库 | 维持现有编排与独立验收边界。计划批准、原生中断、实时输入只在具体提供者具备可核验接口时另行评估 |

**阅读导航** · [Persona 源码调用链与许可证](persona-reference/source-analysis.md) · [ATO 对照与增量契约](persona-reference/ato-design.md) · [实施、迁移及验收](persona-reference/delivery.md)

## 基线与证据等级

只读核对两边 Git HEAD。Persona 为 `76a2a9c10f11a2c81771babd1d43e143b570ab50`，ATO 为 `a56573469b3941c542b9c48fa59f6cf5e97a74ec`。ATO 基线同时包含 `b63f888` 运行可靠性、`141d52d` Observer 执行策略、`a23eec4` 协作能力和当前提交的单回环 HTTP 端口。源码基线与已安装、正在响应和正在执行的版本分别取证，本轮仅核对源码。行号和符号均指固定提交。 [Persona 基线](https://github.com/nwverse/persona/tree/76a2a9c10f11a2c81771babd1d43e143b570ab50) · [ATO 基线](https://github.com/Aias00/agent-task-orchestrator/commit/a56573469b3941c542b9c48fa59f6cf5e97a74ec)

- **源码事实**指固定版本中可追到的控制流、状态和存储。**参考推断**指由这些机制推得的适用边界或可能的失败窗口。**建议**指 ATO 后续契约，接口均为提案。**作者说明**指 README、项目文档、示例或已有自述测量。**未验证**包括真实 provider、设备、网络和上线行为。
- Persona 的公开 README 用虚构数据演示多端和审批，并明示能力随引擎和 runtime 变化。`engines.md` 有作者特定机器的测量，同时保留早期单引擎描述。引擎集合与新会话默认值以源码为准，本轮未复测作者数字。 [Persona README](https://github.com/nwverse/persona/blob/76a2a9c10f11a2c81771babd1d43e143b570ab50/README.md) · [引擎说明](https://github.com/nwverse/persona/blob/76a2a9c10f11a2c81771babd1d43e143b570ab50/docs/integrations/engines.md) · [引擎设置](https://github.com/nwverse/persona/blob/76a2a9c10f11a2c81771babd1d43e143b570ab50/server/internal/devices/engine.go#L141-L223)
- 本轮仅交付分析、设计和未来验收矩阵。未执行参考项目、行为测试、benchmark、真实 provider 探测、部署或运行服务版本核验。既有用户通知偏好只用于定义未来默认设置，现场事实以当次版本、宿主和回执为准。

## 设计约束

1. ATO Task、Run、原生 session、设备 principal、节点身份、消息递送是不同对象。原生内部子 agent 只作为父 Run 的观测实体。DAG 定义、冻结 placement 及依赖产物授权由现有引擎掌握。
2. 保留冻结目标、scope、授权、spec SHA、验收、产品及历史证据。模型输出、PID 活着、观察心跳、工具结果、原生终态、宿主检查、review 和 human accept 各有独立凭证。任何投影都不能推进验收。
3. `unknown` 保持原 Run、原 reservation 和停止/调和栅栏。STOP 继续使用现有 PID 出生身份、lease、epoch 和 generation 验证，恢复需可归属证据。Observer 只定期观测。连接、控制往返、锁及 STOP 清理仍使用各自的短边界。
4. 主控和通知桥可读、可呈现、可转交原请求引用。模型文本、队列唤醒、外部渠道转发、设备 ACK 均不产生真人权限。答复走可信的人类入口，手工验收仍绑定产品、Run 及适用的 generation 与输入。
5. 首版沿用独立的本机/集群权威和现有安全出口。一个回环 HTTP 端口只聚合路径。保持原有 bearer、Host、Origin、repo/principal 检查及独立服务身份。 [ATO 架构](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/architecture.md) · [Observer 策略](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/observer-execution-policy.md) · [回环端口](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/colocated-http.md)
