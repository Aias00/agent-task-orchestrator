# 继任任务操作

适用于已启用继任功能的 Go CLI 和 schema 9。操作发起方需要有权查看证据、续办任务并在原位置提交。更换审阅者另需维护权限。允许原审阅者接手实现，也可保留原审阅配置。接手改变角色选择，保留原任务范围、基准提交、验收要求和审阅规则。

## 预览、确认与查回执

先查看状态和待处理项。仅对已结算的受阻或停止任务接手。运行中的任务需要由有权限的操作人按原流程停止并等待结算。父图操作从父任务发起。执行器仍存活、存在未确认的副作用或预算不足时，先核查原运行。

以下示例在空的私有目录中运行。将 `TASK_ID` 设为原独立任务 ID，或将其设为父 ID 并同时设置 `CHILD_TASK_ID`。选择原合同和执行位置允许的 agent。

```sh
umask 077
jq -n --arg id "$TASK_ID" --arg child "${CHILD_TASK_ID:-}" \
  '{task_id:$id, agent:{kind:"claude"}} +
   (if $child=="" then {} else {child_task_id:$child} end)' > change.json
ato successor preview change.json > preview.json
jq -e '.ok and .data.expected' preview.json
jq '.data | {changed_fields, budget_version, impact, handoff_options}' preview.json
```

- 省略 `reviewer` 会沿用有效配置。如要同时更换，在 `change.json` 中提供完整的规范化 `reviewer`。只更改对应的 agent，保留成员、轮数及清单。
- 需要材料时，从 `handoff_options` 选取引用，添加 `handoff_refs` 数组。每项包含原样复制的 `ref` 和 `recipient`。作者用 `author`，单审用 `reviewer`，面板成员用 `reviewer:成员ID`。每次变更后重新预览。实际派发前会复核内容和收件人权限。后续再次接手需要重新选择。
- 核对 `changed_fields` 和父图的 `impact`，包括需要重验的下游。预览只读。诊断和材料建议不会自动派发。

确认后为此次操作选择新的请求键，完整复制最近一次预览的 `expected`。以下 `create` 会提交变更，符合运行条件时会派发。

```sh
jq -e --slurpfile preview preview.json --arg key "$REQUEST_ID" \
  'select($preview[0].ok and $preview[0].data.expected) |
   . + {request_id:$key,expected:$preview[0].data.expected}' change.json > create.json
ato successor create create.json
jq '{task_id,request_id} + (if has("child_task_id") then {child_task_id} else {} end)' \
  create.json > lookup.json
ato successor lookup lookup.json
```

集群对应命令为 `ato cluster successor --config "$CLUSTER_CONFIG" preview change.json`，确认与查询同样在配置路径后填写动作和文件。使用该控制器配置指定的 CLI 主体。禁止在请求内指定身份、预算组或替换完整合同。

若创建响应丢失，先用同一主体查回执。原样重试 `create` 可核对同一提交，单机已准备且未保留启动权的运行可继续派发。相同键修改参数会冲突。预览失效时重新读取状态并确认新预览，不能手改摘要绕过检查。

独立任务查回执的 `successor`，用新 ID 查运行状态。成员查 `child_task_id` 与 `generation`，从父任务查进度。父图处于 STOP 时，接手不会解除暂停。受影响的下游和最终验收必须重新完成。回执仅证明接手提交成功。执行失败、验证失败、审阅返工、单指纹限制和已批准的追加轮次沿同一逻辑节点继承，兄弟节点各自记账。

## 节点接入与升级

控制面和需要接手的节点均需支持继任协议。直连 PostgreSQL 的执行节点另配 `budget_controller_url` 指向已认证的控制面，可带 `/cluster` 前缀。优先用 HTTPS，需要时通过 `budget_ca_file` 指定 CA。仅当目标是本机回环 IP 时可显式设置 `budget_allow_http` 为 true。代理节点复用 `controller_url`。保留原节点令牌，执行器通过运行专用通道请求记账。旧版节点不能作为继任目标。

升级前备份并排空运行。按[最小权限示例](../../examples/deploy/postgres/least-privilege-roles.sql)中的 Successor authority 段检查增量。控制面需要 12 张预算表的 SELECT 和 INSERT，以及其中 7 张表指定列的 UPDATE。执行节点无需继任表权限，控制面无需 DELETE 或执行端的 budget_delivery 写权限。已有继任记录时，回退前需先核对执行权和未结算事件，避免旧版服务接管已入链任务。

[设计与验证场景](../successor-task-design.md)
