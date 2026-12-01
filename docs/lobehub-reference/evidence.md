# 验收证据与返工

[返回主文档](../lobehub-reference-design.md) · [源码对照](baseline.md)

## 为什么先设计逐项判定

一次返工可能只改文档或局部模块。操作员需要知道哪些命令还要跑、哪些曾执行且仍证明当前产品、哪些只有历史结果。LobeHub 为修复轮保留 carried-from 和证据引用，重新提交该项证据可重新评估。是否被列为修复项不足以说明影响范围。ATO 已有逐行检查回执、前后产品快照守卫、独立 reviewer 和精确人工验收。保留其 authority，把复用作为宿主重新判定的一种结果。 [LobeHub carry-forward](https://github.com/lobehub/lobehub/blob/1a918627564baeb4a349228acc877e36059fbc4d/apps/server/src/services/verify/carryForward.ts#L48-L146) · [ATO 检查执行](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/executor.py#L117) · [现行证据投影](https://github.com/Aias00/agent-task-orchestrator/blob/d5f8b8f21072a46405f7778ddc0be8b6d7431cb7/ato/evidence.py#L25)

P0 只采集元数据并展示判定，所有现有执行路径照常全检查。P1 针对本机、同任务同代次、受宿主约束且显式启用的确定性自动检查跳过重复执行。优先选这一方案，因为最难的部分是证明命令可能读取的状态完整，收益应先用只读差异与实测重复率检验。每次全查仍是默认及回退。按修复理由、文件名猜测或模型推断跳过命令会漏掉隐式输入。通用构建缓存、跨任务或跨节点共享、自动复用评审与人工决定后置。首版集群只读展示，本地启用不影响跨设备发版闸门。

## 证据记录与策略冻结

- **规则身份。** 每项仍使用冻结 `criterion_id`。派生 `criterion_version` 为冻结条款规范 JSON 哈希，覆盖 id/kind/description 与原命令顺序。 `check_version` 绑定有效 argv、脚本/配置内容、执行契约版本、覆盖描述版本和哈希。命令文本相同而脚本、本体、解释器或校验器变化时不得命中。计算使用带域和版本的 canonical JSON，保留原 `spec_sha256`。默认依赖整个冻结定义，历史记录禁止补造版本。
- **范围证明。** 首版只信任经过审核的宿主 coverage profile（按冻结 `spec_sha256` 与 criterion version 绑定，来源与批准人可审计）。profile 设 `mode: whole_tree | declared_closed_scope`，包含 base、可读文件集/通配规则、路径清单、配置及生成输入，以及验证器实际执行边界。执行前登记策略快照和 revision，任务级选择引用快照，使用现有准入审计与请求绑定。初版只接等效本机 package 身份及确定性物料。旧任务没有可信 profile 时整组执行，profile 缺失不改变冻结任务。修改 profile 必须显式授权后用于以后候选，并使旧 profile 下结果不可复用。
- **闭合性。** 选择性跨产品复用仅允许宿主能限制该命令可见的应用源码、依赖和环境（受限制的只读校验环境，或宿主提供且输入可穷举的纯数据检查契约）。无法证明读取闭合、通过联网时序/可变服务决定值、当前工作目录或分支名被用作语义且无法纳入范围的命令，始终执行。内容摘要包含排序后的规范相对路径、文件类型、Git/文件模式及内容哈希，含删除/新增、glob 展开及符号链接目标绑定。外链、子模块、忽略文件、生成数据和大小无法安全归属时转 unknown。禁止以 diff 行数、HEAD 或 mtime 代替。
- **版本与输入。** 记录 `product_id`、base、候选树 `tree_digest`、`scope_digest`、`spec_sha256`、`task_input.revision/sha256`、父子 `generation/input_sha256` 与依赖 artifacts（上游逻辑 ID、generation、commit、tree/artifact digest、manifest）。首版要求冻结材料 revision **和** sha256 相等，确认无未覆盖更新。如需后来放宽，须由独立版本化规则证明具体输入未影响可读集合。
- **环境。** 记录平台/架构、检查执行器及 sandbox 版本与配置摘要、工具/解释器及锁文件/已解析依赖内容身份、必要环境的允许项指纹。非密钥值采用允许列表，凭据仅保存由宿主提供且授权可读的不透明版本引用，无法可靠证明相同则 unknown。涉及网络外部副作用、时钟或未控制随机性的检查默认不可缓存。一次版本探针退出 0 不足以证明确定性。
- **来源与时间。** 新证据 `v:1` 保存 `evidence_id, evidence_type, producer_role/id/build, task_id, run_id, attempt, node_id, generation, authority_epoch, started_at, finished_at, recorded_at`，附受权限控制的输出摘要/附件 digest。以现有 checks 行主键所对应的任务/run/attempt/criterion 和 `evidence_id` 区分实际执行，当前 `receipt_id` 可能随相同 argv 和结果重复，单独使用它无法定位来源。绑定和输出同时持久化。恢复后的接收时间只用于审计，不能变成执行证明。
- **决策记录。** 当前验证批次逐项写 `executed | reused | pending`、`eligible | invalid | unknown`、reason codes、证据差异、原执行 ID、当前候选和策略版本，同时保留原执行时间。例如 `{"criterion_id":"docs.links","decision":"reused","source":{"run_id":"run-a","attempt":1,"evidence_id":"ev-a"},"target":{"run_id":"run-a","attempt":2,"product_id":"P2","input_revision":7},"reason":"same_closed_scope","policy_version":1}`。复用生成新的判定 ID，指针直达实际执行，避免历史链逐级漂移。不生成假退出码或冒充本轮执行。`checks_sha256` 的 v1 含义不变，启用后另加 `verification_manifest_version/digest` 承载 v2 闸门。

## 复用判定表

按顺序判定，拒绝条件可同时返回。失效表示已知不相同。未知表示无法证明。二者均不得满足闸门。

| 输入 | 判定 | 当前处理 |
| --- | --- | --- |
| 有效、未撤销的宿主 passed。同任务/代次、冻结定义、profile、基线、完整输入 revision/digest、依赖闭包和环境均相符。整树或批准的闭合范围一致 | 可复用 | 只读模式照跑。启用后生成当前绑定判定。若有较新的同绑定可信失败或矛盾结果，改为 unknown 并重检 |
| 任一规则版本、覆盖 profile、相关路径内容/可见集、依赖产物、冻结输入或已知环境不相同 | 失效 | 运行受影响项。如涉及全局输入，重检全部自动项 |
| 缺失/无法解析 profile、旧回执字段不足、环境不可重现或不可见、scope/差异/产物来源无法验证、证据被截断无法追溯 | 未知 | 有稳定当前候选及原执行权限时运行。缺完整基线时回退全量，候选/执行 ownership 不明时停在既有阻塞/恢复 |
| 源 failed、回执已撤销、源检查批次未可靠收口、来源无权 | 失效（来源不可用） | 历史留档，当前重新获取有效证据 |
| review verdict、人工 accept、waiver 或模型文本 | 禁止进入自动证据缓存 | 走各自闸门。只在本来严格绑定的产品/审阅配置等范围内读取历史决定 |
| STOP、lease/fence 丢失、输入尚待覆盖、正在验收的产品被修改 | 当前批次不可发布 | 记录原因，沿用 STOP/unknown/INPUT_PENDING/PRODUCT_CHANGED。不得盲重试 |

同一 Run 的前一尝试只要有可靠收口的独立检查批次，其实际执行回执就可进入候选核对。先前整批失败不妨碍其中有可信的逐项通过，但后一同绑定可信失败会阻止复用。历史证据与当前闸门始终分别显示。

对每个候选先确定影响种子（文件、命令/profile、环境项、输入、产物），沿显式「谁读取谁」边求传递闭包。读取同一生成 schema 的校验与依赖它的打包检查都受影响。父子跨产品的影响仍由现有 DAG 按 manifest 代次和 artifact digest 校验，若上游产物失效则下游、传递后继及 final 都重新证明。基线改变、全局依赖锁或工具链变动、路径归属缺失、共享环境未知、merge/重命名无法完整枚举时，从整个批次重新验证，保留原记录。首版无需建立独立依赖服务，profile 中的有限图和现有 DAG 输入足够。循环或未声明的生成依赖一律全检。

## 收口、失败与权限

验证批次状态沿计划生成 → 执行所需项 → 保存当前判定 → 产品闸门复核推进。变更候选后旧计划留作历史，未核实 dispatch 由现有 recovery 对账，不推进判定。

1. `executor._check_product` 在已有 guardrail、当前活跃 run/attempt、宿主权限和 STOP 关卡之后固定候选。由 `evidence.py` 生成纯判定计划，再由 `product.run_checks` 使用冻结 argv、原顺序、原权限运行需要检查的项。只读 preview 不触发环境探针或命令。当只读资料不足，返回 unknown。
2. 校验过程必须稳定，单靠前后摘要会漏掉期间被改回的输入。选择性复用使用只读绑定或不可变快照，当前工作树仍做前后产品和域对账。`runtime_failure.verification_dispatch` 保留宿主 dispatch/cleanup 证据。检查改变产品、基线变更、材料追加、fence 被替换或权限取消时，不能写通过的当前批次。真正 owner 丢失仍走 recovery，已知处理状态的数据库重试可以重读同一个判定批次。
3. `Store.save_checks` 扩展为同事务登记命令事实、manifest 和完成摘要，唯一键锁定 task/run/attempt/verification generation。相同规范内容返回同批次，不同 hash 提示冲突。发布前 `Store._require_host_evidence` 和任务 settle 核验 v2 manifest 引用的源命令覆盖全部 command criteria，重核当前 product/input/base/authority、tripwire 和 reviewer。P1 可由 `forced_full` 走旧路径，不能以旧 `checks_finished` 代替 v2 闸门。首次只读记录失败不允许把证据不足变成通过。
4. **独立检查**是宿主逐项证明。**Review verdict**是只读 reviewer 对当前产品和有效配置下的判断，依旧需要合格面板、禁止 mutation 和按产品重审。**人工 accept**沿用 `accept`。独立任务的既有回执显式绑定 product/base/run，冻结输入从匹配产品取证，P1 在投影中校验并显示该绑定。父子任务已有额外 generation/input manifest 绑定。历史回执仍可见。**Waiver**仅在已有书面例外授权允许且可在同一冻结规则内表达时才可能作为单独人工决定（操作者、依据、项、产品/输入/代次、有效期、撤回）。首版禁止跳过冻结命令与人工条件，若需改变条件另行显式冻结任务或走已有授权机制。拒绝、接受和 waiver 均不冒充 command passed，模型不能签发。
5. 现有宿主执行测试许可只从冻结授权与当次合法操作获得。计划含 `requires_execution_authorization`。未授权时可读判定与运行建议，不能调用 recheck、resume 或测试。产品/输入/授权在 preview 后有变化时，执行端重新判定。自动检查全量回退与显式强制全量遵循同一授权约束。

## 场景 A：返工后只重检受影响项

| 顺序 | 状态与主责 | 持久记录、可观察结果与允许动作 |
| --- | --- | --- |
| 1 | R1 第 1 次尝试，`executor/product` 完成 P1 的独立检查 | 冻结材料 rev 7。`docs.links` passed，`api.contract` failed，`package.contract` 读取 API 生成 schema。保存真实回执、profile 和环境指纹。操作员可读逐项状态，任务按现有返工策略处理 |
| 2 | R1 第 2 次尝试交 P2，`evidence` 算闭包 | 只改 schema 和 API 实现。文档闭合域相同，生成 manifest 决策 docs=可复用、API 和 package=失效。未启用或需权限时仅预览 |
| 3 | 宿主只运行已授权的 API 和 package，`Store` 收口 | 文档条目显示「复用第 1 次实际执行」，新命令附 P2 回执。当前必要 review 仍看 P2。检查通过也不自动代表人工 accept |
| 4 | 若同一时间新增 rev 8，或锁文件变化、环境标识缺失 | 前者不得发布 P2 为覆盖 rev 8，走 `INPUT_PENDING`。后者在可验证且授权时强制全检。操作员能看到原证据、失效理由和计划已废弃记录，不能采信旧 passed |
