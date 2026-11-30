# Go C01–C18 跨层场景源码交付

本轮新增 `internal/integrationtests` 独立测试包，共 26 个测试函数。场景索引列出每项新增测试文件和符号、跨层路径、故障、断言及覆盖边界，并保留原组件用例引用。全部标记为 `not_run`。[场景索引](../../../testdata/compat/integration/scenarios.json)

| 场景 | 新增交付 |
| --- | --- |
| C01–C04 | 合成 Git 探针与历史 golden 接入 SQLite、合同回放及 REST 验证。CLI、REST 和 v1 Node 核对任务、仓库及节点选择。跨任务穿插写入 205 个事件，校验 trace 和历史父成员翻页及撤权。REST 在提交或追加输入已落盘后丢弃响应，断言原 run、原 revision 与异内容冲突。 |
| C05–C08 | Launcher 在 spawn 前失败，恢复分别观察未知 launch 和已申领 owner。HTTP 提交被取消及 Observer 停止后，原 run 仍可查询。STOP 遇到进程检查权限错误时保留阻塞，拒绝异 run 的清理确认与迟到 progress。原生输入核对错 turn、错 epoch、丢失及重复 ACK，检查 ACK 后覆盖仍未产生。 |
| C09–C11 | 五类通知分别注入 claim、begin、send 响应和 finish 故障，并保留成功对照。使用真实 SQLite outbox 与合成队列协议输出，重开数据库核对 unknown 不入待发列表。人机问答验证事务回滚与 answer 先于 begin，父完成通知验证 STOP 后拒绝旧见证。通过 CLI 验证 schema 5 写入、drain、升级、降级和迟到 writer，核对 sent、unknown 与隔离的 pending。 |
| C12–C14 | 独立 host check 使用冻结 argv，产物漂移后保留命令结果并取消产物绑定，STOP 拒绝迟到检查。隔离 Git 检查 binary、symlink、Gitlink、模式、CAS 和 ref 对账。父 scheduler 在集成节点断开时保留容量，final 继续等待，STOP 围住旧控制 epoch 和旧 checkpoint。重建保留成员 ID 与上一代 run，拒绝旧 generation 控制。REST 校验真实父成员选择及越界选择。 |
| C15–C18 | 两个 scheduler 使用真实 RPC client 和进程内传输，模拟竞争 lease 与丢失响应。可选 socket-only PostgreSQL 用例使用真实 authority 检查未知命令占用容量。REST/MCP 检查 Host、Origin、Bearer 和 principal 绑定，typed Node 检查角色凭据、协议及实例。Provider 使用脚本化 exec 检查 MCP 排除、显式网络禁用、凭据别名和 EAGAIN。CLI 检查 version 路径、初始化部分提交重试及报告版本和历史 run owner 的区分。 |

## 隔离设计

默认用例只在临时 HOME、ATO_HOME 和 CODEX_HOME 下持有合成数据。SQLite 文件、历史行、进程身份、队列回执和认证令牌由测试构造。HTTP handler 通过 recorder 调用，集群 RPC client 使用自定义 RoundTripper，两个路径均无需监听网络。Observer 在测试内启动并停止其循环，队列使用合成执行结果。

- `ATO_INTEGRATION_GIT=1` 显式启用临时本地 Git 进程。所有 Git 对象、工作树和 ref 在测试目录中生成。
- `ATO_INTEGRATION_POSTGRES=1` 显式启用测试创建的 PostgreSQL 实例。只接受由用例生成的私有 Unix socket，启动时禁用 TCP。清理由测试负责。
- 真实 PID/PGID 复用与组退出、独立控制器进程退出和长 quiet、native App Server/ACPX、沙箱强制执行和 guest、原版本数据库快照及发行二进制切换仍需另行授权。索引逐项区分合成断言和这些平台边界。

## 主集成接线

- v1 standalone 使用真实 Python v1 envelope 形状，已有节点 validate 正向和仓库、节点负向断言。主集成补齐后，将 `node-v1-workflow-query.json` 交给 opt-in `/node/v1/rpc`，以 Python `workflow_query` 形状断言 `workflow_id` 与 `name` 只解析到冻结成员，校验返回 run 及错误码，增加错成员、错节点负控。当前 `internal/transport/node.(*Handler).dispatch` 缺少 `workflow_query` 分支。夹具字段来自 Python 节点业务入口。[Python workflow 节点实现](../../../ato/cluster/workflow_node.py)
- v1 workflow 效果用例须由主集成接通 `workflow_submit`、`workflow_resume` 的旧 `owner_id`、`fence`、`control_epoch` 与 PG 节点权威。接通后在原 v1 handler 前注入响应丢失，断言同一命令只保留一份 launch journal，旧 fence 不能获取第二次执行。当前 typed v2 调度断言已独立覆盖未知命令只对账。Python→Go 及 Go→Python 的 workflow 混部组合仍待验证。
- 完整 panel 与跨代重建、实际 worker settle 和 publication 崩溃矩阵的现有组件覆盖保留在索引中。新增用例分别验证真实 SQLite 的检查与控制围栏、父 checkpoint 以及本地 Git ref；相关端到端边界逐项见索引。

本轮仅交付源码、静态夹具和覆盖登记。没有运行、编译测试，未构建、安装或部署，也未执行任何实际 provider、发行脚本或数据库操作。静态检查无法确认运行结果。
