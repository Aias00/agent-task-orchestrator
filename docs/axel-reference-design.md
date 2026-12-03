# Axel 借鉴方案：执行交接与逐轮审阅

本期交付覆盖一个退修场景：worker 接手时知道上次交付后发生了什么，审阅人能定位本次尝试改了哪些行，合并意见并交回原任务。以 ATO 的 run、attempt、generation 与 product 为准。一个 attempt 可能包含多个原生模型回合。

## 一、在已有交接中呈现增量

在 `internal/runtime/material.go` 的恢复和重试路径，从已有冻结输入、前次派发、检查、审阅与产品证据生成有序短摘要。说明相对于哪次尝试，列出新增材料、可核对的失败或反馈，以及仍需检查的事项。每项能回到授权证据。只引用经过该任务或依赖授权的内容，转述或引用的外部文本按材料处理。证据缺失时标记未知。按上下文余量截断摘要并注明省略；冻结合同、必需输入、已有派发绑定和模型反馈照原规则处理。

**验收**：同一任务先因审阅被退回，再收到一条补充材料。恢复后的 worker 能区分两项的来源并定位前次产品。原请求重放不会重复追加材料或启动新 run。另一子任务的私有输入不出现在摘要；旧数据或预算不足时仍能沿原路径运行。

## 二、在任务证据中按尝试查看差异

在 worker 派发与结束的宿主边界记录可用的前后快照，沿用现有 worktree 绑定、Git 收集排除规则和产物机制。证据按 task、run、attempt 及适用的成员代次定位。记录可复现该段差异的不可变引用；采集失败、中断、内容超限或历史任务缺快照时明确返回缺口。文件变化表示在该区间观测到的变化，作者归属需要额外证据。延用现有读权限、清理与归档约束。

在已有 diff/evidence 入口添加尝试选择，保留现有默认查询。在工作台允许选择一次历史尝试，查看该次变更，在多行写意见并一次提交。意见绑定原快照、文件和 diff 侧的行位置；通过既有授权退修流程发送，重放能找回相同回执。过期产品继续可读，发起新退修时校验当前产品与代次。按仓库已有模式接通适用的本地与集群读路径。

**验收**：同一文件经过至少三次修改，可以单独打开中间一次的增删行。后续修改相同行后，旧意见仍能定位原文。批量意见只形成一次逻辑提交；权限不足、产品过期或成员已换代时不能错误触发退修。跨任务和快照缺失场景有明确结果；只读查看与采集均不改变用户 index、工作分支或验收状态。

## 交付与核验

复用 Go 运行时、现有任务接口及工作台，补充操作示例和覆盖上述场景的回归用例。任务交付给出对应入口、关键测试名及实际验证结果，按仓库约定由宿主独立执行 vet 与 Git 集成 race 套件。若改动存储格式，则按现有显式升级机制保留历史记录。工作台读出的原生聊天记录不作为交接或行评的数据来源。

## 后续候选：外部 Skill 来源核对

已有 Skill revision 固定正文及 SHA-256。若出现多个项目共同维护外部 Skill 的需求，再在资源管理端按仓库、路径和 commit 校对正文、预览升级差异并创建新 revision。执行时继续使用任务冻结的文本。本次 worker 的交付范围为前两项。

## 设计依据

- Axel 的上下文装配、轮次快照及批量行评见 [catchup.rs](https://github.com/lgalabru/axel/blob/2be8f915a2775435e4455ee0c533ccabdf7fbe93/crates/acp/src/catchup.rs)、[checkpoint.rs](https://github.com/lgalabru/axel/blob/2be8f915a2775435e4455ee0c533ccabdf7fbe93/crates/acp/src/checkpoint.rs)、[diff.rs](https://github.com/lgalabru/axel/blob/2be8f915a2775435e4455ee0c533ccabdf7fbe93/crates/axel/src/cmd/diff.rs)。
- ATO 实施前核对的基线为 `9272e140c980`。已有契约见[任务协作](task-collaboration.md)、[运行时间线](go/run-timeline.md)和[交接与退修](go/team-workflow.md)。

## 操作示例

在工作台的事项任务卡中打开「按运行和尝试审阅」，选择一个 run 下的 attempt，再展开变更文件。当前可退修产物的增删行带有加号。分别填写行评和退修说明后，点「批量提交退修提案」。任务所有者在同一事项的「团队交接与退修」审批。遇到响应丢失时使用「重放行评提交」，浏览器会用原正文和原幂等键查回提案。历史尝试仍可点开到原行，历史提案可用原请求重放。独立任务沿用已结算且阻塞的退修条件，成员任务沿用当前图版本、产品与代次的审批条件。

```sh
ato project evidence "$task" --section attempts --limit 20
ato project diff "$task" --run-id "$run" --attempt 2
ato project evidence "$task" --section diff --run-id "$run" --attempt 2
ato cluster evidence --config controller.json --task-id "$task" --section diff --run-id "$run" --attempt 2
```

父任务使用 `--child-task-id` 选定成员。REST 对应 `GET /api/v1/tasks/{task_id}/diff?run_id=…&attempt=2`，也可在 `/evidence?section=diff` 追加同样的选择参数。通过 `/evidence?section=attempts` 获取最近派发，使用 `next_cursor` 继续。MCP 的 `ato_diff` 和 `ato_evidence` 使用 `run_id`、`attempt`、`child_task_id` 等同名参数。省略尝试选择时，原查询保留原行为。

浏览器通过已有的 `POST /api/v1/issues/{issue_id}/workflow` 提案。先从 `/workflow/evidence` 读取目标的当前产品、图版本和代次。第一次提交和重放使用同一个 `Idempotency-Key` 和正文。以下示例省略实际 ID 的后缀，发请求时使用查询返回的完整值。

```json
{
  "action": "propose_repair",
  "expected_revision": 7,
  "reason": "核对变更涉及的两处边界条件",
  "repair": {
    "target": {"task_id": "task-…"},
    "expected_graph_revision": 0,
    "expected_epoch": 0,
    "generation": 0,
    "run_id": "run-current-…",
    "product_id": "product-…",
    "review": {
      "run_id": "run-original-…",
      "attempt": 2,
      "artifact_sha256": "…",
      "comments": [
        {"path": "app.go", "side": "before", "line": 18, "text": "保留空输入检查"},
        {"path": "app.go", "side": "after", "line": 20, "text": "补上失败返回"}
      ]
    }
  }
}
```

`repair.run_id` 绑定当前退修授权，对应差异响应的 `current_product_run_id`。同一产物经复检退回时，这里填复检 run。查看原意见时使用 `repair.review.run_id` 和 `attempt` 打开原差异，再按 `path`、`side` 和 `line` 定位。两处 run ID 在原产出 run 直接退回时相同。`before` 定位删除行，`after` 定位新增行。绑定使用尝试开始和结束的 Git 树对象 ID、派发事件号以及宿主产物的 SHA-256。产物保存有限的、逐文件的 Git 补丁，工作树清理或后续相同行被修改后仍可按摘要读取。

采集使用可见工作树字节，沿用宿主产品对忽略文件、共享环境链接和运行状态目录的规则。Git index 与分支引用只读，临时 index 用于构建快照。差异描述两个宿主观测点间的变化，作者归属需要额外证据。二进制、符号链接、子模块和非 UTF-8 补丁在对应文件标记行级证据缺口。二进制文件仅记录路径和变更状态，文本文件仍可使用补丁预算。切换子模块检出的提交、反初始化后留下空目录，或移除其工作目录时，尝试差异会显示该路径和子模块行级缺口。每次采集限 200 个变更文件和 256 KiB 补丁，单文件观测限 16 MiB，单边相对基线的变更内容限 32 MiB。旧运行、采集中断、内容超限与产物缺失会返回 `attempt_diff.gap`。

恢复、同一 run 的重试与成员退修后的重建会在现有 worker 交接中附上前次派发的增量。摘要给出前次派发、失败检查或审阅决定、产品和新材料各自的事件引用。通过任务 trace 的 `event_id` 可定位这些记录。冻结输入中保留材料正文，批准的退修材料可通过 `GET /api/v1/tasks/{task_id}/inputs` 的 `repair_source` 字段核对产品来源。摘要最多占 8 KiB，并使用必需上下文及既有反馈之后的余量。缺失事实显示为未知，超出预算时记录省略数量或派发组装中的 `context_budget_exceeded`。

跨 run 恢复以最近一次有执行确认的派发为增量基线。摘要引用其后同任务相关产物的复检检查和审阅决定，各自保留复检 run 和事件号。未派发即结算的 run 会单独显示终止原因。已打开但确认未执行的派发会附上结算回执和原派发事件号。中断且执行效果未知的派发同样保留原事件号，有人工核对时还会引用结算和核对记录。恢复交接继续列出上一次确认执行后收到的材料和审阅证据。成员首次派发的交接正文使用剩余预算，冻结输入仍完整保留。如果已有开始快照，同一 run 中后续尝试已派发或原派发已结束时，缺失的结束快照会显示为已中断。

采集版本与材料来源用现有持久记录的可选字段和新事件保存。读取历史记录时缺失字段保留缺失状态，原材料摘要与审批回执仍可校验。
