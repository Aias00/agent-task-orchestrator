# Platform 静态交付报告

兼容来源为 v2.4.0 的 `7e9e1f8` 与实施方案 `d7b71a2`。本代从固定组合提交 `fb1de624152626d00358263c1da091bf1ab6bc94` 恢复本任务的 Go 源码、AppArmor 资产、用例和报告。当前工作树基线 `0a09cc069f94ddd8d5d6aa6f170c04612e3edca4` 的 ports 和 Go 依赖文件与该组合提交一致。改动限于 `internal/platform/`、`internal/gitops/`、`testdata/compat/platform/` 和本报告。编译、构建、测试、provider、沙箱探针、guest 验证和迁移演练均未运行。

## 实现与兼容根因

| 基线难点 | 交付位置与行为 |
| --- | --- |
| PID 可复用，Go 的 `Cmd.Wait` 会消费组长锚点 | `internal/platform/process*.go` 保留 Linux boot_id/starttime 与 Darwin libproc 秒/微秒 birth 摘要。当前 Wait owner 在回收前扫进程组。恢复端先核对原 birth 和组见证，再用 Linux pidfd 或 Darwin PID 版本对单个成员发信号。身份、权限或清理不可证时返回 unknown。Darwin 的 kill 信号 0 不能单独证明组不存在。 [XNU libproc 与审计令牌信号](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/kern/proc_info.c) · [Linux pidfd](https://www.kernel.org/pub/linux/docs/man-pages/book/man-pages-6.17.pdf) |
| 启动、记录 child、派发和退出须可区分 | `exec.go` 与 `sandbox_entry.go` 通过私有管道放行同一 Go 可执行文件的进程入口，`Started` 返回后才传入命令环境并 exec。从 stdout/stderr 读取活动，支持协议流、有限输出和 STOP。派发之后的错误仍由持久意图和原端证据判定。 |
| 文件锁及 UDS 必须与 Python 的同一宿主资源协调 | `lock.go` 使用共享/独占 flock 和稳定 inode。 `socket.go` 保留 103 字节上限、目录与 socket 所有权、锁文件 dev/inode/ctime 纳秒签名和保守的陈旧 socket 清除。 |
| Seatbelt 与 Linux AppArmor 边界不同，安装二进制不能证明策略生效 | `sandbox*.go` 布置工作树、运行目录、原生状态和 Linux Git 指针只读视图。Linux 由 Bubblewrap、AppArmor v1 与 Go gate 共同执行，核对 enforce、挂载、显式禁网和 DSH proc 环境保护。macOS 生成 Seatbelt 写权限与 DSH 读取边界。Go 诊断可运行合成探针，按声明、安装和可用性分别返回结果。 `apparmor/` 内嵌基线 profile。 |
| Codex 本机 socket 放行与显式网络策略存在优先级 | `codex_policy.go` 仅在配置启用的 macOS workspace-write 调用中创建短路径私有目录和禁止 upstream 的本机 proxy 覆盖。MCP 参数只为已配置的服务器生成。 |
| guest-test 有独立的权限与源文件边界 | `guest.go` 验证 ATO_HOME 内授权文件、精确 Ed25519 pin 和回环 SSH 目标，先见证 VirtualMac。流式 tar 排除 Git 元数据、Gitlink、嵌套仓库、硬链接和外部符号链接。argv 在最后的归档成员中传给 guest 执行，远端脚本处理临时目录清理和退出状态。 |
| Git 清洗规则和 index 标志可能隐藏实际产品字节 | `internal/gitops/product.go` 实现普通 HEAD/index/工作树 fingerprint 和 host-git-v1 两个域。保存 symlink 文本、Gitlink、模式及原始字节，host-git 路径以 hex 入摘要。读取文件逐级拒绝跟随父级符号链接。 `diff.go` 保留普通 diff、隐藏条目检查、review 缺口和显示上限；`VerifyMutationFingerprint` 为审阅提供独立变化见证。 |
| 发布必须使用已验证的产品和持久候选，不能重置别人的 tip | `worktree.go` 验证隔离路径、repo common dir 和 Git 指针。 `publication.go` 使用私有 index、固定身份和日期构造候选，校验 raw selection、guardrails、候选树和旧 ref OID，通过 `update-ref --no-deref` 更新并重新观察。输入、STOP 和 owner 围栏由上层持有。 `workflow.go` 提供本地保留引用、祖先验证、最大依赖头集成和 MERGE_HEAD 冲突证据。 |
| 公共 diff 预览不具备 artifact 的完整性 | `artifact.go` 生产有界的完整 binary patch，原产品变动则终止，使用提交后可验证的 manifest、文件原子替换及 chunk 摘要。Node artifact 读取由共享证据投影补入逻辑归属与验收。 |

## 端口接线

- `platform.Executor`、`Inspector`、`Locks`、`Sandboxes`、`GuestTester` 分别实现 `ports.Exec`、`ProcessInspector`、`HostLocks`、`Sandbox`、`GuestTest`。native/ACP 适配器独占 `Start` 返回的 child，使用 `ProbeExit`、`Reap` 和 `CloseStreams` 管理回收。worker、reviewer 与 host check 使用自己的冻结 argv、环境和执行 hooks。
- 外层 sandbox 适配器使用 `Sandboxes.Run` 接入进程回收、wrapper 失败分类及运行后清理。Codex/AGY 原生路径由 provider stage 传入冻结权限和原生配置，Codex MCP 排除参数接入已解析的 config inventory，socket grant 在 run 结束时关闭。Linux 发行包含 AppArmor v1 资产，部署端保留管理员显式加载。
- `gitops.Repository` 实现 `ports.Worktrees` 和 `ports.Products`。装配时注入私有 worktree/artifact 根、存储侧 `FrozenSpec` 查询、共享 `CanonicalJSON`，以及 Node 使用的 `ResolveArtifactEvidence`。调用者为 `Snapshot` 填入 run/input/check 数据，按现有 worktree lease 管理互斥，并把 `MutationFingerprint` 和 `VerifyMutationFingerprint` 接入每次审阅前后。
- host publication 先由 `GitFinalizationTx` 持久化同一候选，再在 `GitPublicationFence` 或 node input publication fence 中调用 CAS。使用 `PublishWithFence` 可对发布前后再次检查。 `ReconcileRef` 描述精确候选的 ref 结果，旧 base 可见时返回 prepared。是否继续原意图由 owner/STOP/input 与效果状态共同决定。
- workflow 集成调用者先验证 placement、generation、来源授权和隔离 bundle，再将已导入的 commit/tree 交给 `MergeDependencies`。bundle 的传输、隔离验证、远程缓存和生命周期归 distributed lane。入口注册、持久收据、独立宿主检查以及最终发行装配由后续 lane 接入。

## Ports R2/R3 静态适配

- `Repository.RetainProduct(context.Context, ports.Worktree, ports.ProductID, bool) (ports.Product, error)` 实现 `ports.ProductRetention`。应用清理先核对准备移除的产品，再按是否已有 host Git finalization 选择分支 CAS。已有 host finalization 时以当前分支的 raw tree 校验产品。移除前再次比对留存见证。工作流留存使用同一方法创建候选，随后验证祖先并写入本地留存引用。
- `Repository.FullDiff(context.Context, ports.Worktree) (ports.DiffView, error)` 实现 `ports.FullProductDiff`。runtime 与 verification 用它收集独立检查与审阅选择所需的完整文件清单。该实现检查隐藏条目，且不套用公开 diff 的 200 文件截断。两项接口均增加 Go 接口断言。
- 对照固定组合提交中的应用清理、runtime 和 verification 调用点复核参数与返回值。当前 lane 的变更限于复用实现、接口断言和补充未运行用例。

## 延续的 R1 见证合同

R1 适配基线为 `11006a6`，后续组合基线为 `fb1de62`。

R1 为 ACP 启动补原生 launch ID 与围栏 ACK，为成功的交叉审阅结算补宿主见证，并保留历史检查诊断及来源。逐项比对 platform 和 gitops 使用的端口及类型后，`Exec`、`ChildProcess`、`ProcessInspector`、`HostLocks`、`Sandbox`、`GuestTest`、`Worktrees`、`Products` 及所用的 `ProcessGroup`、`Product`、`MutationWitness` 签名一致，Go 源码及 AppArmor 资产沿用保留提交中的内容。

- ACP 调用方使用 `Inspector.Identify` 和 `Inspect` 为原生进程取得宿主 PID/birth 并核对父进程、组归属，按已有运行绑定将 `ProcessGroup` 与原生回调的 `LaunchID` 一起记录到 `ACPLaunchWitness`。派发沿用该 `LaunchID`，ACK 写入调用 `WithACPAck`。`ExecHooks.Started` 提供的是宿主启动见证，原生 ID 由 provider 回调提供。
- verification 调用方使用 `Repository.Snapshot` 取得宿主观测 `Product`，继续用 `MutationFingerprint` 和 `VerifyMutationFingerprint` 核对只读审阅。成功的交叉审阅结算额外传入 `ReviewSettlementWitness`，将产品与读取到的当前任务 revision 一起交给 `VerificationTx`；`AbortCode` 路径可保留中止证据。`Snapshot` 的 run/input/check 绑定由调用方填入并在结算事务中核对。
- platform 返回命令的 `ProcessResult.ExitCode`，由独立 host checks 调用方投影至 `CheckInvocation` 和 `CheckDiagnostic` 的 `returncode`。`RawDiagnostic` 与 timeout/reviewer 历史来源由存储读取，进程执行继续沿用 `observer_only`。

## 未运行用例与剩余项

- `internal/platform/*_test.go` 和 `internal/gitops/gitops_test.go` 提交合成进程、flock、Seatbelt 策略、guest 归档、 raw 产品、CAS、binary artifact 和审阅指纹用例。 [C07/C12/C13/C17 用例矩阵](../../../testdata/compat/platform/cases.json)
- R1 接线增加两个待运行集成场景，覆盖原生 launch ID 与宿主进程见证绑定，以及审阅产品、任务 revision 与只读指纹漂移。待 providers 和 storage 接线后验证。历史检查诊断兼容用例由 bootstrap R1 报告及对应存储用例覆盖。
- Darwin 发布须以 cgo 构建。恢复信号依赖已发布 XNU 中含 PID 版本的 libproc 布局和审计令牌接口。版本不可用时恢复返回 unknown。Linux 需要在目标内核验证 pidfd 和 Bubblewrap/AppArmor。应在隔离环境验证跨语言锁、Wait 锚点、运行外残余见证、别名拒绝和 pin/guest 来源归档。
- 预览里直接比较的文本行使用 Git no-index 生成行计数和 hunks。与 Python difflib 在重复行的匹配和 hunk 切分可能不同。冻结产物摘要、二进制 patch 与界面预览属于独立数据。历史普通 fingerprint 遇到非法 UTF-8 文件名或 link 文本时按不可验证处理。
- rebuild 用两树 checkout 再做旧 OID CAS。进程在两个步骤间中断时可能保留未发布 index，运行 owner 须对账该 worktree 后再恢复。文件清理需要确认退出见证。CAS/崩溃和 Git 的相对指针、SHA-256 以及旧回执差分仍待未来行为门槛。

本代交付 26 个文件，包含 14 项未运行用例矩阵。独立的本代静态验收由 ATO 宿主执行。
