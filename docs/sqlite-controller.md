# SQLite controller storage

A new desktop installation enrolls the host as `local` in its SQLite
controller. Each CLI, REST and MCP request uses the same task IDs and
controller commands. The execution node retains its journal, checkouts and
runtime evidence. The steps below also support a separately configured
SQLite controller. For multiple controller hosts use one PostgreSQL
authority with `dsn_env`.

[Offline migration and rollback for existing installations](zh/single-control-migration.md) · [Isolated verification](zh/single-control-verification.md)

Keep the controller database, control identity and execution root together.
A desktop restart reopens the pinned authority. On a missing or mismatched
binding restore the original files and check the journal before retrying
with the same request ID. An older standalone installation keeps its existing
write path until an explicit offline cutover. Adding a peer to a newly
enrolled desktop uses the current database.

## Ordinary task commands

On a desktop with an enrolled peer, use the alias granted on the chosen
node. The CLI also resolves local checkout paths on its own host.

```sh
ato run --repo . --spec task.json --foreground
ato run --node worker-a --repo @application --spec task.json --request-id example-1
ato nodes
ato list --limit 20
ato inbox --aggregate
ato status TASK_ID
ato trace TASK_ID
```

Omitting `--node` uses the enrolled host for a standalone task. A graph
with explicit placements must name all execution sites. A failed node
request retains its selected site. Use the same request ID and arguments
to retry. The CLI generates a key when one is omitted. For REST send
`Idempotency-Key` and for MCP pass `request_id` on keyed writes.

The desktop listener maps each principal's `repositories` to the pinned
local checkouts. To authorize a peer, add a per-principal grant such as
`"node_grants": {"worker-a": ["application"]}` and grant that alias on the
enrolled peer. Both the site and the principal must still allow the alias.
The read and control scopes also apply. An external controller requires
explicit placement and its existing node grants.

## Enroll execution nodes on this desktop

Use the desktop operator's account to write a complete inventory of remote
sites. The following example grants the pinned checkout to the local operator.
Use a distinct, random node secret in the named environment variable on
both hosts. The inventory contains only its environment variable name.

```json
{
  "nodes": {
    "worker-a": {
      "url": "https://worker-a.example.com:8799",
      "token_env": "ATO_CLUSTER_WORKER_A_TOKEN",
      "capacity": 2,
      "repositories": ["application"],
      "grants": ["application"]
    }
  }
}
```

Run `ato nodes configure --file membership.json` from the enrolled desktop.
Then start or restart `ato serve` with the existing server configuration, TLS
and a host allowlist for its public origin. Configure the peer with
`cluster_id` set to `local`, its enrolled node ID and repositories, and the
desktop listener's HTTPS origin as `controller_url`. Start the execution
service using the [first-start and restart steps](node-authority-proxy.md#initialize-a-new-execution-root).
Heartbeat binding pins the execution identity and repository keys. A connection
loss retains the original command, node and task ID for journal reconciliation.

Replacing the inventory fences old controller handles and reverse sessions.
A busy site must settle before removal. Submit an empty `{"nodes":{}}`
inventory to remove the last remote site. Restart the listener after a
membership change. Reloading the listener's principal policy separately
updates the execution grants used by scheduler processes. The controller
checks the original owner, repository and site at launch, including the
registered session for a session-bound parent. STOP and journal reconciliation
remain available to authorized operators after an execution grant is removed.

## Separately configured host

1. Start with the [cluster controller example](../examples/cluster/control.json).
   Replace the `dsn_env` property with `"sqlite_path": "/srv/ato/controller/control.db"`.
   Configure the same node URLs, per-node tokens, repository grants and
   allowed hosts as for a PostgreSQL controller. The service account needs
   a private directory on a local filesystem for the database and its WAL
   and lock files. Keep this directory off network filesystems.
2. Run `ato cluster init --config controller.json` to create the controller
   authority. Subsequent startup checks its schema, cluster ID and pinned
   policy. Keep the file and policy together when restarting. Storage
   selection takes effect when a process starts.
3. Run `ato cluster serve --config controller.json` and
   `ato cluster scheduler --config controller.json` with that configuration
   on the same host. One process per role holds a lock beside the database.
   CLI and MCP stdio use the same configuration.
4. On each execution node use `controller_url` with the matching node token
   and HTTPS, following the [node proxy setup](node-authority-proxy.md).
   The node uses its own local task store and journal. It needs no database
   credential or access to the controller file.
5. Submit a standalone task with an explicit execution node and a request key.
   For example, run
   `ato run --config controller.json --node worker-a --repo @application --spec task.json --request-id example-1`.
   Query the result with `ato status TASK_ID --config controller.json`.
   The original `ato cluster submit` and `ato cluster status` commands accept
   the same controller file and policy.
   Retry an interrupted submission with the same request key and arguments.

For a Codex destination or tool profile change, update the controller
configuration and send SIGHUP to both controller roles. The authority commits
the new policy before the listener publishes it. A process that still has the
previous policy must reload before it can access the updated authority. Use
the updated configuration when reopening the same SQLite database.

The controller retains placement, node incarnation, command receipts,
reservations, input revisions, lease epochs and the latest witnessed execution
checkpoint. The node retains execution evidence, worktrees and effect
receipts. Keep both authorities when restarting after an interrupted
dispatch. Use SQLite-aware backups or stop both controller processes before
copying the authority files. Select a fresh file when provisioning an
independent authority.

Controller drain keeps accepted submit, resume and recheck commands queued
across restarts. Reopening dispatches the same commands. Observation, input
synchronization and STOP continue during drain. A node that drains after
preparing a run checks admission again when it records launch intent. If the
node journal and run ledger prove the launch never issued, reconciliation
closes the preparation and releases the reservation. Use an explicit resume
after reopening the node. An uncertain launch retains its reservation.

STOP on a verified, idle completion returns a durable acknowledgement. If the
node completes before it receives STOP, the controller checks the final run
and input revision before exposing completion and manual acceptance. Later
inputs fence the old product from acceptance and normal landing.

## Distributed workflows

The scheduler uses the same controller for placement, member IDs, reservations,
input revisions, command receipts, and final approval. Each execution node
keeps a private journal and a local mirror of its assigned work. A dropped
launch response leaves the reservation in place until reconciliation can
identify the original run. Restart the controller and scheduler with their
original file and policy, and reconnect nodes with their original journals.

Workflow and standalone submissions share a request key per principal.
After losing a reply, replay the original submission with its original key.
Changing the submission type with that key returns `REQUEST_CONFLICT`.

An interrupted answer or recovery is reconciled on the bound member under
its task lock. The node retains the original decision or recovery event, or
records a run-bound negative receipt when it can prove no effect occurred.
Once the controller reports that negative result, use a fresh key to request
the effect. Missing evidence keeps the command unresolved. STOP preserves the
identity of the earlier launch attempt so cleanup can release its reservation
after confirming the member is idle.

For a version 1 controller, stop both controller roles, back up the file and
run `ato cluster init --config controller.json` with the pinned policy. The
transaction adds the workflow tables and advances the schema to version 2.
Ordinary startup checks the version. Restore the backup to roll back the
upgrade before accepting new work.

Use [explicit workflow placement](parent-child-tasks.md) to choose more than one
execution node. Each placement needs a grant for the repository alias and
the same base commit. Standalone checks run on the execution node. Cluster
project collaboration, lifecycle export and changes to the pinned node or
repository policy for a separately configured controller use PostgreSQL.
