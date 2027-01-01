# Go ATO operator guide (surface build)

This tree wires CLI, REST, MCP, and execution-node HTTP to the same `gateway.Gateway` and `presentation.Projector`. There is **no global task/worker timeout** on durable runs (`observer_only`); short RPC and transport paths remain bounded.

## One task authority per deployment

Run a new desktop task with `ato run --repo . --spec task.json`. The first
run opens an embedded SQLite controller and binds the host as `local`.
Check `ato nodes`, `ato list`, `ato status TASK_ID` and `ato inbox --aggregate`.
For a loopback or remote peer, enroll its identity on that controller,
authorize the repository and principal, and check the heartbeat.
Use `ato run --node east --repo @demo --spec task.json`. Keep the same
listener, policy and controller data when restarting. [Enrollment](../../sqlite-controller.md#enroll-execution-nodes-on-this-desktop)

## Local standalone

1. Set `ATO_HOME` to the root containing `v2/ato.db`, or `tasks.db` for a classic Go layout. Set `CODEX_HOME` to the selected provider state.
2. Bind an optional repository alias with `ATO_REPO_ROOT`, `ATO_REPO_ALIAS` and `ATO_REPO_KEY`.
3. Preview a local parent with `ato project validate --repo /absolute/repo --spec ./parent.json`. Submit with `ato run --repo /absolute/repo --spec ./parent.json --request-id KEY`. Use `--repo @alias` with a configured alias. Replay the same key with the same arguments, then use `ato status --task-id ID` to follow the parent.
4. Status responses include `progress` (UP-01), `criterion_evidence` / `verification_plan` (UP-07A shadow), and node capability fields when bound (UP-08A).

For per-instance checkout placement and same-filesystem archive and restore, see [local worktree storage](worktree-archive.md#configure-storage-for-new-local-worktrees).

For ingress references, task and run history, and remote node evidence, see the [lifecycle trace queries](lifecycle-trace.md).

## Network REST and MCP

1. Author a server config JSON (see `testdata/compat/transport/server.example.json`).
2. `ato serve --config <file>` exposes `/api/v1/*`, `/health`, `/mcp`, and optional `/node/v2/rpc` when a node is bound.
3. Mutations require `Idempotency-Key` (REST) or `request_id` (MCP/CLI network callers). CLI `@local` may omit keys; the journal replays prior receipts.

Ordinary standalone tasks use a private workspace. A standalone service can omit
repository configuration for principals with `task_workspaces` or delegated
workspace access. [Ordinary tasks and task artifacts](../../zh/go/task-workspaces.md)

## Cluster controller

A single controller host can keep SQLite while serving several nodes.
For a separately managed control host choose one absolute `sqlite_path` or
a PostgreSQL `dsn_env` at initialization. Multiple control hosts require
the same PostgreSQL database, deployment ID and policy. Node SQLite files
hold the effect journal and run evidence. If the authority becomes
unavailable, restore that binding and reconcile existing commands and
runs before permitting a retry. Each task's worker, host checks, and reviewers execute on one node. Controllers do not need Tailscale or a local repository mount.

Use the ordinary commands with the deployment's `--config FILE` for a
separately configured controller, for example
`ato run --node east --repo @demo --spec task.json --config controller.json`
and `ato status TASK_ID --config controller.json`. Keep network paths scoped
to repository aliases and explicit sites.

Administrative launchers and compatibility verbs include `ato cluster init`, `ato cluster serve`, `ato cluster mcp`, `ato cluster scheduler`, and `ato node serve`. `ato cluster submit --node NODE --repo ALIAS --spec FILE --request-id KEY --config FILE` requires a full fixed base commit. PostgreSQL schema migrations from v5 through v8 require an explicit drain and quiescence before DDL. Default loopback ports are in [colocated HTTP](../../colocated-http.md). Deployment templates are in [examples/cluster](../../../examples/cluster/README.md).

1. Configure the cluster ID, PostgreSQL DSN environment alias, principals, grants and nodes in the controller config. `ato cluster serve --config <file>` mounts the cluster gateway. `ato cluster scheduler --config <file>` drives the configured standalone and parent authorities.
2. Submit Recheck, Cleanup, Ask, and SetReviewer through the controller for cluster tasks. The controller checks the caller's grant and queues the command for the pinned node. [Cluster maintenance](../../zh/go/delivery.md#集群维护入口)
3. Before a protocol transition, see the [release and rollback guide](../../zh/go/operator/go-release.md).

### Upgrade an existing installation

Record the current binary, policy, node bindings, paths, issued commands,
open decisions and run evidence. Rehearse on offline copies. Keep a
consistent backup of the control database, execution journals and worktrees.
Use the [migration report and rollback gate](../../zh/single-control-migration.md)
before redirecting the existing listener. Drain and fence every old writer.
For PostgreSQL, check the effective database in the service environment of
each controller, scheduler, direct execution node and other database client.
Change each `dsn_env` binding together while stopped. Proxy nodes can retain
their `controller_url` when every backend at that origin moves together.
Keep admissions closed until the candidate receives fresh heartbeats for
the original instances and the source shows no writes. Heartbeats alone
can change the rollback digest. Reconcile any change before restoring an
earlier state. On authorized rollback, repeat the endpoint inventory in
reverse and verify heartbeats on the original database before admitting work.
Preserve the original IDs, credentials, links, endpoint and policy across
a restart. [Verification matrix](../../zh/single-control-verification.md)

## Execution node

For a fresh execution root, follow the [one-time initialization and service
environment steps](../../node-authority-proxy.md#initialize-a-new-execution-root).
Keep the same instance and journal on subsequent restarts. Each node uses
either its own `dsn_env` for direct PostgreSQL access or `controller_url` for
the authority proxy.

`ato node serve --config <file>` mounts typed `POST /node/v2/rpc`. The file specifies the node, cluster, authority connection, token environment variable, capacity and repository grants. Upgrade the Go controller and every execution node in the same maintenance window. Pause intake, drain or reconcile in-flight work, upgrade all roles, then verify a fresh v2 heartbeat for every pinned node instance before resuming scheduling. The execution listener serves Node v2 only. Keep historical task and node journal state through the cutover. [Upgrade steps](../../zh/go/operator/go-release.md)

For an existing macOS user LaunchAgent that runs `exec-env CONFIG ATO node serve …`, pause dispatch and resolve in-flight work before upgrading. Keep the node running and use the service account with matching `HOME`, `ATO_HOME`, and `CODEX_HOME`. Verify that the running node uses the current wrapper configuration's `HOME` and `CODEX_HOME`. If either path is uncertain or the loaded job's `WorkingDirectory` differs from the plist, reload the intended definition and check node readiness first. Then pass `--launch-agent "$NODE_PLIST" --env-wrapper "$EXEC_ENV" --confirm-wrapper-homes`. The installer checks the live executable and state directory, updates the ATO argument, then verifies the relaunched process and listener. The wrapper continues to provide credentials and the node keeps its local admission state. [Installer requirements](../../../packaging/go/README.md#通过环境包装器启动的-macos-节点)

## Human, recover, and unknown

| Situation | Operator action | Notes |
| --- | --- | --- |
| `waiting_human` / inbox | `ato answer`, `ato accept` | Human scope; does not auto-resume without explicit follow-up. |
| `unknown` execution | `ato recover --recovery-token … --evidence-sha256 …` | Records reconciliation; does **not** re-dispatch or change IDs. |
| Parent exception | Inspect `ato status <parent-id>` and `ato inbox --task-id <parent-id>` on the owning authority. For a cluster parent, use the corresponding `ato cluster status` and `ato cluster inbox` with the controller config. | `parent_exception_delivery` reports the authority's Codex queue history. A DSH submission with a registered MCP principal can read its own `parent_exception_inbox` from the same parent status. |
| Dependency wait | Inspect `progress.blocked_by` | UP-01 explanation only; does not bypass DAG. |
| STOP | `ato stop <task-id>` | Durable request; observer_only shutdown has no hard wall-clock. |

Start with `ato inbox --aggregate` locally or `ato cluster inbox --aggregate --config FILE` on the controller. Copy the occurrence ID into the authorized answer or acceptance, read back the decision receipt, then refresh the list. Use the run ID to open a versioned trace and follow its environment reference. [Action items](../../zh/go/action-items.md) · [Decision receipts](../../zh/go/decision-receipts.md) · [Run timeline](../run-timeline.md) · [Run environment](../../zh/go/run-environment.md)

## Worktree archive

The local Go CLI can archive and restore terminal standalone and parent
member checkouts. [Archive and restore local task worktrees](worktree-archive.md)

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

A Codex queue receipt confirms that a message entered the thread queue. Before
sending another notification, ATO checks `thread/queue/list` through Codex
app-server. While input is queued, task notifications stay pending in ATO and
the Observer checks the thread again after 30 seconds. A queue read failure
also leaves the notification pending. A custom `codex_queue_bin` must target
the same local queue as the Codex CLI used for the check (`ATO_CODEX_BIN` or
`codex` on PATH).

DSH parent exceptions are available to the original registered MCP controller
as soon as its authority commits the checkpoint. They stay readable across MCP
disconnects and Observer outages. The DSH controller can use a recurring
reminder targeted at the original conversation to poll after a DSH restart.
Register the native conversation ID as `dsh_session_id` on its dedicated MCP principal before submitting the parent. Keep that principal’s credential private to that conversation. After reconnecting with the same principal, read `parent_exception_inbox` in the parent status.
