# Go ATO operator guide (surface build)

This tree wires CLI, REST, MCP, and execution-node HTTP to the same `gateway.Gateway` and `presentation.Projector`. There is **no global task/worker timeout** on durable runs (`observer_only`); short RPC and transport paths remain bounded.

## Local standalone

1. Set `ATO_HOME` to the root containing `v2/ato.db`, or `tasks.db` for a classic Go layout. Set `CODEX_HOME` to the selected provider state.
2. Bind an optional repository alias with `ATO_REPO_ROOT`, `ATO_REPO_ALIAS` and `ATO_REPO_KEY`.
3. Use `ato project validate --repo /absolute/repo --spec ./parent.json` to preview a local parent. Submit it with `ato run --repo /absolute/repo --spec ./parent.json --request-id KEY`. A configured alias uses `--repo @alias`. Replay the same key with the same arguments and use `ato status --task-id ID` to follow the retained task.
4. Status responses include `progress` (UP-01), `criterion_evidence` / `verification_plan` (UP-07A shadow), and node capability fields when bound (UP-08A).

## Network REST and MCP

1. Author a server config JSON (see `testdata/compat/transport/server.example.json`).
2. `ato serve --config <file>` exposes `/api/v1/*`, `/health`, `/mcp`, and optional `/node/v2/rpc` when a node is bound.
3. Mutations require `Idempotency-Key` (REST) or `request_id` (MCP/CLI network callers). CLI `@local` may omit keys; the journal replays prior receipts.

## Cluster controller

1. Configure the cluster ID, PostgreSQL DSN environment alias, principals, grants and nodes in the controller config. `ato cluster serve --config <file>` mounts the cluster gateway. `ato cluster scheduler --config <file>` drives the configured standalone and parent authorities.
2. Cluster Recheck, Cleanup, Ask, and SetReviewer are rejected. The typed command interface returns `TASK_CONTROL_UNSUPPORTED`. The cluster CLI has no dispatch for these operations and returns `NOT_FOUND` if a valid call reaches the gateway. REST and MCP expose no routes or tools for them. Use the local commands for tasks under local authority. A node replica must stay under its controller authority.
3. Before a protocol transition, see the [release and rollback guide](go-release.md).

## Execution node

`ato node serve --config <file>` mounts typed `POST /node/v2/rpc`. The file names the node, cluster, PostgreSQL DSN and controller token environment aliases, capacity, and repository grants. Upgrade the Go controller and every execution node in the same maintenance window. Pause intake, drain or reconcile in-flight work, upgrade all roles, then verify a fresh v2 heartbeat for every pinned node instance before resuming scheduling. The execution listener serves Node v2 only. Keep historical task and node journal state through the cutover. [Upgrade steps](go-release.md)

## Human, recover, and unknown

| Situation | Operator action | Notes |
| --- | --- | --- |
| `waiting_human` / inbox | `ato answer`, `ato accept` | Human scope; does not auto-resume without explicit follow-up. |
| `unknown` execution | `ato recover --recovery-token … --evidence-sha256 …` | Records reconciliation; does **not** re-dispatch or change IDs. |
| Parent blocked before a local run exists | Inspect `ato status <parent-id>` and `ato inbox --task-id <parent-id>` on the owning authority. For a cluster parent, use the corresponding `ato cluster status` and `ato cluster inbox` with the controller config. | The owning parent stores the exception delivery intent with its checkpoint and exposes its state in `parent_exception_delivery`. A verified Codex submission origin can receive it through the local Observer or the designated cluster controller. Keep unknown attempts tied to their original ID. |
| Dependency wait | Inspect `progress.blocked_by` | UP-01 explanation only; does not bypass DAG. |
| STOP | `ato stop <task-id>` | Durable request; observer_only shutdown has no hard wall-clock. |

## MCP example (stdio)

```bash
export ATO_HOME=/path/to/state
ato mcp --stdio --config ./server.json
```

Each principal in the config receives a fixed MCP identity; sessions cannot swap principals mid-stream.

For cluster parents, enable the queue on the designated controller with
`ato cluster scheduler --config <file> --parent-notifications`. That host
uses its own `codex_queue_bin`, notification settings and Codex session index.
The authority admits one controller Observer for the database and retains
pending intents across exit. Eligibility uses the recorded Codex origin,
current parent owner and grants, control epoch, generation and STOP state.
An ambiguous handoff stays `unknown` and remains visible in the parent status.
