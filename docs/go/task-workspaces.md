# 普通任务与项目协作

Go 单机任务可以只提交工作目标和材料。执行机为每个任务创建私有工作区，内部使用空 Git 基线和现有 worktree 实现检查、审阅、输入快照与产物留存。每个任务有独立 Git 元数据。备份时一并保留任务库、持久状态目录下的 `task-workspaces`、工作树及产物。恢复执行时使用任务记录绑定的原路径。软件任务和 DAG 继续使用注册过的 Git 仓库、冻结引用及原授权。集群任务仍使用集群仓库和节点放置，普通任务可连接单机 REST 或 MCP 服务执行。

把下列内容保存为 `report.json`。

```json
{
  "schema_version": 1,
  "worker_contract": {
    "objective": "整理样例材料，把摘要写到 report.md",
    "scope": "当前任务工作区",
    "authorization": "读取任务材料并在工作区写入报告",
    "acceptance": [
      {"id": "report", "kind": "manual", "description": "摘要覆盖提供的三条信息"}
    ]
  },
  "materials": ["样例一", "样例二", "样例三"]
}
```

`materials` 是可选的纯文本列表，最多八项，每项最多 8192 字节，连同输入封装合计最多 24 KiB。它们在首次运行登记前原子写入输入台账，可用任务 ID 回读。Agent 可用 `worker_contract.agent` 选择，独立 reviewer 及验收沿用普通任务合同。Agent 将报告、图表和外部结果链接写为工作区文件。凭据用执行机现有凭据配置。文件级 Git 基线引用、共享环境链接、路径形式 reviewer 说明以及 host Git 自动提交留给 Git 任务。

首次使用新的 `ATO_HOME` 时，先执行 `ato system initialize --target local --confirm`。

```sh
ato project validate --spec report.json
ato run --spec report.json --request-id report-2026-12-01
ato status TASK_ID
ato inbox TASK_ID
ato answer TASK_ID --question-id QUESTION_ID --answer '补充说明'
ato stop TASK_ID
ato resume TASK_ID
ato artifact TASK_ID
ato artifact-read TASK_ID --artifact-id ARTIFACT_ID --offset 0
```

人工问题用 `ato answer` 按问题 ID 回答，追加材料用 `ato input-add`，人工验收使用任务返回的验收 occurrence。产物清单提供 `ID`、`Bytes` 和 `PatchSHA`，分段读取返回 base64 的 `Data`、`ChunkSHA` 和 `NextOffset`。将片段按偏移拼接成 Git binary patch，可在空目录应用以取回文件。工作台「任务」也可以直接下载补丁。产物导出要求任务进程已空闲，读取之前导出的产物仍需任务读权限。

## REST、MCP、工作台和渠道

- 配置 `ato serve` 或 `ato mcp --stdio` 的单机主体权限时，有权提交普通任务的主体使用 `"task_workspaces": true` 和 `control` scope。仅使用普通任务的服务及主体可以省略 `repositories`。REST `POST /api/v1/validate` 与 `POST /api/v1/tasks` 接收 `{"spec": {...}}`。提交、停止、恢复等写操作携带 `Idempotency-Key`。MCP 使用 `ato_validate` 和 `ato_submit`，后者提供 `request_id`。
- 使用返回的 `task_id` 访问 `/api/v1/tasks/{task_id}`、`/surface`、`/inbox`、`/inputs`、`/artifact` 和 `/artifacts/{artifact_id}?offset=0`。同一主体可跨 REST 与 MCP 重放请求。新主体的任务隔离由持久绑定决定，个人浏览器会话可以按配置代理指定主体的任务。
- 用个人凭据登录 `/workbench`，从「任务」提交和打开详情。已建立的项目可在事项派发或任务模板中使用相同的 spec，保留任务链接和运行、用量、费用视图。身份配置的 `task_workspace_owners` 可把这些任务的访问按 scope 授给个人凭据，例如 `["reports-bot"]`。按需授予 `read`、`control` 或 `human`，三个 scope 继续各自检查。
- 飞书和 Telegram 的单机会话路由可省略 `repo`、`node` 及 spec 的 `repo`、`base_ref`。路由仍显式配置可信发送者、模板和 ATO 服务凭据，该凭据使用上述 workspace 授权。查询状态和追加材料沿用已送达的 task ID。配置 `task_web_url` 可从回复打开个人任务页并处理授权范围内的回答、停止、恢复与验收。飞书会话操作中的普通派发以 `ATO 操作 submit {"request":"…"}` 使用配置的模板。
- 外部调度、Git 事件、历史交付和预览的切换步骤见 [历史记录与外部交付](../trigger-vcs.md)。

储存复用现有任务、输入和协作表，无需迁移任务库。普通任务的工作区为原生单机类型。提交方持有服务端本来用于信任 task spec 与验收命令的授权。普通任务、省略 repo 的项目派发及服务委派均使用该单机权威。
