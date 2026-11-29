# 实施路线、场景与验收设计

[返回主文档](../prime-agent-reference-design.md) · [参考源码](source.md) · [契约与设计](contracts.md)

验收矩阵是未来实施任务的输入。本轮检查仅限文件范围、链接与文档静态 diff。

## 端到端场景

### A · 上下文压缩后续办同一目标

| 步骤与状态 | 主责与持久记录 | 允许动作 |
| --- | --- | --- |
| Task T、Run R1、input rev 7；宿主两项检查缺一项，另有 open question | `task_material.freeze` 落 rev 7，host check receipt 绑定产品 C1。问题仍由任务权威持有，未完成验收由冻结 criterion 与当前 gate 推导 | T 查询已有证据，发给用户的必要问题走原通知去重 |
| R1 确认可安全结算但产物未满足标准；用户答复并在 cluster 增加 rev 8 | `input_add`/answer 在 authority 落回执。若原生 ACK 仅证明送达，C1 仍最多覆盖起始 rev 7 | 重读回执和当前产品，按既有权限显式 resume。重投同一 key 不产生 rev 9 |
| R2 绑定原 spec hash，交接只附相关尾部 | 跨节点同一 authority 下冻 rev 8。执行器保存 handoff H2，列未通过 criterion、材料 hash 和缺证原因 | worker 读取有权材料，重新核对可疑副作用。即使原生上下文摘要遗漏目标，宿主仍提供原目标与权限 |
| 当前 C2 宿主验收完成 | `executor` 独立检查和所需 review/human 接受，绑定 C2 与 rev 8，Observer 读终态回执 | 允许完成。若 H2 缺对应材料或 C2/回执不匹配，保留 pending 或重查 |

### B · 内部并行子会话与正式 DAG 子 Task

| 步骤与状态 | 主责与持久记录 | 允许动作 |
| --- | --- | --- |
| Worker W 的原生协议产生子活动 X/Y；ATO parent 同时有冻结 child D | adapter 记 `native_activity@1`，DAG engine 独立记录 D 的 generation、node placement、依赖、固定授权 | 查询两者身份。X/Y 的文字最多作输入参考，D 才能按普通 Task 操作 |
| X 先到 native terminal，随后收到早期 active 重投，Y 的 node 断开 | node 按 event ID 去重，保留 X 终态；Y 在无证据时为 unknown。D 的 product/Run gate 与 native 活动投影分离 | 重读当前代次状态。原生 X 的答复不能为 D 或 parent 完成验收 |
| 用户 STOP，迟到的 Y 回执来自旧 epoch，D 的执行节点也无法 reach | authority 写 STOP/epoch，原生匹配已有 turn、中断并清理 PID/birth。未知节点 reservation 保留，旧 epoch 收据留作历史 | 可重读、补充证据并按现有 recover 清理。禁止自动接管、释放或重放。D 的文件只有有效 manifest 经核对才能进入 integration |

### C · daemon/控制端重启与副作用不明

| 步骤与状态 | 主责与持久记录 | 允许动作 |
| --- | --- | --- |
| 用户终端关闭，外部写操作已有 dispatch intent，Observer 后重启 | 原 owner 可继续；`observer`、`watchdog` 和 node journal 以相同 Task/Run 重读，无需保存 CLI 原生内存 | 查询样本、继续等待或发 STOP；长时间静默仍不结束运行 |
| worker 异常退出；provider 终态缺失，或 node RPC 响应丢失 | `runtime_failure` 及 journal 关联 Run 与原请求 key，保存 unknown side effects，保留 lease/reservation 和原通知回执 | 重投控制 key 读原收据。由授权人核对远端结果和本地清理，用准确 token/evidence hash reconciliation；投递未知不自动重发 |
| 合法恢复已记录，用户另发 resume | 新 Run 用 P0 handoff 读取未完成验收和旧回执，附「外部写须重查」指令。旧进程和 late receipts 受 PID/birth、epoch 栅栏 | 允许开展已授权剩余工作。独立验收、review、人验与最终通知分别推进 |

### D · refinement 建议撞上并行人工修改

| 步骤与状态 | 主责与持久记录 | 允许动作 |
| --- | --- | --- |
| 完成两个相似任务后提出项目 skill 描述更新 | controller 用真实 check/产物回执创建候选 K、绑定目标 checksum H0。保存适用版本与评估回执 | 授权人核对证据、拒绝或批准。外部 Markdown 不触发 install/import |
| 批准后另一个编辑写 H1，或 CAS 请求成功后 ACK 丢失 | 源系统 checksum 与 K 不同则 conflict；欠 ACK 标 unknown 并凭外部回执和 readback 核对。重复同 key 不二次写入 | 可读对比、重新评估后批准新版本。当前冻结任务既有标准照原证据 |
| 后续凭同意应用 H2，出现回滚请求时又有 H3 | 按原 after H2 作回滚预期，保存 conflict 与原应用/回滚 ID | H3 保留。人工选择合并或对 H3 创建新批准计划 |

契约形状示例，供 CLI、REST、MCP 及 local/cluster 共用投影。示例只展示证据中的关键字段，字段省略规则见契约页。

```json
{
  "schema_version": 1,
  "task_id": "task-example",
  "run_id": "run-R2",
  "attempt": 1,
  "handoff_id": "handoff-R2-1",
  "authority": {"node_id": "node-n1", "generation": 2, "epoch": 4},
  "frozen": {"spec_sha256": "<digest>", "criteria_digest": "<digest>"},
  "input": {"stored_revision": 8, "snapshot_revision": 8, "covered_revision": 7},
  "remaining_criterion_ids": ["independent-check"],
  "reference_only": [{"receipt_id": "check-C1", "reason": "product_changed"}],
  "unresolved_dispatch_ids": [],
  "execution_policy": "observer_only",
  "execution_deadline": null
}
```

## 分阶段实施包

```mermaid
flowchart LR
    A["A · 本地交接与覆盖投影"]
    B["B · 验收证据与失效解释"]
    C["C · 集群同步和版本验收"]
    D["D · 原生活动只读投影"]
    E["E · 经验候选和人工评估"]
    F["F · 经授权 CAS 与回滚"]
    A --> B
    B --> C
    C --> D
    B --> E
    E --> F
    C --> F
```

| 包与目标 | 实施范围、落点与依赖 | 产物、风险与退出 |
| --- | --- | --- |
| A · 不遗漏待办的本地续办 | `task_material`、`runtime_handoff`、`executor`、evidence。基线 P0。先仅结构化事实和现有全文材料 | 有界、可重建 handoff，含未完成 criterion/unknown 引用。风险是摘要误导或 prompt 膨胀。矩阵 A1–A3、G1 通过后退出 |
| B · 同一回执可核对用途 | 依赖 A。扩展 `product`、`_check_product/recheck`、`joint_review` 和 evidence，保留原 gate，优先完成 current/reference/missing 投影 | 带绑定的宿主回执，现行验收无变化。风险是把旧 passed 当当前。B1–B2、G2 通过后退出 |
| C · 跨节点一致 | 依赖 B。新增 capability、node journal 对齐、`workflow_node`、scheduler authority/lease 和共享 CLI/REST/MCP projection | 同一字段集、拒绝不兼容强制 capability，故障保留占用。风险为恢复时双写或旧节点降级不明显。C1–C3、G1–G2 通过后退出 |
| D · 看见内部活动 | 依赖 C 与明确事件协议。先选一个具备能力的 adapter，用合成 peer 只读投影；其他返回 unsupported | 事件验证、分页、乱序和缺口处理。风险为 provider 演进、输出挂错代次。D1–D2 通过后才广告 capability |
| E · 经验候选 | 依赖 B。只记证据、提案与人工评估，既有 Basic Memory/skills 为真源 | 项目级候选审计与评估手册。风险为 scope 泄漏、把单次结果作长期规则。E1 通过后退出 |
| F · 已批准改进的写入与逆操作 | 依赖 E、C 和目标系统 CAS/readback 支持。有已授权目标 workflow 时把状态关联到现有 journal | 对账、批准和逆变更回执。风险为跨系统单边成功。E2–E3 通过才启用，能力不足可保留纯候选 |

## 兼容、启用与回滚

独立分支 `9ffb100` 使用 `worker_handoff` 表示收到实现声明。本基线已有同名 event 用于给下一位 worker 交接。未来交叉合入时须为两个写入方向保留不同语义，读端按原形状和明确的子类型兼容，不能把续办预览当实现已交付。先核对该分支 recheck 的本地适用范围与当前 cluster/DAG 路径，再复用其预检和宿主阶段诊断。它不作为本轮 P0 已具备能力。 [基线已有交叉提示](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/task-collaboration.md#storage-and-rollout)

- 历史 canonical spec/sha、输入顺序、acceptance hashes、legacy timeout、idempotent 请求归档和既有 passed 历史原样保留。新证据用 versioned 附属事件/可选字段，旧证据字段缺失由投影视图解释。对同一旧 request_id 的重读不按新版本重写响应。新开关的强制影响只绑定新任务或经授权的新 Run，并可在能力证词里回读。开关缺省时维持现有 prompt 与 gate，不给未来字段提前分配 spec digest。
- 优先使用现有事件/回执表。若吞吐、独立索引或事务性确实要求新表或唯一索引，另提显式 migration。停 admission、盘点 active/unknown/human waits、备份并核对 store/历史事件，按现行 quiescence 要求升级。现行 reliability 文档中的 cluster 4→5 是已有迁移，作为前置核对即可。附加字段兼容不需要提高现有 node RPC wire 版本；破坏性协议另行提案。
- 开关按能力独立控制。A/B 默认关闭新写入，先只读显示或 opt-in 内部仓库 synthetic fixture。C 能力握手双方达成后再启用 cluster。D 只对有显式协议且验证通过的 adapter 生效。E 默认只候选，F 默认关闭。历史记录继续可读，待恢复操作不可因关闭功能消失。
- rollback 先禁止新效果并继续只读投影；active Run 由原持有者按原契约完成，STOP、恢复和既有通知照常。若仅附加事件且已验证读端跳过未知 kind，可回退兼容包。若有物理 schema 变更，回退前 drain，停止不兼容服务并走批准的 offline 过程。不要删除新证据或倒带真实写入；只用显式反向迁移/恢复并带原版操作副本。已应用外部修改按其 CAS 回滚，unknown 先对账。
- 环境部署验收将区分 Git main、CLI/protocol 支持、实际运行的 REST/MCP/Observer/scheduler/node、活跃 Run owner 与安装的 skills。单端口 Apache+UDS 的 listener 和 backend 路由配置独立，旧端口回退照当前文档，证据 schema 不与监听绑死。 [可靠性交接](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/runtime-reliability.md#maintenance-and-controller-handover) · [单回环配置及回滚](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/colocated-http.md#roll-back) · [集群 workflow](https://github.com/Aias00/agent-task-orchestrator/blob/a56573469b3941c542b9c48fa59f6cf5e97a74ec/docs/cross-device-workflow-implementation.md)

| 控制端 / 节点 | adapter | 预期 |
| --- | --- | --- |
| 旧 / 旧 | 任意已支持批式或原生 | 旧 spec 与 receipt 一致，沿用既有策略。老进程实际 deadline 有可能不同 |
| 新 / 旧 | 无新版 capability | 兼容读、既有任务按原 owner 执行；强制新契约的 dispatch 在 admission 拒绝。选择只读新字段的请求可返回 unavailable |
| 旧 / 新 | 兼容模式 | 新节点不要求旧端理解新增字段，不对旧任务默认启用新效果。若强制能力已绑定，不用旧 authority 发新运行 |
| 新 / 新 | 旧或批式 | A/B/C 能力可用；实时 ACK 和 native activity 独立降级，batch 依旧 next-run，不能猜测读取/发送 |
| 新 / 新 | 有通过验收的原生能力 | 逐能力声明，只有已匹配的关联事件启用 D。无可信终态则保持 unknown |

## 验收矩阵

未来获用户明确授权后，在临时 `ATO_HOME`/`CODEX_HOME`、合成 Git fixtures、假 CLI/协议 peer 和隔离节点执行；外部 provider/真实部署须另行授权。每行核对客观收据而非界面文字。

| ID / 输入 | 动作 | 可观察结果 |
| --- | --- | --- |
| A1 T 冻结目标、授权和 3 项 checks，R1 只完成 1 项，rev 7 | 生成 R2 handoff，裁剪附属上下文 | R2 收到完整原目标、scope/权限和 criterion 哈希，剩余项及拦截原因可从回执重建。摘要不能改变 gates |
| A2 rev 8 在 R1 后追加，重复 key/异 payload；实时 ACK 迟到 | 先运行 batch，再用假 app-server 送 ACK，观察两个 Run | 同 key 同 hash 回 rev 8，异内容冲突。ACK 关联原 turn，covered 保持原快照，缺必需引用保持 pending |
| A3 材料跨 repo、符号链接越界或 credential path | 请求证据与物化材料 | 未获授权的 principal 被拒；不可用引用带原因，输出无正文/凭据，缺必需材料无 covered |
| B1 产品 P、冻结 check 回执、read-only review 人员 verdict 混合 | 查询适用性，再跑现行 recheck | 可用只限当前有效 gate；旧和缺字段显示 reference_only/missing。全部独立 gates 与人工确认前无完成 |
| B2 依次改 HEAD/base/tree/diff、input、命令/cwd、工具/OS、节点与 dependency manifest | 对每个变更重读原 check/review | 每种失效都有可读原因，不创建虚假 passed。新产品按现有独立命令检查 |
| C1 两个节点仅 A frozen placement；B 送同 ID 不同 epoch 回执 | 重启 scheduler，重复投递 A 的同步 | A 同 epoch event/command 仅结算一次，B 的栅栏不通过，产品不挪节点 |
| C2 丢失 dispatch 回复，提交者断开 | 只重读缺回复请求，再 STOP 并重启控制端。模拟 PID 复用或 node unreachable | 原 Run/预留保留 unknown，复用 PID 不被误杀。未获独立证据不能清空占用或发替代 worker |
| C3 新控制配旧节点/旧客户端，三种接口送同 scope 的操作 | 查询兼容字段并尝试强制新版 capability；REST/MCP 未获 repo scope | 兼容读可用，硬要求不满足在新派发前拒绝，权限拒绝不触发任何外部 effects。接口通过同一 authority |
| D1 adapter 有 source sequence 与匹配 turn | 提供 spawn、terminal、重复 terminal、迟到 active、缺号与旧 epoch | 一条活动保持 terminal，缺口标 unknown/请求重读，旧 epoch 不影响权威，不建新 Task 或 release |
| D2 批式输出伪造 child done；另设真实 DAG 子产品待集成 | 更新投影并执行一次普通查询 | unsupported/诊断，未创建或取消 child task。只有正式验收产物可进入 integration |
| E1 来源只有模型总结，随后补充真实 receipt；使用未获全局权限的人 | 提议、评估、尝试 global apply | 证据不足不能当已评估成功。可创建有 scope 的候选；全局写拒绝，原任务 hash 不变 |
| E2 H0 候选并发 H1，及另一轮 CAS 应用后 ACK 丢失 | 应用原批准、重投 key、回读 | H1 保留且 conflict。丢回复显示 unknown，回读来源确认后方标 applied，无倒序双写 |
| E3 H2 应用后目标变 H3 | 试图按原 applied receipt 回滚 | expected-after CAS 冲突，H3 保留。单独重审产生新 receipt |
| G1 匹配进程存活但多轮无输出，observer stop/start | 查询 quiet→observer_unavailable→fresh，随后发显式 STOP | 无 wall-clock 或静默 kill，无自动替代。短 RPC、PID/birth 与清理验证适用，cleanup 不明保留 unknown |
| G2 完成通知投递未知，独立验收已达标/或尚缺 human accept | 重启 Observer，分别读取两个任务 | 既有 outbox 去重，未知不自动重发。需人工时继续待验收，任何消息确认不充当 accept |

## 自审与待决策

| 要求 | 覆盖 |
| --- | --- |
| 双侧固定源码、事实和推断分开 | [源码链与许可](source.md)、[矩阵与基线](../prime-agent-reference-design.md#能力差距)。正文所列 reference code 仅静态核验；许可缺项见源页 |
| 能实施的 P0/P1/P2、场景与成本、幂等、兼容 | [契约设计](contracts.md)及 A–F，含 local/cluster owner、版本、保留和异常 |
| 独立验收、产品绑定、权限和 STOP/unknown | [验收矩阵](#验收矩阵) G/C/B；运行回执、检查、review、人验与通知各有来源 |
| 对 ATO 瘦身和 observer_only 的影响 | P0 复用现有 task/material/evidence 服务，DAG 和 adapter 保留各职责。P1 仅在真正原生能力出现时扩展，P2 不新增经验库或后台触发器。Observer 无执行期限和静默 kill；仍用短通信和清理栅栏 |
| 交付边界 | 仅四个专属中文文档。未实现、行为测试、benchmark、真实 provider 或部署。本轮无生产服务等级、性能和供应商兼容证明 |

待决策的默认值是固定小材料继续全文提供，大材料引用和覆盖增强初期关闭；验收复用停在同产品/同配置且现有 gate 允许的引用；原生活动保持只读；经验候选以 project scope 和人审起步。需要后续验证的假设包括可读的原生序列协议、cluster 写入/恢复性能、外部 store CAS/删除/回读能力和已部署的实际版本。未核验的第三方打包 notice 不影响独立设计，若未来移植或分发对应资产需补齐。
