# 只读停滞诊断与人工交接

`stall_diagnosis` 是任务 `evidence` 的按需区段。查询要求读取目标任务的权限。通过指定 run 读取成员历史时，仍需核实该 run 的代次。普通状态读取不会扫描诊断历史。

```sh
ato status TASK_ID --diagnosis
ato status PARENT_ID --child-task-id MEMBER_ID --diagnosis --run-id RUN_ID
ato cluster status --config CONFIG --task-id TASK_ID --diagnosis
ato cluster evidence --config CONFIG --task-id TASK_ID --section stall_diagnosis --run-id RUN_ID
```

REST 接受 `GET /api/v1/tasks/{task_id}/evidence?section=stall_diagnosis`，工作台使用 `/workbench/api/v1/` 前缀。MCP 调用 `ato_evidence`，传入同名字段。可选 `child_task_id` 指向单个获授权成员，`run_id` 只选定一轮执行。跟踪、分页、审阅、检查等待、尝试和差异参数均与本区段互斥。

事项入口使用 `GET /api/v1/issues/{issue_id}/tasks/{root_task_id}?operation=evidence&section=stall_diagnosis`，可附相同选择器。事项授权和任务授权都要通过。根任务查询的 `members` 只含可读成员的图状态、固定产物、复核和可见依赖。每个成员的预算和差异需单独读取。

## 工作台交接

当前运行从「跨设备接手」展开「停滞诊断」。先核对归因和限制，再看有效预算与建议。成员或运行切换会取消读取。点击「复制脱敏摘要」会复查授权及快照版本。内容变化时显示新快照，需核实后再次点击。浏览器只将服务端授权并与面板投影一致的 `takeover_text` 写入剪贴板。必要绑定缺失、授权撤销或快照无法核实时关闭复制。[工作台操作说明](../zh/go/execution-workbench.md)

## 读法

- `stall_diagnosis.binding` 给出实际读取的任务、成员、代次、修订、运行及适用的派发、产物和输入绑定。省略运行时只解析一次。显式选择不存在的运行会收到找不到记录的错误。历史选择带 `historical=true`，仅供回溯，旧阶段未留存的计数显示为未知。
- `category`、`summary_reasons`、`constraints`、`remaining_budget` 和 `recommended_action` 一起描述停滞原因及当前可行的行动。待答问题由 `pending_question` 标识。预算计数来自该运行的阶段。`fingerprint_budget` 另列问题指纹的重做余量与环境复检用量。
- `evidence_refs`、`attempt_deltas`、`review_history`、`verification` 和 `failed_checks` 提供可追溯的轮次及回执。命令仅展示可公开的工具摘要、检查项编号、序号与退出码。仅在前后树和归档清单可证实时判定空差异。每次查询为选定运行和显式前序分别关联产物，最多读取最近 100 条相关派发和 100 条聚合审阅回执，超限标记截断。
- `missing_evidence` 给出证据范围和缺失原因。`review_participants` 按成员标识、组和轮次展示参与记录。没有记录姓名或账号不影响接手建议。原审阅者可以接手实现，保留现有审阅配置。
- 当前复核的首次与末次原因、累计失败和下次观察时间位于 `revalidation_state`。已恢复的记录仅见于 `last_revalidation`。父图观察次数与工作者预算独立。
- `exportable=true` 时，`takeover_brief` 和 `takeover_text` 来自同一脱敏对象。若缺少必要快照绑定会关闭导出。遇到 `BINDING_CHANGED` 时丢弃旧结果并重新读取。执行节点不支持该区段或不可达时，入口返回相应错误。

诊断没有执行副作用。所有建议均供人工决定。调用者可使用已授权的原始证据接口进一步核实缺口。

## 共用验收样例

[领域判定样例](../../testdata/parity/stall_diagnosis.json) 同时供 [Go 判定](../../internal/core/task/stall_diagnosis_test.go)、[公开投影](../../internal/controlplane/presentation/stall_test.go) 和[发布包浏览器回放](../../web/workbench/tests/stall-diagnosis-browser.test.mjs) 使用。浏览器按样例预期构造已授权响应，核对逐轮变更、预算、审阅参与记录、历史标签与行动。工作台直接显示服务端给出的分类、预算余量和候选行动。

在仓库根目录设置 `ATO_BOARD_PLAYWRIGHT` 指向本机已安装的 Playwright 模块入口，并使用已安装的 Chromium 运行以下回放。核对回执中通过数大于零、失败数和跳过数均为零。

```sh
node --test --test-reporter=tap web/workbench/tests/stall-diagnosis-browser.test.mjs
```

## 快照失效与交接限制

- 本地读取会核验执行器归属和进程身份。活动执行器仍在处理工作者、检查或审阅派发时，开放派发是运行中证据。执行归属不明、结算后子进程仍无法核实或集群处于派发未知和对账阶段时，只提示先对账，并关闭当前导出。停止清理期间显示 `stop_requested`。控制端有未覆盖输入时显示 `input_pending`。
- 集群读取会复查执行节点的任务修订、事件水位、证据内容及控制端状态。成员同时绑定父图版本和代次。若节点复读无法证明版本，`missing_evidence` 给出缺口并关闭导出。若控制端或节点读中发生变化，返回 `BINDING_CHANGED`，请重新加载。策略重载期间的迟到诊断会被拒绝，请用当前权限重读。
- 复检沿同一产品、任务输入和代次追溯生产派发、明确固定的复检来源和中间审阅。检查复用先前批准时，审阅历史保留实际评审轮次。采集到部分成员回执但审阅组尚未完成时，摘要保留已确认的参与者、缺失范围和上次已知阻塞项。后续尝试缺少尾快照时，文件差异保持未知。
- 派发仍在执行且尚未产生产物时，`binding.product_status=not_applicable`，对应派发标记为 `snapshot_pending`。派发已结束却缺少尾快照时，`product_status=unknown`，按留存证据显示具体断点。两种情况下，前轮阻塞项和审阅记录都保留原有来源。
- 检查命令序号从 1 开始。诊断只公开冻结命令中可确认的工具名、序号和退出码。失败项集合、回执行号、回执 ID、决策问题与检查事件不一致时关闭导出并停止归因。缺少验收项回执时，`missing_evidence[].criterion_id` 标明受影响的检查项。整批失效另按批次错误和派发事件核验。
- 本地 stdio MCP 使用启动配置里的保护值。REST、带配置的 CLI、HTTP MCP 和事项转发复用相同的公开字段和脱敏规则。事项入口显式传入空 `run_id` 会收到参数错误。集群 CLI 的诊断读取跳过生命周期表初始化。
