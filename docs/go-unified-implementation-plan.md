# Go 重构与参考方案统一实施计划

2026-11-29 · 用户已授权设计并通过 ATO 派发，执行端为 3 Codex + 1 Cursor 并行。
本计划覆盖代码与用例交付；测试、构建验证、主分支合并、发布和真实状态切换仍为后续步骤。

## 范围和两个里程碑

M1：Go 实现当前 v2.4.0 的可替代基线，包含所有既有任务、CLI/REST/MCP、provider、检查/审阅、父子任务、跨设备、恢复、Git 和通知能力；不是最小演示。
M2：在同一模块中实现 UP-01 统一解释、UP-03 合同/输入/交接组织、UP-07A 验收来源与适用性只读解释、UP-08A 能力声明/诊断/见证区分。UP-02 基本分页和 UP-04 已修通知必须完整迁入。

M1/M2 的“实现交付”与“行为验收/可生产替换”分开。当前 ATO 父任务只验文件与静态差异，不能声称已编译、测试或生产验证。原Go设计中的行为门槛继续作为未来测试/上线门槛；在禁止运行测试期间允许按接口依赖继续写实现，风险如实累计，不能把行为门槛偷换成已通过。

完整来源为同分支 docs/go-rearchitecture-plan.md，以及从93a36e81ee8e6eb1692c700afb8345eae1bdaf3e原样引入的 docs/reference-upgrade-plan.md。后者描述的是旧基线，已修三项以v2.4.0源码为准。

## 12个工作包的本轮边界

| 原包 | 当前实施 | 后置范围 |
| --- | --- | --- |
| UP-01 | 统一纯状态/原因/动作/依赖解释，原入口共用 | 改变原控制语义须另评审 |
| UP-02 | v2.4.0 task-scoped trace分页全链路 | 签名快照cursor、跨库时间线、额外点查协议 |
| UP-03 | 原合同/完整argv、输入revision与handoff整理、证据引用 | 新上下文压缩/知识引擎 |
| UP-04 | 五类通知持久意图/合法回执/CAS、历史兼容 | 新外部渠道/未知效果自动重发 |
| UP-05 | 保留现有question/answer/accept | 新跨端业务发生实例与回执协议 |
| UP-06 | 保留当前runtime_event/on_activity/usage | 新类型化工具观测writer默认关闭，后续单独实施 |
| UP-07 | A：解释证据来源与适用性，不省略检查 | B：闭合输入证明后的实际复用 |
| UP-08 | A：现有能力按声明/诊断/见证区分并核对绑定 | 新远控/反向传输 |
| UP-09 | 保留现有inbox、父子协作receipts | 新跨任务多端待办聚合 |
| UP-10 | 仅保留外部Basic Memory/skills所有权边界 | 经验候选/外部应用 |
| UP-11 | 既有沙箱/PID/环境与清理证据 | 新外部资源管理 |
| UP-12 | 无新增内部cron | 有明确需求后复用外部触发 |

后置包不消失：在最终交付中逐包给出后续接口、依赖及验收清单，不写成已完成。

## 并行策略与任务DAG

一个父task，max_parallel=4；16个生成worker子任务，另有ATO无生成worker的final验证。
四条并行线在三轮中各为3个Codex和1个Cursor；bootstrap、integration、audit、closure是串行门槛。
这表示最多四个同时运行的执行端，不是四个进程永久覆盖所有阶段。前轮全部完成并被ATO固定为产物，下一轮才能读取组合后的精确基线。

| bootstrap | codex | 无 | 冻结接口与依赖 |
| core | codex | bootstrap | 严格合同与兼容内核 |
| storage | codex | bootstrap | SQLite与PostgreSQL持久层 |
| platform | codex | bootstrap | 进程、沙箱与Git产物 |
| transport | cursor | bootstrap | CLI/REST/MCP入口 |
| runtime | codex | core, storage, platform, transport | 本地执行与应用用例 |
| distributed | codex | core, storage, platform, transport | 父子任务与分布式调度 |
| providers | codex | core, storage, platform, transport | Provider与独立验收 |
| presentation | cursor | core, storage, platform, transport | 统一状态与证据展示 |
| reliability | codex | runtime, distributed, providers, presentation | 运行可靠性与合同交接增强 |
| capabilities | codex | runtime, distributed, providers, presentation | 存储与集群证据完善 |
| observer | codex | runtime, distributed, providers, presentation | Observer、Watchdog与可靠通知 |
| surface | cursor | runtime, distributed, providers, presentation | 入口接线与操作文档 |
| integration | codex | reliability, capabilities, observer, surface | 跨模块集成与迁移交付 |
| audit | cursor | integration | Cursor独立静态审查 |
| closure | codex | audit | 修订审查发现与最终静态交付 |

## 文件所有权与接口规则

- bootstrap独占go.mod/go.sum、internal/ports与共享操作矩阵；选定模块路径和依赖版本后冻结。
- 同一并行波各lane只改自己的目录，单独写docs/go/reports/<child_key>.md。报告包括接口需求、实现证据、未运行用例和明确剩余项。
- transport/presentation由Cursor串行维护；runtime/application由Codex核心线维护；storage/parent/cluster由Codex数据线按阶段维护；platform/gitops、provider/verification、observer在不同阶段由第三Codex线维护。
- 全局接口或依赖变化由bootstrap或者后续integration/closure统一处理。并行worker只能提变更建议，禁止各自改ports、go.mod/go.sum或复制影子接口。
- 测试夹具分别置于testdata/compat/<lane>/；生产包内可补对应_test.go。不从另一worker正在修改的工作树取代码。
- 最后integration与closure可修所有新Go代码；原Python源码/现有测试/原发布配置仍受保护。审查audit只写报告。
- 不自动删除Python，不把Go合main，不动真实ATO数据库。任务工作树中的Go默认不接入正在运行的ATO。

## 实现约束

1. 阅读源码，不能将兼容方案当已经验证的事实。禁止生成空handler、成功stub或用文档代替核心实现。
2. Go读取现有schema与历史摘要，不启动时偷偷升级；Python canonical JSON、大整数/浮点/Unicode/null、legacy spec重放为硬约束。
3. durable run不继承HTTP/MCP请求context；observer_only，无任务/worker/reviewer/check总超时；短RPC/锁/清理仍有界。
4. 一次外部效果先持久intent；unknown不重发、不换ID逃逸、不自动释放远端容量；同task仅一个owner/epoch。
5. macOS/Linux PID出生身份、进程组锚点、只读审阅mutation tripwire、Git product/ref CAS保持。
6. CLI/MCP/API/Node同授权与错误，principal、repo/child/node绑定先核对再读写；尾网连通不等于授权。
7. 所有现有worker/reviewer按真实能力迁移；不得自动新加Claude审阅或用另一个provider替代指定Cursor。
8. 测试代码交付但不执行：禁止go test/build/vet/run、pytest/unittest、编译/冒烟/真实provider调用、协议行为脚本或委托其他agent运行。允许源码读取、依赖文档/版本查询、依赖下载、gofmt格式化、纯文件/差异检查。
9. 工程AGENTS默认测试要求被本次明确的“不运行测试”覆盖。不得因尚未测试或无.git写权限阻塞交付；由ATO宿主集成产物，不由worker自行提交。
10. Basic Memory由主控提供材料，worker不启动MCP/bm；不得创建额外worker，四线并发由父DAG统一限制。
11. 保留外部Git/provider/Node/沙箱工具的真实依赖。Go发行脚本写源码即可，不执行打包/安装/部署。

## 静态交付与后续行为验收

每个子任务检查：目标文件/用例/报告存在、改动只落在分配目录、git diff --check无诊断。最终额外核对共享矩阵、完整实现报告、Cursor审查及处理清单、每个lane产物，并检查原Python与发布文件未改。
这些检查只证明交付范围，无法证明编译正确或运行行为正确。缺陷和未实现核心必须如实blocked或needs_input，不把全量工程缩成样例。

未来经用户通知后，执行原Go方案C01–C18的差分、故障、平台、provider与回滚验证；先隔离环境，再授权实机。不得在本次任务里提前执行。部署门槛不因父任务显示completed而自动满足。

## 调度运行环境

本机默认ATO可编辑安装已随main变为2.4.0，原任务库仍是schema5，现场出现LOCAL_SCHEMA_MISMATCH。新任务采用独立ATO_HOME与固定v2.4.0源码快照，使用原生ATO CLI/父子调度器和Observer，不迁移原库、不停止旧任务、不自制替代调度器。
任务根目录为 /Volumes/data/.codex/tasks/ato-go-unified-20261129/；实际父子ID、有效ATO_HOME、固定运行路径与查询命令在派发后写入该目录dispatch.json/README.md。此目录不进入Git。
