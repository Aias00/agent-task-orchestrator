# 分布式主控与多 worker 合并验证

**Historical record.** The separate workflow commands, routes, tools and IDs shown here have been retired. Use the [current parent task contract](../../parent-child-tasks.md). Results below apply to the revisions recorded here.

后续实现：跨设备 workflow 已另行补充代码与隔离测试源码，见 [实现交付报告](cross-device-workflow-implementation.md)。该后续改造尚未运行测试；本文既有验证结果不覆盖它。

2026-11-28，用户授权「合并到 main 然后一起测试」后，将分布式实现 `88f727b` 和本机多 worker 实现 `c79db35` 合并到 main，合并提交 `3f71815`。原任务的冻结验收记录未改写，本记录是后续独立验证。

## 结果

| 范围 | 执行结果 |
| --- | --- |
| 核心、单机 workflow、服务与官方 MCP SDK：`scripts/run_tests.py --server` | 225 项通过，0 失败、0 跳过；包含 209 项核心与 16 项服务测试 |
| 独立临时 PostgreSQL：`scripts/run_cluster_tests.py` | 27 项通过，0 失败、0 跳过 |
| 实际 loopback HTTP 和独立 stdio CLI：`scripts/check_server_transport.py` | 通过；2 次合成派发，0 次真实 provider 调用，监听器和 stdio 子进程已关闭 |

合计 252 项测试通过。环境为 macOS arm64、Python 3.12.15、PostgreSQL 17.6、psycopg 3.3.9、MCP 2.3.0、Starlette 0.52.1、httpx2 2.16.2。

测试使用临时 ATO_HOME/CODEX_HOME、合成仓库和 provider。PostgreSQL 来自官方源码及 SHA-256 校验，在独立工具目录构建，测试实例仅监听私有 Unix socket，完成后停止并删除临时数据；未连接生产数据库。系统盘容量紧张，因此依赖、临时数据及完整运行日志位于独立外置卷目录。

## 合并修正及首次失败

- 打包清单同时包含 `ato.cluster` 和 `ato.workflows`。
- 集群从共享操作注册表继承时，排除尚未实现的 workflow 操作；HTTP 路由和 MCP 指引以实际服务能力为准。新增回归覆盖 OpenAPI/MCP 不宣称此能力、直接调用拒绝且没有本机派发。
- 首轮 209 项核心测试有 1 项失败：测试临时根目录位于 `.codex` 下，绝对路径被已有 Pi 保护规则拒绝。改用普通私有目录后，在完整 225 项套件中通过；未放宽路径保护。
- 首轮 27 项集群测试在初始化后均遇到 schema 身份比较失败：`initdb --no-locale` 未指定编码，使用 SQL_ASCII。测试初始化改为显式 UTF-8 后，27 项全部通过；同时让测试脚本尊重 TMPDIR。
- 首轮实际 stdio 检查的旧工具清单未包含新增的三个只读 workflow 工具；更新精确清单后复验通过，保持只读权限断言。

## 覆盖与边界

覆盖本机 DAG 并行、依赖产物、集成冲突、停止/恢复、人工验收、接口授权；集群覆盖真实 PostgreSQL 事务与双主控竞争、旧 epoch 拒绝、派发回执丢失、STOP 竞态、节点/仓库权限、共享请求幂等、产物导入及官方 MCP SDK。

两项能力可以在同一代码版本中独立使用，**跨设备多 worker workflow 后端尚未接入**。本机 workflow 仍使用 SQLite/flock；集群节点仍以整任务为执行单位。未将本机编排库放到网络共享目录，也未以接口合并冒充跨设备编排实现。

节点调度测试使用进程内合成 transport/provider，控制端 REST/MCP 使用真实 SDK 与 ASGI；额外传输脚本使用实际 loopback/stdio。未执行真实模型、多台物理设备、TLS 部署、断电恢复或 PostgreSQL HA 资格验证，不能把本次通过范围扩大为生产部署验收。

本轮只合并本地 main 并验证，未推送、升级运行服务或发布新版本。
