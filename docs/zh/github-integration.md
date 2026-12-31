# GitHub 集成

[English](../github-integration.md)

ATO 原生跟踪 GitHub 仓库，把活动投影到执行工作台，并可由 GitHub 事件创建任务、把任务状态写回 GitHub。集成实现在 ATO 服务、`web/workbench` 前端和官方 `ato-webhook` 接收器中；原来的独立桌面看板不再保留，浏览器直接使用工作台。

## 范围

纳入本版本：

- 仓库管理：跟踪已绑定到已授权 ATO 仓库的 GitHub 仓库。
- 看板数据：缓存的 Pull Request、Issue、Projects v2 条目、年度活动热力图与每日活动记录。
- GitHub 事件派发：Issue 标签、Issue/PR 评论命令、Pull Request 事件创建 ATO 任务。
- 状态回写：任务状态变化写回 Issue/PR 评论与标签。
- 关联：保存 GitHub Issue/PR 与由它创建的 ATO 任务之间的关联。

本版本不包含：

- 贡献者排行与 ASF 角色徽章。
- GitHub Enterprise Server 与 GitHub App 安装令牌；首版使用一个服务端令牌访问固定的 `https://api.github.com`。
- 通过 GitHub 评论执行任务操作；回答、验收、STOP 和恢复仍在工作台、REST 与 MCP 中进行。

## 凭据与授权

ATO 服务持有一个 GitHub 令牌，并在服务配置中把 GitHub 仓库绑定到 ATO 仓库别名：

```json
{
  "github": {
    "token_env": "ATO_GITHUB_TOKEN",
    "repositories": { "demo": "example-org/example-repo" }
  }
}
```

- 令牌从 `token_env` 指定的环境变量读取，不写入状态数据库、不由操作返回、不写入日志。
- GitHub API 源站固定为 `https://api.github.com`，ATO 不会为本集成请求用户提供的 URL。
- 每次看板读取和仓库管理都按绑定的 ATO 仓库别名授权，调用者只能看到其有权访问的别名对应的 GitHub 数据。
- `github_board` 需要 `read`；`github_sync` 与仓库管理需要 `control`。修改类操作沿用现有的 `request_id` / `Idempotency-Key` 规则。

修改 GitHub 仓库绑定或服务令牌后，请重启 `ato serve`。监听进程在启动时创建 GitHub 客户端。若用 `SIGHUP` 重载这些变更，进程会返回 `BINDING_CHANGED` 并保留原配置。

## 操作

| 操作 | REST | scope | 作用 |
| --- | --- | --- | --- |
| `github_board` | `GET /api/v1/github/board` | `read` | 读取授权范围内的看板快照，可用 `year`、`date`、`repo`（ATO 别名）过滤。 |
| `github_pr_evidence` | `GET /api/v1/github/pr-evidence?repo=demo&number=42` | `read` | 读取已跟踪 PR 的缓存采样。 |
| `github_pr_evidence_refresh` | `POST /api/v1/github/pr-evidence` | `read` + `control` | 携带幂等键和 `{"repo":"demo","number":42,"refresh":true}` 刷新指定 PR。 |
| `github_sync` | `POST /api/v1/github/sync` | `control` | 同步一个或全部已跟踪仓库的 GitHub 缓存数据。 |
| `github_repo_add` | `POST /api/v1/github/repositories` | `control` | 开始跟踪一个已绑定的仓库，并记录可选的颜色标签。 |
| `github_repo_update` | `POST /api/v1/github/repositories/{repo}/update` | `control` | 修改已跟踪仓库的启用状态或颜色标签。 |
| `github_repo_remove` | `POST /api/v1/github/repositories/{repo}/remove` | `control` | 取消跟踪并删除该仓库的看板缓存行。 |

相同操作同时以 MCP 工具提供（`ato_github_board`、`ato_github_pr_evidence`、`ato_github_pr_evidence_refresh`、`ato_github_sync`、`ato_github_repo_add`、`ato_github_repo_update`、`ato_github_repo_remove`），并在工作台 API 的 `/workbench/api/v1/github/...` 下提供。`github_board` 返回已跟踪仓库及其同步状态、跟踪的 Pull Request 与 Issue、Projects v2 条目，以及所请求年份和日期的活动热力图与日报。

`github_sync` 分页获取 Pull Request、Issue、当年 1 月 1 日零时（UTC）以来的提交、Projects v2 及其卡片。每个仓库的所有分页读取成功后才更新该仓库的快照。Projects 单独保存快照。任一页读取失败时，ATO 会保留对应的上一次快照并报告失败。

重试同一次写操作时，沿用原请求 ID 即可取回已记录的结果。发起新操作（包括重新同步）时请使用新的 ID。参数或相关仓库绑定发生变化后复用旧 ID 会返回 `REQUEST_CONFLICT`。如果把别名改绑到另一个 GitHub 仓库，看板会隐藏旧仓库并停止同步它。需要重新添加新绑定才能开始跟踪。

### PR 证据与 ATO 内部验收

在跟踪项中展开 **PR 证据**。看板及详情 GET 均读取 GitHub 本地缓存。提供已配置的仓库别名和正整数 PR 编号。GET 拒绝 `refresh=true`。执行“刷新此 PR”时，POST 需携带 `Idempotency-Key`，工作台还需启用操作权限。调用 MCP 的 `ato_github_pr_evidence` 时，显式传入 `refresh: true` 和 `request_id` 可执行同一次受控刷新。独立控制工具 `ato_github_pr_evidence_refresh` 也要求这两个字段。重放时核对刷新回执，再按当前权限读取证据。新采样使用新请求键。

详情包含采样的 `head_sha`、`evidence_synced_at`、GitHub 原始审阅与汇总结论、判定后的审阅与 CI、旧采样及已观测历史。证据不完整时两项摘要返回未知，保留已见阻塞与旧意见。取消阶段需要步骤或明确未执行的证明，只有时间戳时显示未知。无法确认尝试顺序时并列展示。历史覆盖 `history_complete` 独立标注。刷新更新 GitHub 派生缓存和请求回执。分支保护及 ATO 任务状态由各自的权威系统判定。

可选对照使用同机接收器。在服务配置中把 `github.webhook_port` 设为接收器的回环监听端口，`github.webhook_principal` 设为该接收器读取任务状态使用的现有 ATO 主体。变更绑定后重启服务。宿主使用该主体的令牌向固定回环管理端点读取 `GET /manage/github/associations?repo=demo&full_name=acme%2Fdemo&pr=42`（最近 200 条匹配），逐条核对当前调用者的任务状态权限及实际仓库绑定。未配置、无关联、不可见均返回空的 `internal` 列表。只有已完成且验收产物绑定完整提交 OID，才能与样本 head 对齐或判定偏离。只有产物标识、分支、树或补丁时显示不可比（`incomparable`）。

内部验收要求适用的宿主检查全部通过、必需审阅获有效批准，且人工标准已有绑定当前任务、运行、产物和基线的验收决定。旧版检查失败的完成记录仍显示阻塞。样本未能确认 head 时提交不可比。有可见任务但关联截断或读取中断时，`internal_partial` 标识内部缺口。

定向刷新仅支持跟踪中的开放 PR。目标已移除或关闭时，同键重放保留原错误，恢复后使用新键采样。连接中断时，已写入缓存的失败样本可通过重放读取。存储结果不明时保留未决请求。

详情读取或定向刷新返回 401 时，工作台清除已展开的证据，等待用户重试。返回 403 或 404 时，工作台清除详情并重新读取可见仓库。控制操作被拒绝时还会隐藏刷新按钮。重新展开可见的 PR 即可读取当前授权下的任务证据。失权前发出的请求即使稍后成功，工作台也会丢弃其响应。

## 存储

GitHub 缓存属于派生状态，单独保存在 ATO 状态目录（`ATO_HOME`，默认 `~/.local/share/ato/v2`）下的 SQLite 文件 `github-cache.db` 中。缓存仅属于本机服务：集群控制端不提供这些 GitHub 操作，PostgreSQL 一致性不在本版本内。

表：

- `github_tracked_repos`：别名、完整名称、owner、name、默认分支、颜色标签、启用状态、上次同步时间，以及开放 PR/Issue 计数。
- `github_tracked_items`：每个仓库的 Pull Request 与 Issue 快照（state、draft、author、标签、URL、时间）。PR 行还记录 head SHA、GitHub 审阅决定、采样时间、完整性和版本。旧记录迁移后等首次同步再判定。
- `github_pr_reviews` 和 `github_pr_checks` 保存已观测的审阅与检查证据。
- `github_project_items`：Projects v2 卡片（项目、仓库、内容类型与编号、状态、优先级、迭代、URL、时间）。
- `github_daily_activities`：供热力图和日报视图使用的按日期活动记录。
- `github_sync_state`：按范围的同步状态、上次同步时间与错误信息。

取消跟踪会删除该仓库的缓存行，下次同步会重新生成。缓存文件以仅属主可用权限创建在任务账本旁，沿用现有单机状态布局。

### Pull Request 证据

同步按每批 20 个开放 PR 查询，逐项核对 REST head、GraphQL head 与末次提交的 SHA。审阅与检查上下文各取前 50 条，各自最多补 3 页。每个仓库的证据同步共用 20 次请求预算，包含复核。剩余额度低于 200 时停止后续证据请求。每条未覆盖的 PR 都带有缺口原因。仓库同步失败时，先前明细归入历史。迟到的结果按采样前记录的版本和 head 校验。

Go 服务将摘要放在 `Item.Evidence`。调用方传入可见仓库别名，通过 `Service.PREvidence` 读取缓存。显式调用 `Service.RefreshPREvidence` 时，调用方还需独立解析控制权限，传入两个授权集合。定向刷新仅采样一个开放 PR，按需读取 Actions 作业与取消注解。历史只列已观测记录，完整性单独标识。无法确认先后时 `is_latest` 为 null。审阅状态描述可见意见，GitHub 分支保护与 ATO 任务验收分别判定。

同次同步的剩余额度低于 200 时，后续仓库也停止证据查询。请求次数按仓库单独计数。`sample_scope` 标明证据来自仓库同步（`repo`）或定向刷新（`pr`）。仓库同步报错后，定向成功只恢复该 PR，其他 PR 仍保留缺口，仓库回执继续反映批量同步结果。

同一 head、来源、工作流、运行和检查在排队、执行和完成期间沿用已核实的尝试编号与逻辑键，状态和时间采用本次采样值。迟到的成功汇总遗漏已知较新尝试时，标记 `attempt_order_unknown`。只在 Actions 作业列表中观测到的历史记录保留引用，最新标记为空。连接变化导致同一 ID 出现冲突状态时，采样标为不完整，保留阻塞项，另一状态记入 `conflicting_state`。

## 工作台

`web/workbench` 新增 GitHub 视图，包含三个区域：

- 概览：所选仓库与日期的年度活动热力图与每日活动记录。
- 跟踪项：所选仓库的 Pull Request、Issue 与 Projects v2 卡片。
- 仓库管理：添加、启用、停用、移除已跟踪仓库，设置颜色标签，执行 `github_sync` 并查看上次同步状态。

视图沿用现有工作台约定：同源会话鉴权、现有 CSP、中英文界面文案，以及与其他任务视图相同的响应封套。仓库变更（同步、跟踪、更新、移除）受执行看板 `can_act` 操作开关约束：只读看板保留读取能力并禁用写入控件。

## Webhook 接收器

`ato-webhook` 新增 `github` 适配器，在回环监听的 `POST /webhooks/github` 提供服务。完整配置示例见 [examples/github-webhook.json](../../examples/github-webhook.json)。

- 验签：每次投递必须携带 `X-Hub-Signature-256`，即用 `github.webhook_secret_env` 指定密钥对原始正文计算的 HMAC-SHA256。缺失或签名不符直接返回 `401`，不读取任务状态。带 `Origin` 头的请求会被拒绝。
- 投递身份：必须携带 `X-GitHub-Delivery`。提交到 ATO 时使用由 `contract.InboundKey` 基于 `ato-webhook-v1`、`github`、仓库完整名称与投递 ID 派生的幂等键，接收器自己的 SQLite 日志对重放去重。`ping` 投递只应答，不创建任务。
- 客户端身份与限流：来源配额按路由和客户端地址计，发送者配额按仓库和已验签发送者计。`ato-webhook` 只监听回环 TCP 地址。请在顶层 `trusted_proxies` 中填写代理的 IP 或 CIDR。配置解析器接受 `"unix"`，该值对 TCP 连接无效。只有来自列出的代理对端时才从右向左解析 `X-Forwarded-For`，或回退到单个 `X-Real-IP`，其他直连对端会忽略转发头并使用对端地址。经由反代部署时，将 `trusted_proxies` 设为反代地址，并要求反代覆盖 `X-Real-IP` 或清除客户端自带值后追加真实客户端地址到 `X-Forwarded-For`。
- 路由：`github.repositories` 把 `<owner/repo>` 映射到一条路由，包含 ATO 仓库别名（`repo`）、必填的 `senders` 允许名单、可选触发器、可选回写策略与任务规范模板。

### 触发器

每条路由可以启用以下任意触发器：

| 触发器 | GitHub 事件 | 配置 | 任务规范来源 |
| --- | --- | --- | --- |
| Issue 标签 | `issues`，action 为 `labeled` | `triggers.issue_label.labels`（标签允许名单） | `triggers.issue_label.spec` |
| 评论命令 | `issue_comment`，action 为 `created`，对象为 Issue 或 Pull Request | `triggers.comment_command.command`（例如 `/ato run`） | `triggers.comment_command.spec` |
| Pull Request | `pull_request`，action 在配置列表中 | `triggers.pull_request.actions`（例如 `opened`、`synchronize`、`reopened`） | `triggers.pull_request.spec` |

评论命令必须是评论正文首个非空行的前缀；命令之后的文本以 `{command_args}` 提供给模板。所有触发器的发送者登录名都必须出现在该路由的 `senders` 允许名单中。

### 任务规范模板

触发器携带与 `POST /api/v1/tasks` 相同的任务规范对象。模板中的字符串值可以使用以下占位符：

- Issue 上下文：`{issue.number}`、`{issue.title}`、`{issue.body}`、`{issue.url}`、`{issue.labels}`。
- Pull Request 上下文：`{pr.number}`、`{pr.title}`、`{pr.body}`、`{pr.url}`、`{pr.head_sha}`、`{pr.head_ref}`、`{pr.base_ref}`。
- 投递上下文：`{sender}`、`{command_args}`、`{comment_url}`。

占位符替换为经过 JSON 转义的值；正文类文本在替换前按 UTF-8 边界截断到有界长度。`{pr.head_sha}`、`{pr.head_ref}`、`{pr.base_ref}` 只对 Pull Request 事件触发器可用；Pull Request 上的 Issue/PR 评论命令提供 PR 的编号、标题、正文与 URL，模板要求不可用的占位符时拒绝该事件。无法生成合法任务规范的模板会被拒绝并记录，不调用 ATO。模板中的 `base_ref` 原样传递：`HEAD` 解析为 ATO 仓库的 HEAD，`{pr.head_sha}` 要求该提交已存在于 ATO 仓库中。

### 关联与回写

ATO 受理任务后，接收器在 SQLite 日志（`github_tasks`）中保存关联（仓库、对象类型与编号、任务 ID、状态评论 ID、最近状态），并在 `GET /manage/github/associations` 提供读取，调用时需携带接收器自己的 ATO bearer 令牌。后台工作器以退避间隔轮询 `GET /api/v1/tasks/{task_id}`，在任务状态变化时按路由的 `writeback` 策略执行：

- `writeback.comments`：在 Issue 或 Pull Request 上创建或更新一条状态评论。评论带有隐藏标记 `<!-- ato-association:<task_id> -->`，后续状态变化原地编辑。
- `writeback.labels`：为当前状态添加配置的标签（`running`、`passed`、`failed`），并移除其他状态映射的标签。

任务状态映射：`completed` 与 `passed` 映射为 `passed`；`failed`、`stopped`、`cancelled`、`canceled`、`invalidated`、`rejected` 映射为 `failed`。其余状态（包括 `blocked`、`waiting_input`、`awaiting_acceptance`）保持 `running` 标签并继续轮询，直至任务结算。配置了 `task_web_url` 时，状态评论附带 `<task_web_url>/tasks/<task_id>` 任务页链接，与其他渠道消息使用同一任务页。

回写只使用 `github.token_env` 指定的令牌和固定的 GitHub API 源站。请求限制响应大小，按原有上限退避重试。明确拒绝的请求记录错误。编辑已删除的评论返回 `404` 时，按创建流程补发状态评论。

**新投递的评论回执。** 接收器先在本地登记创建意图，再发出 POST。评论带有第二个隐藏标记，绑定原投递、请求、任务、目标、状态正文和被替换的评论。保存 ID 后才处理标签。若响应丢失、截断或进程在保存前中断，后续轮询用同一凭据读取 `/user`，分页核实原事项的评论。仅在完整结果中找到一条发布者 ID 和原始正文都匹配的评论，才补记 ID，继续未完成步骤。任务状态已变化时会编辑找回的评论。

无法确认身份（包括不支持 `/user` 的令牌）、无权查询、分页不完整、没有匹配或多条可信匹配时，不再创建评论。身份响应被截断、同文评论无作者 ID、已声明的后续页为空或总页数前后不一致时，都保留待查。使用接收器令牌读取未按 PR 过滤的 `GET /manage/github/associations`。其中 `comment_receipt_pending: true` 和 `done: false` 表示仍待核查。达到原重试上限后自动查证停止，记录保留。核对原仓库、事项、投递和任务，避免通过重跑任务补发。旧投递沿用原策略，升级和重复投递都不会补写旧记录。

## 安全

- 任何状态读取之前先验签：HMAC-SHA256 常量时间比较、只允许单个签名字段、请求体大小上限、严格 JSON 解码、必须携带 Delivery ID。
- 密钥（webhook secret、GitHub 令牌、ATO bearer）只来自环境变量，不写日志，并纳入现有脱敏。
- GitHub API 源站固定，ATO 不请求事件或模板提供的 URL；事件中的链接仅作为文本保存。
- 双重授权：ATO 校验接收器主体对提交与状态读取的 scope 与仓库绑定；工作台校验登录主体对看板读取与仓库管理的仓库访问权限。

## 测试

- 单元测试覆盖签名校验向量、缺失与重复请求头、请求体超限、重放去重、路由允许名单、模板替换与转义、非法模板拒绝。
- 同步测试通过注入的 HTTP 传输连接 `httptest` 的 GitHub GraphQL/REST 夹具与假 ATO API，沿用现有 provider 与 webhook 测试方式。
- 存储测试通过共享记录层同时覆盖 SQLite 与 PostgreSQL 后端。
- 工作台测试覆盖新视图的数据映射，并运行 `tsc --noEmit`、`npm test` 与 `vite build`。
- 仓库守门脚本（`check_core_dependencies.sh`、`check_tracked_artifacts.mjs`、`check_doc_links.mjs` 与操作矩阵）保持通过。

## 首版限制

- 只使用一个服务端令牌；没有按用户的 GitHub 凭据，也没有 GitHub App 流程。
- 看板缓存仅为本机单机状态；不含集群控制端与 PostgreSQL 一致性。
- Projects v2 数据需要令牌具备 Projects 读取权限；缺少权限时项目条目保持为空，同步状态会报告缺少能力。
- `github_sync` 在单个请求内执行（90 秒期限）；特别大的仓库可能需要减少跟踪仓库数量，或将后台同步工作器留待后续版本。
- 不导入原 gh-dash 桌面程序的 `config.yml` 分区规则；仓库跟踪通过上述操作管理。
