# 父任务进度、验证范围与需求覆盖

## 场景与目标

Python 退役任务曾有三个运行中的 worker，同时执行六轮全量 Go race 回归，父任务连续三次只报告“0/5 已通过”。这个数字准确描述了子任务验收，却无法让操作者判断该等待、排查重复工作还是处理阻塞。设计面向已有 Go CLI、API/MCP 和 Observer，沿用同一父任务快照、授权、代次与宿主验收链路。

## 一、让进度说明当前工作

从执行节点采集属于当前 task、run 和代次的活动。优先复用现有 watchdog、执行组身份和检查记录。对可验证归属的 Go 测试命令区分全量 race 与局部测试，按独立顶层命令去重；同一工作树内识别同时运行的同类全量检查。使用已有或新增的有界、结构化 test event 输入时，可提供最近事件时间、包通过数和检查阶段。对缺少事件的普通 go test 可仅报告命令类别。归属不明、节点离线、证据过期时仅返回可核实的部分，保留未知值。采样应有超时、大小和频率上限，避免遍历用户日志或解析任意重定向文件。只公开白名单摘要，不公开命令参数、日志、绝对路径或环境变量。

父任务 status 概览引用同一份活动摘要，Observer 仍按既有间隔、权限、去重和终态取消规则发送。通知优先展示已通过、运行、排队、受阻，附检查阶段、并发全量检查及需要关注的重复项；长列表限长，在 status 查看详情。输入不足仍沿用原有计数。重复项仅作提醒。典型有证据的输出为“子任务通过 0/5；3 项运行、2 项排队；6 轮全量 race，夹具最近一轮已有 34 个包通过”。worker 自测数据用于解释进度，宿主检查结果用于验收。

父任务 status 的 `activity` 字段显示这些计数和已观测成员的阶段、进程状态及 Go 测试。执行节点采样当前运行的工作树，沿已记录子进程的后代关系识别顶层 `go test`，并标记同一工作树的并行全量 race。普通 worker 命令提供类别。宿主直接执行配置的 Go 工具且检查 argv 启用 `-json` 时，运行器从 stdout 管道提取包级事件，并将签名摘要绑定到当前运行和子进程。status 可显示最新事件时间和包通过数。节点未响应、进程身份无法核验或观测已过期时，保留可核实的阶段及父任务计数。

## 二、在派发时说明各自验证什么

在 worker_contract 增加可选 validation_scope，取 focused（局部验证）或 full（全量验证）。子任务用现有 acceptance 中声明的命令指定包、场景和检查；确需全量的子任务可显式选择 full。将范围和已声明检查显示在 validate 预览并放入实际 worker 材料，指导 worker 复用同工作树中正在运行的同类验证。父任务按已有最终验收命令验证集成产物。项目可以提供 Go、前端或其他技术栈的命令，运行器不根据标签猜测命令。

缺省保留既有执行和验收语义。字段参与新规格冻结及摘要；旧规格的规范化字节和摘要必须可重读。恢复、重试、独立宿主检查继续使用冻结的命令。标签既不跳过显式声明的全量验收，也不把工作树上的测试结果当作宿主回执。

## 三、按用户要求查看验收

复用父任务 worker_contract.acceptance 的稳定 criterion ID 作为需求入口。允许子任务的验收项显式引用父验收项（可选 covers_parent 字符串数组）；验证空值、重复、悬空和上下文错误的引用。允许多个子验收项对应同一父要求。父 status 的覆盖视图给出要求 ID、描述、贡献子项的验收回执和最终状态，按授权过滤。命令要求最终通过须有当前集成产物匹配的宿主回执；人工要求沿用已有人工验收绑定。子项已通过而最终验收未做时，显示“子项已有证据，最终待验”。重跑、换代或产物变化后旧回执仅留在历史。无映射的旧任务仍可显示其现有最终验收状态。

在子任务的 `worker_contract.acceptance[]` 中填写 `"covers_parent": ["integration-check"]`，其中 `integration-check` 是父任务验收项的 ID。每个数组须至少包含一个现有 ID，且同一数组内的 ID 必须唯一。规格冻结时保留映射。局部验收仍独立执行，映射也允许在命令项和人工项之间引用。

CLI、REST 和 MCP 的父任务 status 返回 `requirement_coverage`，`ato status <父任务ID> --overview` 同时把覆盖状态和可见回执显示为表格。每行包含父验收项的 `id`、`description`、`kind`、`status`、子项 `contributions`，以及可核实的 `final_evidence`。状态为 `pending`、`child_evidence_final_pending`、`awaiting_acceptance`、`passed` 或 `failed`。执行主机不可达或产物无法核对时继续显示待验状态，原有 `final_acceptance` 保留 DAG 检查点。覆盖视图中的回执只包含状态、来源、ID、run 和代次。

## 交付与验收

| 工作项 | 验收场景 |
| --- | --- |
| 进度与通知 | 从两个子工作树和多轮测试的合成数据得到正确计数；普通子进程不重复计数；旧代次、PID 复用、无事件不冒报；通知去重和终态取消仍有效。 |
| 派发验证范围 | focused/full 在 validate、冻结、恢复和 worker 实际材料中贯通；未知值被拒绝；已声明命令仍全部进入原宿主验收。 |
| 需求覆盖 | 多对一、部分通过、最终通过、失败、人工门槛和旧代次都可区分；授权范围外的子回执不泄露。 |
| 集成 | 使用现有 CLI/API/MCP 入口和隔离夹具验证，兼顾本地及集群；只在最终集成产物统一运行全量 Go race。 |

实现放在独立工作树，全程使用合成数据。并行的 Python 退役任务继续沿用其冻结规格。宿主资源自动限流、跨工作树共用测试结果和自动停止 worker 属于本次范围之外。

参考源码为 GoalX 的 [target attention](https://github.com/vonbai/goalx/blob/cfae93e114912f361728763595a7d929f15898f0/cli/target_attention.go)、[验证分层](https://github.com/vonbai/goalx/blob/cfae93e114912f361728763595a7d929f15898f0/cli/verify.go)和[需求映射](https://github.com/vonbai/goalx/blob/cfae93e114912f361728763595a7d929f15898f0/cli/assurance_plan.go)。

## 父任务摘要与本版验收详情

本机和集群使用同一 Go 投影。普通 `status` JSON 增加可选 `summary`，原字段继续可读。使用 `ato status TASK --overview` 或对应的 `ato cluster status --overview` 查看人读摘要和成员表。工作台事项的任务区提供相同的交付进展、证据入口、当前待办和成员详情。支持 `overview=true` 的状态入口返回结构化摘要。

- STOP 和父任务终态优先。最终验收、真实阻塞及未知执行状态列入交付事项，按可见且当前未满足的下游关系计算影响范围。来源断开时保留最后核实的状态和时间，待办显示来源缺口。
- 正常时显示当前产品的通过回执或宿主观测到的工作树变化。只有运行采样时列出采样时间。执行宿主 Observer 在经核实的 worker 进程组内识别全量 `go test -race ./...`，按顶层 Go 进程计数。同一成员在一次采样中出现多轮时提示疑似重复。采样过期、不可归属或来源不可用时省略相关计数。采样存在时间差，无法推断所有成员上的命令在同一时刻运行。Observer 的定期通知沿用原间隔、去重与 STOP/终态取消规则，正文仅含可读的状态和证据入口。
- 分派规格可在子验收项写 `"covers_parent": ["parent-criterion-id"]`。父需求详情显示其显式映射的子项当前凭据，以及独立的最终宿主检查和审查。旧任务保留最终验收与历史入口。旧凭据缺少产品、运行或代次绑定时，当前证据保持待核实。
- 从摘要打开「本版产物验收详情」，可查看运行、代次、提交和集成输入树。退修或重新检查后，详情显示上一版保留的原因和本版宿主检查；两版输入树可用时，通过 `evidence --section version_diff` 查看版本间的文件变化。执行节点无法读取树对象时，从历史仍可核对已记录的版本。工作台继续使用当前 `occurrence_id` 提交现有人工操作，源缺失或记录仅为最后已知时提供只读入口。

合成回归覆盖 0 项通过时三 worker 的六轮可归属采样、失败传递范围、子项已有证据而最终待验、断联与旧运行证据、权限差异及 CLI、工作台和通知的投影一致性。版本差异测试在临时 Git 仓库比较两棵固定树。

## 本机父任务 STOP 的进程核验

本机父任务执行 `ato stop TASK` 后，用 `ato status TASK --overview` 查看各成员的 Go 测试派生进程收尾。普通 `status` JSON 在成员的 `descendant_cleanup` 返回 run、代次、最近持久化采样时间，以及 `exited`、`pid_reused` 和 `unverified` 数量。内核核验已登记身份消失或进入僵尸状态才计入 `exited`。已复用的 PID、run 或代次绑定不符的记录只报告。当前绑定中的已知进程仍无法核验退出时，父任务保持 `stopping`，调度器继续核对。

运行中约每两秒采样已登记的 worker 或检查进程，每次最多扫描 500 毫秒，每个 run 最多保留 256 个身份。宿主沿可核验的父子链识别工作树中的 Go 测试和它们的子进程，已记录身份在脱离进程组或被重新托管后仍可核对。`unobserved` 表示缺少记录，`partial` 表示扫描或保留范围受限，`unavailable` 表示当前无法读取或核验收尾证据。两次采样之间产生并脱离父子链的进程、采样时不可见的进程以及旧版本未记录的进程均可能超出可观察范围。

## 本机父任务工作树清理

`ato project cleanup TASK` 预览每棵工作树的处理结果，`--confirm` 执行归档和移除。报告的 `descendant_evidence` 按 run 列出退出、PID 复用、仍存活和无法核验的已知身份数量，并用 `coverage_gaps` 说明历史覆盖缺口。

新版记录将采样和收尾绑定到父任务、成员、run、代次、执行器身份及子进程启动事件。子进程的 Wait 所有者核实进程组清理并回收子进程后写入收尾证据。在 macOS 上，如果从启动门放行前到退出的内核记录能证明该子进程未派生后代，清理可以解除这一次启动的采样缺口。其他未解决的历史缺口、缺少收尾记录或绑定不符都会保留工作树。旧完整采样沿用已有核验规则，旧 `partial` 采样保留为 `legacy_sample_incomplete`。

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
