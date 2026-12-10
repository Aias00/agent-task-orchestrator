# ATO 通用编排核心参考设计（精简版）

- **状态**：设计提案（由 9 仓外部竞品调研归档 `dori-dim-reference-design.md` 瘦身收敛，并补充结合 Antigravity CLI `agy` 与 Claude Code 编排机制的互补增强；原 120 KB 归档文档保留未改动）
- **ATO 基线**：`main @ 416af406`（在 `v2.6.2 · fa8e68b4` 之上已合入 `P2-13` `416af406`，本批次 9 路修复已全部落地）
- **定位**：**仅保留属于 ATO 通用执行编排内核的能力**；与上层动态协调器（如 `agy` Subagent / `run_workflow` / Swarm、Claude Code Subagents / Agent Teams）明确分工——动态探索、点对点讨论、临场改派留在上层主控，ATO 专注做好持久化契约执行、宿主机独立验收与多 Provider 隔离交付，防止已退休的 `LegacyBusiness` 变相回流。

> **核心原则**：遵循 [trigger-vcs.md](../../trigger-vcs.md) 与 [projects.go](../../../internal/application/projects.go)（`LegacyBusiness` 退休边界），**ATO 内核只负责冻结规格、任务队列与租约、运行与重试、STOP 与恢复、父子 DAG 依赖、独立验收与证据回执、只读观测与摘要**。外部系统通过普通 `POST /api/v1/tasks`、`POST /api/v1/tasks/{task_id}/resume`、`POST /api/v1/issues/{issue_id}/dispatches` 派发，并通过 `POST /api/v1/issues/{issue_id}/deliveries` 登记纯文本交付链接或错误；ATO 不主动发起远端页面核验或业务流程编排。

---

## 0. 边界裁决：严禁进内核 / 留在外部 / 延后试点

下表对照 9 仓调研原稿、`agy` 与 Claude Code 编排机制，明确**裁剪、外置或延后**的内容及替代方案：

| 原稿 / 上层编排机制 | 裁决 | 原因 | 现行替代路径 |
| --- | --- | --- | --- |
| `agy` 动态 Python 脚本流（`run_workflow`）、Swarm 公共消息板与临场 `fork`；Claude Code Agent Teams 点对点自由邮箱（peer-to-peer mailbox）、共享自由抢单板、`PreToolUse/PostToolUse` 任意用户 shell hook 与 `bypassPermissions` | **留在上层主控，不进 ATO 内核** | 动态探索、点对点自由协作是上层协调器的优势；任意用户工具 hook 与 `bypassPermissions` 会削弱 ATO 沙箱确定性与凭据边界 | 由 `agy` / Claude Code 等上层主控负责调研、讨论与动态编排，通过 CLI / MCP / REST 驱动 ATO 执行冻结交付（见模块 5 上层主控对接） |
| §7.2 `experience` 项目经验库（候选/核实/过期/取代/反例、`markIssued` 撤销审批、审阅成员级定向摘录与 finding 隔离）及 Linger Wiki/Memory | **严禁直接进内核** | 相当于在编排器内造带生命周期与权限隔离的知识库，且与现行 `markIssued` 重入路径（[project_dispatch.go](../../../internal/application/project_dispatch.go)）、任务级单一 `input_revision / input_sha256`（[evidence.go](../../../internal/task/evidence.go)、[inputs.go](../../../internal/storage/sqlite/inputs.go)）冲突，并存在“保密隔离 vs 自动退修盲改”死锁 | 直接复用现有项目 **`skill` 修订**（[team-workflow.md](../../go/team-workflow.md)）+ **`input-add --source-ref`**（[task-collaboration.md](../../task-collaboration.md)）。若未来确需轻量经验检索，须另立独立 RFC 并先解决上述 3 项架构冲突 |
| §1.2 重型派发模板 / 自动选人流程、§1.6 CCG `dsh-ccg` 直接加载与 Hook 隐式改写 prompt | **不进内核** | ATO 已将 `TeamWorkflow` 关在 `LegacyBusiness` 之后（[team_resources.go](../../../internal/application/team_resources.go)）；`dsh-ccg` 依赖 `<0.2.2-0` 与 ATO 固定 `0.2.2-rc.2`（[dsh.go](../../../internal/provider/dsh.go)）冲突且禁用子代理 | 由主控/客户端在提交前展开成普通冻结 `spec`，复用现有 [team_placement.go](../../../internal/application/team_placement.go) 与 `agent` / `skill` 修订；外部 DSH 主控走 [mcp-controller.md](../../mcp-controller.md) |
| §2.4 OpenPals 工作树准备失败回退可写目录、Agent Teams AI 桌面端直接逐块改文件 | **严禁破坏内核契约** | 回退非隔离目录会破坏 ATO 隔离工作树与只读审阅基线；直接改写文件会绕过不可变产物与独立验收 | 隔离写任务准备失败必须失败关闭并入启动诊断；代码修改统一走现有行评 + 退修入口 |
| §1.3 GitHub Issue backlog 巡检与定时拉取 | **留在外部控制器** | 避免复活已退休的内置 `trigger-rules` | 外部控制器维护去重键、游标与忙闲推迟，通过普通任务接口 + 稳定 `Idempotency-Key` 提交 |
| §2.1–2.3 Slack / Discord 渠道、语音转写、输入指示/草稿 | **移出内核** | 属于聊天机器人与多媒体产品层，非编排内核职责 | 维持既有 `codex` / `feishu` / `workbench_inbox`（[board_notifications.go](../../../internal/ports/board_notifications.go)）与 `ato-webhook`（[feishu-webhook.md](../../feishu-webhook.md)）；其余平台以独立外部消费者接入 |
| §3.2 同任务跨节点热迁移 | **延后为远期试点** | 涉及分区脑裂、未提交 worktree/本地账本搬运与权威摘要校验，复杂度与风险极高 | 首版仅支持原节点恢复 + 只读交接包；跨节点换机统一走“核实原执行已停止 → 按原授权新建关联任务” |
| §3.4 主动发起付费模型 API 能力探测 | **移出首期内核** | 只读预览不得触发外部付费调用，且缺配额/鉴权防护 | 沿用现有 [doctor.go](../../../internal/provider/doctor.go) 与 [team.go](../../../internal/provider/team.go) 就绪见证；若后续试点，仅允许 `admin/maintain` 显式触发并加 singleflight 与预算上限 |
| §5 外部 URL 探活 / npm 包 / PR 核验 & §6.1–6.4 PR 自动合并、推 `main`、服务端远端回读 | **留在外部发布者** | 避免复活已退休的内置 `project_vcs`（[project_vcs.go](../../../internal/application/project_vcs.go)）；现行契约规定 `deliveries` 链接仅作调用方文本记录保留（[historical_delivery.go](../../../internal/application/historical_delivery.go)） | 外部发布者独立持有凭据、核验远端并回写 `deliveries`；界面统一标注 **“调用方提供的链接/声明”**（外部实现注意事项见附录 B） |
| §6.6 ShareOne 文件托管与多社交平台发帖（版本宣传） | **彻底移除** | 属于具体运营/营销业务场景，与任务编排内核无关 | 由外部工具按制品引用自行发布 |
| §7.3 外部 Webhook / Shell Hook | **留在外部消费者** | 避免内核同步执行任意外部脚本或引入凭据泄露面 | 外部消费者订阅现有通知路由 / outbox / `receipts` 自行触发 |

---

## 1. 核心事实边界（内核 vs 外部）

一条交付链严格拆分三项可独立询问、独立恢复的事实：

| 事实 | 权威归属 | ATO 最小核对依据 | 允许的后续动作 |
| --- | --- | --- | --- |
| **1. 任务验收** | **ATO 内核** | `task_id`、`run_id`、`product_id`、冻结 `spec_sha256`、检查/审阅回执；人工项带 `occurrence`；父任务取当前代次最终 checkpoint | 按原授权本地交付，或交由外部发布者执行发布 |
| **2. 外部交付回执** | **外部发布者**（ATO 仅存记录） | 关联 `task_id`、`revision`、幂等键与调用方提交的链接/错误文本（始终标明“调用方提供”） | 仅作展示与追溯；ATO 不据此自动放行或抓取远端 |
| **3. 本地资源收尾** | **ATO 内核** | 工作树登记 ID、所有权/路径校验、清理回执、通知路由 `delivery / attempt` | 清理失败可仅重试未完成项；通知按路由策略去重 |

现有基础接口见 [task-surface.md](../../task-surface.md)、[board-notifications.md](../../go/board-notifications.md)、[host-validation-handoff.md](../../host-validation-handoff.md)、[host-git-finalization.md](../../host-git-finalization.md)。

---

## 2. 保留的通用核心能力（6 个独立模块）

### 模块 1：固定版本逐项证据、前置轻门禁、结构化断言与交付摘要
- **逐项证据明细**：直接基于已有 `criterion_evidence` 生成只读视图，每行列出：冻结验收项 ID、判定结果、证据来源、`run_id`、`product_id`、`input_revision` 及可点读的检查/审阅/人工决定回执。
- **确定性前置轻门禁（Fast Pre-Check，借鉴 Claude Code `TeammateIdle` 早停拦截）**：在重型宿主机验收（如 `-race` 测试）与只读 Reviewer 启动**之前**，内置纯确定性、毫秒级的宿主机前置检查——校验改动路径是否越出冻结 `scope` 白名单、是否残留禁用临时目录/依赖锁定变动（如 `node_modules`、`go.mod`）、以及是否满足下述 `output_schema`。不通过时直接把精确缺项退回给 Worker 补齐，**不浪费重任务槽位，也不消耗正式审阅轮次**（且不引入任意外部用户脚本）。
- **结构化产物 Schema 宿主机断言**（借鉴 `agy` `run_workflow` `schema` 约束）：对非代码分析/调研任务或父子 DAG 上游需要向 `consumes` 下游传递结构化结论的场景，允许在冻结验收项中声明可选的 `output_schema`（JSON Schema），由 **ATO 宿主机对指定交付物文件做确定性校验**并出具独立检查回执（不轻信 Worker 自述），既保证下游机器可读，又无需编写一次性校验脚本。
- **差异可审阅性覆盖摘要**（吸收自 Agent Teams AI）：在既有 `attempt_diff`（[attempt_diff.go](../../../internal/transport/host/attempt_diff.go)）、行评与产物锚点校验（[workbench_delivery.js](../../../internal/transport/http/workbench_delivery.js)、[team_native.go](../../../internal/application/team_native.go)）文件列表上方增加只读覆盖摘要，例如“3 个变更文件：2 个可逐行审阅，1 个二进制/超限缺口”。严格区分 **“快照完整且确认零改动”** 与 **“采集失败/截断/无快照”**，避免误判无改动。
- **区分证据等级**：明确区分 `worker 自检`、`宿主检查回执`、`独立审阅结论`、`人工决定`、`测试中止` 与 `前台结案`；将当前事项编辑后的文字与冻结规格分列，不污染历史结论。
- **同名产物规则**：
  - 同代次新增待检候选（如第二份 `report.md`）时，若第一轮已验收产物仍有效，主入口保留已验收版本，新文件列为候选；
  - 显式子树重建换代后，当前代次显示“待验”，旧代次仅在“上次通过”历史中按读权限下载，下游消费与发布预检拒绝旧代次。
- **可复制 Markdown 摘要**：CLI 与工作台共用同一只读投影导出：
  - 抬头：任务 ID、生成时间、当前状态、待办动作与责任方；
  - 正文：固定交付物、已登记的外部链接（标明“调用方提供”）、逐项证据、人工决定、结案方式与工作树清理状态；
  - **安全与一致性**：按当前调用者读权限过滤；**严禁写入**受限材料、凭据或临时签名 URL；生成时校验预期规格修订与产物 ID，发生漂移则提示刷新。缺失字段显式写明缺项。

### 模块 2：两阶段方案批准、双向依赖、失败策略、路径预警与冲突恢复
- **可选的“先方案批准、后放行写权限”门禁**（借鉴 Claude Code Plan Mode & Plan Approval）：高风险变更任务可在冻结规格启用 `plan_approval_required`：第一阶段仅赋予**只读权限**，要求产出结构化实施方案与预期修改路径清单后暂停进入既有人工 `occurrence` 审批（[decision-receipts.md](../../go/decision-receipts.md)）；获批后才解锁隔离写 worktree 进入实施，驳回则按输入修订继续调整方案；该路径清单可直接喂给下述“并行写入路径重叠预警”。
- **双向依赖索引**：从父任务 validate 已有的 `dependency_graph`（节点、`depends_on`、`handoffs`、`consumes`）派生只读的 **“依赖谁 / 被谁依赖”** 两个索引，按当前代次父 checkpoint 标注是否满足与具体缺项（[parent-child-tasks.md](../../parent-child-tasks.md)、[parent-progress-and-validation.md](../../go/parent-progress-and-validation.md)）。
  - 声明了 `consumes` 时关联到提供方交付项与实际验收产物；粗粒度依赖仅关联到子任务；
  - 失败、取消、完成后保留原依赖图供回看；返修换代时可对照“当时采用”与“当前待验”。
- **可选的 DAG 失败快速止损策略**（借鉴 `agy` `parallel` 失败即取消）：在父任务冻结规格中提供显式 `failure_policy`（默认 `continue_independent` 兼容现行行为；可选 `fail_fast`）。当关键分支明确进入终态失败且无法继续汇合时，`fail_fast` 由父调度器向同代次仍在执行的无关分支自动发起标准 `STOP`（走正常进程清理与审计回执），避免白烧 token 与宿主机 `-race` 算力。
- **并行写入路径重叠预警**（统一收口 OpenPals + CCG）：在父任务预览中允许实现子项选填预期修改的**规范化仓库相对路径**（仅按**完整路径组件前缀**比较，例如 `internal/provider` 与 `internal/provider/dsh.go`，不引入易产生歧义的复杂 glob），仅对比同仓库、依赖关系允许并行的子项并标出重叠成员与路径；未声明的子项显式显示“范围未知”。该声明**仅作只读分工提示**，不替代隔离工作树、权限或冻结调度契约。
- **事项派发冲突保留上下文**（吸收自 OpenPals）：两位操作者并发点击「派发」触发既有 `IssueConflict`（[project_dispatch.go](../../../internal/application/project_dispatch.go) 返回 `Current: Issue` 与 `Fields`）时，工作台落后方保留原表单上下文，刷新获准读取的事项并补充拉取最新派发回执与关联任务（响应丢失用原键重试；仅当用户查看新修订并确认后才提交新操作）。
- **泳道列与折叠规则**：沿用现有五固定列（`等待中`、`执行中`、`校验中`、`待处理`、`已结束`，[execution-workbench.md](../../go/execution-workbench.md)），空列保留。**“已结束 / 已通过”列超过阈值（建议 `> 10` 项）时默认折叠或分页**，避免大型 DAG 挤占首屏。
- **双栏详情首屏“四问”**（每项附观测时间与原记录入口，仅展示调用者可读任务）：

| 操作者问题 | 展示事实与来源 |
| --- | --- |
| **谁在处理？** | 区分计划节点、实际接手的执行者/角色与当前应行动主体；等待答复时定位当前问题 `occurrence`；失联前旧 owner 标明时间 |
| **它在等谁？** | 列出未满足的直接上游、所需产物与缺失回执；子 run 已结算但父 checkpoint 未登记时，明确显示“等待父任务登记产物” |
| **谁在等它？** | 从同代次冻结图反查直接消费者，区分仍等待本项与已取得产物的下游（先做权限过滤） |
| **已经交了什么？** | 展示当前已登记通过的提交/制品、通过的检查与 `run_id`；仅有候选时标注候选与下一步 |

### 模块 3：两次 Run 对比、按 Attempt 派发回看与父任务事件回放
- **两次 Run 对比**：任务详情默认选中“上次失败 run”与“修复 run”，复用已有 `version_diff` 与 run 详情，按验收项 ID 对齐输入修订、产物文件变化、宿主检查结果与对应回执入口；增删条件单列。
- **按 Attempt 回看派发组装信息与分段字节基线**（吸收自 Linger）：
  - 工作台直接按 attempt 呈现 `worker_dispatch_open`（[runs.go](../../../internal/storage/sqlite/runs.go)）已记录的 `prompt_sha256`、`input_sha256`、`assembly`，并补充各段字节数（固定指令 / 职责 / 任务输入，对照 `promptLimit = 128 KiB`，[material.go](../../../internal/runtime/material.go)）及截断/省略理由；
  - **存储与安全边界**：**严禁将 128 KiB 派发原文直接落盘到 SQLite `events` 表**（防数据库膨胀）；仅当存在获准留存的独立制品、经 `provider.Redact` 脱敏、身份与 `prompt_sha256` 匹配、且调用者持有完整任务读权限（**排除 `ProjectGuest`**）时才允许展开，其余一律显示“仅有摘要与组装记录”；
  - 先用同模型、同任务取得分段字节基线并与 provider 实测输入/缓存用量配对测量，再评估稳定前缀收益。
- **可比性约束**：耗时、token、费用**仅在统计范围与口径一致时给出差值**，缺失项标“未知”，禁止把缺数当 `0` 相减。
- **父任务事件回放**：支持按事件前进/回退，以“子任务检查通过 → 父 checkpoint 登记 → 下游进程启动”三个可点读事件解释等待窗口；按各来源事件序号与代次还原当时可见状态，跨节点缺少统一时钟依据时不虚构耗时；采样缺失时显式标记覆盖缺口。

### 模块 4：启动见证、预算天花板、停止清点、停滞哨兵、配额换模与迟到进度
- **启动阶段见证**：基于 [run-environment.md](../../go/run-environment.md) 在时间线分列：`请求已受理 → 容量已预留 → 进程已创建 → 协议握手 → 输入已送达 → 首次活动`（无终端 batch/provider 用等价协议事件）。诊断窗口到期未齐全时标“启动尚未证实”与具体缺失阶段，不自动重复拉起。
- **硬性执行预算天花板**（借鉴 Claude Code `maxTurns` / 费用上限）：在现有 `timeout_seconds` 之外，允许冻结规格声明可选的硬上限 `max_turns`、`max_tokens` 与 `max_cost_usd`（对具备实时上报能力的 provider 强执行，不支持细粒度计数的 provider 在 validate/preview 明确标明“仅超时护栏生效”）。触发预算上限时由宿主机发起标准 `STOP` 并结算为可恢复阻塞态，**保留工作树已有改动**，支持操作员显式追加预算后 `resume`。
- **只读交接包**：基于冻结 `spec`、输入修订、最后 checkpoint、产物、未答问题、STOP 状态生成只读交接摘要；原节点按原授权恢复，旧进程生死未知必须先走 [recover-unknown.md](../../go/operator/recover-unknown.md)。
- **停止与清点**：STOP 后分列控制意图、provider 响应、宿主处置与剩余资源（子进程 / 工作树）；回收严格校验登记所有权与进程出生身份（防 PID 复用）。
  - **幂等防刷盘约束（已落地为回归基线）**：`settleStop` 在 `(status, reason)`、run 结算态与 `child_pid` 均未变化时不递增 `revision` 或追加重复 `stop_observed`；父任务 `(*Engine).stop` 对已结算且 `child_pid == NULL`、等待人工 `recover` 的 `EXECUTION_UNKNOWN` 成员跳过重复 `StopChild`，并复用带索引事件提示避免慢扫历史事件表。
- **进展观测、全盘单点停滞识别与用量口径**：
  - 复用 [observer-execution-policy.md](../../observer-execution-policy.md)，区分“进程存活、测试静默运行中”“连接断开、等待执行节点核对”“进程已退出且有未交付项”；重复静默采样不触发第二个 worker，不刷新交付里程碑；
  - **单点停滞哨兵（借鉴 `agy` Swarm `swarm_monitor`）**：当一个父 DAG 或任务组进入全局停滞（无活跃推进且所有未结成员被阻断）时，在只读看板与通知去重层**聚合识别唯一能解锁僵局的责任方与具体动作**（如某个 `waiting_input` 问题、`EXECUTION_UNKNOWN` 恢复项或关键上游阻塞），发出单条精准提示而非向所有等待子任务群发告警；
  - 复用 [usage.go](../../../internal/provider/usage.go)，分开显示累计用量、上下文窗口占用、估算费用与实收费用；缓存/推理仅作分解不重复计入总额；同一样本重放幂等，未披露与实测 `0` 分开显示。
- **受控配额换模续跑（借鉴 `agy` Swarm `model` 切换）**：补全既有配额恢复（[task-followups.md](../../go/operator/task-followups.md)）：当任务因**已证实配额耗尽或容量不足**停在可恢复态时，允许获授权操作员通过**显式带原因的 `resume` 覆盖**切换至同一授权集合内的备选模型/档位，**保留原工作树已有改动与输入台账继续收尾**，无需推倒重建丢上下文。严禁静默切模；新模型与原因写入审计事件，并重新绑定后续 `check_binding` / `reviewer` 配置摘要。
- **迟到进度定位与合并**：按同一 `task` / `run` / 源事件 / `delivery-attempt` 串联 `采样 → 开始外发 → 发送回执 → 接收端确认` 四跳（[delivery.go](../../../internal/observer/delivery.go)）。仍在本地待发的普通进度在发送前向执行权威复核 `run` 与终态；可控消费者记录每 `run` 终态与最后展示修订，静默合并旧进度（终态、阻塞与人工决定按原策略保留）；无法确认展示顺序的渠道标注最后可证实的一跳。

### 模块 5：时间线续读、消费回执与上层主控无轮询对接
- **Trace 分页、过滤与续读**：沿用固定 watermark 分页 + checkpoint 增量读取与 **24 小时游标有效期**（[run_timeline.go](../../../internal/storage/sqlite/run_timeline.go)、[run-timeline.md](../../go/run-timeline.md)）。游标过期或来源切换时按当前权限重开窗口，按来源与事件 ID 去重，并显式标注无法补读的区间。
  - **结构化过滤回读**（借鉴 `agy` `run_workflow` `trajectory(types, min_index, max_index, last)`）：在 `trace` 查询入口支持按事件类型白名单（如仅看 `checks_finished`、`review`、`question_opened`、`worker_finished`）与窗口截取低噪声读取，大幅降低上层主控（如 `agy` / Claude Code）的上下文消耗，避免直连 SQLite。
- **事件驱动等待 / 订阅入口**（借鉴 `agy` 响应式唤醒）：在 CLI / REST / MCP 提供只读、有超时的状态变更等待或事件流订阅（如等待指定 `task_id` 集合进入终态、`waiting_input` 或 `blocked`），让上层动态编排器/脚本无需 `sleep` 轮询即可精准唤醒，同时不引入任何写副作用。
- **父任务 Receipts 累计确认**：按 `(parent_task, principal, consumer)` 维护确认位置；消费者在同一事务落盘业务效果与 `receipt_id` 去重记录。并发处理出现缺口（如 41 失败、42 成功）时，**ACK 仅推进到连续成功的末条（40）**；重启后补办 41、按 `receipt_id` 跳过已生效的 42，再以 42 累计确认。

### 模块 6：工作区分层、工具级权限裁剪、节点容量诊断与重任务槽位
- **只读 vs 隔离写工作区分层**（借鉴 `agy` `inherit / share / branch` 与 Claude Code `isolation: worktree` 分层思路）：在冻结规格与节点执行准入上，显式区分**只读分析/审阅模式**（绑定不可变 `base_commit` 只读视图或无写普通工作区，[task-workspaces.md](../../go/task-workspaces.md)，不占用写工作树配额、不产生脏工作树清理负担）与**隔离写工作树模式**（并行改代码必用隔离 worktree），从源头减少高扇出只读任务造成的工作树堆积。
- **工具级白/黑名单显式裁剪**（借鉴 Claude Code `tools` / `disallowedTools`）：在冻结 `worker_contract` / `reviewer` 中支持可选的工具能力白/黑名单（按各 provider 适配能力映射，如强制只读角色禁用写/执行类工具；不支持细粒度工具裁剪的 provider 显式标明退化为沙箱 + `Tripwire` 兜底），形成“事前工具阻断 + 事后工作树篡改绊线”双保险。
- **只读容量诊断**：将可用磁盘、内存、活跃 worker 数、宿主检查并发与采样时间纳入节点观测，与 DAG 冻结并发上限分别展示。采样过期时退回配置的保守并发并标原因；磁盘低于安全阈值时暂停新写任务准入（仅影响新写准入，不中断已运行任务，也不误伤纯只读任务）。
- **节点槽位 vs 模型端点等待分离**（吸收自 Linger）：槽位占用以 ATO 节点租约与 [slots.go](../../../internal/storage/postgres/slots.go) 为据；模型端点排队**仅在执行端提供相应证据时**并列展示（附来源与采样时间），无执行端证据时端点状态标“未知”，不改变现有准入策略。
- **有界重任务槽位**：经冻结规格声明的重步骤（编译、全量 `-race` 测试）在执行节点共享独立有界槽位，按等待年龄防饥饿；普通任务不占该类槽位。归还/回收槽位前必须核对 `run` 归属与进程处置（防 PID 复用抢占）。
- **与集群租约兼容**：复用现有 [scheduler.go](../../../internal/cluster/scheduler.go) 与 `ato_cluster.nodes` `FOR UPDATE` 容量预留；容量等待独立计数，不消耗执行失败重试额度。

---

## 3. 跨模块硬约束

1. **不可转授审批 / 防“代理洗白同意”**（借鉴 Claude Code Agent Teams 权限铁律）：凡冻结规格标记为人工验收（`manual`）、方案批准（`plan_approval`）、`EXECUTION_UNKNOWN` 恢复（`recover`）、追加预算或配额换模授权的决定，**服务端严格拒绝由同任务或同父任务链路下的执行端主体（Worker / Reviewer / 子 Agent）代签**，彻底杜绝跨 Agent 提示词注入后的“互批闭环”。
2. **滚动升级 Wire 协议兼容**：集群 `NodeWireVersion=1 / RPCVersion=2`（[rpc.go](../../../internal/cluster/rpc.go)）默认严格拒绝未知 JSON 字段（`DisallowUnknownFields` / `RejectUnknownMembers`）。任何新增心跳、节点观测、任务状态或证据字段，**必须通过显式能力头协商，并在向旧版本节点通信时剥离新字段**。
3. **权限过滤前置**：所有分页、汇总计数、双向依赖反查、回放、派发组装查看、事件订阅与 Markdown 摘要导出，必须在**分页与聚合之前**执行当前调用者权限检查（含 `ProjectGuest` / `link.Shared` 边界与 `collab_principals.active`）。
4. **渐进数据演进**：新增字段一律可选；历史任务缺失字段显式展示“未记录 / 未知”，禁止回填猜测值。仅当独立 RFC 确需新增核心持久字段时，才执行显式 SQLite / PostgreSQL schema 迁移，并覆盖旧版只读回显测试。
5. **单文档不直接派工**：每个子项进入实施前，须拆出 **≤ 250 行的短 RFC**，写清精确 DTO、schema 变更、wire 能力头、零重叠文件边界与验收命令，再派发 ATO Worker。

---

## 4. 统一实施梯队（单一全局排序）

| 梯队 | 包含模块 | 存储迁移 | 预期风险 | 验收门槛 |
| --- | --- | --- | --- | --- |
| **第一梯队**（只读高收益 + 上层主控提效，优先） | **模块 1**（逐项证据、差异可审阅性覆盖摘要、Markdown 摘要）<br>**模块 2**（双向依赖索引、泳道四问大列折叠、事项派发冲突保留上下文）<br>**模块 3**（两次 Run 对比 & `worker_dispatch_open` 组装信息只读展示）<br>**模块 5**（`trace` 按类型过滤与只读事件等待/订阅入口） | **无**（纯只读投影/查询/前端） | 低 | 零写路径改动；权限过滤、差异采集缺口、冲突刷新与只读等待超时单测通过；老任务缺字段正常回显 |
| **第二梯队**（验收门禁、预算与协作增强） | **模块 1**（确定性前置轻门禁 Fast Pre-Check、宿主机 `output_schema` JSON Schema 断言）<br>**模块 2**（两阶段 `plan_approval_required`、父任务预览路径重叠预警、可选 `fail_fast` 策略）<br>**模块 3**（分段字节基线测量与父任务事件回放）<br>**模块 4**（启动见证、硬性预算天花板 `max_turns/max_cost_usd`、单点停滞哨兵、受控配额换模续跑、迟到进度四跳合并、用量口径、只读交接包）<br>**模块 5**（`receipts` 乱序缺口回归强化） | 可选 / 极小（新增可选字段需兼容旧数据） | 中 | 覆盖 `run_timeline`、`decision_receipt`、`host_check_handoff`、`failure_dedupe` 既有套件与新增故障窗口（含不可转授审批负例） |
| **第三梯队**（工作区、工具与节点资源治理） | **模块 6**（只读 vs 隔离写工作区分层、工具级白/黑名单裁剪、节点容量诊断、低磁盘准入保护、有界重任务槽位、端点排队区分展示） | 视持久槽位而定（需 wire 能力头） | 中高 | 并发抢最后一个槽位仅 1 成功；PID 复用不可抢占；旧版节点心跳兼容 |

---

## 5. 核心故障窗口验收表（仅内核范围）

沿用临时 `HOME` / `ATO_HOME` / 合成 Git 仓库、真实 SQLite + 子进程终止及临时 PostgreSQL（若宿主机具备 `initdb`）验证：

| # | 故障注入场景 | 公开入口可观测结果 |
| --- | --- | --- |
| 1 | 停止中的父任务含 `EXECUTION_UNKNOWN` 已结算且 `child_pid=NULL` 子任务，反复触发调度 tick | `stop_observed` 事件数与 `tasks.revision` 保持恒定；`StopChild` 零额外调用且不慢扫历史事件；人工 `ato recover` 后下一 tick 结算为 `stopped` |
| 2 | 宿主已写检查终态，通知尚未入队时崩溃；重复恢复两次 | 以原 `run` / `product` / 检查事件补发；检查命令副作用共 1 次，授权路由仅 1 条逻辑通知 |
| 3 | outbox 已开始外发，外部消息 ID 尚未确认时重启 | 按原 `delivery / attempt` 对账；无外部凭证保持未知；打开工作台不触发重发 |
| 4 | 终态回执已展示，随后重放旧 run 的普通进度 | 本地队列复核终态后静默；可控接收端仍显示终态；有效新 run 独立展示；未知一跳显式标注 |
| 5 | 子 run 已结算，父 checkpoint 尚未登记 | 看板明确显示“等待父任务登记产物”；同一代次只登记 1 次；旧代次迟到回执不推动新代次 |
| 6 | 同名产物（`report.md`）普通新增候选 vs 显式子树重建 | 普通候选保留已验收版本为主入口；重建后当前代次标“待验”，旧版本仅历史可读，下游拒绝旧版 |
| 7 | 导出 Markdown 摘要时产物/修订变化，或查看者失去附件权限 | 提示刷新或标不可用；导出结果不含受限正文、凭据或临时签名 URL；保留中止/前台结案区分 |
| 8 | 仅获取 PID 但协议握手失败 | 启动时间线标“启动尚未证实”与缺失阶段；不自动拉起第二个 worker |
| 9 | STOP 后进程重启 | STOP 保持生效；若登记子进程仍存活，继续显示清理待完成 |
| 10 | `trace` 翻页期间新增事件，或游标超过 24 小时 | 首窗口固定 watermark；过期重同步按当前权限重开并标注无法补读区间 |
| 11 | 父任务 `receipts` 已 ACK 至 40；41 失败、42 已生效后重启，且 ACK 应答丢失 | 缺口期间确认位置停在 40；重启补办 41、按 `receipt_id` 跳过 42，再累计 ACK 至 42；业务效果各 1 次 |
| 12 | 两个任务争抢最后一个重任务槽位；回收期间发生 PID 复用 | 仅一方获准预留；PID 复用无法误释放/抢占槽位；容量等待不计入失败重试次数 |
| 13 | 新版节点向不支持新能力头的旧版 `NodeProxyServer` / 节点发送心跳 | 能力协商剥离新增字段，不触发 `DisallowUnknownFields` 导致整条心跳被拒 |
| 14 | 两位操作者并发点击事项「派发」，落后方收到 `IssueConflict`；或首次响应丢失后用原键重试 | 落后方保留表单上下文并刷新出最新修订与已有派发回执，不自动重发；原键重试返回原派发记录且任务数不增 |
| 15 | 父任务并行子项声明重叠路径（`internal/provider` 与 `internal/provider/dsh.go`）与未声明子项混排 | 预览标出重叠成员与路径，未声明子项标“范围未知”；不阻断显式确认后的隔离工作树派发 |
| 16 | 差异采集截断/含二进制文件；`ProjectGuest` 或普通读主体查看 `worker_dispatch_open` 派发详情 | 差异区显示可审阅文件数与采集缺口（不误报“零改动”）；派发详情仅返回组装摘要，`ProjectGuest` 无法展开原文，SQLite `events` 表不写入 128 KiB 原文 |
| 17 | 配额耗尽任务经显式 `resume` 换用授权备选模型，或换用未授权模型 | 授权备选模型保留既有工作树改动续跑并落审计事件与新配置绑定；未授权模型被拒且不启动新 run |
| 18 | 启用 `fail_fast` 的父任务关键子项终态失败；事件等待订阅者在等待期间权限被撤销 | 父调度器自动向仍在跑的同代次无关子项发标准 `STOP`；权限被撤销的订阅者立即断开，不得泄露后续事件 |
| 19 | Worker 越出冻结 `scope` 白名单或残留禁用临时目录后回报 `completed`；或触发 `max_turns / max_cost_usd` 上限 | 前置轻门禁直接退回精确缺项，零重型 `-race` 消耗、零审阅轮次消耗；预算触顶发标准 `STOP` 并保留工作树待操作员追加预算后 `resume` |
| 20 | 启用 `plan_approval_required` 时 Worker 试图直接改写文件，或同链路子 Agent 试图代签人工 `plan_approval / manual` 决定 | 方案未批准前写权限处于只读阻断态；任何执行端主体代签人工/方案审批均被服务端拒绝（`FORBIDDEN`），零审批落账 |

---

## 附录 A：外部参考项目与许可证合规清单（9 仓 + `agy` / Claude Code 互补对照）

> **洁净室声明**：以下外部项目与平台仅作为**公开架构思路参考**，ATO（[MIT 许可证](../../../LICENSE)）所有实现均须独立编写，**禁止直接拷贝外部源码、脚本、素材或提示词模板**。

| 参考对象 | 锁定快照 | 主要借鉴点（仅限本文保留范围） | 许可证状态 |
| --- | --- | --- | --- |
| **Antigravity CLI (`agy`)** | 本机内置编排能力 | `output_schema` 宿主机断言、只读/写工作区分层、`fail_fast`、受控配额换模、单点停滞哨兵、按类型过滤 `trace` 与无轮询事件等待 | 专有平台能力对照（仅架构概念互补，无源码引用） |
| **Claude Code** | 公开官方编排特性（Subagents / Agent Teams / Plan Mode / Hooks） | `plan_approval_required` 两阶段只读→可写门禁、确定性前置轻门禁（Fast Pre-Check）、`max_turns / max_cost_usd` 硬预算上限、工具级白/黑名单裁剪、不可转授审批防同意洗白 | 专有平台能力对照（仅架构概念互补，无源码引用） |
| **Dori** (`sisyphuslabs/dori-superagent`) | `9c3b095` | 启动见证、freshness、host guard / heavy slot、收尾清点 | **Sustainable Use License 1.0**（非 OSI 开源，严禁直接引入源码） |
| **Linger** (`simplexai-labs/linger`) | `92989ff6` | 按 attempt 派发组装回看、分段字节基线、节点槽位与端点等待分离 | **修改版 Apache 2.0**（附托管服务与前端标识等限制，严禁直接引入源码） |
| **Dim** (`arcships/dim`) | `6ee758ad` | 分页/增量续读、用量/上下文口径、故障窗口验证方法 | **待复核**（未联网校验，按洁净室参考处理） |
| **SoduWork** (`mdiri-ai/SoduWork`) | `405c26cf` | 固定版本逐项证据、可复制验收摘要、迟到通知定位 | **待复核**（未联网校验，按洁净室参考处理） |
| **SudoWork** (`sudoprivacy/sudowork`) | `039fe8d` (`v0.2.20`) | 双向依赖视图、泳道四问、静默与断连区分、同名制品聚合 | **待复核**（未联网校验，按洁净室参考处理） |
| **Ruflo** (`ruvnet/ruflo`) | `c61201eb` | 两次 run 对齐比较、父任务事件回放 | **待复核**（未联网校验，按洁净室参考处理） |
| **OpenPals** (`chishan-ai/openpals`) | `a0343cc8` (`v0.2.9`) | 事项派发冲突上下文保留、并行写入路径组件重叠预警 | **待复核**（未联网校验，按洁净室参考处理） |
| **CCG Workflow** (`fengshao1227/ccg-workflow`) | `310c23c8` (`3.7.6`) | 并行修改范围预警思路（与 OpenPals 统一为路径组件前缀比对） | **待复核**（未联网校验，按洁净室参考处理） |
| **Agent Teams AI** (`777genius/agent-teams-ai`) | `94ab220c` | 差异可审阅性覆盖摘要（区分可逐行审阅、二进制、采集缺口与完整零改动） | **待复核**（未联网校验，按洁净室参考处理） |

---

## 附录 B：外部适配器实现安全清单（不在 ATO 内核实现）

若后续在仓库外编写独立 backlog 控制器、PR 发布者或通知消费者，保留原稿中以下高价值工程约束：

1. **发布状态机**：外部动作落盘 `planned → issued → verified / failed / unknown`，使用稳定 `operation_key`；响应丢失先读远端对账，严禁盲目重推。
2. **GitHub PR 防换头与防改投现实约束**：GitHub REST Merge API（`PUT /pulls/{n}/merge`）与 GraphQL `enqueuePullRequest` **仅能原子约束 `head` SHA（`sha` / `expectedHeadOid`），不支持原子校验 `base` 分支**。需结合 **Ruleset / 分支保护** 或 **目标分支专属 Merge Queue** 防止改投；不具备严格约束的仓库须改为人工确认或明确启用兼容复核策略。
3. **URL 可用性探活防 SSRF**：校验 allowlist origin、路径与重定向目标之外，必须阻断解析到 loopback / RFC 1918 / link-local（`169.254.169.254`）的 IP（防 DNS rebinding），设置超时与响应体上限，禁止转发默认凭据/Cookie。
4. **外部附件 / 转写 / Hook**：限制下载大小与 MIME 类型、防路径穿越，并在外发给第三方服务前执行敏感凭据脱敏。
