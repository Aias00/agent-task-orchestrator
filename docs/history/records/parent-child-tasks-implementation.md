# Parent task implementation

Historical design or implementation record. The current execution contract is described in the [Observer execution policy](../../observer-execution-policy.md).

Task `task-9ce976cbffd04dc99517a056b6c34da5` starts at checkpoint
`126f85ac30dd19673e348d096524c86c95bd681b`, based on main
`e52f763d7a9a9797254e57dcf906aedc7938e9eb`. This delivery covers the code,
documentation and isolated fixture source on the task branch. Verification is
limited to source review, AST/JSON/TOML parsing and Git whitespace checks.

## Implementation

- The submission parser takes the new parent spec directly. REST and MCP
  discovery describe both submission shapes. Local file validation uses the
  source file directory and cluster validation uses the configured node bindings.
- The parent journal uses the public task ID as its primary key. Local SQLite
  and PostgreSQL index child task IDs before dispatch, including the final
  verifier. The persisted backend and configured authority determine routing.
  Node-side SQLite mirrors carry cluster and node identity and serve runner
  startup and STOP. The local parent driver cannot execute a cluster mirror.
- Local admission checks the same request key as standalone submission.
  Parent submission can recover a lost receipt by finding its persisted
  identity. Other unresolved local effects require evidence inspection before
  further action. Cluster admission serializes request and task identity
  claims in PostgreSQL. Command receipts retain the shared parent/child IDs.
- Status, paginated lists, evidence and controls authorize the parent repository
  and owner. Human-scoped operators also need the applicable repository grants,
  including every frozen cluster placement. Parent scheduling preserves the
  base, reviewer settings, timeouts and dependency products. Child STOP and
  mutation of a frozen contract report the parent ID.
- PostgreSQL scheduling retains leases, fencing, shared capacity reservations
  and unknown reconciliation. A lost integration reply can retry the same
  input while no integrated base or run was admitted. The node protocol checks placement, run
  and input generation. Bundle publication retains exact commit/tree ancestry,
  including shared ancestors on the cross-device join. Conflict resolution,
  invalidated descendants, independent final checks and cumulative review
  evidence use the existing execution and integration paths.
- Parent notifications use durable local outbox entries for the exact
  integrated commit. The observer verifies the parent and claims delivery
  once. Ambiguous delivery stays recorded and is not retried automatically.
  The cluster reports completion through status and evidence. Cluster
  submissions have no local Codex notification target.

## Breaking API change and upgrade

The standalone task submission and existing standalone status/control entry
points remain available. The separate `ato workflow` and `ato cluster workflow`
groups, `workflow_*` CLI names, `/api/v1/workflows`, and `ato_workflow_*`
tools were removed. The task interfaces reject `workflow-*` IDs and the old
`parent`/`nodes` request shape. Task lists now expose a task-ID cursor and
include parents, children and final verifiers. Reconnect MCP clients and
rediscover the schemas when changing releases.

For a future upgrade, settle or stop old orchestrated work with its existing
release and quiesce its drivers/controllers before replacing binaries. Keep
the database, worktrees, refs and logs. Historical workflow rows and request
receipts are retained in place. Old child IDs that match a retired record
report `LEGACY_TASK_STATE`. A new binary does not schedule, map or replay a
historical parent. Active legacy local parents prevent new parent admission.
The local sidecar can open its existing version 2 SQLite layout. An older
layout reports `UNSUPPORTED_VERSION` and is left intact.

PostgreSQL schema version 3 creates the index for new child memberships. An
authorized operator runs the explicit `ato cluster migrate --config FILE
--confirm` command offline. It checks cluster and policy identity, rejects
non-quiescent tasks, active leases, unresolved commands and reserved slots,
and retains all existing rows. The cluster refuses mismatched schema versions.
Upgrade controllers and nodes together because the placement input and
internal evidence/command payloads changed. Rollback after admitting version 3
tasks requires a separate operational decision based on an offline snapshot.
There is no down-migration or translation of new parent data into the old API.

## Pending verification

After explicit test authorization, run the suites using synthetic fixtures and
temporary homes. The cluster suite additionally requires local PostgreSQL
tools and the cluster extra. Its launcher creates a private temporary database.

```sh
python3.12 scripts/run_tests.py
python3.12 scripts/run_tests.py --server
python3.12 scripts/run_cluster_tests.py
```

Fixture sources cover ordinary and parent submissions, CLI/REST/MCP discovery
and replay, authorized pagination, child identity and placement, capacity and
unknown cleanup, generation and final acceptance, human questions, completion
notice deduplication, and rejection of retired entrypoints. Runtime behavior,
SQL concurrency, HTTP/MCP execution, real providers and actual devices remain
unverified. No tests, builds, migrations or deployments were run for this delivery.
