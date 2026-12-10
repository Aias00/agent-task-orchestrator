# 多 worker 编排首版实现报告

Historical design or implementation record. The current execution contract is described in the [Observer execution policy](../../observer-execution-policy.md).

**Historical record.** The separate workflow commands, routes, tools and IDs shown here have been retired. Use the [current parent task contract](../../parent-child-tasks.md). Results below apply to the revisions recorded here.

后续实现：跨设备 workflow 已另行补充代码与隔离测试源码，见 [实现交付报告](cross-device-workflow-implementation.md)。该后续改造尚未运行测试；本文既有验证结果不覆盖它。

后续状态（2026-11-28）：已合并本地 main，完成联合版本的 225 项核心/服务测试、27 项 PostgreSQL 集群测试及实际 HTTP/stdio 检查，见[合并验证记录](combined-validation.md)。下文“未执行”描述原实现交付时状态；跨设备 workflow 后端仍未接入。

实现日期：2026-11-28。基线：`f7a9dbb`（设计）/ `c65583a`（v2.2.0）。

**本报告表示代码交付和静态审查，不表示测试、真实 provider、本机端到端或人工验收已通过。** 按任务授权，未执行测试、测试性质构建、服务启动、真实 provider 调用、部署、数据库维护、合并 main、推送或发版。隔离测试代码已补充，等待用户通知执行。

## 输入与首版决策

入口规范 `schema_version: 1`，字段为 `repo`、`base_ref`、`parent`、`nodes`、`max_parallel`，可选父 `reviewer`、`guardrails`。CLI 使用仓库路径；API/MCP 使用已配置白名单 alias，内外 `repo` 必须一致。`parent` 和子 `worker_contract` 复用单任务目标、scope、authorization、acceptance、agent、sandbox 和 timeout 结构。

- DAG 包含 1–64 个**必需**节点；ID 唯一，依赖存在，无自依赖、重复依赖或环。确定性拓扑顺序采用同层 ID 排序。所有节点都连到隐含最终节点 `__final__`，没有被遗忘的可选分支。`max_parallel` 为 1–16 的整数，bool 非法。
- `base_ref` 在提交时解析为初始 commit。规范存储 canonical SHA-256，读取时核对；运行时输入、产物、run 和人工回执放在独立状态/manifest 中。任务原始 DAG 不可在线修改。
- CLI、REST、MCP 均要求父/每个子 worker 显式 `timeout_seconds`（5–7200），每个 reviewer 显式 timeout（5–3600）。子任务普通恢复沿用冻结值，不能套用单任务 timeout override。父没有生成代码的 worker：其 timeout 用作最终每条独立 command check 的期限；子任务 command check 也使用该子 timeout。Reviewer 保留自己的期限。不是全 DAG 总时长截止线。
- 首版授权文本必须与父逐字一致，父 objective/scope 会加到子 scope 中。自由文本不能自动证明语义子集，因此不能通过改写文字扩大授权。禁止额外 writable_roots 和共享环境链接。父 read-only 时子也必须 read-only。网络权限继承；显式打开必须由父显式允许。没有声明时保留原 adapter 策略；Claude/Pi 尚不能兑现显式网络策略，因此这种组合在规范校验阶段拒绝。不同 agent 可用于不同节点，支持范围仍受现有 adapter/平台限制。
- 失败策略冻结为 `continue_independent`：有依赖的分支等待，无关分支可继续。没有自动拆分、自动改变 DAG 或自动扩权。
- 合并冲突由操作者在保留的集成工作树显式解决，再提交 `resolve` 回执。没有自动选择 ours/theirs，也没有额外集成修复 provider。修复导致需要重新实现时，可显式重建源节点及其后代。
- 原始规范上限 1 MiB，规范化总文档上限 4 MiB；节点、依赖、generation、证据分页另有限额。API 输出超过 4 MiB 拒绝，使用单节点和分页证据继续读取。手工回执文字最多 8192 字节，只持久存储 SHA-256、actor、product/run 和时间。

## 模块与实际执行链路

| 文件 | 职责 |
| --- | --- |
| `ato/workflows/spec.py` | 规范、依赖检查、权限约束、显式 timeout、冻结摘要 |
| `store.py` | 独立 SQLite v1、事务化整份节点状态、稳定 task ID、提交去重、STOP epoch、OS lease |
| `engine.py` | 容量准入、对账、依赖就绪、状态汇总、停止恢复、失效传播、人工验收 |
| `backend.py` | `LocalBackend` 本机 Store/单 worker executor 适配、精确通过证据核对（未使用的 Protocol 声明已移除） |
| `runner.py` | 同 run 单次启动锁/标记、PID 身份、父 STOP 检查、无生成 worker 的最终验证 |
| `products.py` | 独立输入集成工作树、祖先去重、保留冲突、精确快照与 Git refs |
| `daemon.py` | 本机唯一 driver、循环调度、提交/控制唤醒、服务和 Observer 重启恢复 |
| `cli.py` / `interfaces.py` | CLI 命令、共享 REST/MCP facade、权限检查、发现 schema、证据读取 |

提交持久保存父身份与每个节点预留的稳定 `task_id`，再启动独立 driver。一个 tick 持有 workflow 的本机 `flock`，用 SQLite `BEGIN IMMEDIATE` 持久保存容量预留及派发意图；事务提交之后才做 Git/task DB/Popen 副作用。子工作树并行执行，driver 的 Git 准备/集成串行执行。子节点用现有 executor 的 worker、checks、guardrails 和 reviewer，最终节点复用相同检查/审阅流程但传入无副作用的 worker stub。

`ato/executor.py` 只增加可选 check timeout 和外部 STOP predicate，原单任务默认值不变。`ato/worktree.py` 的快照模式默认关闭，不改变原 cleanup 行为。`ato/cli.py`、server service/HTTP/MCP/entrypoints、Observer 是必要接线；主 Store schema 和 `ato/spec.py` 未修改。`pyproject.toml` 显式包含 workflows 包，无新增必装依赖。

## 持久性、状态和恢复

独立文件为 `<task-db-stem>-workflows.db`，`PRAGMA user_version=1`，私有文件/锁目录。单行事务包含所有节点，避免容量与派发意图分别提交。`UNIQUE(owner, request_key)` 处理提交重试；摘要绑定仓库 root/key 和调用者原始规范，HEAD 移动不改变同 key 的历史提交。任务 ID 使用 workflow/node 的 UUID5，generation 改变工作树身份而不改变 task 身份。

这**不是跨两个数据库的原子事务**。恢复按稳定 ID 查询已有 task/run：

| 中断点 | 后续处理 |
| --- | --- |
| 预留之后、Git 之前 | 沿原预留节点重做准备，不再分配容量/ID |
| 工作树/分支之后、task DB 之前 | 核对同路径/分支/基线，复用原工作树 |
| task 之后、run 之前 | 识别 prepared，沿原 task 创建 run |
| run 之后、Popen 之前 | 查询同 active run，重试启动同 run |
| Popen 已启动但回执丢失 | runner 非阻塞锁及 `workflow-started` 排他标记阻止第二次 provider 执行 |
| 已写启动标记但无可核验存活 PID | `unknown` 保留容量，不自动重放；显式 STOP/清理后才能恢复 |
| Git merge 冲突后、manifest 写入前 | 从 MERGE_HEAD、当前 HEAD 和未解决路径恢复冲突证据 |
| 快照之后、artifact 写入前 | 固定提交身份/时间重建相同快照 OID，保留 product ref |
| 新 generation task 记录之后 | 用确定性新路径识别已替换记录，不重复创建 task |

节点的主要状态：`pending → reserved → preparing → launching → running → passed`，也可进入 `waiting_input`、`awaiting_acceptance`、`blocked`、`integration_conflict`、`unknown`、`stopped`。`retry_pending/resuming` 是原 task 新 run 的恢复意图；`invalidating/invalidated` 表示旧输入及验收作废；`resetting` 保留清理意图，清理成功才回 pending。未知、清理中的失效节点继续占并发容量。

父状态汇总为 queued/running/waiting_input/blocked/reconciling/stopping/stopped/completed。独立分支仍执行时保留 running 并呈现分支阻塞；执行未知可显示 reconciling。`status` 同时提供持久状态和当前只读执行观察；它不偷偷启动 worker。`list` 是持久摘要，实时状态读 status。

STOP 先独立事务写 `stop_requested/control_epoch`，然后传播到已知子任务。scheduler 每个准入前、backend 派发前、runner 注册前和 executor 执行检查点都读取停止条件。恢复用 epoch CAS，不能擦除并发的新 STOP。清理继续复用 PID birth identity/process group 安全机制及 ACP 未知回执保护。未核验退出不释放容量，不显示为已停止。

普通 `resume` 保留已通过且输入不变的节点，受容量限制恢复失败/停止节点；有未答问题或未知执行则拒绝。显式 `resume --node-id ID` 选择 passed/awaiting_acceptance/invalidated 节点时，先持久撤销自身及所有后代/最终节点的旧验收，停止旧活动，再建立新 generation 工作树，复用 task ID、新建 run。旧工作树/提交/run/manifest 留在 history。每节点最多 16 次 generation 变更；超过须提交新的显式工作流，不静默循环。

## 精确依赖、集成与总体验收

每份 manifest 记录规范摘要、初始 base、全部直接依赖的 node/task/run/product/commit/tree、集成工作树以及组合后 `base_commit`。下游从该 commit 建工作树，绝不读取上游活动目录。上游未提交但已经检查的内容用临时 Git index 构造 commit，并挂到 `refs/ato/workflow-products/TASK_ID/PRODUCT_ID`；不移动原 HEAD/index，避免使已有 review fingerprint 失效。

合并先选不被其他来源包含的最大 heads，确定性顺序 `git merge --no-ff -s ort`，保留 ancestry。这处理菱形共同祖先，也避免最终集成时重复制造已被下游解决的祖先冲突。冲突保留 source commit、previous HEAD、未解决文件列表和工作树。resolve 要求干净工作树、HEAD 等于明确提交、无 MERGE_HEAD，且提交同时包含初始基线、冲突来源和冲突前已集成 HEAD；然后继续剩余来源。

所有必需子任务通过之后才准备 `__final__`；最终 task 的 checkout 是集成 commit，但 diff/review/guardrail base 是父初始 base，因此审阅覆盖完整产品。checks 在最终 checkout 上执行；完成后快照 tree 必须仍等于输入集成 tree。检查或审阅改变产品不能冒充通过。

依赖通过不只看 completed：还核对 settled run/outcome、reason、清理、未答问题、当前 fingerprint、全部独立 command receipts/hash、配置匹配的单审阅/联合审阅。存在 manual 条件时需额外 workflow human 回执绑定 product **及 run**。子 task 的历史 completed 不等于 workflow 节点 passed，更不等于父完成。

发现上游产品改变，先持久撤销相关后代验收，再清理进程；清理失败仍保留失效状态及容量。最终失败可先修复对应源节点并重建下游，不能直接改最终工作树后沿用旧通过结果。所有自动检查、review 和 manual 条件满足才持久 completed。

父完成通知走现有 outbox，按 workflow + 最终 commit 去重；重试 tick 不再发送。旧产品的排队完成通知在投递前再次检查当前父状态/产品，失效则取消。显式重建得到不同最终产品时有新的去重键。子任务没有 origin session，不推送每个 child 的完成。问答使用原 task inbox/answer 权限，实际问题可在节点 execution 证据读取；不会代答或自动接受。API/MCP origin 没有 Codex 会话绑定，依靠轮询，不承诺主动送达。

## CLI 使用

先按实际授权编辑 当时的 `examples/workflow-spec.json`：alpha/beta/gamma 三个根分支并行，join 消费三者，父有真实文件检查和手工验收。以下为供后续授权运行的命令示例，本轮没有执行：

```sh
ato workflow validate --repo /path/to/repo --spec /path/to/workflow.json
ato workflow submit --repo /path/to/repo --spec /path/to/workflow.json --key feature-v1
ato workflow list --repo /path/to/repo --limit 20 --cursor 0
ato workflow status WORKFLOW_ID
ato workflow evidence WORKFLOW_ID --node-id join --section manifest
ato workflow evidence WORKFLOW_ID --node-id __final__ --section diff
ato workflow evidence WORKFLOW_ID --node-id __final__ --section reviews --review-section groups
ato workflow stop WORKFLOW_ID
ato workflow resume WORKFLOW_ID
ato workflow resume WORKFLOW_ID --node-id alpha
ato workflow accept WORKFLOW_ID --node-id __final__ --product-id PRODUCT_ID --evidence '人工实际验收记录'
```

`workflow evidence` 的 section 为 manifest/history/spec/execution/diff/reviews/trace。history 使用 cursor/limit（1–20）；reviews 支持 group-id/member-id/review-section/cursor/limit，复用完整联合审阅分页。diff 是当前执行工作树差异；历史精确 commit/tree/run 可由 history 获取。trace 至多 200 条事件，execution 最近 20 个 run；更早 run/工作树仍保留在本机 task DB/历史。

冲突时从 manifest 获取 integration.worktree_path，在该独立工作树人工处理文件，显式 `git add`/`git commit` 完成合并；随后 `ato workflow resolve WORKFLOW_ID --node-id join --commit FULL_COMMIT`。resolve 不是自动批准，不跳过后续 worker/check/review/manual。

问题先用 `ato inbox`/`ato answer REQUEST_ID --answer TEXT` 提交实际答复，然后 workflow resume。禁止用普通 task resume/stop/accept/recheck/cleanup/reviewer 修改 workflow child；这些入口返回 FORBIDDEN，防止绕过冻结契约。只读 task 入口继续可用，本地 CLI 保留原本单用户操作者边界，不能把它视为隔离不可信 OS 用户的授权服务器。

提交和控制自动确保 driver 存在。可使用 `ato workflow serve` 前台长期驱动，或 `ato workflow tick WORKFLOW_ID` 单次推进。Observer、HTTP/stdio 服务重启时若 workflow DB 存在，会恢复 driver；未运行任何守护进程时，SQLite 本身不会推进任务。

## REST/MCP 与权限

所有入口共享 `interfaces.py` 和 server service；MCP 通过现有 registry/SDK 自动发现，不实现第二套协议。

| 操作 | REST | MCP | scope |
| --- | --- | --- | --- |
| 校验 | POST `/api/v1/workflows/validate` | `ato_workflow_validate` | control |
| 提交 | POST `/api/v1/workflows` | `ato_workflow_submit` | control |
| 列表 | GET `/api/v1/workflows` | `ato_workflow_list` | read |
| 状态 | GET `/api/v1/workflows/{workflow_id}` | `ato_workflow_status` | read |
| 节点证据 | GET `/api/v1/workflows/{workflow_id}/nodes/{node_id}/evidence` | `ato_workflow_evidence` | read |
| STOP | POST `/api/v1/workflows/{workflow_id}/stop` | `ato_workflow_stop` | control |
| 恢复 | POST `/api/v1/workflows/{workflow_id}/resume` | `ato_workflow_resume` | control |
| 冲突回执 | POST `/api/v1/workflows/{workflow_id}/resolve` | `ato_workflow_resolve` | control |
| 人工验收 | POST `/api/v1/workflows/{workflow_id}/accept` | `ato_workflow_accept` | human |

写操作需 REST Idempotency-Key / MCP request_id。提交使用 workflow journal 去重；其他控制复用 transport journal，不自动重放结果未知的控制意图。收到 REQUEST_UNRESOLVED 先查 status/evidence，对照实际已发生操作再决定新请求；不要以新 key 盲目反复重建。REST submit/resume 返回 202，表示异步受理。

每次读取/控制检查仓库 alias/root/key 和 workflow owner；不同控制主体不能通过猜 workflow/child task ID 读到内容。repo 范围内单独配置的 human 主体可验收/答复，control 不能替代 human。普通 task 的 status/diff/reviews/inbox/answer 同样检查 child membership。出参使用现有路径/凭据脱敏，worker/driver 环境去掉服务凭据和控制会话标识。

[控制器调用示例](../../../skills/ato/templates/controller-calls.example.json) 包含全部 workflow 操作。不要把 reviewer members 数误作 worker 并发数。

## 静态审查与待执行验证

| 验收项 | 代码交付及静态核对 | 未执行验证 |
| --- | --- | --- |
| dag-spec | normalize 在 create/launch 前；ID/环/缺依赖/timeout/权限/remote 拒绝；digest 和 schema v1 | 全部非法输入负控与旧单任务兼容回归 |
| durable-scheduling | 稳定 ID、容量事务、同 workflow lease、同 run 单次启动、双 DB 对账、epoch STOP、未知占位、generation 重建 | 真实多进程竞争、所有崩溃点、STOP/恢复压力与 OS 重启 |
| product-integration | manifest 精确输入、祖先 merge、冲突留存/解决回执、最终差异/检查/审阅、manual 回执失效 | 三分支/菱形/冲突/检查修改产品/联合审阅运行 |
| interfaces | CLI parser/dispatch、REST routing/OpenAPI、MCP registry/schema、owner/repo/human 校验、服务启动恢复 | HTTP/stdio SDK 实测、白名单越权负控、用户使用验收 |
| delivery | 示例、设计补充、本报告、打包列表、隔离测试源码；未引用分布式工作树内容 | Python 3.12 隔离测试与可选 server 套件、真实 provider 均等待通知 |

新增 `tests/test_workflows.py`、`tests/test_workflow_service.py`、`tests/server/test_workflow_http_mcp.py`，扩展既有 transport 工具发现断言。测试使用临时 ATO_HOME/CODEX_HOME、合成本地 Git 仓库、mock driver/launch、合成 worker/reviewer。包含并发 barrier、稳定 ID/重复 run、启动不确定、STOP 竞态、人工条件、独立失败分支、不同 agent、依赖实际传递、菱形祖先、冲突恢复、generation 失效重建、最终修改 tripwire、repo/owner 越权、显式网络能力拒绝与凭据剥离。

本轮静态检查限于阅读源码和调用路径、差异空白检查、Python 源码 AST/JSON/TOML 解析；不导入/运行应用，不启动 fixture 或 provider。这些检查不代替行为测试。获得通知后再运行仓库规定的 `python3.12 scripts/run_tests.py`，可选依赖已具备时再运行 `python3.12 scripts/run_tests.py --server`；缺依赖不能当作跳过通过。

## 部署、迁移、回滚与剩余边界

没有在本轮部署。运行前需要 Python 3.12、Git、本机支持 flock 的文件系统、所选 agent 的 CLI/凭据；Claude/Pi/Cursor 仍要求既有 macOS sandbox。服务需已有 server extra、白名单和分离的 control/human 凭据。单机无 PostgreSQL 依赖。SQLite/OS lease 只支持同主机，不适用于 NFS 多主控共享。

新 journal 懒创建，不迁移主 task schema。升级时须保留原 task DB、workflow DB、locks、runtime 单次启动标记、worktrees、Git refs 和 transport journal；不能仅恢复一个数据库后让另一个继续执行。回滚前先通过新版 workflow STOP 核实全部子进程清理，再停止 driver/Observer/服务，由操作者一致备份。旧版本会把 workflow 子任务当普通 task，**不能用旧版控制这些 child**；回滚只恢复普通单 worker 使用，保留 workflow 证据，不能删除 journal 逃过去重。首版不提供 workflow 自动清理/GC；保留全部 generation 便于审计，需规划磁盘空间。

远端 backend **尚未接入**，任何非 local selector 在准入前返回 UNSUPPORTED_CAPABILITY，不回落本机。本报告不声称支持跨设备组合。与 `task-3a45052c67b9411882be384543abf9a7` 的后续接口对接：

1. backend.prepare/submit/query/stop/resume/artifact/evidence 需支持稳定 task ID、可对账的 run admission、unknown 与 PID/远端执行身份；远端 durable receipt 不能等价于本机 PID。
2. workflow lease/容量/STOP epoch 需要集群事务和 fencing 适配；不能让多个主机共用本机 SQLite/flock。
3. commit/tree/product/input manifest 必须可传输、校验并 pin，包含依赖 ancestor closure；远端状态 completed 不能替代完整检查/review/manual 证据。
4. 远端节点 capability、仓库授权、证据权限、显式 timeout 与取消结果都要接入；拒绝未配置节点或不支持策略。
5. 公共冲突点：`ato/cli.py`、`ato/server/{service,http,mcp,entrypoints}.py`、`ato/executor.py` 的新增可选参数、`pyproject.toml`；generation 替换当前用本机 Store transaction，未来须抽为有 fencing 的存储操作。`ato/observer.py` 的恢复/通知入口也需核对。
6. 当前 Protocol 是本机先行的适配契约，尚无远端实现或契约实测；分布式接口稳定合入后单独集成及验证。

静态记录补充：最终源码解析涉及 22 个 Python 文件、2 个 JSON 文件和 1 个 TOML 文件，解析成功；三个新测试文件共定义 39 个测试方法，均未执行。`git diff --check` 无空白错误。另逐处核对了原 single-task 默认参数保持、MCP 工具 registry 与 REST routes 对应、主 Store schema 未变、打包名单包含新增模块。这不是测试通过记录。
