# 按任务 ID 查看和处理 ATO 任务

Go 本机服务和集群控制端提供下列入口。任务查询沿用现有仓库、节点、所有者和人工授权。

- `ato task-surface <task_id> --details` 以本机 operator 身份读取。集群 CLI 使用 `ato cluster task-surface --config … --task-id <task_id> --details`。
- REST 使用 `GET /api/v1/tasks/{task_id}/surface?details=true`。MCP 使用 `ato_task_surface`，参数为 `task_id` 和可选的 `details`、`child_task_id`、`cursor`。省略 `details` 返回摘要。传入 `details: true` 可读当前问题、输入修订和运行回执；按 `details.next_cursor` 翻页。
- 浏览器访问 `/tasks/{task_id}`。父任务页的子任务和最终验收链接使用各自的任务 ID。飞书通过相同路径定位到任务或问题。

需要项目、事项与个人待办时，启用[项目工作台](issue-workbench.md)。

## 浏览器登录和操作

工作台登录需要设置 `"personal": true` 并授权目标仓库。单机和集群模式下，读取需要 `read`，恢复和补充材料需要 `control`，人工答复和验收需要 `human`。集群恢复还会检查该任务的控制授权。每个集群主体必须显式配置至少一项 scope。只有个人主体可以同时持有 `human` 和 `control`。

把浏览器地址的 host 和完整 origin 写入 `allowed_hosts`、`allowed_origins`。使用 HTTPS，或为本机启用 `http://127.0.0.1:<port>`。登录表单使用 personal principal 对应的令牌创建八小时服务器会话，浏览器收到 HttpOnly Cookie。会话令牌不保存在服务端；退出后的撤销记录持久化在状态目录的 `browser-revocations.json` 中，服务重启后仍保持注销状态。撤销文件损坏时按失效处理，使旧会话不可继续使用，同时保留恢复截止时间供新登录使用。

回答写入指定问题，恢复另行操作。恢复表单绑定打开时的 run、代次和控制 epoch。若任务已变更，刷新详情后使用新动作。浏览器请求与 REST、MCP 共用命令校验和幂等回执。集群返回已受理时，可刷新查看实际执行结果。

## 执行进度和阻塞回执

父任务页把已验收子任务数和当前执行活动一起显示。刷新会更新同一任务、run、代次和尝试的步骤行。活动仅有阶段证据时显示阶段。节点离线或采样过期时，页面将缺少的当前活动标为未知。首次启动失联且尚无 run ID 时，页面仍显示同一代次记录的最近已知状态和时间。同一代次的 run 已结算而父任务尚未记录结算时，执行进度显示「运行已结算」，验收按父任务的记录计数。拥有 trace 读取权限的用户可从该 run 打开原有时间线。时间线上的「当前授权绑定代次」对应打开页面时的访问绑定。

任务状态和运行时间线可以显示带 run 与事件 ID 的 `worker_blocker`。其中的缺口、仓库相对定位、影响范围和下一步由 worker 报告，用于诊断。控制端沿现有权限与验收流程核实、提案和修复。

集群控制端通过 `Ato-Node-Evidence` 请求步骤采样与时间线回执的扩展字段。基线 v2 请求仍可读取原有活动和时间线事件。来自基线节点的阶段缺少当前 run 的绑定时，当前步骤显示未知。会话过期后，重新登录会打开原时间线并重新检查读取权限。

## 查看审阅覆盖情况

首审先按冻结验收条件梳理规则，追踪每条受影响的路径，直到能观察到实际结果。即使调用方的代码没有改动，也要检查它如何使用新结果。按业务选取会影响结果的条件组合，例如触发原因、已有状态、身份变化和响应顺序。发现一个失败后，继续核对同一规则下的其他路径。

每个验收条件仍写一条四行的 `checked_items`。例如，登录失效和仓库撤权都可能让已打开的表单残留。即使详情面板已经隐藏，仍要分别检查这两种情况下的表单。

```text
criterion access
rule 失去读取权限时撤下受保护的内容和操作
original case pass | 登录失效 | 详情面板 | 浏览器回放确认已隐藏
variant case fail | 登录失效 | 预算表单 | 回放时草稿仍可见 || case fail | 仓库撤权 | 预算表单 | 回放时草稿仍可见 || case unverified | 迟到的响应 | 缓存 | 缺少请求记录
```

`original` 写原始场景，`variant` 用 ` || ` 分隔多个对照场景。每个场景依次写结果、条件、受影响路径和证据或原因。`pass` 表示通过，`fail` 表示失败，`unverified` 表示未核实，`not_applicable` 表示不适用并需说明原因。缺少的证据按验收条件列入 `assessments.missing_evidence`。格式完整时，详情查询的 `reported_coverage[].cases` 会逐项展示。未列出的场景不推断为已覆盖。原有文字记录仍可查询，验收条件不变。

首审一次报告所有已证实的阻塞问题，按根因归并。同一根因下每个可独立验证的失败组合都在 `required_fix` 中单列一行 `item`，即使超过两项也要列全。最后两行用 `original` 和 `variant` 标出两个不同的代表场景。首次退修回执固定本次整改的检查清单。Worker 和复审员收到同一份清单及当前待修项。停止、恢复或追加预算后仍沿用首轮清单。旧记录缺少场景标签时，按已有整改要求和冻结验收条件核对，历史记录保持原样。

上例中，登录失效时清除草稿、仓库撤权时清除草稿分别写为两条 `item`。若阻塞项编号为 `R13`，ATO 依次编号为 `R13:1`、`R13:2`，另列 `R13:original` 和 `R13:variant`。旧评审沿用原文，按行和标点提取已有要求。

整改 Worker 在 `repair_checks` 中逐项提交编号、核验结果、仓库文件、行号与实际观察。宿主核对编号、文件存在性、行号格式和证据完整性。漏项、重复、未知编号和未核验项会退回执行阶段，沿用执行失败和无进展上限，不扣复审轮次。需要人工输入或确实被阻塞时仍走原流程。每次尝试分别记录 `worker_repair_coverage`，后续产物须重新核验。证据齐全后仍须通过宿主检查和独立复审。

同一轮未完成的整改跨运行累计执行失败次数和连续无进展次数。停止后恢复、重启调度器或追加复审预算都不会重置执行额度。不同漏项仍累计失败次数。补齐证据会结束无进展连续计数，累计失败次数保留到本次评审结束。达到任一上限后，普通恢复会在派发前返回 `WORKER_FAILED` 或 `REPEATED_NO_PROGRESS`。每次派发只按有效回执记一次，未产生回执的中断和缺少回执的历史记录不补扣。新任务代次独立计数。

复审逐项回报上轮阻塞 ID，并原样引用两个场景名。未解决的问题沿用原 ID、文件、类别、标题和整改要求。首审遗漏的普通问题单列建议或风险。新增阻塞必须注明冻结验收项、原因、复现依据和实际影响。直接回归要指向已核实的本次整改文件。重大安全、越权和数据完整性问题可以单独阻塞。程序核对记录格式、引用关系和文件范围，评审员负责核实实际影响。

先查单人审阅或联合审阅的记录 ID，再读取对应的复核证据。

```sh
ato project reviews TASK_ID --section legacy
ato project reviews TASK_ID --review-id 3 --section checked_items
ato project reviews TASK_ID --group-id 12 --section checked_items
ato project reviews TASK_ID --group-id 13 --member-id codex --section revised_checked_items
```

集群使用 `ato cluster reviews --config FILE --task-id TASK_ID`，其余选择参数相同。按 `next_cursor` 翻页。每页的 `items` 保留原文，符合[记录格式](../cli-and-spec.md#reading-review-coverage)的条目还会显示在 `reported_coverage` 中。首审按 `criterion_id` 查看，复审按 `previous_finding_id` 查看。联合审阅保留成员 ID。

| 复审标记 | 审阅者报告的结果 |
|---|---|
| `resolved` | 原例和变体均已核实 |
| `unresolved` | 原问题仍可复现 |
| `variant` | 原例已修复，首审已指定的对照场景仍失败 |
| `unverified` | 证据不足，尚无法确定 |

例如，首审已指定“预算表单打开后登录失效”作为对照场景，复审时审阅区已清空，但表单仍显示审阅标题，才应记录为 `variant`。缺少必填项、改换场景或新增阻塞依据不足时，按现有协议纠错流程处理。纠错不消耗整改轮次，也不会自动批准。

## 输入证据

每条已存储输入显示自己的修订号、写入方、时间和摘要。批处理的选取、适配器准备、已提供以及原生运行的已提议、已确认各有独立证据。选取、准备和批处理提供记录使用输入前缀修订号。原生投递和确认可附单条输入 ID。当前已覆盖修订绑定产物与 run；DAG 成员当前的产物覆盖取自权威 checkpoint。历史回执按原 run 显示，并保留已知的执行代次。

旧任务继续按 task ID 读取。缺少证据的时间、代次或覆盖显示未知。新增 `worker_input_provided` 和 `task_input_covered` 使用现有事件表、版本 1 事件载荷，与对应的派发结算或产物结算同事务写入。已有 schema 无需升级，历史行原样保留。
