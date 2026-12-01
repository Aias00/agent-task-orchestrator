# 自动化规则与 Git 交付记录

Go CLI、REST 和 MCP 共用协作数据库的规则、事项和回执。单机使用 SQLite，集群在所属控制器使用 PostgreSQL。任务的准入、STOP、恢复和验收仍由原任务权威处理。

## 启用与迁移

```sh
ato automation migrate --config automation.json
ato automation bootstrap --config automation.json --server-config server.json
ato serve --config server.json --automation-config automation.json
```

单机配置的 `control_id` 必须与已有协作库一致。首次配置可仅填写 `control_id`，创建项目后把实际项目 ID 加到来源配置。集群使用控制器的 `cluster_id`，迁移和管理命令加 `--cluster-config controller.json`，并通过 `ato cluster serve --config controller.json --automation-config automation.json` 启用网络入口。两个角色的 MCP stdio 同样接受 `--automation-config`。协作 schema 通过显式迁移升级到 v4，保留旧任务、协作记录和游标。单机默认项目的仓库别名取自首次 bootstrap 时的任务配置。

本机操作员可用 `principal-put` 和 `member-put` 按项目授予权限。前者接受 `id`、`kind`（`human` 或 `service`）和 `active`。后者接受 `request_id` 及 `member` 对象，其字段包括 `project_id`、`principal`、`role` 和 `active`。网络主体还须列在任务服务器或控制器的认证配置里。集群从该配置的 `stdio_principal` 读取 CLI 操作主体。首次建立集群项目时，先 provision 该人类主体，再用 `bootstrap --input project.json` 提供 `request_id`、`name` 和 `repositories`。

撤销待执行工作可停用原执行主体或项目成员关系、暂停规则、移除 webhook 来源或收回仓库授权。配置文件的变更随服务重启生效。以 `ato automation drain` 排空受理入口，再用 `ato automation disable` 关闭协作写入。`--retain-unresolved` 显式保留尚待对账的意图。任务和协作历史始终可按原标识读取。

## 规则和触发

`ato automation trigger-rule-put --config automation.json --input rule.json` 接受如下文档。模板内容沿用原有任务规格，父任务与独立任务均通过原生 validate/submit。模板修订由规则版本及规范化后的 SHA-256 固定。

```json
{
  "project_id": "project-00000000000000000000000000000000",
  "request_id": "daily-v1",
  "expected_version": 0,
  "run_as": "scheduler",
  "rule": {
    "id": "daily",
    "state": "active",
    "action": "create",
    "source": "schedule",
    "repository": "demo",
    "title": "例行检查",
    "objective": "执行已授权的检查并保存验证证据",
    "template": {
      "schema_version": 1,
      "base_ref": "HEAD",
      "worker_contract": {
        "objective": "运行 Python 版本检查并保存结果",
        "scope": "当前工作树",
        "authorization": "仅允许运行本地版本检查",
        "agent": {"kind": "codex"},
        "acceptance": [{
          "id": "version",
          "kind": "command",
          "description": "Python 可用",
          "checks": [["python3", "--version"]]
        }]
      }
    },
    "time_zone": "Asia/Shanghai",
    "window_seconds": 600,
    "expires_at": "2027-01-01T00:00:00Z"
  }
}
```

以本仓库的 [任务规格](cli-and-spec.md) 填写实际 `template`。集群的独立任务还要固定 `node`。默认发起主体为规则管理员。`run_as` 可显式指定另一名当前项目的服务主体。自动化配置的 `trigger_delegations` 必须列出对应的 `publisher`、`executor`、`repository` 和 `action`，例如 `{"publisher":"@local","executor":"scheduler","repository":"demo","action":"create"}`。规则记录两名主体，调度前重查委托和权限。定时或手动投递必须以该主体认证。外部调度器负责计算时区、夏令时以及唯一的计划时刻，每次调用提交 RFC 3339 UTC 时刻和已发布规则版本。重试沿用原计划时刻。超出允许窗口或规则到期后的计划会留下跳过回执。

```sh
curl -X POST "$ATO_URL/api/v1/projects/$PROJECT/trigger-rules/daily/deliveries" \
  -H "Authorization: Bearer $ATO_SCHEDULER_TOKEN" -H 'Content-Type: application/json' \
  -d '{"delivery":{"source":"schedule","version":1,"occurrence_at":"2026-12-31T08:00:00Z"}}'
```

手动规则用 `source: manual`，触发时提供独立 `delivery_id` 或 HTTP `Idempotency-Key`。提醒规则用 `action: remind` 和 `issue_id`，按当前指派人写入提醒与时间线。续办规则用 `action: resume`，另需绑定事项的主任务 `root_task_id`。只有原生任务权威确认可续办时才启动，持久 STOP、待人工和执行未知会在回执说明。提醒和续办可以配置 `merge_seconds`，原投递和每条合并回执都可追到同一条受理记录。

更新规则时使用当前 `expected_version`。暂停或撤销只需在 `rule` 内提供 `id` 和 `state`（`paused` 或 `revoked`）。恢复时重新发布完整规则。API 和 MCP 服务会推进已保存的触发，单次 CLI 调用可另执行 `ato automation advance`。

## Webhook

```sh
ato automation serve-webhooks --config automation.json --server-config server.json
```

默认监听 `127.0.0.1:8789`，外部供应商可通过 HTTPS 反向代理转发 `POST /webhooks/automation/<来源名>`。明文 TCP 的 `--listen` 必须使用回环 IP。反向代理也可以连接 `--uds /绝对路径/webhook.sock`，套接字应放在服务用户拥有的目录中，可使用权限为 `0700` 的私有目录。使用 `--uds` 时须省略 TLS 参数，`--listen` 须省略或保留默认值。直接对外提供 HTTPS 时，可使用 `--listen 0.0.0.0:8789 --tls-cert /path/cert.pem --tls-key /path/key.pem`，证书和私钥须成对提供。

默认每秒推进一次自动化队列。如果 `ato serve` 或 `ato cluster serve` 已通过 `--automation-config` 推进同一协作库中的队列，可给 webhook 服务加 `--no-worker`，只接收投递。

`automation.json` 可选的 `allowed_hosts` 列出允许的 HTTP `Host` 值。条目必须非空、为小写且不含空白或控制字符。按 webhook 服务实际收到的 `Host` 填写，包括请求传入的端口，例如 `webhooks.example.com` 或 `127.0.0.1:8789`。反向代理通过 Unix 套接字转发时同样按收到的 `Host` 匹配。省略该字段或提供空列表时，接受任意 `Host`。

路径、仓库、项目和规则从服务器配置绑定。GitHub 验证 `X-Hub-Signature-256`，GitLab 验证 `X-Gitlab-Token`，Gitea 和 Forgejo 验证各自的 SHA-256 HMAC。可用通过验证的供应商事件名及动作作为规则 `event`，例如 `pull_request.opened` 或 `merge_request.merge`。将集成自己的账号列入 `own_actors`，相应投递会记录 `self_event`。重投相同 ID 返回原回执，内容不同会返回冲突。已有飞书投递键与历史状态仍可重放。

合成本地来源设为 `synthetic`。请求体例如 `{"delivery_id":"ci-1","event":"pipeline.ready","repository_name":"example-org/demo","actor":"fixture"}`。用来源密钥对原始字节计算 HMAC-SHA-256，将 `sha256=` 和十六进制签名放入 `X-ATO-Signature-256`。仓库及事件必须匹配配置与规则。

## PR、MR 和 CI

[配置样例](../examples/automation.json) 展示了命名的 GitHub 连接。其他平台的 `provider` 使用 `gitlab`、`gitea` 或 `forgejo`，`api_url` 分别使用实例的 `/api/v4` 或 `/api/v1`。GitLab 支持含子组的仓库路径。读取令牌与创建 PR/MR 的写令牌独立配置在服务进程环境中。写动作还要求明确列出的 `writers`、`allowed_bases`、当前事项写权限和原生任务控制权限。配置可以为只读。

创建和绑定的 `subject` 包含 `project_id`、`issue_id`、`root_task_id`、可选 `child_task_id`、`remote`、`head`、完整 `commit` 和 `base`。先用事项主链接绑定任务，再以 `vcs-bind` 关联已有 PR/MR（另传整数 `number`），或以 `vcs-create` 创建（另传 `title` 和可选 `body`）。两个操作都需要 `request_id`。创建限定同仓库 head 和 base，执行前会验证远端 head 指向提交。提交成功后可用事项 VCS 时间线打开外部记录。新提交应另行核对并绑定，以保留原来 commit 的记录。

如果创建响应丢失，保存的随机关联标识会随外部 PR/MR 描述一起提交。使用原键重试或对回执调用 `vcs-reconcile`，从外部记录查找该标识。读取权限仍然有效时，原写权限撤销后也可核对。外部无匹配证据时回执保持 `unknown`。同一远端的 head/base 只允许一个已受理或仍需对账的 ATO 创建意图。明确失败后可用新键重试。新一轮交付可用新分支。

用 `vcs-refresh` 按回执更新 PR/MR、合并时间和 commit、以及绑定提交的 CI 状态。CI 接口不可用时显示 `unknown`。外部合并事实和任务技术验收各有自己的权威和记录。

| CLI 操作与 MCP tool 后缀 | REST |
| --- | --- |
| `trigger-rule-put` / `trigger_rule_put` | `POST /api/v1/projects/{project_id}/trigger-rules` |
| `trigger-rule-get` / `trigger_rule_get` | `GET /api/v1/projects/{project_id}/trigger-rules/{rule_id}`，可传 `version` |
| `trigger-rule-list` / `trigger_rule_list` | `GET /api/v1/projects/{project_id}/trigger-rules`，可传 `cursor` |
| `trigger-fire` / `trigger_fire` | `POST /api/v1/projects/{project_id}/trigger-rules/{rule_id}/deliveries` |
| `trigger-receipts` / `trigger_receipts` | `GET /api/v1/projects/{project_id}/trigger-rules/{rule_id}/deliveries` |
| `wakeup-inbox` / `wakeup_inbox` | `GET /api/v1/me/wakeups` |
| `vcs-create` / `vcs_create` | `POST /api/v1/vcs/pull-requests` |
| `vcs-bind` / `vcs_bind` | `POST /api/v1/vcs/bindings` |
| `vcs-refresh` / `vcs_refresh` | `POST /api/v1/vcs/{receipt_id}/refresh` |
| `vcs-reconcile` / `vcs_reconcile` | `POST /api/v1/vcs/{receipt_id}/reconcile` |
| `vcs-timeline` / `vcs_timeline` | `GET /api/v1/issues/{issue_id}/vcs` |
| `task-vcs` / `task_vcs` | `GET /api/v1/tasks/{task_id}/vcs` |

CLI 使用 `ato automation <操作> --config automation.json --input args.json`。路径参数在 MCP 和 CLI 请求中作为同名 JSON 字段传入，MCP tool 名带 `ato_` 前缀。
