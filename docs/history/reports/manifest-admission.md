# 子任务依赖 manifest 准入修复

2026-11-29，基线 b3617322221cdbd122179e5f055842698002c9e7。主控针对 reliability 的跨目录阻塞补充源码；本补丁尚未导入总任务的最终集成，不代表行为验收。

## 已改源码

- parent.LocalBackend.prepare 重新解析规范化 manifest，核对 digest、base 和 input_tree。首次使用 CreateChildTask，任务行与完整 dependency_manifest 事件在同一 SQLite 事务提交；后续 generation 的替换、旧 question 处理、task_generation 和完整 manifest 也使用同一事务。
- 事件包含完整规范化 authority manifest、task/parent/child、generation、spec digest、冻结 base、integrated base、input tree、manifest digest、仓库及工作树绑定。final 保留原冻结 base 与集成 base 的区别。
- 同 generation 重入只核对已有事件，匹配零条、多条或内容不同都拒绝；缺失的历史不补造。现有普通 CreateTask 的行为保持，launch 仍须通过原 parent STOP/epoch/placement 围栏。事件是准入来源证据，不是授权替代物。
- 新增接口限于 parent.ChildStore 与 SQLite 实现，不改 shared ports。cluster 嵌入 ChildStore 的实际 SQLite 装配需由 integration 再核对。

## 必须完成的后续接线

1. reliability 在其允许目录内按 task/parent/generation/spec/base 过滤 dependency_manifest，并重算嵌套 manifest digest，不能把最新历史事件无条件作为当前证据。旧 task_generation 的摘要只作历史引用，不提升为完整 manifest 证明。首轮不适用 handoff 的既有规则不得误称缺失证明已获验证；当前依赖记录仍须可由授权 evidence/event 入口读取。
2. integration 实际导入本提交涉及的 parent/storage 文件及本报告，适配同波各 lane 改动，将 runtime.ReadExecutionEvidence 接入授权 status/event。不能只在报告里宣称已接入；缺失仍是总任务未完成项。
3. audit 检查上述调用与原子性、当前代次绑定、历史 unknown、final 基线差异和 cluster 装配。若 Go 历史数据不含该记录，保留 unknown/拒绝，不自动回填；显式迁移/对账需后续单独设计。

## 检查边界

已做 gofmt 和 git diff --check、人工阅读调用链。新增未执行测试源码覆盖事务回滚、重复只读核对、错摘要/代次拒绝、历史不补造、代次替换保留历史。没有运行测试、编译、构建、vet、go run、真实 provider 或行为脚本；没有修改正在使用的 Python ATO、数据库、服务或 main。
