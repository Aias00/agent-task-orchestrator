# Prime Agent 参考设计 · Cursor 独立审查报告

**审查任务**：`task-9b2cfaa23fcd45599ab7771dccbf38de`（仅 prime-agent 设计，静态源码）

**被审交付基线**：`f936da788b06b212df85851ebfd4ed9ae836922e`（含四份设计文档，未改稿）

**ATO 源码核对基线**：`a56573469b3941c542b9c48fa59f6cf5e97a74ec`（本工作树 `ato/` 与该提交无差异；`HEAD` 仅增设计文档）

**Prime Agent 核对提交**：`546aacfa3ed50e89bea6bd535909b74f2eb2d189`（抽样 `curl` 读 raw；未构建/运行）

**对照 main（只读）**：`f1f74fc23e342d32caaa98496168ed8a508dcd76` 相对 ATO 基线 `ato/` 仅 2 文件 MCP 禁用逻辑变更，与本案 P0–P2 结论无实质冲突。

## 总体意见

| 项 | 结论 |
| --- | --- |
| **采纳建议** | **需修改后采纳** |
| **审查覆盖** | 四份设计全文；ATO 基线 `ato/` 核心路径（handoff、material、executor、evidence、product、joint_review、workflows、cluster node、watchdog、observer 文档、adapters）；Prime 侧抽样 3 处固定链接；`9ffb100` 分支只读 `worker_handoff` 用法 |
| **信心水平** | ATO 基线主张：**高**（工作树与 `a565734` 一致）；Prime 调用链：**中**（关键路径已双侧取证，未全树走读）；运行中 CLI/集群部署：**未验证**（设计自述一致） |

设计方向（复用 task/run/receipt、不引入 REPL/自动 refine/静默 kill、P0 续办与验收证据优先）与 ATO 固定源码和 `observer_only` 文档一致。主要问题集中在：**现行能力 vs 提议契约的表述边界**、**部分 GitHub 行号锚点偏移**、**P0-B / 阶段 C 范围略偏大**。无阻断级事实性错误（如声称已存在未实现的命令接口、或否定已具备的 DAG/STOP/journal 能力）。

---

## 发现项（按严重度）

### F-001 · 中 · P0 交接触发条件未区分「现状」与「提议」

| 字段 | 内容 |
| --- | --- |
| **原设计位置** | `contracts.md` §P0「最小落点」：由 `executor._execute_claimed_run` 在 **run 起始和 attempt 开启时**组装；`delivery.md` 场景 A R2 handoff |
| **原设计主张** | 续办交接应在每次 run/attempt 起点可重建未完成验收与材料状态 |
| **ATO 现状证据** | `f936da7` / `a565734` — `ato/executor.py` L481–485：仅当 `run["kind"] == "resume" or turn > 1` 调用 `runtime_handoff.build`；L471 先 `task_material.freeze`，与 handoff 组装分离 |
| **设计/参考证据** | 同文件 L487–490：`worker_handoff` 事件已写入 `facts`/`facts_sha256`；`ato/runtime_handoff.py` L23–74 `build()` 已含 `spec_sha256`、`input_revision`、`checks` 摘要、`open_question_ids` 等 |
| **触发条件** | 实施者把契约句读成「所有 initial run 的 attempt 1 也要有 handoff」 |
| **影响** | 范围膨胀或与现行为不一致；场景 A 需隐含「R2 为 resume run」才可满足 |
| **最小修改建议** | 在 `contracts.md` 与主文档 P0 增表：**现状**（resume 或 turn>1）vs **目标**（是否在首次 initial 也 opt-in）；场景 A 标明 R2=`run.kind=resume` |
| **后续验证** | 合成任务：initial attempt 1 无 handoff、resume attempt 1 有 handoff、同 run turn 2 有 handoff（行为测试方案，本轮未跑） |

### F-002 · 中 · P0-B `evidence_binding` 与 `criterion_evidence` Evaluator 可能双轨

| 字段 | 内容 |
| --- | --- |
| **原设计位置** | `contracts.md` §P0-B 表 `evidence_binding@1` 字段集；`eligibility` 派生规则 |
| **原设计主张** | 跨 Run 展示证据 **current / reference_only / missing** 及失效原因 |
| **ATO 现状证据** | `ato/evidence.py` L25–59：`criterion_evidence()` 已对 command/manual 绑定 `product_id`、`base_commit`、`run_id`，并设 `superseded_check`、`snapshot_mismatch`、`unbound_receipt` 等 **reason**；`ato/joint_review.py` L298–310 `approval_blocker()` 已管 review 复用 |
| **设计/参考证据** | `contracts.md` L41–43 正确要求不伪造新 passed rows；Prime 无对应（不适用） |
| **触发条件** | 首版把 20+ 字段全部新落盘并另写 eligibility 逻辑 |
| **影响** | 与 `criterion_evidence` / `save_checks` 分叉，CLI/REST/MCP 三套投影易不一致 |
| **最小修改建议** | 首版：**只加** receipt 侧 binding 元数据 + **单一 evaluator** 包一层 `criterion_evidence` 输出 eligibility；`host_env_witness` 等重字段标 P0-B 二期或 opt-in |
| **后续验证** | B1/B2 验收矩阵：改 HEAD 后同一 receipt 从 `current`→`reference_only`，且不设新 passed row |

### F-003 · 低 · 阶段 C「集群同步」与现有 input 镜像重叠，依赖可收敛

| 字段 | 内容 |
| --- | --- |
| **原设计位置** | `delivery.md` 包 C「跨节点一致」「新增 capability、node journal 对齐」 |
| **原设计主张** | handoff/证据字段集群一致 |
| **ATO 现状证据** | `ato/task_material.py` L102–114 `synchronize()`：有序 INPUT 复制与 prefix 校验；`ato/cluster/workflow_node.py` L41–73 `mirror()`：epoch/generation 栅栏与 workflow 镜像 |
| **Prime** | 不适用 |
| **触发条件** | 把整块 cluster input 管线重做 |
| **影响** | 不必要工期与双写风险 |
| **最小修改建议** | 包 C 收窄为 **handoff/evidence 新字段** 的 node journal 对齐与 capability 握手；input revision 继续复用 `synchronize` |
| **后续验证** | C1/C3 矩阵在现有镜像上只增字段 diff 断言 |

### F-004 · 低 · 若干固定行号锚点与符号不一致（不影响技术结论）

| 字段 | 内容 |
| --- | --- |
| **原设计位置** | `prime-agent-reference-design.md` L28–29；`contracts.md` P0-B 链接 |
| **原设计主张** | `_execute_claimed_run` 处冻结输入；`joint_review` review 绑定 |
| **ATO 证据** | L365 为 `_execute_claimed_run` **入口**，`task_material.freeze` 在 L471；`joint_review.py` L281 为 `approved_group`，产物复用门禁为 L298 `approval_blocker`；`workflows/engine.py` L433 为 `integrate()`，DAG 结算更接近 L441 `_settle()` |
| **影响** | 复审换行后跳转误导 |
| **最小修改建议** | 链接改符号名或核对行号；正文注明「以符号为准」 |
| **后续验证** | 文档 CI 或 `git grep` 锚点脚本（可选） |

### F-005 · 低 · `evidence` 接口 `section=handoff` 为提议，现状枚举未含

| 字段 | 内容 |
| --- | --- |
| **原设计位置** | `contracts.md` P0「接口建议为已有 evidence 增加 `section=handoff`」 |
| **ATO 证据** | `ato/task_arguments.py` L76：`evidence` section enum 为 manifest/history/spec/execution/diff/reviews/trace/runtime/usage/incidents；`ato/workflows/interfaces.py` L125 等对 section 白名单分流 |
| **影响** | 实施须同一变更扩展 schema + 三入口，否则「提议」被误当已存在 API |
| **最小修改建议** | 主文档 P0 _transport 表增列 **现状/提议**；实施单写明 CLI/REST/MCP 同步扩 enum |
| **后续验证** | MCP/HTTP schema 快照对比 |

### F-006 · 低 · P0 handoff 事件键与契约表不完全一致

| 字段 | 内容 |
| --- | --- |
| **原设计位置** | `contracts.md` 表「`(task_id,run_id,attempt,version)`」 |
| **ATO 证据** | `executor.py` L487–490：`worker_handoff` detail 无顶层 `attempt`（attempt 在 run 内 `turn`）；`9ffb100` 分支 `worker_handoff` 仅 `{"attempt": turn}`（`git show 9ffb100:ato/executor.py`），与设计警告的语义冲突 **属实** |
| **最小修改建议** | 保留 `delivery.md` 合流警告；新字段用 `handoff@1` 子类型或 `kind` 区分续办 vs 实现声明 |
| **后续验证** | 合流前双形状只读投影测试 |

---

## 逐建议矩阵

| 建议 | 裁决 | 说明 |
| --- | --- | --- |
| P0 续办交接快照 | **修改后保留** | 方向对；收紧触发条件表述，MVP 扩 `runtime_handoff.build`/`worker_handoff` 即可，避免重复 `facts.binding` 已有字段 |
| P0 验收证据关联与失效 | **修改后保留** | 与 `criterion_evidence` 合并 evaluator，首版投影优先 |
| P1 原生内部活动投影 | **保留（延期到 C+D）** | `on_activity` 仅时间戳（`runtime_control.py` L32–48），设计正确拒绝日志升格 Task |
| P2 经验/技能候选 | **保留（延期）** | ATO 无 bm 内置；外置 MCP 假设合理，F 阶段再议 |
| 拒绝 REPL/pickle/自动 refine/cron | **保留** | 与 ATO 边界一致，Prime `refine` 提交路径为规划基线 CAS（抽样 `refine.rs` L684+），与设计 source.md 推断一致 |
| 阶段 C 全量「新增同步」 | **合并进 A** | 复用 `task_material.synchronize` + `workflow_node.mirror` |
| `evidence_binding` 全字段首版落盘 | **拆分** | 核心绑定 + witness 二期 |
| 包 F CAS 回滚 | **延期** | 依赖外部 store 能力，设计已写默认关闭 |

---

## 已核对且未见问题的项

1. **observer_only / 无执行 deadline**：`ato/spec.py` `EXECUTION_POLICY`；`docs/observer-execution-policy.md` 与 `watchdog` 采样子进程 `SAMPLE_TIMEOUT`（L529）仅杀 **sample 子进程**，不对 worker 静默 deadline（L563–571）。
2. **能力差距「不适用/已具备」**：无 adapter 内模型 DAG（`WorkflowEngine` L273+ 冻结子 task）；无进程内存快照交接（handoff 为 JSON facts）。
3. **unknown/STOP/dispatch intent**：`executor.py` L513–515 `worker_dispatch_open` execution/side_effects unknown；与契约「不盲重放」一致。
4. **Prime 子会话 spawn 准入**：`host.rs` L146+ `SupervisorChildSessions::spawn` 与 source.md 一致（网络 raw 取证）。
5. **分支 `9ffb100` 与 `worker_handoff` 同名冲突**：只读验证存在不同 payload 形状，设计警告有效。
6. **main 漂移**：`f1f74fc` 相对基线仅 `codex.py` / `codex_app_server.py` worker MCP 参数，不改变 handoff/evidence 结论。

---

## 未验证 / 取证限制

| 限制 | 说明 |
| --- | --- |
| 运行中服务 | CLI/REST/MCP/Observer/scheduler/node 现场版本未测 |
| Prime 全树 | 仅抽样 RLM spawn、refine commit；crossterm/Photon LICENSE blob 未读正文（与原 spec 一致） |
| Basic Memory `bm_read`/CAS | 非 ATO 仓库内实现，P2 仅契约层 |
| 行为测试 / benchmark | 按任务授权未执行 |
| 网络 | 部分 gh 对象依赖 curl；稀疏 clone 未本地挂载 |

---

## 建议修订先后顺序

1. 澄清 P0 **现状 vs 目标**（F-001）与 `worker_handoff` 子类型（F-006）。
2. 收窄 P0-B 为 **单一 eligibility evaluator**（F-002）。
3. 修正文档行号/符号链接（F-004）。
4. 收窄阶段 C 范围（F-003）；标注 `section=handoff` 为 schema 变更（F-005）。
5. 再派发实施包 A→B→…（维持 delivery 依赖图，但 C 输入同步不重做）。

---

## 总评

Prime Agent 参考设计在 **不复制对方运行时**、**强化冻结契约与验收证据** 上与 ATO 基线高度对齐；对 Prime 机制「借鉴点 vs 不适用项」区分清楚。确认问题均为 **表述精度与首版范围**，非架构性反面证据。完成上述修改后，可作为 P0 实施任务的输入；P1/P2 保持文档中的延期默认即可。

---

*本报告仅新增于此路径；未修改被审设计、ATO 源码或测试。*
