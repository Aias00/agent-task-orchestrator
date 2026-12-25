# 宿主 Git 提交收尾

独立任务需要把验证产物自动提交到主分支时，在 `worker_contract` 中显式设置
`"commit_on_completion": true`。本地 CLI、REST、MCP 与集群独立任务使用同一契约。
省略或设置 `false` 时关闭。省略字段不进入冻结文档，已有规格摘要和请求重放保持兼容。
父任务、子任务及最终验收继续使用 DAG 产物协议，规格拒绝在这些角色上设置 `true`。

验证回显有效开关。开启后，worker 在原沙箱交付文件并真实返回 `completed`。
宿主独立运行冻结检查、执行 guardrails 和配置的审阅，然后核对执行清理、STOP、run
归属及产物绑定。人工验收继续通过原有人工入口记录。已有 worker 权限继承和
`approval_policy` 保持原样。

## 产物与提交

- 宿主读取冻结 base、绑定工作树、非忽略的新增文件和已跟踪文件。共享环境路径
  与 `.codex/tasks` 保留 base 中已有的条目，工作树中的本地变化不进入产物。
  新增的 Git 忽略文件不进入提交，包括被强制加入索引的新增忽略文件。
- 产物标识由 base、路径、Git 模式和实际文件字节摘要得到，并包含 Gitlink 条目。
  符号链接记录链接文本，安全读取不会穿过符号链接目录。二进制和可执行位原样映射
  到 Git。Git 的过滤器、换行转换和索引标志可能影响常规 diff，审阅需以列出的路径
  和原始字节为准。发布时再用同一产物计算核对完整 guardrails。
- 宿主由固定参数、独立的临时宿主索引和 Git plumbing 创建候选提交，以冻结 base
  为唯一父提交。空改动使用 base 并返回 `changed: false`。有改动时，宿主先通过 CAS 更新
  `refs/heads/ato/<task_id>`，保留可核验的任务分支，然后自动发布到本地 `main`。
  仓库没有 `main` 时，目标为主工作树 HEAD 所指的本地分支。
- 目标必须包含冻结 base。若目标仍在冻结 base，直接快进到候选提交。若目标已经前进，宿主以冻结 base 为
  合并基点，使用 `git merge-tree --write-tree --merge-base` 合并两边的改动，
  生成以当前目标分支顶端为唯一父提交的线性提交，沿用候选提交的验证信息。
  每次发布尝试都用冻结的 guardrails 检查相对于目标分支顶端的实际改动，包括合并后发生路径变化的文件。
  目标分支并发移动时，宿主重新读取分支并计算合并，最多尝试三次。
- 主工作树检出目标分支时，宿主在移动分支前检查将要更新的路径。如果与已暂存、
  未暂存或未跟踪的本地改动重叠，本次发布阻塞。成功后宿主同步主工作树和索引，
  保留无关改动。目标在其他工作树中检出时，宿主拒绝移动目标引用。目标无人检出时，只更新目标引用。任务工作树保留验证现场。
- 集群 worker 只写本地待收尾状态。绑定执行节点的 reconcile 持共享任务行锁核对
  节点身份、控制版本、运行意图和租约，并在 ref 更新和本地结算边界复核。
  控制机只持久化命令及节点快照。待收尾状态保持节点容量预留，明确失败后释放，
  集群产物导出沿用相同的内容标识和 Git tree。

## 推送与手动发布

同时启用 `commit_on_completion` 和 `push_on_completion` 时，宿主在本地分支更新并同步后，把落地记录指向的确切提交推送到原目标引用。空产物和树内容未变的落地会跳过推送。推送默认关闭。支持本地裸仓库、`file://`、HTTPS 和 SSH 地址。明确的非快进拒绝可按冻结合同和修复预算触发续跑。其他明确拒绝记录 `HOST_PUSH_FAILED`。

自动推送在发送前持久化任务、输入版本、落地提交和远端绑定。远端请求期间，其他任务可以继续写入 SQLite。发送未决时，同一任务拒绝 STOP、新增输入和审阅配置变更。集群控制端在自动推送预约期间拒绝 STOP，保留换租后对账的入口。重试查询原回执或核对原远端引用是否包含落地提交。完成前重新核对任务引用、落地见证、同步状态和当前产物。升级后恢复旧版成功回执时也进行同样的复核。现场漂移时保留远端结果，恢复原引用及产物后可继续结算。无法见证原任务引用更新时，发布保持未决。

已完成的独立任务可以使用 `ato project land TASK_ID [--push]` 发布到现有的 `main`。空产物同样要求 `main` 包含冻结基线。清理工作树后再执行 `--push`，发送的仍是原落地记录中的提交。集群接口为 `ato cluster land --config CONFIG --task-id TASK_ID [--push]` 和 `POST /api/v1/tasks/{task_id}/land`。HTTP 请求使用幂等键及可选布尔字段 `push`，调用方需要目标节点、仓库的授权以及 `maintain` 权限。控制端将命令与已验证的运行及执行节点绑定，同一幂等键可查询执行回执。

### HTTPS 认证

仅当原始 `remote.origin.url` 指向 `https://github.com/OWNER/REPO`（可带 `.git`，端口省略或显式指定 `:443`）时，宿主才为推送、`ls-remote` 和核验用的 fetch 启用凭据助手。其他 HTTPS 主机及端口维持匿名访问。SSH 和本地路径的处理不变。

GitHub 要求认证时，宿主优先使用固定安装位置的 GitHub CLI（`gh auth git-credential`），在 macOS 上还可使用系统 Git 的钥匙串助手。助手只收到读取请求，ATO 不保存或删除凭据。宿主会检查助手文件和目录的所有者及写权限，允许 macOS 的 admin 组维护 Homebrew 目录。Git 全局及系统配置、仓库助手、URL 重写、重定向和交互提示仍然禁用。Worker、验收命令和托管仓库克隆不会获得这条认证路径。

请确认运行宿主的账户已通过 `gh auth status --hostname github.com` 登录，或可访问已有钥匙串条目。前台登录成功也可能因后台进程的钥匙串访问权限而无法使用。

Git 交付层会区分缺少凭据、认证被拒和网络不可达。连接失败时，远端可能已收到提交。对于发送结果未决的任务，修复认证或手动推送原落地提交后，执行 `ato resume TASK_ID`。宿主只读核验原目标引用是否包含原落地提交，不会重复推送。验证成功后记录 `observed`。端点变化、引用缺失或提交未被包含时保留未决状态。

## 回执与恢复

| 收据状态 | 含义 |
| --- | --- |
| `pending` | 原 worker、检查和审阅的收据已持久化。Git 对象准备后，`candidate_commit` 和 `tree` 先于 ref 更新持久化 |
| `blocked` | 宿主收尾失败，记录稳定错误码，保留原证据、工作树和已有候选提交 |
| `completed` | 任务分支已核对，有改动的产物已发布到目标分支。可读到 `commit`、`branch`、`product_id`、`verified_run_id` 和本次收尾的 `run_id` |

用 status 查看 product 中的 `host_finalization`，用 trace 查看收尾事件。
发生冲突时，status 的 `host_finalization.conflict` 保留有界的
`category`、`frozen_base`、`candidate`、`target_ref`、`target_head`、`paths`、
`landing_receipt` 和 `recovery`。本地状态沿用既有凭据与路径脱敏规则。
本地 SQLite 使用既有 run、product JSON 和 event，无需迁移。ref 更新和收尾收据之间
存在跨存储崩溃窗口。恢复时核对原验收收据、任务引用及目标分支的发布记录。
若任务引用已更新，宿主可继续未完成的目标分支更新或主工作树同步，避免重复提交。
若目标引用已更新但主工作树尚未同步，恢复时会重新核对索引和文件。与发布路径重叠的本地改动（包括删除）会保留，并报告 `HOST_GIT_CONFLICT`。
若同步在部分文件写入后中断，宿主会核对这些路径与新旧树的内容，继续同步同一提交。
在前一任务完成同步前，后续任务不能移动同一目标分支；前一任务恢复后即可重试。
收据中的 `branch` 与 `commit` 记录任务分支及其候选提交。目标分支 CAS 同时记录
`refs/ato/landed/<candidate_commit>/<target_ref>`，该引用指向实际发布的提交。
宿主在更新目标引用前，将发布协议写入任务的宿主产物目录。即使候选提交由旧版宿主生成，只要在升级后发布，重新核验时仍要求目标发布记录。缺少记录会报告冲突。主工作树随后切换分支时，恢复仍核对原发布目标。
STOP 后保留 intent，恢复需要显式 resume。任务分支出现意外提交时保留现场。
内容漂移在发布前检测时拒绝更新 ref，在 CAS 后发现漂移时保留已发布的已验证提交并阻止
结算，恢复时须重新匹配已验证内容。

`HOST_GIT_CONFLICT` 表示任务分支异常移动、目标分支合并冲突或主工作树无法安全更新，收尾回执中的 `conflict.category`
会进一步标记 `text_merge_conflict`、`target_moved`、`retry_exhausted`、`dirty_worktree`、`stale_candidate`
或 `invalid_candidate`。回执同时保留冻结 base、候选提交、目标引用与目标 head、冲突路径和修复动作。
只有 `HOST_GIT_CONFLICT` 且 `conflict.category=text_merge_conflict` 会进入现有 landing repair 的 resume 续跑。
可安全处理的纯文本冲突会重建工作树，worker 解决标记后再运行原有检查。目标移动、脏工作树、候选过期和候选无效仍需按收据中的修复动作处置，不能通过该续跑路径恢复。
`HOST_GIT_FAILED` 表示 Git 对象准备或发布
失败。`PRODUCT_CHANGED`、`GUARDRAIL_VIOLATION`、`BINDING_CHANGED`、
`INVALID_EVIDENCE` 与清理错误指示相应的门禁。修复原因后，resume 创建宿主收尾 run，
保留原验证 run，不重投 worker、重跑检查或重跑审阅。宿主收尾 run 的历史 worker timeout
为 `not_applicable`。worker 真实失败仍走原 resume。
已发布的本地独立任务可在相同产物上 recheck。旧版宿主已完成的任务按原收据核验任务引用，主分支保持原位。落盘失败时按现有请求日志处理不确定回执，
用 status 和 trace 核对结果。

## 验证

在仓库根目录运行 `ATO_INTEGRATION_GIT=1 go test -race -run TestPublishPrimaryBranch ./internal/gitops`，
可验证快进、并发提交的线性合并、冲突处理、主工作树同步及发布中断后的恢复。
