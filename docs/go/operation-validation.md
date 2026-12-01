# ATO 操作矩阵复验

[操作矩阵](operation-matrix.json)的 126 行使用冻结的操作名索引。每行的 `validation.cases` 列出精确测试选择器和该测试支持的断言，`results` 记录每个选择器的执行结果，`command` 给出该行的复跑入口。现有 Python 参考实现和 Go 待验实现来自同一工作树，初次采证以 `c3bdc04` 为基线。原矩阵仍保留最初的 Python 契约和实施计划来源。

```sh
python3.12 scripts/run_operation_matrix.py --preflight --postgres-bin "$ATO_TEST_PG_BIN"
python3.12 scripts/run_operation_matrix.py --only runtime_drain --only receipt_ack --plan
python3.12 scripts/run_operation_matrix.py --only runtime_drain --only receipt_ack --log /tmp/ato-matrix-local.log
python3.12 scripts/run_operation_matrix.py --only cli.cluster.configure --postgres-bin "$ATO_TEST_PG_BIN"
python3.12 scripts/run_operation_matrix.py --postgres-bin "$ATO_TEST_PG_BIN" --log /tmp/ato-matrix.log > /tmp/ato-matrix.json
```

省略 `--only` 会复跑全部行。重复选择器执行一次，精确到 Go 子测试或 Python unittest 方法。Go 关闭结果缓存和在线依赖解析，使用 PATH 中的 Go 和已准备好的可写 `GOCACHE`、`GOMODCACHE`、`GOTMPDIR`。Python SDK 用例需要同一 Python 环境具备项目的可选依赖 `.[server]` 或 `.[cluster]`。有 PG 选择器的行应将 `command` 中的占位参数换成已有 PG 工具目录。

运行器为测试提供临时 `HOME`、`ATO_HOME` 和 `CODEX_HOME`，从指定的可执行文件启动仅监听 Unix 套接字的 PostgreSQL。Go v2 node 测试通过内存 HTTP 验证当前协议、身份、参数拒绝以及 health 成功路径。公开行为对照通过 Python service 及其 HTTP 错误映射、Go 内存 REST 比较响应字段和持久化结果。独立 Go CLI stdio 用例使用临时 Git 和 SQLite。存量 Python journal 的历史读取保留在矩阵中。

- `checked` 表示该行写明的断言全部通过，范围以相应夹具为准。
- `partial` 表示已有通过的断言，剩余场景在 `pending`，未执行的用例标有前置条件。
- `divergent` 表示对应选择器执行后确认了 `differences` 所列的公开差异。
- `blocked` 表示本轮没有可计入的通过结果。Unix 套接字权限受限或缺少 Python SDK 时，从具备这些前置条件的宿主运行该行命令。
- `failed` 表示断言失败或缺失精确的用例结果，运行器返回非零。详细命令、输出和失败位置写入 `--log`。

确认环境和报告后，用 `--record <基线>` 写入选中行的结果。对仍需新增的用例，按 `pending` 中的场景补上断言和选择器，再运行该行。真实主机、用户会话、provider、guest 或登录恢复验收使用用户选择的运行环境。
