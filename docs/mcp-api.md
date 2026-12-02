# Deploying the REST and MCP entrypoints

Install the Go CLI from the checkout with `sh ./install.sh`. Configure the service account, its state directory, authorized repositories and principal tokens. Use a persistent local filesystem for SQLite. [Example server configuration](server-config.example.json)

- Start the authenticated REST and MCP listener with `ato serve --config /absolute/path/server.json`. Its default address is `127.0.0.1:8787`. REST uses `/api/v1` and MCP uses `/mcp`.
- For a local stdio client, use `ato mcp --stdio --config /absolute/path/server-stdio.json`. The config selects the principal, and the client forwards the corresponding token. [Controller templates and setup](../skills/ato/references/setup.md)
- For cluster controllers and execution nodes, follow the [Go operator guide](go/operator/README.md). For ordinary task submission, see the [workspace and artifacts guide](go/task-workspaces.md).

## Idempotency and recovery

Send a stable `Idempotency-Key` with a REST mutation or a `request_id` with an MCP mutation. Retry the same intent using its original key. Inspect the task status and receipts on the authority that received the request before resolving an unknown outcome. [Go operator guide](go/operator/README.md#human-recover-and-unknown)

The [archived Python deployment guide](https://github.com/Aias00/agent-task-orchestrator/blob/c8b8c4c5e2598169ad2c2737d52e8fa53049b1c2/docs/mcp-api.md) documents the former service.
