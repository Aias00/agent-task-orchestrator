# Go 发行辅助交付

固定来源 `d8856fe12844ffb71b958c79e284d3ae7a6660ff`，即保全的集成 WIP。父任务与 integration 负责接受产物和确认最终接口。

## 交付及源码依据

| 文件 | 用途与依据 |
| --- | --- |
| `packaging/go/release.sh` | 从显式 Git 提交取得编译输入，按目标构建，生成版本/提交/平台/工具链及逐文件 SHA256 清单。Go 1.27.4 来自 `go.mod` 与 `docs/go/dependencies.md`，版本注入对应 `internal/transport/host/executor.go`、`internal/transport/cli/cli.go` 和 `cmd/ato/main.go`。 |
| `packaging/go/install.sh`、`common.sh` | 以外部可信清单摘要和显式版本验证固定发行文件，在调用者私有路径创建新前缀。安装不需要原 CLI 或 Go，使用单独的 `ato-go` 文件名。 |
| `packaging/go/README.md` | 参数、目录契约、发布信任来源与候选矩阵。发行目录交由发布方传输，无不可信归档解包入口。 |
| `docs/go/operator/go-release.md` | 以 `cli/maintenance.go`、`cli/cluster.go`、`cli/node.go`、`cli/cli.go`、`host/{maintenance,paths,bootstrap,observer}.go`（均在 `internal/transport`）以及 `internal/storage/{sqlite,postgres}` 为据，列出独立维护边界和切换顺序。Python 接口核对 `ato/cli.py`、`ato/store.py` 与 `ato/workflows/store.py`。 |

Darwin 只允许 Apple Silicon 原生 cgo，`process_darwin.go` 依赖 libproc 和审计 token 信号接口，`process_darwin_nocgo.go` 明确返回未知。Linux 从 `process_linux.go` 保留 PID、boot ID 和 starttime 见证及精确信号路径。Linux amd64 与 arm64 的 Linux 主机交叉组合是脚本有限允许范围。Darwin amd64、Darwin 跨编译、Linux 非矩阵目标以及其他操作系统会被拒绝。最低 macOS/内核版本、真实可运行性、签名和公证均待授权验证。

SQL、Pi guard 与 ACP bridge 由 Go embed 提供，见 `internal/storage/{sqlite/schema.go,postgres/db.go}` 与 `internal/provider/provider.go`。Linux 两份 AppArmor profile 亦嵌入源码，但外部操作员部署需要独立文件，故发行器保留文件名并提供 SHA256。应用不会因安装包附带 profile 获得已加载或受保护见证。第三方声明从目标导入模块的根目录收集，缺少可识别许可时发行失败。正式发布前须复核 Go 工具链与各依赖随附的适用声明和分发义务。

## 集成接入要求

1. 冻结发行版本入口及版本变量。若集成移动模块名、入口、`host.Version`、工具链或资源路径，同步调整脚本并核验 `version`、`--version` 和运行时声明均输出清单版本。独立文件名应支持 executor、Observer、DSH 和沙箱通过 `os.Executable` 自启动，核对所有固定 `ato` 名称的调用与 Python 并存行为。
2. 固定维护及检查入口。明确普通 Bootstrap、只读盘点、独立维护的边界。补齐或明确拒绝从未 drain 的旧 schema 5 建立 drain 的离线路径。核对目标校验是否先于路径写入，统一实际锁位置及 BUSY 诊断。Go 现有 `system runtime-status` 提供声明、drain 和 Observer 报告，接管需要的 active/unknown/human、容量与外部副作用盘点仍须结合任务、节点和账本。
3. 明确 Python 状态接入及 SQLite 事务检查点。普通入口先要求可用的请求日志，`system initialize` 又依次触及任务、请求和父库；对已存在父 schema 2 或缺请求库的旧状态，需要验证可重试的显式顺序。保持现存 idempotency/通知证据。Go local 退回 5 和 parent 退回 2 分别验证，PG、node journal、transport journal 无已公开通用降级。
4. 核对角色对 Observer 的隐式启动以及旧、新 runtime 对相同 DB 和锁的识别。至少审阅 `node serve` 与 host 的 Observer 启动入口。先保证停写、唯一通知 owner 和 PID/birth 见证，再允许切换。分别验证 v1 适配开关与 v2 的 authority、节点实例、fence 和回执契约。等待人工、未知执行或未决外部效果时必须能停在原绑定上。
5. 依照 `docs/go-unified-implementation-plan.md` 的集成门槛和 `docs/go-rearchitecture-plan.md` 的 G5 执行后续发布评估。若集成改变参数、预设的 ATO_HOME 布局或命令语义，交付合并时同步操作文档。发布渠道须给出核准版本、提交及各目标的可信清单摘要。

## 后续验收用例（均未执行）

| 用例 | 输入与判定 |
| --- | --- |
| 固定来源、版本、资源 | 用合成 Git fixture 的完整提交及不同的未提交文件构建。核对工作树改动不进入包，输出版本与清单一致。缺失提交、路径、工具链或许可应在发布之前失败。检查 notice 及 AppArmor 字节，检查 SQL、JS embed 可用。 |
| 平台矩阵 | 分别在 Linux 两种架构验证原生及交叉构建，在 Apple Silicon 用 SDK 验证 native cgo。拒绝 Darwin amd64、Rosetta 与其他平台；使用授权实机核对 PID/birth、信号及进程组清理。 |
| 清单失败 | 对合成发行目录改变可信摘要、版本、平台、单个文件字节，增加或重复清单字段、调换字段或使用 symlink/FIFO。每次都应拒绝且无安装前缀。 |
| 路径及中断 | 在非特权私有 fixture 使用含空格父路径以及相对、点路径、现有前缀、dangling symlink、可写祖先。检查两进程竞争、发布中断清理和 SIGKILL 残留的人工恢复，核对原前缀不变。 |
| 并存 | 隔离 HOME 中安装两版，直接路径调用，对比 Python CLI 的位置、PATH、现有服务和库字节无安装导致的变更。 |
| 维护兼容 | 合成 SQLite WAL、旧 5/6、父库 2/3、请求和节点 journal 及隔离 PG，覆盖 drain 未设、锁冲突、中途部分成功与恢复；用旧目标 reader 验证当前库与证据兼容。 |
| 交接与回滚 | 合成活跃、human、unknown、持有容量、通知送达不明、未完 Git/原生输入。验证旧 owner 终止顺序、Observer 独占和禁止重放，覆盖不支持 schema 回退时仍能保持停写。 |

本次人工检查参数、路径、源码与差异。发行器、安装器及其帮助、预检均未执行。未运行测试、构建、编译、vet、冒烟或行为脚本，未操作真实状态、服务、provider 或发布渠道。
