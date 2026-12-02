# 外部调度、交付与历史记录

Go 的新入口使用普通任务协议。外部系统自行验证 webhook、解释事件和安排周期，将授权后的规格提交到 `POST /api/v1/tasks`，或对已掌握的任务 ID 调用 `POST /api/v1/tasks/{task_id}/resume`。需要事项关联时使用 `POST /api/v1/issues/{issue_id}/dispatches`。服务凭据按任务、项目、仓库和节点授权，使用由外部事件 ID 派生的稳定 `Idempotency-Key`。REST 和 MCP 支持相同任务接口。外部调度器维护业务去重与事件关联，ATO 继续维护任务队列、运行、重试、超时和 DAG。

部署新版时从 `serve`、`mcp`、`cluster serve`、`cluster scheduler` 的启动参数移除 `--automation-config`，并停止旧的 `ato automation serve-webhooks` 服务。代理可以删除旧 Git 自动化 webhook 路径。飞书和 Telegram 入口继续指向 `ato-webhook`。

## 历史回执和未结事项

- 工作台「历史自动化投递」及项目的 `GET …/trigger-rules`、`GET …/trigger-rules/{rule_id}`、`GET …/trigger-rules/{rule_id}/deliveries` 保留规则版本和投递事实。具备项目管理和原仓库控制权限的操作员可对指定回执调用 `POST …/deliveries/{receipt_id}/reconcile`。未执行的旧请求结为交接，已执行的请求按原生回执核对，缺少见证时保留未知。新任务可由外部系统在核对后经普通 API 显式提交。
- 原有 Git 交付在工作台「历史 Git 交付」、`GET /api/v1/issues/{issue_id}/vcs`、`GET /api/v1/tasks/{task_id}/vcs` 和 `GET /api/v1/vcs/{receipt_id}` 可查。对仍待结算的记录，具备项目管理和任务控制权限的操作员可从单条回执读取外部核对标记，在外部确认相关请求后通过 `POST /api/v1/vcs/{receipt_id}/settle` 提供 `url` 或 `error`。旧关联、事实、原始请求和标记保持可查。结算调用只写协作记录。旧配置的 `control_id` 可继续用于 `ato automation ... --config old.json`，历史读写无需供应商凭据。
- 新交付由 Agent 或授权外部工具创建。工作区报告可以直接附上链接与错误。事项下也可以调用 `POST /api/v1/issues/{issue_id}/deliveries`，携带 `revision`、主链接的 `task_id` 和 `url` 或 `error`。结果进入有事项和任务读权限的时间线。链接作为文本记录保留，ATO 不发请求读取目标页面。
- 项目资源仍可捕获、列出和撤销输入快照。旧环境可用原任务、资源和节点绑定读取状态、停止及清理。客户端重放已登记的准备或启动键只核对原回执。工作台在关联资源下提供清理，CLI 可用 `ato project resources stop|cleanup --args …`，REST/MCP 保留 `project_resource_action`。新预览在外部运行，通过任务报告或事项交付记录链接。
- 旧组织流程模板及采用历史仍可查。更新事项阶段和指派使用现有工作台字段。Agent/Skill 修订、任务级放置、依赖、选定产品的独立验收、退修预览与授权批准使用原任务及协作接口。退修按 task、run、product 和 DAG 修订绑定。批准或核对退修会登记回执，事项的业务阶段由操作员或外部流程更新。

项目和事项的原用量及计价权限、任务 stop/resume、协作成员关系与历史数据沿用既有模型。本次切换无需运行 `ato automation disable`，它会改动整个协作库的写入状态。旧库迁移和降级仍是显式运维操作。
