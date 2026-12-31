# 任务级 Agent、交接与退修

## 启用和身份

在已初始化的 Go 本机任务库上运行 `ato project migrate --confirm`，PostgreSQL 控制端运行 `ato cluster project-migrate --config controller.json --confirm`。协作库 v5 保留事项、事件游标、请求回执和派发意图。`ATO_PROJECT_CONTROL_ID` 默认是 `local`。接入已有侧库时使用它原来的控制端 ID。任务库版本独立管理。

本机命令沿用 `@local`。配置服务器或 MCP 后，用 `ato project collaborate principal --id alice --kind human` 注册对应的已认证主体。集群使用 `ato cluster collaborate --config controller.json principal --id alice --kind human`。用 `--active=false` 可停用此主体的协作访问。通过 `project_member` 可在单个项目内撤权。服务身份可以获得项目和 Agent 使用权，人工交接和退修决定要求已登记的 human。带 `read` 和 `human` 的审阅凭据可处理工作流，批准退修仍需原生任务的控制授权。

本机 `ato serve` 和 `ato cluster scheduler` 会处理持久派发队列。本机 CLI 可用 `ato project collaborate dispatch-pending` 处理一批，处理网络主体的意图时可传同一个 `--config`。父任务继续由本机 `ato system parent-scheduler` 或集群 scheduler 执行。

## 固定资源和节点选择

在 `POST /api/v1/projects/{project_id}/team/{kind}` 上提交 `name`、`expected_revision` 和 `body`。用 `Idempotency-Key` 提供重放键。新名称的预期修订为 `0`，更新会创建下一版。`GET` 支持按 `name` 和 `revision` 查历史。`kind` 支持写入 `skill`、`agent`、`squad`。历史 `workflow` 修订仍可读。

- Skill 保存 `source`、`source_revision`、`text` 和计算出的 `sha256`。来源与版本由资料提供者声明，ATO 固定实际提交的文本并核验可选的 `sha256`。可在 Skill 中保留仓库路径与 commit，或外部资料的名称与修订。执行使用已存文本，无需在宿主安装 Skill。
- Agent 固定 `provider`、`model`、`protocol`、`role`、`instructions`、`repositories`、可选的 `nodes` 和 `capabilities`，以及按 `{name, revision}` 引用的 `skills`。`users` 供使用，`managers` 可更新指令、模型和 Skill 选择。项目管理员管理授权与 placement 范围，并可用 `disabled` 停用 Agent。队列送达原生任务权威前重查这些授权。原生任务已受理时可沿原请求键核对。
- `POST /api/v1/projects/{project_id}/agent-preview` 接受 `agent` 固定引用和 `repo`。按当前仓库及节点授权检查安装诊断、provider、角色、协议、可用容量和节点在线状态。项目管理员可查看实际拼装的角色指令。能力包括 `start`、`resume`、`stop`、`read_only_review` 和 `live_input`。`resume` 对应 ATO 的材料与工作树恢复。实时补充还要求当前节点有可读的能力见证。任务规格由原有 validate/submit 作最终校验。
- 通过 `POST /api/v1/issues/{issue_id}/dispatches` 提交 `expected_revision`、`repo`、`spec`、`purpose` 及可选的 `agents` 数组。每项有 `agent` 固定引用，父任务可另传 `child`。联合审阅指定 `reviewer` 成员键。省略 `child` 选中最终验收所在规格。已有的 placement 必须满足选择。集群的单任务、子任务和 final 可从候选冻结节点；父任务仍明确声明 `integration_node_id`。台账保留选择并校验节点实例，节点失联沿原生准入与恢复规则处理。

## 分派与退修

在事项编辑与指派入口更新阶段和经办人。历史 Squad、模板与阶段记录可供交接参考。新交接可以直接指定拥有项目访问权的成员。

在 `POST /api/v1/issues/{issue_id}/workflow` 使用以下动作。每次写入都带 `expected_revision` 和幂等键。`GET` 返回历史模板和可见的退修状态。

1. 在事项指派入口显式交接并填写原因。已有流程或退修记录也可用 `handoff` 指定 `to` 和 `reason`。事项阶段的变动由操作员或外部业务系统提交。
2. `POST /api/v1/issues/{issue_id}/workflow/evidence` 接受 `target`。用返回的 `graph_revision`、`epoch`、`generation`、`run_id` 和 `product_id` 绑定 `propose_repair`。`repair` 内传 `target`、`expected_graph_revision`、`expected_epoch`、`generation`，以及已出现的 `run_id`、`product_id` 和可选的 `criterion`。附上退修 `reason`。可选 `repair_child` 将一个同合同、同节点的修复节点插在目标之前，继承目标的前置依赖。留空时按原图重建。预览展示受影响分支、会撤销的决定、保留的产品、合同摘要和 placement。
3. 原生任务所有者用 `apply_repair`、批准理由和新的幂等键确认。引擎在同一父任务租约、STOP、图版本、run、generation 与产品围栏下提交，拒绝影响仍活跃或执行未知的分支。预览后新增或变化的受影响产品和人工决定要求重新提案。审批回执、修复节点索引和图修订在 DAG 权威事务内保存。已撤销的验收留在旧代次。修复通过后才重建该分支和 final，其他分支保留固定产物。
4. 审批返回丢失时重发原请求正文及原键。项目管理员可用 `reconcile_repair` 从 DAG 权威找回回执，或取消尚无 DAG 回执的批准。未批准的提案可以 `cancel_repair`。两库各自保留独立回执。正在排空的协作存储仍允许对账。

独立任务可以为当前已结算且阻塞的可核对产物发起同合同退修。提案携带 `target.task_id`、`run_id`、`product_id` 和理由，图版本字段为零。批准后，原生输入接口记录绑定产物的退修材料，原生恢复接口检查该 run 与持久 STOP，然后启动同一任务的新 run 或返回集群命令回执。批准回执保留事项当前的业务阶段与经办人。批准响应丢失后，仍有权限的原批准人可在活动模式用原键重放。当前项目管理员在活动或排空模式可用 `reconcile_repair` 按原批准键查询原生回执。查到受理就登记结果，确认恢复尚未发出时记录终止，保留已经存下的补充材料修订。结果不明时保留未结算状态。

客户端可以通过 `GET /api/v1/issues/{issue_id}/task-links` 找到已关联的根任务，并经原有状态接口定位 child 与 final。旧任务可以通过事项的 `task-links` 入口显式关联。Go 会继续读取历史任务。Python 仍能处理已有格式的图。已修订的图要求 Go 调度和读取权威状态，本机父任务降级会拒绝这类记录。

## 根据最终失败定向返工

在主关联事项上，先读父任务 `GET /api/v1/tasks/{parent_id}?overview=true` 中的 `final_repair`。只有当前最终运行的宿主检查失败或已核实的退修意见可以作为依据。再向事项的 `workflow/evidence` 提交所选成员的 `target`，取得该成员的当前绑定。成员由人选择，需求映射仅用于定位。环境故障先修复环境，集成冲突走原冲突处理流程。

以下是向同一个 `POST /api/v1/issues/{issue_id}/workflow` 提交的两个请求。示例中的标识、修订、代次和摘要均须替换为实际返回值。每次操作使用独立的 `Idempotency-Key`。

先提交提案。`expected_revision` 取事项当前修订，`repair` 的图修订和运行绑定取自成员证据，`repair.final` 的运行绑定与回执来自最终失败。

```json
{
  "action": "propose_repair",
  "expected_revision": 3,
  "reason": "补上空页处理并核对分页次数",
  "repair": {
    "target": {"task_id": "<parent_id>", "child_task_id": "<member_id>"},
    "expected_graph_revision": 0,
    "expected_epoch": 1,
    "generation": 0,
    "run_id": "<member_run>",
    "product_id": "<member_product>",
    "final": {
      "final_run_id": "<final_run>",
      "final_generation": 0,
      "parent_criterion": "page-budget",
      "receipt_id": "<failed_check_receipt>"
    }
  }
}
```

若依据为审阅意见，保留 `final_run_id` 和 `final_generation`，以字符串 `review_id` 或 `group_id` 二选一替换 `parent_criterion` 和 `receipt_id`。可附 `finding_id`，该意见必须在当前审阅中唯一可查。`criterion` 如有填写，指成员自身的验收项。

保存只增加事项记录。核对响应中的 `repair.preview`，其中 `affected` 包括尚无正式产物的最终运行，`withdrawn` 和 `retained` 分别列出将撤销和保留的产物。逐项核对运行、代次、输入清单、材料修订、提交和人工批准。`blocked` 非空时不能执行。任务所有者确认后，使用**更新后的事项修订**和原样复制到顶层的 `repair.preview.impact_sha256` 提交第二次决定。

```json
{
  "action": "apply_repair",
  "expected_revision": 4,
  "reason": "已核对修复、基准测试和最终验收会重跑，说明文档保留",
  "impact_sha256": "<repair.preview.impact_sha256>"
}
```

确认需要主关联所有者的原生任务控制权、项目写权限和当前相关证据访问权。时间线、待办和旧请求回放也会按当前授权过滤。提案保存后，材料、图、运行、产物、审批或最终失败依据发生变化时，旧确认不能执行。收到 `STALE_REQUEST` 后刷新事项和失败证据，未批准的旧提案仍在时先用 `cancel_repair` 撤销。收到 `repair.receipt` 说明图修订和返工材料已登记，最终验收须在新集成版本上重新完成。响应丢失沿用原键核对，避免重复发起。

## CLI、REST 与 MCP 入口

CLI 和 MCP 使用相同的应用操作。例如 `ato project collaborate team_workflow_action --json request.json` 对应 `ato_team_workflow_action`。集群 CLI 使用 `ato cluster collaborate --config controller.json team_workflow_action --json request.json`。JSON 参数包含 `issue_id` 或 `project_id`，需要重放时保留 `request_id`。CLI 接受 `--json -` 从标准输入读取。可从 REST 的 `/api/v1/openapi.json` 或 MCP 的工具目录发现操作。
