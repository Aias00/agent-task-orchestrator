# 团队工作流与退修

## 启用和身份

在已初始化的 Go 本机任务库上运行 `ato system collaboration-schema`。升级把协作侧库从 v1 迁到 v2，保留事项、事件游标、请求回执和派发意图。`ATO_PROJECT_CONTROL_ID` 默认是 `local`。接入已有侧库时使用它原来的控制端 ID。PostgreSQL 控制端使用 `ato cluster collaborate --config controller.json migrate`，集群任务库的版本独立管理。

本机命令沿用 `@local`。配置服务器或 MCP 后，用 `ato project collaborate principal --id alice --kind human` 注册对应的已认证主体。集群使用 `ato cluster collaborate --config controller.json principal --id alice --kind human`。用 `--active=false` 可停用此主体的协作访问。通过 `project_member` 可在单个项目内撤权。服务身份可以获得项目和 Agent 使用权，人工交接和退修决定要求已登记的 human。带 `read` 和 `human` 的审阅凭据可处理工作流，批准退修仍需原生任务的控制授权。

本机 `ato serve` 和 `ato cluster scheduler` 会处理持久派发队列。本机 CLI 可用 `ato project collaborate dispatch-pending` 处理一批，处理网络主体的意图时可传同一个 `--config`。父任务继续由本机 `ato system parent-scheduler` 或集群 scheduler 执行。

## 固定资源和节点选择

在 `POST /api/v1/projects/{project_id}/team/{kind}` 上提交 `name`、`expected_revision` 和 `body`。用 `Idempotency-Key` 提供重放键。新名称的预期修订为 `0`，更新会创建下一版。`GET` 支持按 `name` 和 `revision` 查历史。`kind` 支持 `skill`、`agent`、`squad` 和 `workflow`。

- Skill 保存 `source`、`source_revision`、`text` 和计算出的 `sha256`。来源与版本由资料提供者声明，ATO 固定实际提交的文本并核验可选的 `sha256`。可在 Skill 中保留仓库路径与 commit，或外部资料的名称与修订。执行使用已存文本，无需在宿主安装 Skill。
- Agent 固定 `provider`、`model`、`protocol`、`role`、`instructions`、`repositories`、可选的 `nodes` 和 `capabilities`，以及按 `{name, revision}` 引用的 `skills`。`users` 供使用，`managers` 可更新指令、模型和 Skill 选择。项目管理员管理授权与 placement 范围，并可用 `disabled` 停用 Agent。队列送达原生任务权威前重查这些授权。原生任务已受理时可沿原请求键核对。
- `POST /api/v1/projects/{project_id}/agent-preview` 接受 `agent` 固定引用和 `repo`。按当前仓库及节点授权检查安装诊断、provider、角色、协议、可用容量和节点在线状态。项目管理员可查看实际拼装的角色指令。能力包括 `start`、`resume`、`stop`、`read_only_review` 和 `live_input`。`resume` 对应 ATO 的材料与工作树恢复。实时补充还要求当前节点有可读的能力见证。任务规格由原有 validate/submit 作最终校验。
- 通过 `POST /api/v1/issues/{issue_id}/dispatches` 提交 `expected_revision`、`repo`、`spec`、`purpose` 及可选的 `agents` 数组。每项有 `agent` 固定引用，父任务可另传 `child`。联合审阅指定 `reviewer` 成员键。省略 `child` 选中最终验收所在规格。已有的 placement 必须满足选择。集群的单任务、子任务和 final 可从候选冻结节点；父任务仍明确声明 `integration_node_id`。台账保留选择并校验节点实例，节点失联沿原生准入与恢复规则处理。

## 分派与退修

节点选择与派发分别核对配置版本、授权、节点实例和能力。实际能力约束包括 Agent 配置和本次分工的声明。独立任务的阶段推进和续办使用当前 run 和产物绑定的宿主检查、已配置审阅和人工决定。技术检查和审阅通过但仍待人工验收时，仅满足 `verified` 门槛。产物更新后由新版本重新取得合同要求的决定。

Squad 声明 `leader` 和 `members`。工作流模板固定 Squad 修订，声明 `escalation` 和顺序 `stages`。每个阶段指定 `stage`、可选 `assignee`、`gate` 以及可选的 `return_to`。可用的 gate 为 `handoff`、`verified`、`passed`。产品门槛默认使用关联根任务，可用 `member` 绑定某个子任务键或 `__final__`。最后一阶段为 `archived`。采用模板后，模板及 Squad 修订会固定在事项上。撤销经办人项目访问时，待办交回有效 Squad 负责人、升级人或工作区所有者，时间线记录变更。反复互转也会升级给负责人。

在 `POST /api/v1/issues/{issue_id}/workflow` 使用以下动作。每次写入都带 `expected_revision` 和幂等键。`GET` 返回当前阶段、经办人、模板版本和可见的退修状态。

1. `adopt` 带 `template`。`handoff` 带 `to` 和 `reason`，`to` 为空时交回负责人。`advance` 带 `reason`，产品门槛阶段还要带 `target` 和 `product_id`。
2. `POST /api/v1/issues/{issue_id}/workflow/evidence` 接受 `target`。用返回的 `graph_revision`、`epoch`、`generation`、`run_id` 和 `product_id` 绑定 `propose_repair`。`repair` 内传 `target`、`expected_graph_revision`、`expected_epoch`、`generation`，以及已出现的 `run_id`、`product_id` 和可选的 `criterion`。附上退修 `reason`。可选 `repair_child` 将一个同合同、同节点的修复节点插在目标之前，继承目标的前置依赖。留空时按原图重建。预览展示受影响分支、会撤销的决定、保留的产品、合同摘要和 placement。
3. 原生任务所有者用 `apply_repair`、批准理由和新的幂等键确认。引擎在同一父任务租约、STOP、图版本、run、generation 与产品围栏下提交，拒绝影响仍活跃或执行未知的分支。预览后新增或变化的受影响产品和人工决定要求重新提案。审批回执、修复节点索引和图修订在 DAG 权威事务内保存。已撤销的验收留在旧代次。修复通过后才重建该分支和 final，其他分支保留固定产物。
4. 审批返回丢失时重发原请求正文及原键。项目管理员可用 `reconcile_repair` 从 DAG 权威找回回执，或取消尚无 DAG 回执的批准。未批准的提案可以 `cancel_repair`。两库各自保留独立回执。正在排空的协作存储仍允许对账。

独立任务可以为当前已结算且阻塞的可核对产物发起同合同退修。提案携带 `target.task_id`、`run_id`、`product_id` 和理由，图版本字段为零。批准后，原生输入接口记录绑定产物的退修材料，原生恢复接口检查该 run 与持久 STOP，然后启动同一任务的新 run 或返回集群命令回执。事项回到模板的 `return_to`，并使用该阶段当前有效经办人。批准响应丢失后，仍有权限的原批准人可在活动模式用原键重放。当前项目管理员在活动或排空模式可用 `reconcile_repair` 按原批准键查询原生回执。查到受理就登记结果，确认恢复尚未发出时记录终止，保留已经存下的补充材料修订。结果不明时保留未结算状态。

客户端可以通过 `GET /api/v1/issues/{issue_id}/task-links` 找到已关联的根任务，并经原有状态接口定位 child 与 final。旧任务可以通过事项的 `task-links` 入口显式关联。Go 会继续读取历史任务。Python 仍能处理已有格式的图。已修订的图要求 Go 调度和读取权威状态，本机父任务降级会拒绝这类记录。

## 入口与可嵌入组件

CLI 和 MCP 使用相同的应用操作。例如 `ato project collaborate team_workflow_action --json request.json` 对应 `ato_team_workflow_action`。集群 CLI 使用 `ato cluster collaborate --config controller.json team_workflow_action --json request.json`。JSON 参数包含 `issue_id` 或 `project_id`，需要重放时保留 `request_id`。CLI 接受 `--json -` 从标准输入读取。可从 REST 的 `/api/v1/openapi.json` 或 MCP 的工具目录发现操作。

工作台可打包 [team-workflow.js](../../internal/presentation/web/team-workflow.js)。`<ato-issue-workflow issue-id="…">` 提供经办人、交接、阶段完成、退修预览、批准和恢复。`<ato-agent-pool project-id="…" repo="…">` 提供 Skill 来源、能力和节点预览。宿主可在连接组件前设置 `request(path, init)`，通过自己的已登录会话或同源代理请求 API。
