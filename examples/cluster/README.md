# Two controllers, two execution nodes, one PostgreSQL authority

These are deployment templates, **not a deployment performed by this change**. Install the Go ATO executable on each controller and execution host. PostgreSQL 14+ is the intended baseline; database HA, backups, roles, certificates, firewalls and service supervision belong to the operator. Nothing requires Tailscale.

For one controller host with a local SQLite authority, see [SQLite controller storage](../../docs/sqlite-controller.md).

For roles on the same host, see the [single loopback Apache listener](../../docs/colocated-http.md).

Topology:

- `control-a.example.invalid` and `control-b.example.invalid`: each runs one `ato cluster serve` and one independent `ato cluster scheduler` process. All four use the same database and policy. CLI and MCP stdio can run on either control host without any repository checkout there.
- `worker-a.example.invalid`: Linux, `/srv/ato/repos/application`, dedicated node `ATO_HOME` and `CODEX_HOME`, capacity 2; Codex worker/reviewer.
- `worker-b.example.invalid`: macOS, `/Users/worker/Repositories/application`, separate persistent homes, capacity 1. Other adapters retain their existing platform/sandbox requirements.
- PostgreSQL: a dedicated logical database with the `ato_cluster` schema. Nodes also connect to this authority to validate control rights at the effect boundary. Do not put SQLite or worktrees on shared storage.

## Configuration and credentials

Copy `control.json` to each controller. Configure `ATO_CLUSTER_DSN` using a secret manager (for remote TCP use libpq `sslmode=verify-full` and a trusted CA). Set distinct random, printable 32+ character values in `ATO_CLUSTER_WORKER_A_TOKEN`, `ATO_CLUSTER_WORKER_B_TOKEN`, `ATO_SERVER_TOKEN_OPERATOR`, `ATO_SERVER_TOKEN_HUMAN`, `ATO_SERVER_TOKEN_READER`. The examples contain **no credential values or real addresses**. Do not put values in arguments, Git, task specs or logs. Each node receives only its own node token and its database credential; it does not need user entrypoint tokens. DSNs may differ by service role but must reach the same authority. All entrypoints use identical principal names, grants, token values and node registry.

Install certificates for the placeholder DNS names after replacing them. The transport validates the server certificate/hostname, rejects redirects, ignores inherited HTTP proxies and never accepts task-supplied URLs. Optional `ca_file` in a controller node entry names an absolute administrator-owned CA file. For a trusted tunnel/loopback listener, `allow_http: true` is an explicit per-node option; it does not provide encryption or server identity by itself. Public/untrusted networks require TLS. No Tailscale API or IP-derived identity is used.

Set node `ATO_HOME` to a **dedicated persistent local directory**, and `CODEX_HOME` to a dedicated provider home. Preconfigure any required agents there; capability discovery does not call providers. Keep the node journal, SQLite, worktrees and provider evidence together. Never clone these homes to create another node. Different nodes need different IDs/tokens. Administrator-owned repository mappings must already contain the full commit used by a submission; ATO does not fetch.

## Later startup commands

The following commands are documentation only and require a separately authorized deployment.

1. Provision the database with an administrator account. Run `ato cluster init --config /etc/ato/control.json` once with that account; the command is idempotent for the identical schema/policy. It does not install PostgreSQL or create HA infrastructure. Runtime database roles need schema USAGE, table SELECT/INSERT/UPDATE and sequence USAGE/SELECT; initialization additionally needs CREATE. Runtime services must not have permission to edit the pinned meta policy outside the supported administrative migration procedure.
2. On each node, export its persistent homes in the service environment, then launch:

   ```sh
   ato node serve --config /etc/ato/node-a.json --host 0.0.0.0 --port 8775 \
     --tls-cert /etc/ato/tls/node.crt --tls-key /etc/ato/tls/node.key
   ```

   Worker B uses `node-b.json`. A private local node SQLite journal is initialized on startup, then the instance identity and repository binding are pinned in PostgreSQL by the heartbeat. A second different home claiming that identity fails closed.
3. On **both** controller hosts, supervise these as separate processes:

   ```sh
   ato cluster serve --config /etc/ato/control.json --host 0.0.0.0 --port 8765 \
     --tls-cert /etc/ato/tls/control.crt --tls-key /etc/ato/tls/control.key
   ato cluster scheduler --config /etc/ato/control.json
   ```

   Each scheduler generates a fresh owner ID and competes for task leases; neither is a proxy to the other. The API process does not start a scheduler implicitly. An MCP stdio client instead launches `ato cluster mcp --config /etc/ato/control.json`; the selected `stdio_principal` must be explicit. A human CLI/stdio configuration can change only `stdio_principal` to `human` without changing the pinned policy.
4. Query `ato cluster nodes --config /etc/ato/control.json`. Heartbeat freshness (90 s), actual adapter availability, reservation count and capacity are distinct facts. Authenticated control `/health` verifies the database/schema/policy, not providers. The node `health` RPC validates database/node binding and protocol; a successful TCP connect is insufficient.

## Use from either controller

Replace the zero commit in `task.json` with the full existing commit shared by the node repositories. Replace the objective/authorization/scope before submitting.

```sh
ato cluster validate --config /etc/ato/control.json --node worker-b --repo application --spec task.json
ato cluster submit --config /etc/ato/control.json --node worker-b --repo application --spec task.json --request-id example-submit-1
ato cluster status --config /etc/ato/control.json --task-id task-REPLACE_WITH_32_HEX
ato cluster reviews --config /etc/ato/control.json --task-id task-REPLACE_WITH_32_HEX --limit 2
ato cluster stop --config /etc/ato/control.json --task-id task-REPLACE_WITH_32_HEX --request-id example-stop-1
ato cluster resume --config /etc/ato/control.json --task-id task-REPLACE_WITH_32_HEX --request-id example-resume-1
```

REST uses the existing `/api/v1` routes plus `/api/v1/nodes`, `/tasks/{task_id}/artifact`, `/tasks/{task_id}/artifacts/{artifact_id}` and `/tasks/{task_id}/accept`. The authenticated `/api/v1/openapi.json` is generated from the active cluster manifest. Submit/validate JSON adds required `node`; mutation keys use `Idempotency-Key`. MCP exposes `ato_nodes`, `ato_submit`, etc. with the same arguments and a `request_id`. Submit omits execution timeout fields on every transport. Status reports the node Observer sample and heartbeat. Request replay works across REST/CLI/MCP with the last stored receipt, even while the node is offline. [Observer execution policy](../../docs/observer-execution-policy.md)

`status.commands` distinguishes persisted intent from node acknowledgement; follow `next_command_cursor`. `snapshot.execution` distinguishes process activity, unknown state, and verified idle. `stop_requested` is a desired state until a node acknowledgement and verified exit are observed. `resume` is a new run on the same logical task and same node, using the original frozen spec/authorization; its new command ID is the execution deduplication number. It cannot escape an unknown prior launch.

## Disconnect, restart and diagnosis

- Controller failure: leave the node running. Another scheduler claims an expired lease, increments epoch, queries the original local task/run, and reconciles the original command. Never resubmit under a new key as a timeout workaround.
- Node HTTP/network outage: running workers continue locally. Reservations remain occupied, status becomes `dispatch_unknown`/`reconciling`, and no task moves to another node. Restore connectivity and the same persistent home; the next scheduler pass reconciles it.
- Database outage: new submissions, resumes and node effects close. Running workers still write local evidence. Restore the same authority without a stale-state rollback, then reconcile. Remote STOP cannot be authenticated while authority is down; emergency local process containment is an operator action outside this API.
- Node restart: start the same node with the same homes/config. It pins the same instance ID; the durable command journal prevents replay. An unresolved launch with no verified PID/run remains unresolved. Explicit STOP proves/requests cleanup before any resume. A crash before local task insertion can leave an orphan worktree; retain it and investigate locally, rather than clearing the command journal or launching a replacement automatically.
- `BINDING_CHANGED`: compare node ID, instance identity, repository root/Git key, registry, policy hashes and service credentials offline. Do not edit runtime tables to force a new home into an active node ID. `BASE_COMMIT_UNAVAILABLE`: have an administrator synchronize the trusted repository and resubmit the rejected validation. A task cannot provide a fetch URL.
- `NODE_CAPACITY`: inspect reserved tasks and their last verified execution; stale heartbeats alone never free slots. `LEASE_LOST` on a delayed controller is expected fencing. `REQUEST_UNRESOLVED` requires inspecting the original execution, not changing its ID.
- Check node readiness and `status`, then paginated `reviews`, bounded `diff`/`trace`, paginated `inbox`. Answer/accept only with an actual human instruction and human credential; schedulers do not invent answers.

Credential/capacity/grant changes require a drained cluster and the explicit `ato cluster configure --config NEW_FILE --expected-policy-sha256 OLD_DIGEST --confirm` command, followed by service configuration reloads. The initialization receipt contains the old digest. Existing node/home bindings cannot be replaced by this command.

See [implementation, safety boundaries and rollback](https://github.com/Aias00/agent-task-orchestrator/blob/8d703524bbf2cb4491aca7dfeca7b351af710732/docs/history/records/distributed-control-implementation.md). No tests or deployment commands above were run during implementation.

## Two-device parent task

`parent-task-two-devices.json` uses the same worker-a and worker-b aliases as
the example control configuration. Set the full base commit to one available
on both configured repositories. Use `ato cluster validate` and
`ato cluster submit` with the parent spec and omit the standalone `--node`
flag. Inspect the parent with `ato cluster status --task-id ID` and each
child's retained evidence with `ato cluster evidence --task-id ID`.
See the [parent task contract](../../docs/parent-child-tasks.md).
