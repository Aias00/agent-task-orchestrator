# 父任务进度、验证范围与需求覆盖

## 父任务摘要与本版验收详情

本机和集群使用同一 Go 投影。普通 `status` JSON 增加可选 `summary`，原字段继续可读。使用 `ato status TASK --overview` 或对应的 `ato cluster status --overview` 查看人读摘要和成员表。工作台事项的任务区提供相同的交付进展、证据入口、当前待办和成员详情。支持 `overview=true` 的状态入口返回结构化摘要。

- STOP 和父任务终态优先。最终验收、真实阻塞及未知执行状态列入交付事项，按可见且当前未满足的下游关系计算影响范围。来源断开时保留最后核实的状态和时间，待办显示来源缺口。
- 正常时显示当前产品的通过回执或宿主观测到的工作树变化。只有运行采样时列出采样时间。执行宿主 Observer 在经核实的 worker 进程组内识别全量 `go test -race ./...`，按顶层 Go 进程计数。同一成员在一次采样中出现多轮时提示疑似重复。采样过期、不可归属或来源不可用时省略相关计数。采样存在时间差，无法推断所有成员上的命令在同一时刻运行。Observer 的定期通知沿用原间隔、去重与 STOP/终态取消规则，正文仅含可读的状态和证据入口。
- 分派规格可在子验收项写 `"covers_parent": ["parent-criterion-id"]`。父需求详情显示其显式映射的子项当前凭据，以及独立的最终宿主检查和审查。旧任务保留最终验收与历史入口。旧凭据缺少产品、运行或代次绑定时，当前证据保持待核实。
- 从摘要打开「本版产物验收详情」，可查看运行、代次、提交和集成输入树。退修或重新检查后，详情显示上一版保留的原因和本版宿主检查；两版输入树可用时，通过 `evidence --section version_diff` 查看版本间的文件变化。执行节点无法读取树对象时，从历史仍可核对已记录的版本。工作台继续使用当前 `occurrence_id` 提交现有人工操作，源缺失或记录仅为最后已知时提供只读入口。

合成回归覆盖 0 项通过时三 worker 的六轮可归属采样、失败传递范围、子项已有证据而最终待验、断联与旧运行证据、权限差异及 CLI、工作台和通知的投影一致性。版本差异测试在临时 Git 仓库比较两棵固定树。

## 看懂父图的自动并发

支持自动并发的 Go 版本沿用 `schema_version: 1`。在新父规格顶层显式写
`"max_parallel": "auto"`。整数 1 至 16 继续使用原有调度顺序和并发上限，
其中 1 串行，16 也属于数字模式。旧图沿用冻结值。配置数字时要用 JSON 整数，
字符串 `"3"`、`"AUTO"` 和小数都会被拒绝。旧的整数读取器无法读入自动图，
集群需要提交端、控制器和参与节点都支持此模式。用对应版本的本机或集群
`validate` 核对 `max_parallel` 为 `"auto"` 且返回 `parallel_plan`。

在[本机示例](../../../examples/parent-task.json)的同目录副本中把
`"max_parallel": 3` 换成 `"max_parallel": "auto"`。让 `alpha`、`beta`、
`gamma` 分别写各自的文件，`join` 只读 `alpha.txt` 并写 README，因此只声明
`"depends_on": ["alpha"]`。如果还需要 `beta` 的内容，就把它也列为依赖。
预检给出理论宽度 3 和建议值 2。假设子任务耗时相同且资源充足，先做
`alpha` 和 `beta`，再做 `gamma` 和 `join`，两个名额就能在两轮完成。
实际调度可以先安排三个独立子项，优先考虑关键路径长、影响下游多的候选。
读写范围提示有助于错开共享文件的修改。拆得过细会增加工作树开销、重复检查
和集成冲突的风险，重型检查可选较低的数字上限。

在父任务普通状态和概览的 JSON 中查看 `summary.parallelism`。只有具备所有成员
和最终验收状态权限、且自动图检查点完整时，才返回这组汇总。CLI 概览同步显示
检查点估算。下表沿用示例图，假设 `alpha` 正在运行，`beta` 状态为 `unknown`，
`gamma` 待调度，`join` 在等待 `alpha`。

| 字段 | 此时的值和含义 |
| --- | --- |
| `width`、`recommended` | 理论宽度 3，等时模拟建议 2。两者只算子图，最终验收单列 |
| `occupied`、`graph_limit` | 2 个名额已占用，图内上限为 3。状态待核实的启动仍占位。图内上限取理论宽度与 16 的较小值 |
| `waiting_dependencies`、`dependency_unknown` | 1 个子项等待上游完成，0 个等待核实。上游已登记通过但缺少本轮核验时，后者会计入下游 |
| `ready`、`capacity_limited`、`additional_upper_bound` | 1 个子项通过可核对的依赖门槛，0 个被已知容量挡住，从这组候选中最多再容纳 1 个。实际派发以调度器的确认和预留为准 |
| `resource_status`、`unknown_signals` | 状态读取缺少可信实时资源观测，显示 `unknown`。有候选时按信号种类列出缺口。待调度项的 `last_node_capacity`、`last_node_unavailable` 记录上次预留遇到的节点问题 |
| `final_gate` | `waiting_dependencies` 表示最终验收还在等子项。子项全部通过后，缺少本轮核验时显示 `dependency_unknown`。验收启动后占用一个图内名额 |

个人行动来源失联时，成员可能显示为 `unknown`。占位和依赖等待仍按父图检查点
计算。例如，检查点中等待输入或等待人工验收的成员占用 0 个名额，检查点中
已登记为 `unknown` 的成员占用 1 个名额。

本机按调度进程的 Go 运行时并行上限收紧名额。集群按执行节点的新鲜容量和
已有预留计算余量。某节点已满时，其他节点的就绪项仍有机会补位。可信的
工作树存储故障或执行器配额耗尽也会限制新预留。观测缺失或过期时，调度器
沿用其余已知限制，由预留事务复核。资源下降时，已占位的任务继续按原流程收尾。

## 从概览核对交接

先运行 `ato status "$PARENT_ID" --overview` 查看人读摘要。需要结构化字段时，用已有权限读取 `GET /api/v1/tasks/{parent_id}?overview=true`。普通状态去掉 `overview`，其中的 `acceptance_detail` 用于交叉核对。两次读取得到的任务来源、父任务、`control_epoch`、状态或 STOP 标志不一致时，重新读取。控制代次相同仍须核对成员的 `task_id`、`run_id`、`generation` 和 `product_id`。

| 概览字段 | 怎样解读 |
| --- | --- |
| `graph_capacity.occupied / max_parallel` | 检查点上占用的图内名额，含仍占位的 `unknown`、`resetting` 和最终验收。自动模式分母取 `graph_limit`，数字模式分母取原设置值。图不完整时省略。执行节点的可用名额另查 |
| `children[].handoff.wait` | `review` 等审阅，`waiting_parent_checkpoint_registration` 等父登记，`input_pending` 缺少最新材料覆盖。`graph_capacity`、`node_capacity` 和 `node_unavailable` 区分图内名额与节点问题。`observation_unknown` 表示缺少可信观测 |
| `handoff.stage / child_process / observed_at` | 只取本次运行和代次的活动采样。处于审阅阶段也可能缺少进程证据 |
| `handoff.pins[]` | 按实际整合顺序列出有权读取的直接输入。`matched` 表示与本检查点的上游版本匹配。`changed` 或 `unknown` 时不沿用旧提交。继续从提供者反查祖先材料 |
| `handoff.inputs` | `stored_revision` 已保存，`selected_revision` 已选取，`prepared_revision` 已装配，`covered_revision` 为正式覆盖。`null` 代表未知。审阅期间覆盖为空且 `pending=true` 很常见，先看父检查点的结算结果 |
| `handoff.registration` | `receipt_id` 指向当代正式登记。`input_sha256` 与 `handoff.manifest_sha256` 核对 Git 清单，`input_material_sha256` 核对材料快照 |
| `handoff.checks[]` | 提供已核实的父项映射或最终命令检查。用 `receipt_id` 对照 `requirement_coverage`，用 `event_id`、`attempt`、`product_id` 追到当次宿主记录。`input_sha256` 和 `product_input_sha256` 应与登记的材料摘要相符 |

`final_acceptance.handoff` 使用同样的字段。最终检查的 `base_commit` 可指向父规格的初始基线。实际交付起点要取 `acceptance_detail.version.commit`，并对照最终清单的 `base_commit`、`input_tree` 和产物的 `tree`。两个验收项可以共用一次宿主事件，各自仍需匹配相应回执。详见[导出工单的复查入口](../noodle-cursor-plugins.md#本轮实现与复查入口)。

交接记录要求成员状态和证据的读取权限。输入修订及材料摘要还需材料列表权限，登记详情还需父回执权限。`activity.running` 沿用父图的运行计数，`activity.observed_members` 只统计获准且有新鲜采样的成员。即使前者为 1，后者也可能为 0。字段缺失时只能说明当前视图无法核实。概览不会确认消费回执、修改父图或触发派发。

## 本机父任务 STOP 的进程核验

本机父任务执行 `ato stop TASK` 后，用 `ato status TASK --overview` 查看各成员的 Go 测试派生进程收尾。普通 `status` JSON 在成员的 `descendant_cleanup` 返回 run、代次、最近持久化采样时间，以及 `exited`、`pid_reused` 和 `unverified` 数量。内核核验已登记身份消失或进入僵尸状态才计入 `exited`。已复用的 PID、run 或代次绑定不符的记录只报告。当前绑定中的已知进程仍无法核验退出时，父任务保持 `stopping`，调度器继续核对。

运行中约每两秒采样已登记的 worker 或检查进程，每次最多扫描 500 毫秒，每个 run 最多保留 256 个身份。宿主沿可核验的父子链识别工作树中的 Go 测试和它们的子进程，已记录身份在脱离进程组或被重新托管后仍可核对。`unobserved` 表示缺少记录，`partial` 表示扫描或保留范围受限，`unavailable` 表示当前无法读取或核验收尾证据。两次采样之间产生并脱离父子链的进程、采样时不可见的进程以及旧版本未记录的进程均可能超出可观察范围。

## 本机父任务工作树清理

`ato project cleanup TASK` 预览每棵工作树的处理结果，`--confirm` 执行归档和移除。报告的 `descendant_evidence` 按 run 列出退出、PID 复用、仍存活和无法核验的已知身份数量，并用 `coverage_gaps` 说明历史覆盖缺口。

新版记录将采样和收尾绑定到父任务、成员、run、代次、执行器身份及子进程启动事件。子进程的 Wait 所有者核实进程组清理并回收子进程后写入收尾证据。在 macOS 上，如果从启动门放行前到退出的内核记录能证明该子进程未派生后代，清理可以解除这一次启动的采样缺口。

父任务已完成且所有成员及最终验收均通过时，`cleanup` 可以复核短命进程退出、缺少实时样本、命令元数据不可读和采样期间拓扑变化造成的新版采样缺口。复核匹配各代次的准入、启动预约与认领、运行归属、子进程启动、回收及清理记录。配置人工验收的成员还需核对审批与当前 run、产物、代次和输入的绑定。复核检查实际执行器（包括已确认启动回执中的进程）、子进程、采样身份及相关进程组，发起已确认启动请求的调度器可以继续运行。任一证据缺失或不符、仍有存活或无法核验的执行进程、工作树或私有 Git 目录被占用，均保留相关目录。

`--confirm` 会重新核验，并在删除前验证独立的恢复归档。报告和移除回执保留原 `coverage_gaps`，同时记录 `recheck`。当前执行目录已单独归档时，核对归档回执和恢复数据后显示 `already_archived`。该归档保留原位，符合条件的历史执行目录和集成目录可以清理。归档或恢复进行中时保留关联目录。清理中断并留下 `prepared` 回执时，重复同一条命令即可重新核验和继续。

旧完整采样沿用已有核验规则。旧 `partial` 采样保留为 `legacy_sample_incomplete`，按 [旧版退役的确认流程](../../go/operator/worktree-archive.md#retire-completed-parent-worktrees-with-legacy-observations) 处理。

## 等待同一次宿主检查

对正在验证的成员，在 `ato project evidence TASK --section checks` 查询登记 ID。
使用 `--check-id CHECK --wait-seconds 5` 等待对应批次。父任务查询可用
`--child-task-id CHILD` 指定成员或最终验收任务。两个有读取权限的等待方
可以独立取消请求，完成后读取同一结果事件和命令回执。重新验证会生成
新登记，可用原 ID 查历史。未知执行通过现有恢复流程核对。

Observer 的 `suspected_duplicate` 继续表示普通 shell 活动的采样提示。
worker 自测、执行节点的宿主检查和独立宿主验收各自保留原有证据来源。

以下定向回归使用隔离 SQLite、合成原生回执和临时检查命令，覆盖输入
修订、撤回与 offer 竞争、原生未知与确认、两个等待方、取消、重新打开
存储和人工对账。

```sh
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race -run 'Test(MaterialAmendments|MaterialNativeReceipt|RegisteredCheckShared|WorkflowStandaloneResumeFreezesPendingInput|FinalCheckProductBinding|ForegroundClose)'
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race -run '^TestRunEnvironment$/^material_native_ack$'
```
