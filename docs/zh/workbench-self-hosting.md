# 自托管工作台

[普通任务](go/task-workspaces.md)及[外部调度、交付与历史记录](trigger-vcs.md)说明当前 Go 服务入口。

桌面和手机使用同一套 Go 工作台。在 `/workbench` 用个人凭据登录，从项目或事项打开「运行、用量与故障」。事项时间线按时间显示讨论、交接与已读取的任务执行事件。飞书和 Telegram 可以在已配置的会话中受理任务、查询状态和保存补充材料。人工回答和验收使用浏览器中的个人会话，规则沿用原任务的授权和产物绑定。

执行任务的看板入口、发布包及分页接口见[执行工作台发布接口](go/execution-workbench.md)。

从原入口登录后可查看同一控制库内获准的本机与远程任务。首次本机提交自动登记 `local`。管理员在原控制库[接入远程执行节点](../sqlite-controller.md#enroll-execution-nodes-on-this-desktop)，按账号设置仓库和 `node_grants`。重启服务后，用同一账号核对原任务和新节点。节点筛选只改变当次显示，提交时另选执行节点。[任务、成员与验收](go/execution-workbench.md#在同一看板处理本机和远程任务)

## 单人运行

复制[本机示例](../../examples/workbench/local.json)。Git 任务填写已有仓库的绝对路径。仅使用普通任务时可省略仓库配置，为提交主体开启 `task_workspaces`，并按需为个人凭据配置 `task_workspace_owners`。为个人和渠道服务主体分别提供配置引用的环境变量。已有任务库先[核对历史和回退点](single-control-migration.md)。以下命令为需要预先启用项目协作的新目录准备。

```sh
ato system initialize --target local --confirm
ato project migrate --confirm --config local.json
ato serve --config local.json --port 8787
```

访问 `http://127.0.0.1:8787/workbench`。首次可在浏览器创建个人工作区与项目，或以本机 operator 把 `owner` 加入迁移返回的默认项目。

```sh
ato project call project-member '{"project_id":"<id>","request_id":"enroll-owner","principal":"owner","role":"admin","active":true}'
```

### 连接执行看板

在服务配置中设置 `"execution_board_enabled": true` 后启动服务。协作工作台使用 `/workbench`，执行看板使用 `/workbench/board/`。如需在看板新建任务，还要开启 `execution_board_actions` 并为个人账号授予相应权限。

单机服务 `ato serve` 默认监听 `127.0.0.1:8787`。未配置地址时，`ato web` 会打开 `http://127.0.0.1:8765/workbench/board/`。使用上面的单机示例时，在另一个终端设置看板地址并核对链接。

```sh
export ATO_WORKBENCH_URL=http://127.0.0.1:8787/workbench/board/
ato web --print-url
ato web
```

要跨终端保留地址，可将完整网址写入 `~/.config/ato/workbench-url`。设置了 `XDG_CONFIG_HOME` 时，文件路径为 `$XDG_CONFIG_HOME/ato/workbench-url`。`ATO_WORKBENCH_URL` 优先于文件配置。服务使用 `--base-path=/cluster` 时，看板路径为 `/cluster/workbench/board/`。

环回 HTTP 仅供本机访问。远程访问可使用保留原始 Host 的 HTTPS 反向代理，也可让 `ato serve` 直接提供 HTTPS。直接启用时同时传入 `--tls-cert FILE` 和 `--tls-key FILE`，不能与 `--uds` 同用。看板网址应使用证书覆盖的主机名和 `https://`，并将浏览器实际使用的 Host 和 Origin 分别加入 `allowed_hosts` 和 `allowed_origins`。

### 添加本地仓库

在单机看板的「新建任务」中选择「添加本地仓库」，保留当前草稿。管理员使用运行 `ato serve` 的账号和凭据环境，进入 Git 仓库的主工作树根目录。将 `ATO_CONFIG` 设为服务所用配置文件的绝对路径，路径中不能包含符号链接。

先预览仓库映射，确认路径和别名后再执行带 `--confirm` 的命令保存。

```sh
ato repository add --config "$ATO_CONFIG" --alias my-project --repo .
ato repository add --config "$ATO_CONFIG" --alias my-project --repo . --confirm
```

登记路径时仓库可以暂时离线。派发时以命令行指定的路径或已授权的仓库别名为准，规格中旧的 `repo` 值不会改变目标。冻结任务时 Git 需要实际读到所选提交及其文件树。

保存映射不会自动授权。把 `my-project` 加入目标账号在 `principals` 下的 `repositories` 列表。由于 SIGHUP 无法重载仓库映射，请重启 `ato serve`，再回到草稿点击「刷新并选择」。

## 团队运行

复制 [Go 团队控制端示例](../../examples/workbench/team.json)和[执行端示例](../../examples/cluster/node-a.json)。替换占位域名和仓库路径。每个节点使用独立持久的 ATO_HOME、CODEX_HOME 和工作树。控制端连接同一 PostgreSQL 权威。给个人签发独立凭据，分配节点和仓库授权，再从项目成员页授予项目角色。渠道使用单独的服务主体。

新数据库先运行 `ato cluster init --config team.json`。随后在控制端显式启用协作 schema，再启动 API 和调度器。

```sh
ato cluster project-migrate --config team.json --confirm
ato cluster serve --config team.json --host 0.0.0.0 --port 8788 --tls-cert /etc/ato/tls/control.crt --tls-key /etc/ato/tls/control.key
ato cluster scheduler --config team.json
```

从桌面或手机访问配置中的 HTTPS Origin 下的 `/workbench`。执行端启动、数据库回退和故障恢复沿用现有 Go 部署流程。 [Go 运维说明](../go/operator/README.md)

## Telegram

复制 [Telegram 示例](../../examples/workbench/telegram.json)，换入 BotFather 发给该机器人的 Bot API 令牌，将随机 webhook secret 放到单独的环境变量。把已知聊天 ID 与可信发送人 ID 写成十进制字符串。普通单机任务使用省略 repo 和 base_ref 的规范。Git 任务配置仓库别名与固定提交。集群部署还需要在聊天路由中设置 `node`，并给服务主体同一节点和仓库授权。现有飞书配置可与 Telegram 共存。

```sh
ato-webhook serve --config telegram.json
```

把反向代理的 HTTPS 路径 `/webhooks/telegram` 转到接收器的环回端口 8770。用 Telegram Bot API 的 `setWebhook` 注册该 HTTPS URL，传入相同的 `secret_token`，并将 `allowed_updates` 设置为 `["message"]`。保持应用令牌、webhook secret 和 ATO 服务凭据只存在凭据管理及接收器进程所需的环境中。接收器验证 Telegram 签发的 secret header，在 SQLite 持久接收后确认。请求和回复经固定的 ATO 与 Telegram API 地址发送。接收重投沿用原任务请求键。回复送达结果未知时，状态记录保留 `uncertain`。

私聊使用 `/ato run <材料>`。普通群聊可以使用 `/ato@<bot_username> run <材料>`。回复机器人回执可查询「状态」或补充文本，也可使用 `/ato status <task-id>` 或 `/ato input <task-id> <文本>`。普通文字回复需由 Telegram 的隐私模式规则实际投递。现有任务可用 `task_ids` 显式授权只读状态查询，配置 `task_web_url` 后返回已认证页面的链接。Telegram 适配器接收个人私聊和普通群聊的用户文本消息。论坛话题、机器人消息、频道消息和匿名管理员消息不进入工作队列。 [飞书配置](feishu-webhook.md)

## 读模型和用量口径

- 项目和事项分别使用 `GET /api/v1/projects/{id}/insights` 和 `GET /api/v1/issues/{id}/insights`。可按 `agent=名称/版本`、`agent=provider/model` 或 `run_id` 筛选。初次及恢复运行有冻结配置时返回 `agent_config`，其他运行使用实际 provider 与 model。项目结果按可见事项分页，汇总当前页主任务链接下的运行，每个 run 只计一次。任务状态计数也使用当前页可见任务。返回 `incomplete` 时，查看未读运行游标与证据不可用原因。
- 执行端保存的历史运行、故障计数和有效 usage samples 是证据来源。用量字段缺失为 `null`。同一采样范围以最新累计样本为准，否则累加增量样本。耗时使用运行登记到结算的间隔。
- 可在本机或团队控制端 JSON 中设置 `insight_pricing`。每条价目填写 `provider`、`model`、三字母 `currency`、`input_per_million` 和 `output_per_million`，并用 `version` 标识整张表。估算使用 provider 已报告的输入与输出计数，保留原计量口径。原生费用和估算费用各自按币种汇总。选择记录中出现多个模型的运行时，成本可能无法从价目推算。更新价目版本会按新版本重算估值。
- 节点容量从已有集群节点库存读取。可用槽位计算采用权威保留数，失联节点显示上次核验时间并将可用量留空。单人控制端报告授权任务状态，容量留空。
- 事项附属的任务证据使用 `operation=evidence&section=run_usage` 或 `section=execution_timeline`。每个任务的执行时间线游标使用持久事件 ID，重连时从上次游标继续读，保留事件对应的旧 run。协作讨论继续使用事项时间线游标。执行摘要只返回事件类型、时间和运行绑定。
- CLI 使用 `ato project call --config local.json project-insights '{"project_id":"<id>"}'` 或 `ato cluster project-insights --config team.json --args '{"project_id":"<id>"}'`。MCP 使用同名的 `ato_project_insights`。浏览器会话与 bearer REST 使用同一操作目录和授权路径。
