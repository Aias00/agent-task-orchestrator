# 父任务进度、验证范围与需求覆盖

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
