# 单控制面接单与存储（P1）

[已确认的分阶段设计](single-control-plane.md)把执行地点放在任务归属中。P1 的接入点是 [cluster.Service](../../internal/controlplane/cluster/service.go)。宿主按部署选择一个 `ports.ControllerAuthority` 实例，同时提供普通任务和工作流事务。节点身份由集群、节点、实例三元组确定，授权主体、调度租约持有者和执行实例各有独立字段。控制库不可用时，接单直接返回存储错误。

## 接单与回读

| 业务动作 | 生产接口 | SQLite Controller | PostgreSQL Store |
| --- | --- | --- | --- |
| 提交与查重 | `Service.Submit`、`Service.SubmitLocal` → `FindClusterRequest`、`AdmitCommand` | `receipts`、`tasks`、`commands` | `requests`、`tasks`、`commands` |
| 分配与回执 | `ClaimTask`、`FenceTask`、`SettleCommand`、`CommandHistory`、`ClusterTask` | 任务行租约和版本、命令正文及状态、任务文档中的快照 | 任务行租约和版本、命令结果、任务快照 |
| 工作流及归属 | `FindParentRequest`、`CreateParent`、`ResolveMember`、`Parent` | `workflows`、`workflow_tasks` | `workflows`、`workflow_tasks` |
| 工作流控制 | `EnqueueParentControl`、`ParentCommandHistory`、`SettleParentCommand` | `workflow_commands`、`receipts` | `workflow_commands`、`requests` |

PostgreSQL 表均位于 `ato_cluster`。两种库复用原有表、索引和版本。本阶段没有 DDL、回填或数据复制。普通任务的创建、容量预留、首次命令和回执一起提交。工作流在一次事务内写入父记录和成员索引，父记录保存创建请求键和摘要。子任务与最终任务通过成员索引回到父图。节点日志按命令记录执行效果，重启后控制端仍按原业务 ID 读取控制库。

同一主体、操作和请求键命中后比较请求摘要。普通任务与工作流共用提交键空间，跨类型冲突在节点校验前返回，写事务内仍检查并发竞争。远程请求沿用旧摘要。本机将已登记的仓库、节点、仓库键、前台标志和可选规格目录纳入请求绑定。可移动引用在首次提交时冻结，重试直接回读原任务和命令。

本机接单在查找历史回执前核对控制库登记的集群、节点和实例。新请求摘要包含集群和实例，重试可在节点离线时从控制库取回回执。父图接单在同一事务中校验所有执行位置的冻结实例、仓库根和仓库键，校验通过后才写入父图和成员索引。PostgreSQL 托管仓库的所有者和远端地址属于登记元数据，接单时按当前授权核验。父图外层沿用仓库别名，最终任务和子任务各自用执行节点的冻结路径回读检查清单。

PostgreSQL 的 `tasks.owner_id` 保存租约持有者。独立任务的提交人从最早的 `submit` 命令读取，与 SQLite 任务文档中的 `Task.Owner` 对齐。缺少历史提交证据时保留空值。父任务沿用工作流的 `owner`。读取既有冻结文档继续使用 `record.Frozen` 和父图解码器，兼容历史序列化字节摘要与规范化摘要。旧行的节点绑定、任务 ID 和运行关联继续由原读取器解释。

两种库均在事务内先校验租约持有者、代次和有效期，再由 `record.CheckSettlement` 核对命令归属、主体、类型、版本、摘要及派发许可。首次启动受排空和停止状态约束。已登记的未知效果可以继续对账。终态回执重放只比对结果，相同则成功返回，冲突则报错。后续状态观察走独立的快照结算，旧回执携带的快照不能回退新证据。

STOP 替代尚未派发的执行和恢复命令。效果未知的命令保留原身份，调度器用新租约核对节点日志，启动操作仍需通过当前控制版本和输入校验。已确认完成并释放容量的运行直接回执 STOP。完成与停止竞争时，控制端按已验证的执行快照和最新输入版本决定能否继续验收。通信回包丢失后，控制端保留完成和停止证据，允许重新领取需要核对的任务。确认未启动且没有既往运行时，最近的失败回执使任务保持 `blocked`，快照记录 `LAUNCH_FAILED`，显式恢复仍需通过工作树和空闲证据校验。

## 本机字段和接线边界

可信 CLI 宿主向 `SubmitLocal` 提供已登记的进程内节点、映射后的控制端主体和请求键。本机目录须精确匹配已登记的仓库根，别名、预期仓库、节点实例、运行声明及仓库授权仍受检查。网络入口继续只接收仓库别名和明确的节点放置。显式跨节点图经 `Submit` 校验每个站点的权限。本机隐式图将所有子任务、集成和最终执行固定到给定节点，再用同一图装配器保存仓库与能力绑定。

- 本机 Git 任务沿用本机规格规范化，保留隔离工作树选项、保护路径、共享环境链接、审阅配置、验证范围和冻结的 `check_files`。委托节点仍拒绝本机专用检查。控制库保存原始与冻结规格，路径解析和 Git 读取留在本机。
- `ExpectedRepository` 和预期节点实例用于接单校验。`Foreground` 参与普通任务请求摘要，等待进程和终端输出由后续调用方负责。当前接口返回接单回执。
- 无仓库文本工作区涉及宿主分配的目录、空基线和初始材料。`After` 涉及前序任务终态及自动接续，`RetryFrom` 涉及原运行、提交和替代关系。P1 新入口只处理已登记仓库，缺少这些前置能力时显式报错。后续接线需要保留这些语义和原有授权。现有 CLI 默认入口、历史本机数据和节点运行接线留给后续阶段。

## 验证

在隔离宿主运行以下命令。测试每次使用私有 Git 仓库、回环 RPC、临时 SQLite 和经显式开关启用的临时 PostgreSQL。测试通过真实接单服务、控制命令及存储读写核对本机和远程归属、请求冲突、受保护检查、重启回读、旧租约、重复回执和成员关系。

```sh
ATO_INTEGRATION_POSTGRES=1 sh scripts/run_go_tests.sh -v -run '^TestSingleControlAuthority$' -- ./internal/testkit/integrationtests
```

核对 `sqlite` 和 `postgres` 两个子测试各自的 PASS 记录。PostgreSQL 需要宿主允许临时实例使用共享内存。P1 验收覆盖接单与状态持久性，节点执行和环境切换按后续阶段验收。
