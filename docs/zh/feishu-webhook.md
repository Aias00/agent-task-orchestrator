# 飞书事件订阅接入 ATO Go

独立进程 `ato-webhook` 监听 `POST /webhooks/feishu`，默认绑定
`127.0.0.1:8770`。公网 HTTPS 反向代理只需转发这条路径。已有的 ATO Go
管理监听器留在私网或回环地址，接收器经 bearer 认证调用它的
`POST /api/v1/tasks`。可选的消息功能通过同一入口接收状态查询和补充材料。

## 配置和启动

1. 为接收器在 **ATO Go 本地模式**的管理 API 配置中建立专用主体。按路由限制仓库别名，提交和补充材料需要 `control` scope，启用消息功能时也授予状态查询所需的 `read` scope。将专用 bearer 密钥注入接收器进程的 `ATO_WEBHOOK_BEARER`。示例使用回环 HTTP。跨主机时将 `ato_url` 设为私网 HTTPS origin，路径由接收器固定。保持同一主体、仓库绑定及 ATO 幂等记录。参考 [ATO 管理 API 配置](../mcp-api.md)。
2. 在飞书开放平台创建企业自建应用，启用机器人能力，在「事件与回调」选择「将事件发送至开发者服务器」。启用 Encrypt Key，取得同一应用的 Verification Token。由进程管理器将两个值分别注入 `ATO_FEISHU_ENCRYPT_KEY` 和 `ATO_FEISHU_VERIFICATION_TOKEN`。添加「接收消息」事件 `im.message.receive_v1`，为接收群里直接发送的命令，申请「获取群组中所有消息」权限 `im:message.group_msg`（敏感权限）。只有群 @ 消息权限的应用只能收到提及机器人的群消息。需要单聊时再申请「读取用户发给机器人的单聊消息」`im:message.p2p_msg:readonly`。发布并安装已批准版本，把机器人加入目标群。参考 [接收消息](https://open.feishu.cn/document/server-docs/im-v1/message/events/receive) 和 [加密配置](https://open.feishu.cn/document/server-docs/event-subscription-guide/event-subscription-configure-/encrypt-key-encryption-configuration-case)。
3. 复制 [脱敏配置与任务模板](../../examples/feishu-webhook.json)，填入目标租户 key、应用 ID、机器人 open ID，以及同一应用视角下的 chat ID 和允许的发送者 open ID。飞书管理侧可从授权的事件调试数据核对 `header.tenant_key`、`header.app_id`、`event.message.chat_id` 和 `event.sender.sender_id.open_id`，机器人 open ID 可从机器人信息接口核对。Git 路由的两处 `repo` 使用 ATO 的别名，`base_ref` 使用已存在的完整 commit。普通任务路由省略 `repo` 和 `node`，其模板省略 `repo` 和 `base_ref`，服务主体开启 `task_workspaces`。状态目录使用专用绝对路径，其父目录须已存在。接收器会创建状态目录和数据库，权限分别为 `0700`、`0600`。现有目录和数据库须归接收器用户所有，目录权限仅限该用户。以下命令从仓库根目录执行。 [普通任务与项目协作](go/task-workspaces.md)

   ```sh
   install -d -m 700 "$HOME/.config/ato-webhook" "$HOME/.local/state/ato-webhook"
   cp examples/feishu-webhook.json "$HOME/.config/ato-webhook/feishu.json"
   chmod 600 "$HOME/.config/ato-webhook/feishu.json"
   ```

   编辑复制后的配置文件，将 `state_dir` 设为上一步创建的状态父目录下的绝对路径，例如 `…/ato-webhook/state`。
4. 示例选择启用消息功能。为飞书应用申请「以应用的身份发消息」权限 `im:message:send_as_bot`，将应用的 App Secret 注入 `ATO_FEISHU_APP_SECRET`。接收器在 `https://open.feishu.cn` 用配置的 App ID 和 App Secret 换取企业自建应用的 `tenant_access_token`，然后以机器人身份调用 `POST /open-apis/im/v1/messages/{message_id}/reply`。仅接收任务的配置可省略 `feishu.app_secret_env`，只需原有三个密钥和 `control` scope。[获取 tenant_access_token](https://open.feishu.cn/document/server-docs/authentication-management/access-token/tenant_access_token_internal) · [回复消息](https://open.feishu.cn/document/server-docs/im-v1/message/reply)
5. 在核准的运行环境中构建和启动，启动前在进程环境注入配置引用的密钥。

   ```sh
   mkdir -p "$HOME/.local/bin"
   go build -o "$HOME/.local/bin/ato-webhook" ./cmd/ato-webhook
   "$HOME/.local/bin/ato-webhook" serve --config "$HOME/.config/ato-webhook/feishu.json"
   ```
6. 将公网 HTTPS 路径 `https://hooks.example.com/webhooks/feishu` 转发到回环监听器同一路径。代理保留请求原始正文和 `X-Lark-Request-Timestamp`、`X-Lark-Request-Nonce`、`X-Lark-Signature` 请求头，关闭请求正文及凭据日志。到飞书控制台保存该请求地址。URL 校验只使用飞书 Verification Token 并回送 JSON `challenge`，不会创建任务。加密模式下校验请求也使用 `encrypt` 包裹，允许该请求没有签名。业务事件必须加密并签名，时间戳允许前后五分钟偏差；同一时间戳与 nonce 的签名请求在该窗口内只受理一次，重放会返回 401，防重放缓存满时会返回 503。若代理与本服务同机，为按客户端隔离来源限流，在配置顶层设置 `trusted_proxies`（例如 `["127.0.0.1"]`），并让代理覆盖 `X-Real-IP`，或清除客户端自带值后追加真实客户端地址到 `X-Forwarded-For`；直连请求会忽略这些转发头。

## 启用自然语言会话

以下配置适用于同一主机上的新版 `ato-webhook` 和 **ATO Go 本地模式**管理服务。保留已有的回调 URL、监听地址、签名密钥、状态目录和工程模板。需要无 @ 的群消息时，保留飞书的 `im:message.group_msg` 权限并设置 `feishu.accept_group_text: true`。若已有开放工程组和 `allow_unlisted_group_chats: true`，机器人所在的未单独配置群也会收到普通文本的回复。显式群授权优先，私聊继续使用现有私聊授权。

在 webhook 配置的顶层添加 `conversation`。下面使用仓库 DSH 文档里的 DeepSeek 模型名作为示例，部署时填写现有服务实际可调用的模型。

```json
{
  "conversation": {
    "base_url": "https://api.deepseek.com",
    "token_env": "ATO_DSH_PROVIDER_API_KEY",
    "model": "deepseek-flash",
    "worktree_repos": ["tetherd"],
    "allow_actions": true
  }
}
```

- 推理使用配置 origin 下固定的 `/v1/chat/completions`、非流式 JSON 模式 `response_format.type=json_object`。服务需支持 `max_tokens` 和普通 `system`、`user`、`assistant` 消息。使用已配置 DeepSeek 直连的主机可通过现有 secret manager 把 DSH 的 API key 注入 webhook 进程。也可指向已安装的兼容推理网关。回环 IP 可用 HTTP，且可省略 `token_env`。远端需要 HTTPS 和 bearer。交互式 Codex 登录本身不提供这个 API bearer。工程任务仍由各自的 ATO 模板选择已安装的 worker。
- 若操作者明确选择沿用当前 Codex 的自定义 Responses 模型账户，可以用 `codex_provider` 替代 `token_env`。其值为本机 `~/.codex/config.toml` 的 `model_provider` 名称。将 `base_url` 填为 HTTPS 源站（不含 `/v1`）。`conversation.model` 指定飞书对话使用的模型，可与 Codex 默认模型分别配置。接收器在启动及推理时核对提供方、地址与协议，只向匹配的 `POST /v1/responses` 发送文本。支持私有配置中的显式 bearer 以及可选的 `x-openai-actor-authorization`，不加载 Codex 会话、插件或工具。
- 在 ATO Go 服务的现有 webhook 专用主体配置中加入 `"worktree_repositories": ["tetherd"]`。该字段必须是该主体 `repositories` 的子集，且主体须有 `read` scope。模型只能检查同时出现在主体的工作树许可、webhook 的 `worktree_repos` 和当前聊天工程模板中的别名。删除 `worktree_repos` 可只启用普通会话。派发使用现有专用主体的 `control` scope，只有模板和 `allow_actions` 都允许时才从会话派发。省略 `allow_actions` 时仍可使用原有显式命令。
- 模型会收到已授权的聊天文本、有限的会话上下文和查询到的工作树事实。启用全群普通文本即转送授权群的普通消息。在群里配置可以向该群披露的工程和模板。工作树查询只读，返回名称、分支、提交、锁定、清洁度、当前本地参考的可达性，以及能绑定到本地任务时的 ATO 状态与清理账本检查。参考优先使用本地 `refs/remotes/origin/HEAD`，否则使用登记 checkout 的 HEAD，查询不会 fetch。一次最多观察 32 个 checkout，忽略文件和子模块内更改需要额外核对，部分结果和读不到的状态会明确标注。是否有其他进程在使用 checkout，以及 ATO 是否能保全验收产物，仍需清理时核实。

清理已有工作树复用 ATO 的 `POST /api/v1/tasks/{task_id}/cleanup`。给接收器主体添加 `maintain` scope，并开启现有会话的 `allow_actions`。群聊和私聊沿用原有路由；群成员可以引用本群机器人的编号清单。问「tetherd 的哪些工作树可以清理」，再回复「将前 8 个可以安全清理的清理掉」。清单记录当时的任务 ID、顺序与 HEAD。每项执行前重新检查现场，保留和移除由 ATO 校验，机器人逐项返回结果。升级前的自由文本清单可通过重新查询生成编号清单。

在部署主机使用候选源码构建两个二进制。以下示例把它们放到临时目录供协调人核对，然后由现有进程管理器切换二进制，沿用服务原来的参数和环境。先切换 `ato serve --config ...`，再切换 `ato-webhook serve --config ...`，继续使用原来的代理路径。凭据通过现有环境注入。

```sh
candidate_dir=$(mktemp -d)
go build -o "$candidate_dir/ato" ./cmd/ato
go build -o "$candidate_dir/ato-webhook" ./cmd/ato-webhook
```

启用后可在原群或私聊中发「你好」和「检查一下 tetherd 的工作树，哪些可以清理」。机器人直接回复原消息，后一条应列出观察依据。私聊可直接追问「那这三个呢」，已配置名单的群聊则引用机器人的回答。模型最近原文最多取五轮、七天，按应用、租户、聊天、发送者及当前配置隔离。改动授权模板、可共享证据或模型地址会切换上下文。

只有明确要求做实际工作时才由模型选择已授权模板派发。在该轮已经发起只读查询时，后续模型输出只能继续查询或作答。兼容模式下，新派发的任务完成后仍通过原消息的回复发送摘要。启用授权通知后，完成消息改由订阅投递。旧的 `/ato run`、`状态`、`补充` 及对旧任务回执的普通补充回复继续可用。

## 连续讨论和跨入口跟进

已配置发送者名单的私聊延续最近一次讨论。发送「换个话题」开始新讨论，引用旧消息会切回原讨论。已配置聊天及发送者名单的群聊通过父消息或根消息延续话题，每条无引用的顶层消息创建新话题。可用「决定：」「备选：」「方案二：」「待办：」标记需要保留的条目。每条摘要记录来源消息 ID，群摘要只保存类别、来源和可引用的任务编号。发送「按方案二做」时，接收器从当前讨论回查原文。来源不唯一时会请用户明确引用。接收器的 SQLite 保存原消息、`conversation_id`、任务和输入回执。升级会为能核实的旧引用链补齐讨论 ID；旧任务回执仍可查询。

为两个 ATO 主体分别设置 `feishu_followup_targets`。私聊目标用 `tenant/app/ou_…`，群用 `tenant/app/oc_…`。在接收器的主体上设置 `feishu_operator` 为已开启 `personal` 的本人主体名。接收器凭据保留 `read` 和业务所需的 `control`，人工答复及验收在本人 ATO 会话内办理。两个主体均须具备当前目标任务和仓库的相应权限。群路由依然要求飞书发送者在当前 `sender_open_ids` 内。

1. 在要关联的私聊或群话题发一条消息，例如「跟进 task-…」。用 `ato-webhook status --state-dir <目录>` 查该条消息的 `idempotency_key` 和 `conversation_id`。
2. 在 CLI 中使用本人 ATO bearer，向接收器的回环地址提交关联。公网代理只转发 `/webhooks/feishu`。

   ```sh
   curl --fail-with-body -sS http://127.0.0.1:8770/manage/feishu/associations \
     -H "Authorization: Bearer $ATO_PERSONAL_BEARER" \
     -H 'Content-Type: application/json' -d @association.json
   ```

   `association.json` 示例。普通任务工作区的 `repo` 填空字符串。

   ```json
   {
     "action": "grant",
     "request_id": "followup-20261203-1",
     "conversation_id": "conv-<status 中的完整 ID>",
     "source_key": "webhook-v1:<status 中的完整 key>",
     "task_id": "task-<完整 ID>",
     "repo": "demo",
     "query": true,
     "append": false
   }
   ```

   成功回执包含 `association_id`、授权者、讨论、任务和操作。使用同一 `request_id` 可核对原回执，用新 `request_id` 提交替换可调整操作范围。撤销时将正文换成 `{"action":"revoke","association_id":"<完整 ID>"}`，由原授权者提交，回执给出 `revoked_at_unix_ms`。
3. 在该讨论发「跟进 task-…」查实时状态。只有单独勾选 `append` 时才可用「补充 task-… 文本」追加材料。保存回执给出修订号，采用的运行和替代记录来自 ATO 的输入证据。授予查询和追加时，后续跟进也可核对最近一次补充。关联与授权在处理回调和发送回复前重新核对。

## 切换到授权通知

在本人和接收器的 ATO 主体上分别设置 `notification_targets.feishu`。以接收器身份为需要播报的任务登记显式订阅，目标仍须匹配 webhook 当前配置的群或用户。查询和追加关联不会创建订阅。普通问题发送本人 `/workbench/board` 深链，人工验收提示指向原 `/workbench`。[通知订阅与回执 API](go/board-notifications.md)

将 `feishu.notification_outbox` 设为 `true`，并配置 `task_web_url` 为用户可登录的工作台基址。`ato_url` 用于接收器调用控制 API。两处分别使用对应入口的 origin 和可选挂载前缀。例如 Go 服务使用 `--base-path=/cluster` 时，可设 `ato_url` 为 `http://127.0.0.1:8788/cluster`，`task_web_url` 为 `https://tasks.example.invalid/cluster`。接收器追加 API 或页面路径。此模式只消费授权通知，关闭旧完成轮询及待发旧完成回复。旧模式中已发送或结果不明的终态回执会抑制同一目标的重复播报。通知常规正文使用 ATO 的任务、状态、原因和产物引用；若同一白名单私聊派发的任务有与结算产物绑定的可分享摘要，则附上该摘要。发送结果不明时在 outbox 核对 `uncertain`，确认请求失败时接收器会用已保存的消息 ID 重试确认。

已有接收器状态绑定首次使用的 `ato_url` 和凭据。仅变更对用户发布的工作台地址时，更新 `task_web_url`。移动控制 API 时，先用原绑定对账，沿用原 URL 到同一权威服务的受控代理，或在有明确状态迁移方案的维护窗口切换。

需临时恢复旧轮询时，可在同一新版接收器中关闭 `notification_outbox`。保留升级后的状态库以识别已发送和结果不明的 outbox 终态消息。旧版本二进制需要升级前的状态库，只有核对切换期间的回执后才可使用该备份回退。

## 直接私聊机器人

只使用私聊时，申请 `im:message.p2p_msg:readonly`，启用机器人能力并订阅 `im.message.receive_v1`。如需受理回执、状态查询和补充材料，再启用前述回信配置。仅私聊无需群消息权限。

需要固定一个默认工程时，从示例配置开始，将 `routes.oc_replace_chat` 对应的完整对象移到顶层数组 `direct_routes` 中，删除原来的 `routes`。对象中保留 `repo`、`spec` 和 `sender_open_ids`，填入该应用下允许发任务的用户 open ID。同一个用户只能出现于一个私聊模板。可以直接使用下面的命令从示例生成这份配置草稿，再填写真实账号和仓库信息。

```sh
jq '(.routes.oc_replace_chat) as $route | del(.routes) | .direct_routes = [$route]' examples/feishu-webhook.json
```

授权用户打开与机器人的私聊，直接发送 `/ato run 总结 README`。机器人使用该用户的默认仓库，聊天 ID 从已验签的飞书事件取得。回复受理消息发送“状态”或补充文本，沿用原来的任务。默认按 `routes` 中的显式聊天授权处理群聊。若已经为某个私聊配置了显式聊天路由，以该聊天的仓库和人员名单为准。

### 把私聊接到一个工程组

顶层 `project_groups` 可用工作区名称（如 `/Volumes/data`）标识一组工程。每组通过 `sender_open_ids` 或 `allow_any_sender` 控制私聊准入，并用 `projects` 选择工程；后者由 ATO 已登记的仓库别名映射到各自完整的任务 spec。每份 spec 按该仓库锁定 `repo`、`base_ref`、执行权限和验收条件。同一用户只配置一个私聊入口。目录名仅用于命名，目录内新出现的工程须明确加入。

临时向所有能私聊机器人的用户开放时，在该组设置 `"allow_any_sender": true`，移除 `sender_open_ids`。最多可以配置一个这样的组。仅配置该开放组时，可以省略 `feishu.tenant_key`；接收器从已验签的私聊事件读取租户。用户可以在组内派发模板授权的工作，任务关联仍按应用、租户、聊天和发送者区分。默认仅对私聊开放。恢复名单模式时，填写固定租户、移除 `allow_any_sender`，再填写 `sender_open_ids`。

要让机器人所在群的成员也能使用同一开放工程组，在 `feishu` 中设置 `"allow_unlisted_group_chats": true`。仅配置这个开放组时，租户、群和成员均无需预登记。显式聊天路由优先，包括其成员限制。在群里实际 @ATO 后直接写任务，例如「@ATO 帮我总结 tetherd 的 README」。通过飞书提及信息识别机器人。开通全群消息权限后，也可用 `/ato run` 发起没有 @ 的任务。若任务未指定工程，发起人可引用提示选择；同群成员可引用已有任务查询状态或补充材料。如需直接把群成员单独发送的纯文本作为任务，再设置 `feishu.accept_group_text` 为 `true`，并在飞书开通全群消息权限 `im:message.group_msg`。此时可以直接发「帮我总结 tetherd 的 README」。两个开关同时启用时，机器人加入的所有未单独配置的群都使用这个工程组。

例如，若组内有 `agent-task-orchestrator` 和 `tetherd`，未启用会话时的派发方式如下。启用会话后，显式命令继续使用同样的工程选择方式。

- 私聊发送「帮我看一下 tetherd 的 README」，唯一匹配的工程直接受理。工程名按完整别名匹配。
- 发送「总结 README」或同时提到两个工程，机器人保存这条任务材料并列出可选工程。引用选择提示回复 `tetherd` 即可派发原任务；多条待选请求可分别回复。
- 涉及比较或迁移时可显式指定执行目标，例如 `/ato run --repo tetherd 比较 tetherd 和 agent-task-orchestrator 的文档`。单次派发只使用所选工程的模板。
- 回复受理回执查询「状态」或补充材料，会沿用该任务的工程。

配置示例可以从仓库自带模板生成。将生成的两个基线分别改为相应仓库的真实完整提交，并填写实际授权用户和模板。

```sh
jq '.routes.oc_replace_chat as $r | del(.routes) |
  .project_groups["/Volumes/data"] = {
    sender_open_ids: $r.sender_open_ids,
    projects: {
      "agent-task-orchestrator": ($r.spec | .repo = "agent-task-orchestrator"),
      "tetherd": ($r.spec | .repo = "tetherd")
    }
  }' examples/feishu-webhook.json
```

## 触发与映射

在聊天路由填入 `project_id` 可在指定项目建事项并排队派发。管理端须使用已迁移的 Go 协作库。为专用服务主体授予 `read`、`control`、项目成员资格及目标仓库授权。团队独立任务还需配置已授权的 `node`。后台以稳定键重放建单和派发，读到权威根任务后建立会话绑定。项目或路由授权变化会在派发时重新核对。省略 `project_id` 时走直接任务入口。

在允许的群聊或单聊中，直接发送 `/ato run 提取 README 的运行要求`。群聊和单聊都无需 @ 机器人，也支持在命令前 @ATO 机器人。未启用会话时，群里实际 @ATO 后的自然语言沿用直接派发行为。默认忽略没有提及机器人的普通群消息；启用 `accept_group_text` 后也接收顶层纯文本。
接收器仅处理当前路由允许的真人发送者的文本命令。
`<task>` 是最多 2048 个 UTF-8 字节的材料。接收器把它作为 JSON 引号包住的文本追加到
模板的 `worker_contract.objective`，并标注材料不授予权限。仓库、提交基线、范围、授权、
沙箱、验收命令和目标 URL 都来自运维侧配置。

在聊天路由增加 `project_id` 可在指定项目建立事项并排队派发。使用已迁移协作库的 Go 本机或团队控制端，给已有专用服务主体 `read`、`control`、项目成员资格和目标仓库授权。团队独立任务同时配置已授权 `node`。后台分别使用稳定键重放建单和派发，保存路由及派发回执引用。已登记的派发会继续轮询，权威端稍后给出根任务时建立会话绑定。查询及回执发送重新核对当前项目、聊天路由和派发权限。收到消息与排队之间的项目或路由撤权会阻止派发。接收器升级时将状态库迁移至 v4，使用原键补齐已受理项目消息的派发引用。省略 `project_id` 沿用既有任务入口。

启用消息功能后，取得 ATO 受理回执时，机器人会在飞书回复原消息，附上完整任务 ID。ATO 创建任务但启动失败时，回执也会说明启动失败。

| 操作 | 飞书消息 |
| --- | --- |
| 查询任务状态 | 单独发 `状态` 查询本人在当前聊天中最近受理的任务。引用任务原消息或受理回执发送 `状态` 可查指定任务。也可在同一聊天直接发送 `状态 <完整任务 ID>`。 |
| 补充任务材料 | 回复同样的原消息或受理回执，发送补充文本。也可在同一聊天直接发送 `补充 <完整任务 ID> <文本>`。 |

聊天配置决定谁可以用哪个仓库与任务模板；每次顶层 `/ato run` 各自创建一个 ATO 任务。在同一群里先创建 A、再创建 B，回复 A 的原消息查询“状态”，再回复机器人给出的状态消息补充材料，操作仍归 A。成功的查询消息、补充消息和飞书已确认发送的对应机器人回执都会保留这一关联，接收器重启后仍可继续回复。失败提示不建立关联。

直接回复按飞书的 `parent_id` 精确关联。只有话题根 ID 或无法唯一关联时，可按提示发送完整任务 ID。同一个聊天可以有多个独立任务。显式 ID 也必须来自当前接收器记录，并匹配提供方、应用、租户、聊天及当前路由的仓库。发送者仍须在当前聊天许可名单内。回复里的显式 ID 必须与已知的直接关联一致。如果已识别的话题根和目标指向不同任务，接收器会提示使用完整任务 ID。

状态调用 `GET /api/v1/tasks/{id}`，消息只显示任务 ID 和 ATO 状态。补充最多 8192 个 UTF-8 字节，以纯文本和基于飞书消息的稳定 `Idempotency-Key` 调用 `POST /api/v1/tasks/{id}/inputs`。成功回执的修订号表示 ATO 已保存材料，执行端是否收到仍待确认。补充材料没有验收、答复 ATO 问题、停止或恢复任务的权限。已完成、已停止或当前不可用的任务只获得相应说明。

## 本地状态与排查

接收器把首次受理的任务或会话操作写入独立 SQLite 后才返回 HTTP 200。回调只做认证、路由和持久入队，入队上下文限时 1.8 秒。提交、查询、补充和飞书回信均由后台 worker 处理。回调应答在飞书的 3 秒时限内返回。
同一应用和租户下，飞书可能用不同 `event_id` 重投同一 `message_id`，接收器始终生成同一个
`Idempotency-Key`。重复投递不刷新模板或重置尝试次数。同一消息携带不同的已授权内容时，
本地累计 `conflict_count` 并保留首次受理的内容和会话关联。模板更新适用于新受理的消息。
状态命令列出最近 50 条记录，也可按完整幂等键查询。

```sh
ato-webhook status --state-dir "$HOME/.local/state/ato-webhook/state"
ato-webhook status --state-dir "$HOME/.local/state/ato-webhook/state" --key "$WEBHOOK_KEY"
ato status "$TASK_ID"  # task_id 来自接收器的 ATO 回执
```

- `pending` 表示已写入，`in_flight` 表示已预留一次提交尝试，`retry` 表示等待同键同正文重试。超时、未知回执及 ATO 的 `REQUEST_UNRESOLVED` 最多尝试六次，等待间隔为 2、4、8、16、32 秒。进程崩溃后会继续使用已冻结的正文。
- `submitted` 表示取得含任务 ID 的 ATO 受理回执。任务的执行与验收由 ATO 报告。`dispatch_failed` 表示 ATO 提供了任务 ID，但回执显示未成功启动。
- `rejected` 表示 ATO 明确拒绝。下游 `IDEMPOTENCY_CONFLICT` 记为 `conflict`。带 `ambiguous` 的记录可能已有 ATO 任务，重试用尽或收到重定向时记为 `uncertain`。按现存任务 ID、幂等键和服务端回执核对，避免换键重提。
- 会话操作另有 `kind` 和 `outcome`，例如 `status_read`、`input_stored` 或 `input_unconfirmed`。补充结果未知时，在 ATO 核对该任务的输入记录。
- `reply_state` 独立记录飞书回信。飞书请求前持久保存发送意图，使用稳定的 `uuid`。`sent` 表示收到并保存飞书返回的 `reply_message_id`。`unavailable` 表示未能发出回信，`skipped` 表示当前配置已撤销该路由、仓库或发送者权限。超时、无法确认的飞书响应以及进程中断时仍在发送的回信记为 `uncertain`。接收器不会自动重发这些回复。可回复原消息，或从本地 `status` 取得任务 ID 后在原聊天使用显式命令。
- 回调返回 401 时，核对 Encrypt Key、Verification Token、服务器时钟和代理。回调返回 503 时，检查目录权限、磁盘和接收器运行状态，飞书可重投。回调返回 200 但无记录时，检查事件权限、租户及应用、发送者和聊天许可名单，以及命令格式。
- 每个状态目录由一个接收器进程使用。本地库保留请求和去重记录，供重启恢复。状态查询只展示标识、结果和计数。备份或迁移时保护库中的任务材料，保持接收器与 ATO 幂等记录的一致性。启动时会拒绝用新的 ATO URL 或 bearer 打开旧状态，凭据或目标迁移需先核对未决请求。

版本 2 启动时在原私有库中以事务升级版本 1 的表结构，从原始提交请求恢复仓库别名，保留已受理任务的原消息关联、任务 ID 和去重记录。版本 1 的任务不会补发受理回执，包括升级时仍在队列中的任务。启用消息功能后，已取得受理回执的旧任务仍可通过原消息或同一聊天内的完整任务 ID 查询和补充。

版本 3 在同一私有库事务升级，保留版本 1/2 的原始记录，新增会话上下文和最终回信记录。切换前停接收器再备份状态目录。需要关闭会话时可删除 `conversation` 并继续使用新版二进制，旧版二进制不能读取版本 3 的库。会话回复和任务结果沿用持久发送意图和稳定 UUID，已确认回复不重发。发送前重新检查当前聊天授权，授权配置变化时跳过旧会话中待发送的回复。不确定的在途发送仍记为 `uncertain`，需要在原聊天核对。模型临时不可用时回退到普通错误提示，重复投递同一消息不会派发任务。保护状态目录与备份，它们会保留聊天材料和最终摘要。

接收器的回归测试源码使用合成事件、临时目录和本地模拟 ATO。


## 已有任务与个人操作页

在 webhook 配置中设置 `"task_web_url": "https://tasks.example.org"`，查询回复会使用 ATO 的任务投影。父任务的回复优先列出待人工处理的子任务，链接指向子任务以及对应问题。回复包含处理方、原因、下一步、执行代次、证据时间和已有输入覆盖摘要。

对通过其他入口提交的任务，可在对应聊天路由下配置 `"task_ids": ["task-…"]`，填写完整任务 ID。此设置给已允许发送者开放该聊天内的状态查询，ATO 服务身份仍须能读取对应仓库和任务。通过 webhook 提交的任务继续使用已有回执关联。机器人依旧使用服务身份处理查询和补充。个人登录、回答与恢复的配置见[任务详情页](task-surface.md)。

### 从现有会话调用 ATO

在接收器设置 `conversation.ato_operations: true` 后，已接入的群聊和私聊可以发送 `ATO 操作` 查看操作目录，也可发送 `/ato op <操作名> <JSON 对象>`。两种写法都直接解析当前飞书用户签名消息，无需模型。接收器沿用会话工程路由和 ATO 主体的权限。操作目录展示支持的命令，具体请求仍要满足服务的 scope、仓库、项目角色和任务状态要求。群聊无需增加人员名单。

- `ATO 操作 list {"repo":"tetherd","limit":5}` 查询任务。`检查任务状态 <完整任务 ID>`、`停止任务 <完整任务 ID>`、`恢复任务 <完整任务 ID>` 和 `复核任务 <完整任务 ID>` 调用对应的任务接口。
- `ATO 操作 cleanup_list {"repo":"tetherd"}` 返回带编号的候选列表。直接回复「清理前 8 个」。单机服务需在接收器专用主体上启用 `local_task_maintenance: true`。清理、复核和更改 reviewer 使用 `maintain`，ask 使用 `control`。默认配置维持原有单机 REST 范围。已移除的工作树由 ATO 返回任务绑定和 applied 回执，集群排队与回执丢失会分别标注。
- 提交、验证、issue 派发和保存项目模板接受 `repo` 与 `request`，实际 spec 来自该工程的固定模板。个人草稿、个人收件箱、个人视图通过已配置的 `task_web_url` 打开 ATO 工作台。需要独立人工决定的操作保留 ATO 的 human 鉴权，普通服务凭据会得到 FORBIDDEN。请用个人 ATO 身份处理。服务会继续核验项目成员资格和任务证据。
- 群内回执展示可公开的标识、状态和计数。原始 diff、日志、私有材料和凭据留在 ATO。签名消息重复投递时沿用第一次受理记录。写操作已发出后进程中断会报告回执待核对。
