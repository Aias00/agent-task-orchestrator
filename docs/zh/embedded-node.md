# 本机节点接入与验收（P2a）

空的 ATO_HOME 可以直接执行 `ato run --repo . --spec task.json`。`ato system initialize --confirm` 也会在首次安装时创建 SQLite 控制库并登记唯一的进程内节点 `local`。每次启动从节点日志恢复实例身份，核对控制库和执行账本的部署绑定。初始化在登记后提交首次安装状态。原有本机安装继续使用旧入口，迁移由 P4 处理。 [宿主装配](../../internal/transport/host/embedded.go)

## 数据归属和调用

- 控制库持有接单、请求去重、输入、租约、命令及状态快照。执行账本在建库事务中记录节点实例。即使只剩执行账本，启动和初始化也会识别该部署并拒绝接单，直到恢复原控制库和节点日志。 [执行账本](../../internal/infra/storage/sqlite/schema.go)
- 可信本机入口解析仓库、授权工作区并冻结规格。路径以固定仓库别名登记。远程入口继续拒绝服务器本机路径和规格目录。本机节点使用进程内调用，无需监听器、来源文件或用户另启服务。 [接单](../../internal/controlplane/cluster/local_admission.go)
- 普通接单经 `cluster.Service.SubmitLocal` 进入控制库。前台等待沿用调度器。异步提交由独立子进程调度，在持久启动回执可读时返回。提交 CLI 退出后，调度器继续在原任务的租约下收取执行证据、推进 Git 最终化和回环检查，并在确认空闲后释放预约。同键重放从已有命令、节点日志和执行证据对账。普通 `status` 和 `list` 读取控制库中的结论。 [调度](../../internal/controlplane/cluster/scheduler.go)
- `check_files` 仍按原冻结清单核验。可信进程内节点为受保护检查准备非委派运行身份，控制端放置和命令租约继续绑定节点实例。验证回执关联原任务、运行、产物和清单。 [执行绑定](../../internal/controlplane/cluster/local_runtime.go)

## 隔离复验

使用仓库隔离测试脚本单独运行 `TestSingleControlLocalNode`。测试用私有 HOME、临时 Git 仓库、独立 CLI 进程和离线 Worker 夹具。延迟 Worker 在提交进程退出后才继续，让测试观察控制库自行结算及释放容量。测试覆盖正常检查和受保护检查、篡改拒绝、回环交接、文本输入、Git 最终化、同键重放和隔离库缺失恢复。验收范围为 A1 和 A3 的本机部分。 [行为测试](../../internal/testkit/integrationtests/single_control_local_node_test.go)
