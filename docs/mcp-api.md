# Deploying the REST and MCP entrypoints

Install the Go CLI from the checkout with `sh ./install.sh`. Configure the service account, its state directory, authorized repositories and principal tokens. Use a persistent local filesystem for SQLite. [Example server configuration](server-config.example.json)

- Start the authenticated REST and MCP listener with `ato serve --config /absolute/path/server.json`. Its default address is `127.0.0.1:8787`. REST uses `/api/v1` and MCP uses `/mcp`.
- For a local stdio client, use `ato mcp --stdio --config /absolute/path/server-stdio.json`. The config selects the principal, and the client forwards the corresponding token. [Controller templates and setup](mcp-controller.md)
- For cluster controllers and execution nodes, follow the [Go operator guide](go/operator/README.md). For ordinary task submission, see the [workspace and artifacts guide](zh/go/task-workspaces.md).

## One deployment across clients

On a newly enrolled desktop the listener uses the same controller as the CLI.
The same read grants govern `GET /api/v1/tasks`, `GET /api/v1/tasks/{task_id}`,
`ato_list`, `ato_status` and `ato_execution_board`. Follow the opaque cursor
with the original principal and filters. A withdrawn grant invalidates
access to affected rows, counts and evidence. A failed live observation can
leave a controller snapshot. Check its origin and freshness before acting.

For a write, supply the registered repository alias. A listener with a
trusted in-process local node can resolve an omitted standalone placement.
Set `node` explicitly on a separate controller. Use a bare task ID on later
operations and bind an answer or acceptance to its current occurrence.
[Enrollment and storage](sqlite-controller.md) · [Historical selectors](unified-sources.md)

## Idempotency and recovery

Send a stable `Idempotency-Key` with a REST mutation or a `request_id` with an MCP mutation. Retry the same intent using its original key. Inspect the task status and receipts on the authority that received the request before resolving an unknown outcome. [Go operator guide](go/operator/README.md#human-recover-and-unknown)

The [archived Python deployment guide](https://github.com/Aias00/agent-task-orchestrator/blob/c8b8c4c5e2598169ad2c2737d52e8fa53049b1c2/docs/mcp-api.md) documents the former service.
