# Worker 交付与宿主验收

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="../assets/ato-lifecycle-dark.gif">
  <img alt="ATO Task Lifecycle — Frozen Spec to Verified Delivery" src="../assets/ato-lifecycle-light.gif">
</picture>

[Interactive HTML source](../diagrams/ato-animated.html#lifecycle) · [Render the diagrams](../diagrams/README.md)

适用于本仓库的 Go 执行器及 v2.4.0 Python 兼容运行时的共同交付边界。Worker 在隔离工作树交付实现，并在其获准的环境里执行必要的验证。结构化结果的 `completed` 和空 `blocker` 表示实现交付。用 `summary` 记录实际运行的验证，用 `next_step` 记录尚待执行的宿主阶段。实现缺失时返回 `blocked`，需要人决定时返回 `needs_input`。

执行宿主按冻结规范检查 guardrail、执行 command criteria，并在配置了 reviewer 时进行独立只读审阅。对每条命令核对 argv、工作树、运行环境和对当前产物的适用性。普通检查在原绑定节点执行。声明 loopback 需求的 worker 验收项可交给具备该能力的授权节点。父任务和最终验收沿用 DAG 的冻结 placement、依赖与产物授权。[CLI 与规范](../cli-and-spec.md) · [父子任务合同](../parent-child-tasks.md)

## 查看宿主结果

- 在当前 task 和 run 上从 status 和 trace 读执行阶段，在检查历史读 host check 回执和错误。用 `criterion_evidence` 核对证据是否适用于当前产品、run 与冻结条件。检查失败、无可用执行文件、宿主拒绝和产品变化应以对应的回执及诊断判断。
- 审阅结果应核对 reviewer 配置、运行、产品和只读变更探针。对 STOP 或未决执行先核对进程清理与原请求记录。[运行对账](../go/operator/recover-unknown.md)
- 完成条件包含人工验收时，由有权限的操作者提交决定。是否由宿主提交任务分支取决于独立任务冻结的 `commit_on_completion`。[宿主 Git 收尾](host-git-finalization.md)

## 复检旧实现

从任务所属的权威读回冻结规范、原始 check argv、运行历史、固定 base 和完整实现差异。将旧 worker 对其环境的诊断与宿主实际回执分别核对。当前产品、运行和权限满足复检条件时，使用[对应权威的复检入口](../cli-and-spec.md)。已有待结算 Git intent 使用原恢复入口，保留既有检查和审阅见证。

本仓库的 Python 兼容运行时在独立任务的 validate 预览中返回 `host_validation`，列出执行宿主负责的命令检查、审阅、Git 收尾和人工条件。旧 worker 已完成实现但缺少结构化交付见证时，先核对对应 run 和工作树，再用 `ato project recheck TASK_ID --implementation-product PRODUCT_ID` 对已检查的当前产物发起完整复检。该入口适用于关闭宿主 Git 收尾的任务。产物变化会返回 `PRODUCT_CHANGED`。

## 登记前台接管结案

本地负责人独立完成交付后，在原任务的 `ATO_HOME` 下运行 `ato status TASK_ID`。确认任务为 `stopped`、`execution.state` 为 `idle`，并取 `execution.run_id`。该 run 必须已经结算。若 worker 先以 `blocked` 结束，随后由负责人停止任务，回执会保留 `blocked`。仍有未决执行或清理时应先对账。该命令适用于当前 Go CLI 的本地 standalone 任务。

```sh
ato project close-foreground "$TASK_ID" --run-id "$RUN_ID" \
  --operator '负责人的名称或标识' \
  --delivery-repo 'team/delivery-repo' --commit "$FULL_DELIVERY_COMMIT" \
  --static-review '通过，证据索引 REVIEW-42' --product-tests not_run
```

`--commit` 接收完整的小写 Git 对象 ID。交付仓库和基线可以独立于 ATO 任务。回执记录本地 CLI 主体 `@local`、`--operator` 指定的负责人和登记时间。交付信息、静态审查和 `--product-tests`（`not_run`、`passed` 或 `failed`）由负责人声明，ATO 核对本地任务、run 和执行围栏。证据信息会随任务可见，填可追溯的引用即可。

`status` 和按原仓库筛选的 `list` 显示 `completed`、`FOREGROUND_CLOSED` 和 `foreground_closure`。`ato project trace TASK_ID` 可查 `foreground_closed` 事件。回执的 `run_outcome` 记录原 run 的实际结果。冻结检查、人工验收、产物与通知继续按原记录展示，依赖放行仍以原宿主验收为准。相同登记返回原回执，修改声明返回 `DECISION_CONFLICT`。登记后普通 `resume` 和 `project recheck` 返回 `NOT_RESUMABLE`。

## 原任务内主机检查交接

在冻结的 command criterion 中设定 `requires_loopback: true`，可对整项验收声明 TCP loopback 需求。Codex worker 的工具事件记录实际沙箱探测，worker 可继续离线实现。已授权的检查主机独立探测 bind 和 connect，通过后才领取并运行该项的冻结 argv。原任务权威把回执写入同一 task ID 的普通输入，再启动原角色续办。DAG 成员沿用父任务的输入与启动围栏。候选和输入仍适用时，续办复用带原回执引用的检查结果，并在原节点运行其余验收项。

用 `ato status TASK_ID` 或执行工作台查看当前阶段、责任方、最近进展、缺失证据和下一步。DAG 成员用父任务 ID 和 `--child-task-id MEMBER_ID` 定位。

| 阶段 | 查看证据和下一步 |
| --- | --- |
| Worker 实现 | 查看当前运行和阶段。`worker_probe` 记录 worker 沙箱的探测结果 |
| 等待授权宿主 | 查看缺少的宿主探测或回执。等待授权宿主探测并领取计划 |
| 宿主领取或执行验收 | `assigned_node` 来自有效领取记录。看到本地命令进程登记时会显示正在验收 |
| 导入宿主回执 | 用 `host_result`、`receipt_node`、`receipt_event_id` 核对独立宿主结果，等待原执行权威核验并入账 |
| 待原 worker 核对 | 核对 `input_revision` 和 `continuation_run_id`。产物覆盖该输入后显示 `input_covered` |
| 验收失败待修复 | 查看失败标准和断言。续跑失败时根据检查记录修复产物或恢复宿主环境 |
| 用户决策 | 通过原入口查看并答复当前问题，或核对人工验收凭证 |

`last_progress_at` 取自保存的交接事件或续跑结算记录。`suggested_owner` 是 worker 的建议。自动派发仍可在 `host_check_execution` 查看计划和探测。普通 `ato resume TASK_ID` 显示当前解除条件。探测条件恢复后，本地独立任务可运行 `ato project retry-host-check TASK_ID`。已有回执时，该入口继续导入或启动，过期租约则要求先核对原执行。工作台写开关、权限和通知投递仍按现有配置。

Go 调用方通过 `ports.HostCheckHandoffTx` 在原任务的执行权威登记和读取交接。当前持久化实现在本地任务 SQLite 上。适配器从已认证身份和实际授权构造 `HostCheckActor`，按冻结任务合同和节点授权构造各步的 `HostCheckRequirement`。DAG 调用方在现有 placement、generation 和控制围栏内使用此接口。跨节点调用在原任务权威提交，读取也要经过原任务访问控制。

| 调用方 | 操作 | 事务结果 |
| --- | --- | --- |
| 原 worker 角色 | `OpenHostCheckHandoff` | 核对已结算的 worker 派发、原 run 和 attempt、输入前缀与 spec。登记候选的 base、head/tree 或补丁/源码摘要、worker 探测、从冻结规范选取的完整命令条件和各步授权，并在同一事务中挂起原 run。 |
| 授权检查节点 | `ClaimHostCheckHandoff`、`RecordHostCheckReceipt` | 领取时核对计划摘要、节点、能力和探测。回执绑定领取事件和实际候选，按计划顺序记录命令结果、运行时间、构建参数、用例、业务断言和日志/制品引用。 |
| 原任务权威 | `ImportHostCheckReceipt` | 核对回执事件和摘要及当前输入修订。一次提交普通任务输入及入账凭据，输入含结果统计和回执引用。 |
| 原任务权威 | `PrepareHostCheckContinuation` | 核对入账事件、当前输入和重新观察的候选。一次提交同一 task ID 下的普通 worker resume 和续办凭据，后续用现有启动及对账入口处理新 run。 |

原 run 内的交接键、每次领取键、终态回执、入账键和续办键均可重放。完全一致的请求返回原记录，内容冲突返回 `IDEMPOTENCY_CONFLICT`。新领取返回 `fresh=true`，作为启动检查的凭据。原任务权威用自己的时钟判定租约到期，探测和运行时间来自检查节点。到期状态表示执行结果未知。授权检查方先确认原执行已停止且没有待结算结果，再以新键、被替换的租约事件和恢复证据摘要重新领取。过期或被替换的租约无法提交终态回执。失败与跳过保留在原回执里，导入后由续办 worker 核对或返修。

集群调度器从当前仓库授权和节点实例登记选择检查节点。DAG 成员的选择还受父任务冻结的仓库节点约束。调度器先探测已就绪的原节点，再探测其它授权节点。原节点冻结候选并签发检查租约。跨节点传输复用 Git patch 与分块校验，数据包括候选 HEAD、暂存区和可见文件所需的差异。接收节点在自己的仓库对象和隔离目录中重建候选，重新观测候选摘要后才执行。命令来自原计划的冻结验收项。

节点在启动检查前持久登记租约及实际进程标识。调度器只有从原权威读到仍有效的租约才会刷新节点执行许可。停止、授权撤回或调度中断会切断刷新。检查进程在最后一次刷新后最多 30 秒内收到停止信号。已执行的回执可重读，传输中断且接收节点尚未登记的请求可在同一租约内重放。需要核对原执行时，状态仍保留候选和租约。集群普通 resume 显示当前解除条件。

日志与制品引用包含源节点、对象 ID 和 SHA256，读取方通过相应资源授权获取并校验字节。自动检查的终态回执携带脱敏摘要。独立验收仍按任务原有检查和交付规则判定。

跨机检查适配器先观测候选及环境，再执行冻结命令。计划可以冻结操作系统、架构、工具链摘要及各命令必须通过的用例、业务断言和制品。回执回填环境及输入修订和摘要。日志与制品引用包含源节点、对象 ID 和 SHA256，原执行权威通过资源授权读取并校验实际字节。不同提交之间复用证据需要授权检查方提供相同 Git 树、可见源码摘要和各命令的同摘要制品。相同提交上的临时改动也会改变可见源码摘要。

独立任务执行权威使用 Go 的 `application.Local.ContinueHostCheck` 串联校验、入账、续办及启动对账。它使用适配器提供的入账和续办身份、当前能力授权及对象读取函数。DAG 启动适配器可在既有 placement 和 launch 围栏内调用共享账本的续办准备接口。入账事务保留原 run 和回执，续办事务只准备一个新 run。可验证回执进入原 worker 的输入，续办记录保留计划、实测和当前候选以及需要重跑的条件。

worker 必须处理包含该回执的修订并报告完成，执行器才会在交付检查中采用适用的通过证据。检查历史保留原回执事件引用。失败、跳过和候选变化按受影响的冻结条件重新检查。环境就绪独立于业务通过。旧记录仍可读取和按原账本接口对账。

普通 `resume` 在挂起时返回 `HOST_CHECK_HANDOFF_PENDING`，说明欠缺的证据、处理角色及下一步。输入修订变化会阻止入账或续办，原回执保留。本地独立任务可用 `ato resume TASK_ID --force` 重新打开 worker 以准备更新后的检查，后续交付仍经过冻结验收。STOP 使未续办交接失效，历史各阶段仍可按交接事件 ID 读取。读取接口用事件 ID 0 查找最近一次交接。

本地 schema 8 通过显式维护迁移添加事件索引，保留已有检查、输入和交接事件。仍有交接挂起时，旧版通知兼容回滚会返回 `HOST_CHECK_HANDOFF_PENDING`。升级历史的入口与 drain 要求见维护文档。[维护与迁移](go/operator/go-release.md#维护入口与数据门槛)
