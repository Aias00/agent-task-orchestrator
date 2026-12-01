# 飞书事件订阅接入 ATO Go

独立进程 `ato-webhook` 监听 `POST /webhooks/feishu`，默认绑定
`127.0.0.1:8770`。公网 HTTPS 反向代理只需转发这条路径。已有的 ATO Go
管理监听器留在私网或回环地址，接收器经 bearer 认证调用它的
`POST /api/v1/tasks`。可选的消息功能通过同一入口接收状态查询和补充材料。

## 配置和启动

1. 为接收器在 **ATO Go 本地模式**的管理 API 配置中建立专用主体。按路由限制仓库别名，提交和补充材料需要 `control` scope，启用消息功能时也授予状态查询所需的 `read` scope。将专用 bearer 密钥注入接收器进程的 `ATO_WEBHOOK_BEARER`。示例使用回环 HTTP。跨主机时将 `ato_url` 设为私网 HTTPS origin，路径由接收器固定。保持同一主体、仓库绑定及 ATO 幂等记录。参考 [ATO 管理 API 配置](mcp-api.md)。
2. 在飞书开放平台创建企业自建应用，启用机器人能力，在「事件与回调」选择「将事件发送至开发者服务器」。启用 Encrypt Key，取得同一应用的 Verification Token。由进程管理器将两个值分别注入 `ATO_FEISHU_ENCRYPT_KEY` 和 `ATO_FEISHU_VERIFICATION_TOKEN`。添加「接收消息」事件 `im.message.receive_v1`，为接收群里直接发送的命令，申请「获取群组中所有消息」权限 `im:message.group_msg`（敏感权限）。只有群 @ 消息权限的应用只能收到提及机器人的群消息。需要单聊时再申请「读取用户发给机器人的单聊消息」`im:message.p2p_msg:readonly`。发布并安装已批准版本，把机器人加入目标群。参考 [接收消息](https://open.feishu.cn/document/server-docs/im-v1/message/events/receive) 和 [加密配置](https://open.feishu.cn/document/server-docs/event-subscription-guide/event-subscription-configure-/encrypt-key-encryption-configuration-case)。
3. 复制 [脱敏配置与任务模板](../examples/feishu-webhook.json)，填入目标租户 key、应用 ID、机器人 open ID，以及同一应用视角下的 chat ID 和允许的发送者 open ID。飞书管理侧可从授权的事件调试数据核对 `header.tenant_key`、`header.app_id`、`event.message.chat_id` 和 `event.sender.sender_id.open_id`，机器人 open ID 可从机器人信息接口核对。按聊天或按私聊用户配置任务模板（见下文），令两处 `repo` 与 ATO 的别名一致，并将占位 `base_ref` 换成已存在的完整 commit。状态目录使用专用绝对路径，其父目录须已存在。接收器会创建状态目录和数据库，权限分别为 `0700`、`0600`。现有目录和数据库须归接收器用户所有，目录权限仅限该用户。以下命令从仓库根目录执行。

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
6. 将公网 HTTPS 路径 `https://hooks.example.com/webhooks/feishu` 转发到回环监听器同一路径。代理保留请求原始正文和 `X-Lark-Request-Timestamp`、`X-Lark-Request-Nonce`、`X-Lark-Signature` 请求头，关闭请求正文及凭据日志。到飞书控制台保存该请求地址。URL 校验只使用飞书 Verification Token 并回送 JSON `challenge`，不会创建任务。加密模式下校验请求也使用 `encrypt` 包裹，允许该请求没有签名。业务事件必须加密并签名，时间戳允许前后五分钟偏差。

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

例如，若组内有 `agent-task-orchestrator` 和 `tetherd`：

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

在允许的群聊或单聊中，直接发送 `/ato run 提取 README 的运行要求`。群聊和单聊都无需 @ 机器人，也支持在命令前 @ATO 机器人。群里实际 @ATO 后也可以直接用自然语言。默认忽略没有提及机器人的普通群消息；启用 `accept_group_text` 后也接收顶层纯文本。引用已有任务的回复继续按原任务处理。
接收器仅处理当前路由允许的真人发送者的文本命令。
`<task>` 是最多 2048 个 UTF-8 字节的材料。接收器把它作为 JSON 引号包住的文本追加到
模板的 `worker_contract.objective`，并标注材料不授予权限。仓库、提交基线、范围、授权、
沙箱、验收命令和目标 URL 都来自运维侧配置。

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

接收器的回归测试源码使用合成事件、临时目录和本地模拟 ATO。


## 已有任务与个人操作页

在 webhook 配置中设置 `"task_web_url": "https://tasks.example.org"`，查询回复会使用 ATO 的任务投影。父任务的回复优先列出待人工处理的子任务，链接指向子任务以及对应问题。回复包含处理方、原因、下一步、执行代次、证据时间和已有输入覆盖摘要。

对通过其他入口提交的任务，可在对应聊天路由下配置 `"task_ids": ["task-…"]`，填写完整任务 ID。此设置给已允许发送者开放该聊天内的状态查询，ATO 服务身份仍须能读取对应仓库和任务。通过 webhook 提交的任务继续使用已有回执关联。机器人依旧使用服务身份处理查询和补充。个人登录、回答与恢复的配置见[任务详情页](task-surface.md)。
