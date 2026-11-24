# ATO 同仓追加设计

基线为统一入口 `1828574`。同仓已经按 Git 公共目录加锁。当前实现遇到
占用时可以预留独立 Task 和首个 Run，仓库空闲后由调用方手动
`resume`。追加功能复用这些身份、执行门禁和隔离 worktree。
[统一契约](ato-unified-contract.md) · [仓库锁](../ato_execution.py)

## 使用方式

```sh
ato run --repo PATH --spec next.json --after TASK_ID
```

调用返回新 Task ID 和排队状态。前置任务继续按原规格执行。再次追加时
把上一条追加任务的 ID 作为 `--after`，形成 A → B → C。现有 `list`、
`status`、`stop` 和 `resume` 用于查询、停止和人工恢复；本功能不增加
顶层命令。带 `--after` 的提交返回排队收据，`--foreground` 组合返回
`USAGE`。首版使用现有本机账户权限。调用方需要能看到前置 Task，且
两个任务必须具有同一规范化 Git 仓库身份。

## 第一阶段 · 同仓顺序接续

1. 提交时验证授权、解析新规格，冻结其独立基线提交、目标、范围、
   执行约束和验收条件。普通 `base_ref` 语义保持原样。队列只存入
   规范化仓库身份、两个 Task ID、新规格摘要和当时的运行版本等调度字段。
2. 排队记录先于新 Task 的首个 Run 落盘，再用相同 Task ID 调用
   `TaskStore.create_task(intent_id=...)`。只有进入 ready 的任务参与
   自动准入。两次写入之间中断的意图可识别为待核对，禁止将其隐式
   当普通任务启动。重复的观察或执行重试沿用原 Task 和首个 Run。
3. Observer 按持久序号查看同仓追加。从队首准备准入时读取可信
   前置任务状态和 Run 收据。前置任务达到 `needs_acceptance` 或
   `completed` 且执行收尾已核实，才具备接续资格。第一阶段的后续
   任务使用自己已冻结的提交，因此无需等待前置产物的人工验收。
   失败、停止、人工决定待处理、清理未明和执行结果未知都保留
   可见的等待原因。前置任务恢复并满足条件后可继续。
4. 使用同一受控执行准入服务和仓库锁，在启动前重新验证仓库、
   规格摘要、版本、前置结果、队首位置、STOP 和初始 Run 记录。
   手工 `resume` 与自动入口共用这些判断，避免越过队列。
   普通 `run` 保留既有仓库准入语义。
5. 首个 Run 若已发布启动、活动或未知回执，Observer 只核对其
   关联状态。普通仓库忙可等待下一次观察。已知启动失败、配置异常
   以及运行结果未知由现有恢复路径处理。Observer 重启时沿用已有
   收据，不重新提交任务或消耗新的 Run 尝试。
6. 排队中的 `stop` 持久写入原 Task 的 STOP。观察器不启动已取消项。
   停止与准入并发时按现有 STOP 及 Run 发布边界判定，取消不会影响
   前置 Task。用户显式 `resume` 时仍检查前置条件和序号。
7. `status` 显示新 Task ID、前置 Task ID、同仓顺序和具体等待原因。
   队列状态来自队列记录加 Task/Run/STOP 事实，`running` 继续以
   已核验的执行 owner 为准。运行版本与发布门禁使用现有 seal。

### 持久记录与调用边界

使用新的根级叶模块 `ato_followup_queue.py`。记录位于私有
`store.root / "followups"`。每个 Task ID 对应一个不可替换的 JSON
文件，使用现有私有目录、读写校验和原子写入。短元数据锁用于分配
单调 `sequence`，仓库执行锁仍负责实际 Worker 准入。记录的确切字段：

```text
schema_version, task_id, after_task_id, repo, repo_key,
spec_sha256, runtime_seal, sequence, created_at
```

| API | 契约 |
| --- | --- |
| `FollowupQueue(store).register(*, task_id, after_task_id, repo, repo_key, spec_sha256)` | 返回持久记录。相同 ID 和相同内容返回原记录，冲突 fail-closed。当前 seal 从该 store 取得。 |
| `get(task_id)` | 返回该任务记录或 `None`。畸形私有记录返回既有结构化错误。 |
| `list(repo_key=None)` | 按序号和 Task ID 排序，支持精确仓库过滤。历史记录保留，执行状态由上层判断。 |

公共访问由 Host 或 Application 先核实身份和 Task 可见权限。队列
记录与 Task 的当前规格摘要、仓库身份及 seal 必须一致。没有任务账本
的意图以及损坏的记录不能取得运行权限；已知仓库的异常单独报告。
观察回路只为显式追加的本机账户任务行使原始授权，保持现有 scoped
凭据、技术审阅、人类验收和通知策略。

## 第二阶段 · 承接前置产物

为希望「接着前一项的修改做」的请求加入显式基线选择。在登记时冻结
后续工作的范围和验收要求，以及前置 Task 的身份。实际创建 Task
前，从前置 Task 的正式验收回执解析精确提交，再以该提交冻结最终
规格。保存前置 Task、产物 ID、验收回执与 Git 对象的对应关系。

现有产物度量覆盖索引、工作区和未追踪文件。单独读取前置
`HEAD` 无法证明它包含已验收的完整产物。初次支持产物继承时，
只承接与验收清单逐项匹配的 Git 提交。缺少符合条件的提交进入显式
等待状态。已登记的后续工作不会擅自切换到更新的分支、未验收的修订
或部分文件，也不会合并主分支。
[产物度量](../ato_product.py) · [精确验收](../ato_acceptance.py)

## 实施拆分与离线验收

| 子任务 | 源码范围 |
| --- | --- |
| A · 队列持久层 | `ato_followup_queue.py`、`pyproject.toml` 的模块登记和独立单测。 |
| B · CLI 与自动调度 | `ato_cli`、`ato_application.py`、`ato_execution.py`、`ato_observer.py` 的必要集成及离线回归。依赖 A 的接口。两项代码可分别按本文的接口编写，集成时共同验证。 |

两项工作先交付源码和离线用例。覆盖并发登记、身份和记录损坏、
前置仍在运行、干净结束后自动启动、不同仓库拒绝、重复 Observer
tick 和重启、停止与启动竞态、未知回执、跨版本拦截与普通任务回归。
第一阶段的开发以无真实 Provider 的合成 Worker 用例验证。实现时
保持八个核心模块、核心 AST 和既有架构基线，并保持同仓单执行。
