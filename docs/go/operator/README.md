# Go ATO operator guide (surface build)

This tree wires CLI, REST, MCP, and execution-node HTTP to the same `gateway.Gateway` and `presentation.Projector`. There is **no global task/worker timeout** on durable runs (`observer_only`); short RPC and transport paths remain bounded.

## Local standalone

1. Set `ATO_HOME` to the state directory containing `tasks.db` (same layout as Python v2.4.0).
2. Optional repository binding: `ATO_REPO_ROOT`, `ATO_REPO_ALIAS`, `ATO_REPO_KEY`.
3. Run operations against JSON stdout, e.g. `ato status --task-id <id>`, `ato list`, `ato run --repo <alias> --spec @spec.json`.
4. Status responses include `progress` (UP-01), `criterion_evidence` / `verification_plan` (UP-07A shadow), and node capability fields when bound (UP-08A).

## Network REST and MCP

1. Author a server config JSON (see `testdata/compat/transport/server.example.json`).
2. `ato serve --config <file>` exposes `/api/v1/*`, `/health`, `/mcp`, and optional `/node/v2/rpc` when a node is bound.
3. Mutations require `Idempotency-Key` (REST) or `request_id` (MCP/CLI network callers). CLI `@local` may omit keys; the journal replays prior receipts.

## Cluster controller

1. Requires PostgreSQL authority (`ATO_PG_DSN`) and frozen grants; not fully wired in this delivery without integration helpers.
2. `ato cluster serve --config <file>` reuses the REST stack with cluster principals (`authority: cluster` in config).
3. List/status against cluster tasks use `cluster.Service` after integration supplies `NewController` and scheduler drivers.

## Execution node

1. Go nodes speak **`POST /node/v2/rpc`** (typed fences, instance id). Python **`/node/v1/rpc`** is not wire-compatible.
2. `ato node serve --controller-token <bearer>` mounts the v2 handler when `cluster.BindNode` succeeded.
3. Until bundle storage, PG mirror, and parent node authorities are composed, node serve returns `CLUSTER_TASK_CONFIG_REQUIRED`.

## Human, recover, and unknown

| Situation | Operator action | Notes |
| --- | --- | --- |
| `waiting_human` / inbox | `ato answer`, `ato accept` | Human scope; does not auto-resume without explicit follow-up. |
| `unknown` execution | `ato recover --recovery-token … --evidence-sha256 …` | Records reconciliation; does **not** re-dispatch or change IDs. |
| Dependency wait | Inspect `progress.blocked_by` | UP-01 explanation only; does not bypass DAG. |
| STOP | `ato stop <task-id>` | Durable request; observer_only shutdown has no hard wall-clock. |

## MCP example (stdio)

```bash
export ATO_HOME=/path/to/state
ato mcp --stdio --config ./server.json
```

Each principal in the config receives a fixed MCP identity; sessions cannot swap principals mid-stream.