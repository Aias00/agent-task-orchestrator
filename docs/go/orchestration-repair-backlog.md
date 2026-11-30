# Go 编排优化：接口阻塞与受控任务图修订

状态：用户于2026-11-29要求记录，归入Go版本优化清单；本次先用现有主控协调与子树重建推进，未修改Python调度器。
来源：父任务task-33a6fcdc80a258b59ee67cd5d2bcf9af，storage子任务因共享接口遗漏而阻塞。ACP上游本来已有launchId，缺口在bootstrap的Go接口映射；集成修订安排在依赖该存储完成的下游，构成规划死结。

## OGO-01 结构化阻塞

为worker结果增加可选、版本化blocker_details。包含category（contract_gap、missing_dependency、permission、execution_unknown等）、所需接口/证据、代码位置、建议负责子任务、受影响能力。保留原blocker文本与旧reader兼容。
这些是worker提供的诊断建议，不是授权或调度事实。主控必须核对真实源码与证据；不得仅因模型填写provider_error就修改外部工具。

## OGO-02 父任务修复流程

允许经原主体授权的控制操作提出repair proposal：关联阻塞task/run/generation及原产品，声明修复子任务、可改路径、依赖调整和复用产物。
先静态校验无环、权限不扩大、保留验收、容量和平台选择，再提交显式修订。修复应先于被阻塞节点恢复，不能依赖一个必须等待该节点完成的下游集成节点。
修复产物达到其独立门槛后，恢复原逻辑任务ID；新generation绑定新输入/产品，未知执行不得旁路。

## OGO-03 任务图版本和产品失效

持久保存graph_revision、修订者、原因、expected_revision、原图/新图摘要、受影响子树和保留产物引用。用CAS拒绝并发冲突；操作可幂等重放，响应丢失不得重复追加修复任务。
目标、授权、checks/reviewer/human门槛不可静默改写；需要扩大授权时单独请求。已完成结果保留历史，受变更影响的验收失效，不修改旧回执伪造新通过。
调度lease/epoch与STOP围栏必须覆盖图修订，跨库落盘继续走既有intent和reconciliation，不假装原子跨库事务。

## OGO-04 减少无谓返工与可见性

恢复时引用已固定的旧产物，只重做接口适配与受影响检查。每项reuse说明来源commit/product/输入版本和适用性；源文件复用不等于验收证据复用。
父status显示“阻塞原因→负责者→修复任务→等待哪项产物”，区分需要用户授权与主控可协调。无有效处理者的阻塞按既有通知政策告知一次，不刷屏。

## 待验收场景（未运行）

- bootstrap遗漏字段、storage被阻塞、integration在下游：允许合法插入前置修复，无环并保留原验收。
- 同一提案重复请求和响应丢失：同回执，无双修复任务；并发旧graph_revision冲突。
- 修复不得扩张路径/provider/网络权限，不得清除人工验收或unknown。
- STOP与图修订竞态、新旧epoch并存、节点失联：不新派发，不释放未知容量。
- 保留原task身份和历史gen；旧产品及回执不变，新输入必须重新覆盖。
- CLI/API/MCP授权与错误一致；未知字段旧reader保持兼容。
- 单独展示结构化诊断的来源与可信级别，不将模型建议自动应用。

## 本次临时推进

主控已准备接口修订commit 90281a05aac522efaee201e5ddc3f7babec1730f，补ACPLaunchWitness/显式LaunchID/ACK围栏、ReviewSettlementWitness、历史来源字段及returncode诊断键。
原storage未完成源码保全为d34e04b5f0607b9dccd843cb392702b671da786f；它是WIP，不是通过的产物。
采用现有ATO原生resume/input-add更新bootstrap generation并复用core/platform/transport/storage的固定源码，不修改冻结spec或数据库状态来放行。
此优化应在Go版本形成独立设计/实施任务；当前integration交付阶段先纳入docs/go与最终后续清单，不宣称动态DAG修订已实现。
