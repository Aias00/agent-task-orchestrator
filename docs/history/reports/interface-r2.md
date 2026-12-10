# Go R2 共享事务接口修复

本交付对应 `task-0cad4c99821a4ab69e7fd05d0d5389da`，关联原总任务 `task-33a6fcdc80a258b59ee67cd5d2bcf9af`。源码基线固定为 `5cb0f33ff3932eafe886a652c7682f8754fd6f99`，其中 runtime 保全 WIP 为 `e91979959df9731af03fa39d54eacc4d7cdefe21`，providers 保全 WIP 为 `b335a068974088e319f1e6f1e3499b3b80de5a60`。对照 Python v2.4.0（`7e9e1f8`）的实现。交付状态为源码修复，行为验收为 `not_run`。

## 根因、来源与接线

| 路径 | Python v2.4.0 来源 | Go 修复与入口 |
| --- | --- | --- |
| 检查证据及产品漂移 | `ato/product.py::run_checks` 按单条结果散列源码规定的字段，按观察到的产品保留适用性。 `ato/executor.py::_check_product` 和 `ato/store.py::save_checks` 将命令结果与批次失败独立处理。 | `internal/ports/proof.go` 的 `CheckSet` 增加实际 run 与批次原因，`CheckRequest.Dispatch` 指出调用方已开启 dispatch。 `internal/storage/sqlite/proof.go` 核对来源实例、task、run、owner、attempt、产品基线、输入 revision/SHA 及快照引用、冻结 argv 与原 receipt hash。受影响的回执行存空产品，命令状态和 hash 留存。批次结果与 dispatch 关闭同事务。完全相同的绑定及原因才可幂等重放。 `internal/verification/checks.go` 独立入口负责开关，`internal/runtime/checks.go` 和 `verification.go` 走 runtime 持有的同一 dispatch。 |
| Prepare 与 Claim 间的启动失败 | `ato/executor.py::_spawn_background_run` 先创建 run，再持久化实际 PID/birth，确定启动失败时结束 launching。 `resume` 的 `on_prepared` 和 `ato/request_journal.py` 提供对账来源。 | `RunRequestLookup`、`RunLaunchTx` 和 launch DTO 在 `internal/ports/{storage,execution}.go`。SQLite 在 prepare 事务保存请求身份关联，在 spawn 前提交单次 token、launcher PID/birth、spec、owner/epoch 和请求摘要。 `internal/runtime/launch.go` 用 token 连起私有文件、继承管道、Mark 和 Claim。确定未启动写 `LAUNCH_FAILED`，失去进程结果存 unknown 和已有身份。 `internal/application/{admission,local}.go` 丢回执只观察原 request/run，`internal/storage/sqlite/recovery.go` 对已知原进程提供显式恢复，缺少身份时保留阻断。 |
| STOP 后核销检查或审阅 | `ato/runtime_failure.py::verification_dispatch` 与 `ato/store.py::_settle_stop` 保留原意图，并根据进程和清理证据结算。 `ato/adapters/acpx.py::reconcile_cleanup` 独立核对实际 bridge。 | `VerificationExitTx` 在 `internal/storage/sqlite/verification_exit.go` 对原 run、owner、dispatch、宿主 PID/birth 和进程组退出证据核销。正常 SaveProgress、SaveChecks 和 review 写入继续受 STOP 围栏。 `internal/runtime/{stop,executor,review}.go` 使用原 owner 或结束后的宿主观察。已知子进程退出先写专属事件，当前 owner 可证明派发未发出时也可核销。ACP 行仍由原 journal 检查启动、派发和 cleanup。 |
| 已发布产品的 recheck | `ato/executor.py::_recheck` 保留原 `host_finalization` 和覆盖输入，`ato/host_git.py::current_id` 检查原提交仍为分支 head。 `ato/joint_review.py::approval_blocker` 校验原审批适用性。 | `VerificationRecheckTx` 由 `internal/storage/sqlite/recheck.go` 实现，调用从 `internal/application/admission.go` 到 `internal/runtime/{executor,verification}.go`。先对齐原产品与 ref，新 run 做真实检查。新单审阅按冻结输入写适用性事件。checks-only 原审批须匹配产品、base、spec、配置、reviewer 类型及冻结输入，新输入和 STOP 由结算围栏拒绝。保留原 Git 收据及原覆盖输入，更新本次验证 run/检查摘要。 |
| Cleanup 的存储/文件围栏 | `ato/executor.py::cleanup` 和 `ato/store.py::remove_worktree` 在归属正确的工作树租约下执行保留和删除，再更新行。 | `WorktreeRemovalTx`、`WorktreeRemoval`、`RemovalWitness`、`ProductRetention` 在 `internal/ports/storage.go`。 `internal/application/{control,cleanup}.go` 调用已有 Git 保留实现。 `internal/storage/sqlite/control.go` 在同一工作树锁内提交删除意图和保留的 head/tree，继而在短 writer 围栏中复核 revision、执行删除与状态 CAS。回调不重取工作树锁。丢结算时使用原 head 和 checkout/Git 注册消失的见证补结算。 |
| Git 本地发布 | `ato/store.py::finalize_host_git` 先提交候选证据，再把短 ref CAS、owner/STOP/输入核对与 SQLite 结算放在一个 writer 围栏。 `ato/host_git.py::publish` 与 Git 旧 OID 对齐。 | `LocalPublicationTx` 暴露已有 `PublishAndFinish`。 `internal/runtime/publication.go` 仅对本次首次提交的候选进入 CAS，writer 中复核 revision、owner PID/birth、STOP 与输入。已持久化候选走 `ReconcileRef`，已见同一候选可以结算，旧 OID 保持待对账。 `internal/storage/sqlite/git.go` 保留原 cluster lease fence 和既有端口。 |

## 迁移和历史兼容

- SQLite 本机 schema 版本无变化。新事实写入既有 `events`，命令行继续使用原 `checks` 表及 `returncode` 摘要域。保留历史行、诊断原 JSON 和原 receipt hash。R1 悬挂 dispatch 缺少新 owner、输入快照或退出来源时走原显式恢复。旧请求已完成的 journal 回执继续可读。未完成且无 request→run 关联时维持 unresolved。
- R2 run 保留 prepare 模式与单次启动许可。已记录 unknown 的 run 仅在原启动进程有确切 PID/birth、进程组可证为空且显式恢复时才解除对应围栏。未记录副作用身份的历史 launching 行保守处理。新旧托管 executor 应随新工作树一并装配，宿主模式按原要求隔离。
- Python 的发布收据可能省略 `expected_ref`。观察时使用收据绑定的 frozen base，原收据字段保留。旧单审阅若没有可核对的冻结输入适用性，只能重新审阅同一产品。旧 advisory completion 和待发布产品继续不能通过 cleanup。检查与审阅回执的来源独立于历史 completed 状态。独立检查和审阅按 Git adapter 的分支名接线，SQLite 的完整 ref 继续用于持久绑定。
- 本地请求库和运行库通过意图对账。Git、文件系统和 SQLite 之间保留各自提交点。短副作用发生后若 SQLite 提交丢失，发布候选或删除见证仍可读。若在保留分支更新后、保留见证提交前中断，先前删除意图仍可读，原 product 已漂移时需人工核对。若删除只移走目录并留下 Git 登记，cleanup 继续待对账。发现 STOP、新输入、陌生 OID 或子进程未知时保留证据和原围栏。

## 原任务导入

导入以本工作树为固定源码产物，使用宿主最终生成并固定的 R2 commit/tree。基线与两份 WIP 见开头。用原生输入或重建把源码交给相应 lane。

| Lane | 导入路径与接续 |
| --- | --- |
| runtime `task-4abd9ae6d76c5259954c080f4cf9bece` | 从 runtime WIP 继承既有代码，再导入 R2 的 `internal/application/`、`internal/runtime/`、本报告及 runtime 报告的 R2 段。随 R2 `internal/ports/`、`internal/storage/sqlite/` 构造同一 authority。保留验证端口及 Git/进程适配器装配。 |
| providers `task-221824a513b556c898b28d677987d0d1` | 从 providers WIP 继承 `internal/provider/` 与 `internal/verification/`。再导入 R2 `internal/verification/checks.go`、`reviews.go`、`verification_test.go`、`internal/ports/proof.go` 及其 SQLite 实现。保留现有 ACP 和 DSH 宿主配置门槛。 |
| shared storage / integration | 从同一个 R2 固定产物导入完整 `internal/ports/`、`internal/storage/sqlite/`、接口契约与 `testdata/compat/interface-r2/`。runtime 和 providers 的调用方替身应随对应实现一起导入。 |
| distributed | 继续原 lane。保留 PG lease、节点 journal、DAG 放置和原 cluster 发布接口，集成时核对共享 DTO 的兼容性。 |

## 未运行用例和剩余风险

`internal/storage/sqlite/r2_test.go` 使用临时数据库验证合成漂移、伪造绑定与原因重放、STOP/PID 复用、未认领启动失败、丢回执关联、cleanup 删除后结算丢失、发布 CAS 中断和旧审批不适用。 `internal/runtime/publication_test.go` 检查原 ref 观察不重发，`internal/verification/verification_test.go` 检查真实通过 receipt 在漂移后仍可保存。 `testdata/compat/interface-r2/cases.json` 补充组合、并发输入、STOP、ACP、crash-after-effect 和 Git 注册残留用例。所有行为用例均为 `not_run`，包括既有 Python/Go 回归、真实 Git 崩溃窗口、宿主进程观察、集成装配、真实 provider 及 DSH 指纹验证。

恢复原总任务时仍需完成 surface 装配、原生 provider/ACP 的授权验收、Go 的 DSH 宿主接受指纹及隔离回归。原任务状态、冻结 spec、Git 元数据和宿主状态由主控与 ATO 宿主管理。
