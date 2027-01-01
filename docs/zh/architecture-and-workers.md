# ATO 系统架构与父子任务执行图

主控 Agent 或用户提交目标、子任务依赖和验收条件。ATO 根据这些条件调度执行，Worker 在独立工作树里修改代码，执行宿主检查候选产物。父任务和最终验收任务都不会启动写代码的 Worker。

## 系统架构

下图按职责划分，箭头表示运行中的请求、产物或回执。单机模式下，调度和执行可以在同一台机器上完成。

```mermaid
flowchart TB
    client["用户或主控 Agent"] --> entry["CLI · REST · MCP"]
    entry -->|"提交或控制"| route["校验权限与任务来源"]
    subgraph core["ATO 核心"]
        task["任务与契约<br/>目标、权限、验收条件"]
        parent["父任务引擎<br/>依赖、并发、产物版本"]
        run["运行时<br/>派发、检查、审阅、结算"]
        task -->|"父任务"| parent
        task -->|"独立任务"| run
        parent -->|"就绪的子任务或最终验收"| run
    end
    route --> task
    optional["可选控制面<br/>工作台、项目协作、通知"] -.->|"按权限查询或发起操作"| task
    parent <-->|"调度检查点"| db[("父任务状态库")]
    run <-->|"执行记录与证据"| journal[("宿主本地存储")]
    run -->|"隔离工作树"| worker["Worker<br/>实现与自测"]
    worker -->|"候选产物"| verify["宿主独立检查<br/>按配置进行只读审阅或人工验收"]
    run -->|"仅验收集成产物"| verify
    verify -->|"绑定本次运行与产物的回执"| run
    run -->|"成员结果"| parent
    classDef control fill:#e7f0ff,stroke:#4977b7,color:#142f54
    classDef execution fill:#dff5ed,stroke:#27826d,color:#134c3d
    classDef support fill:#f3f0ff,stroke:#8a77ba,color:#493777
    class task,parent,run control
    class worker,verify execution
    class db,journal,optional support
```

| 部署方式 | 谁调度 | 谁保存状态 |
| --- | --- | --- |
| 本机 | 本机驱动推进父任务 | 本机 SQLite 保存任务与运行记录 |
| 单控制主机管理远程节点 | 集群调度器领取父任务，通过节点接口派发 | 控制端可用独立 SQLite 保存调度检查点。节点保留各自的工作树、日志和执行证据 |
| 多控制主机 | 多个调度器按租约协调 | PostgreSQL 共享控制端状态。执行证据仍由各节点保管 |

工作台从授权的任务来源读取进度。控制操作会回到管理该任务的服务。查看[应用边界](../architecture-boundaries.md)、[统一任务来源](../unified-sources.md)和 [SQLite 控制端](../sqlite-controller.md)。

## 主控、父任务和 Worker 如何协作

下图使用仓库里的[本机示例](../../examples/parent-task.json)。每个蓝色节点代表一个子任务及其 Worker，各自使用独立工作树，产物需通过该子任务的宿主检查。虚线表示调度，实线表示提交、产物交接和验收。

```mermaid
flowchart TB
    lead["主控 Agent 或用户"] -->|"提交一次"| parent["ATO 父任务<br/>最多同时执行 3 个子任务"]
    parent -.-> a["alpha · Worker<br/>定义 alpha.txt"]
    parent -.-> b["beta · Worker<br/>生成 beta.txt"]
    parent -.-> c["gamma · Worker<br/>生成 gamma.txt"]
    parent -.-> j["join · Worker<br/>根据 alpha.txt 生成 README.md"]
    a -->|"通过后交接固定版本"| j
    a --> merge["集成全部 4 份产物"]
    b --> merge
    c --> merge
    j --> merge
    merge --> final["最终验收 __final__<br/>宿主核对文件内容与 README.md"]
    final -->|"命令检查通过"| human["人工核对本次集成提交"]
    human -->|"确认通过"| done["父任务完成"]
    classDef child fill:#e7f0ff,stroke:#4977b7,color:#142f54
    classDef product fill:#dff5ed,stroke:#27826d,color:#134c3d
    class a,b,c,j child
    class merge,final,done product
```

- **何时启动**由 `depends_on` 和可用执行名额决定。`alpha` 通过后，`join` 可以在 `beta` 和 `gamma` 仍运行时启动。调度器把已核实的上游产物交给下游，两个 Worker 无需共享可写目录。
- **交接什么**可以通过 `deliverables` 和 `consumes` 进一步声明。这个示例只声明了任务依赖。文件内容由各自的验收命令核对。
- **何时完成**取决于全部子任务和独立的最终验收。这里的人工确认来自示例中的 `manual` 条件。若集成冲突，任务先在 `integration_conflict` 暂停。
- **返工影响谁**取决于依赖方向。显式重建 `alpha` 会影响 `join` 和最终验收。独立的 `beta`、`gamma` 无须因此重跑。若只是临时读不到已保留的产物，先查看复核状态，避免把一次读取超时当成产物变更。

用 `ato status PARENT_ID --overview` 查看父任务检查点和成员关系。用 `ato status CHILD_ID` 核对具体运行、宿主检查和审阅结果。集群任务使用相应的 `ato cluster status` 入口。详见[父子任务合同](../parent-child-tasks.md)和[父任务进度与验收依据](go/parent-progress-and-validation.md)。
