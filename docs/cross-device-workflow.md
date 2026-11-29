# 跨设备 workflow 设计

**Historical record.** The separate workflow commands, routes, tools and IDs shown here have been retired. Use the [current parent task contract](parent-child-tasks.md). Results below apply to the revisions recorded here.

本任务基线 ccb4ab9。共享权威为 PostgreSQL；每台节点的 SQLite 仅保存执行、一次启动门和本机镜像，不参与跨机锁。原本机 workflow、集群单任务继续独立工作。网络仅依赖配置的认证 HTTP(S) 节点协议，不依赖 Tailscale。

## 冻结与执行

集群规范版本 1 在原 DAG 上增加每个节点的 `node_id`，以及必填的 `integration_node_id`、`final_node_id`。只有白名单 alias 和完整初始 commit；所有选中节点预先具有该 base。父子、最终验收和审阅统一使用 Observer 执行策略，可以省略超时字段。规范冻结实际节点绑定、能力、父子授权和输入；运行中不重新选机、不回落本机。最终生成阶段禁用，仅执行父检查、guardrails、review 和独立 human 回执。

共享 workflow 行保存冻结规范、DAG 状态、STOP epoch、lease owner/fence。节点容量槽与 DAG 状态同一事务保存，和旧单任务共用节点行锁；unknown、失效清理和重建保留容量。最终阶段保守同时预留集成及验收节点。控制意图及幂等回执在 PostgreSQL；STOP 先落意图。普通恢复沿原任务/run 对账，显式重建撤销后代验收并使用新 generation。多主控通过数据库时间租约与 fencing 工作，节点每次副作用重新查共享权威；本机任务锁串行化已准入效果和后续 STOP。

## 精确输入

已独立验收的快照提交保留祖先；受限 Git bundle 携带 initial base 之后的完整 commit/tree/blob closure，以 base 为唯一允许 prerequisite。传输分块校验大小/hash，绑定 workflow/spec、节点/task/run/generation、product、input manifest。目标只接受共享依赖表中已经通过且仍相同的源，先在独立 bare quarantine 导入、fsck 和核对 commit/tree/parents/base ancestry，再原子发布专用 ref。不接受 URL/任意路径，不用拼 patch 替代 DAG ancestry。

下游在自己的独立输入工作树合并。最终在显式集成节点合并全部必需产物，必要时将集成 bundle 送到最终验收节点。冲突保留工作树，resolve 必须包含冲突两边和父 base。最终 diff 从父初始 base 开始，最终 tree 必须等于集成输入 tree。

## 边界

外部 provider/OS 与 PostgreSQL 无法原子提交；一次启动标记使重复 RPC 只能对账同一 run。未知执行不自动重放，不因 lease 失效释放槽。数据库/网络断开时新派发关闭；已准入 worker 可继续；远端 STOP 等待恢复可达性。无自动节点迁移、GC、生产迁移、节点注册、provider 资格验证。DB 服务账号和节点 OS 管理员属于可信基础设施。

本轮只实现与静态审查。测试源码、部署步骤、实际实现边界及待运行命令以 cross-device-workflow-implementation.md 为准，不把静态解析当行为验收。

执行节点的 Observer 样本、节点心跳与通信故障分开记录。 [Observer 执行策略](observer-execution-policy.md)
