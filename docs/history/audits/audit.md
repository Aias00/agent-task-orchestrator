# Go 集成独立静态审查（Cursor audit）

| 字段 | 值 |
| --- | --- |
| 审查任务 | `task-0cf5195bd1cd55fea21d8490f6447408` (attempt 1) |
| 工作树 HEAD | `e32696258d2f22f3b6786440809a0a6abe4d0bd4`（generation 2，input revision 12） |
| 源码对照 | Python v2.4.0 `7e9e1f8`；计划 `d7b71a2` |
| 方法 | 只读源码、契约文档、`operation-matrix.json`、lane 报告与固定辅助产物；**未**编译、测试、构建、vet、发行脚本或真实 provider/DB |
| 完整报告 | [reports/audit.md](../reports/audit.md) |

## 审查结论（非批准）

本次交付为**独立审阅报告**，不代表实现批准、行为验收、可编译或可上线。全部 125 条 matrix 行 `validation: not_run`；未因缺少测试将任何项标为 `auth_blocked`。

相对固定预审 WIP（`d8856fe`）与 lane 孤立世代，generation 2 集成已在集群 Status 合流、manifest 准入、父异常通知、v2 协议门槛等方面前进；但仍存在集群维护操作硬拒绝、Observer/Watchdog 读模型缺口、父任务预启动异常无子 ledger 路由、发行脚本未执行、C01–C18 全 `not_run` 等**未验证边界**。OGO-01–07 在 `orchestration-repair-backlog.md` 中明确为**待实现**，不得当作本次已交付能力。

## 发现摘要

| 级别 | 数量 | 说明 |
| --- | ---: | --- |
| 阻断（closure 前应处置或书面收窄范围） | 4 | 见报告 §阻断 |
| 主要 | 9 | 见报告 §主要 |
| 次要 | 11 | 见报告 §次要 |
| 未验证边界 | 全局 | 行为、编译、实机混部、发行脚本、真实队列 |

## 预审（PRE）处置核对

integration 对 PRE-001–015 的处置表已对照当前源码重核：PRE-001/002 **已修**（`cluster/queries.go::mergeNodeStatus` 在 run/generation 绑定时合并 inputs/handoff/checks）；PRE-005/013 **已收紧**（`postgres/capability.go::CheckNodeProtocol` 要求 `protocol==2`，`protocol:0` 拒绝）；PRE-007 父异常 **部分落地**（`parent_notice.go` + `observer/sample.go::SampleParentException`）；PRE-011 **观察确认**（历史 trace 保留，脱敏收敛）。PRE-006 集群 Recheck 等硬拒绝仍为**有意的范围差异**，closure 须在 matrix 中明示。详情见 [reports/audit.md](../reports/audit.md) §预审处置。

## 12 个工作包静态归类

| 包 | 静态状态 | 关键源码锚点 |
| --- | --- | --- |
| UP-01 | 已接线，未验证 | `presentation/progress.go`、`task/rules.go` |
| UP-02 | 基本分页已迁，未验证 | `task/pages.go`、trace presenter |
| UP-03 | 已接线，未验证 | `task/input.go`、`runtime/material.go` |
| UP-04 | 五类 outbox 已迁，未验证 | `sqlite/outbox.go`、`observer/delivery.go` |
| UP-05–06、07B、08B–12 | 按计划保留/后置 | `implementation.md` 后续表、无本轮扩 scope |
| UP-07A | A 已接线 | `presentation/verify.go`、`sqlite/check_sources.go` |
| UP-08A | A 已接线 | `presentation/capability.go`、`sqlite/capability.go` |

## 辅助产物导入核对

| 辅助 | 固定提交 | 工作树可见 | 审阅备注 |
| --- | --- | --- | --- |
| 预审 | `b3d5ffd` | 是 | 15 条为观察非全量 bug；本报告逐项重核 |
| 包装 | `7a03fdd` | 是（`packaging/go/*`） | 脚本未执行；`host.Version` 与 ldflags 待行为核对 |
| R2/R3 | `fb1de62` | 是（ports/sqlite/夹具） | 见 R1 链路 §报告 |
| manifest | `92e5157` | 是 | `CreateChildTask`/`VerifyChildManifest` 已消费 |
| Observer | `3b341ee` | 是 | 跨进程/完整 CAS 仍缺 |
| DTO/metrics | `59d49e2` | 是 | host status 部分字段仍依赖上游填充 |
| 场景 C01–C18 | `8d90aa9` | 是 | 26 函数，**未运行** |

## 下一步（供 closure，非本 worker 执行）

1. 处置 4 项阻断（报告 §阻断）或写入明确拒绝说明与 matrix 行。
2. 授权后按 `testdata/compat/integration/scenarios.json` 与 matrix 执行 C01–C18 与发行用例；在此之前不得宣称生产可替换。
3. Cursor 审查已完成；Codex closure 修订 findings 并刷新 `operation-matrix.json` 的 `validation` 仅在测试授权后更新。