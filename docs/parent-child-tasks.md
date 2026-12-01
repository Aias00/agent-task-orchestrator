# Parent and child tasks

Submit one task for the overall objective. When its spec includes `children`,
ATO records a parent task and schedules the submitted child dependency graph.
Each child gets its own worker, worktree, checks and configured review. The
parent's `worker_contract` defines the shared constraints and final checks.
ATO runs final acceptance in a separate task on the integrated product without
starting a generating worker for either the parent or the final verifier.

## Submit and validate

Use `ato run` and `ato project validate` with a JSON file. For inline calls use
`ato_submit` or `POST /api/v1/tasks` and `ato_validate` or `POST /api/v1/validate`.
Select an authorized repository alias for inline calls and use that alias in
both `repo` fields. A standalone task uses the existing single-worker spec.

- A parent specifies `schema_version: 1`, `repo`, `base_ref`,
  `worker_contract`, `children` and `max_parallel`. It can also specify
  `reviewer` and `guardrails`.
- Give each of the 1–64 children a unique `child_key`, lists of sibling keys in
  `depends_on`, a `worker_contract`, and optionally a `reviewer`. The graph
  must be acyclic. `max_parallel` is an integer from 1 through 16.
- Parents, children and final verification use the same execution policy.
  Omit timeouts from worker and reviewer contracts. Each command remains
  independently witnessed and STOP can interrupt the run.
  [Observer execution policy](observer-execution-policy.md)
- Child authorization text equals the parent's. The parent objective and scope
  are included in each child contract. Children inherit bounded sandbox and
  network permissions. Parent and child specs reject extra writable roots.
- Cluster submissions require a full fixed commit present at every named
  node, `execution_node_id` on every child, and explicit `integration_node_id`
  and `final_node_id` on the parent. Submit these to the configured cluster
  service. The outer `node` argument is for standalone cluster tasks.

From the source checkout, the local [example](../examples/parent-task.json)
runs three independent branches and then a join. Commands for a configured
cluster use the [two-device example](../examples/cluster/parent-task-two-devices.json),
where the cluster alias and fixed base must match the operator's repositories.

```sh
ato project validate --repo . --spec examples/parent-task.json
ato run --repo . --spec examples/parent-task.json --request-id "$PARENT_SUBMIT_KEY"

ato cluster validate --config "$CLUSTER_CONFIG" --repo application --spec examples/cluster/parent-task-two-devices.json
ato cluster submit --config "$CLUSTER_CONFIG" --repo application --spec examples/cluster/parent-task-two-devices.json --request-id "$PARENT_SUBMIT_KEY"
```

Use a fresh request key for a new action. Persist the key and exact arguments
before dispatch. Replay uses the same principal and persistent authority.
Local authenticated REST and MCP share an owner and journal. Local CLI keys are
scoped to the host operator. Cluster CLI, REST and MCP share the PostgreSQL
authority when using the same principal. A submission only admits the task.

## Observe and control

Scope material to the parent controller, a named child, or the final acceptance
task by ID. The current run keeps its selected input revision. A late append
cannot make its result current for downstream dependencies. Use the existing
child resume to rebuild an already settled product through its descendants.
A pinned product needs this explicit rebuild before accepting new input.

Use `ato_receipts` with a stable consumer name to observe child failures,
human questions, unknown execution, invalidations, and verified completion.
The DAG scheduler progresses from its own durable checkpoints. External
controllers resume receipt consumption after reconnect from their acknowledged
cursor. Human acceptance and task resume retain their existing authorization.
See [task collaboration](task-collaboration.md) for examples.

All roles use `task-*` IDs. List pages contain standalone, parent, child and
final acceptance roles. `parent_task_id` lists the children and final verifier
of one parent. Cursor pagination uses ascending task IDs after authorization
and filtering. Use the returned cursor with the same filters.

| Operation | Parent ID | Child or final ID |
| --- | --- | --- |
| Status | Summary, children, final acceptance and current product | Execution, dependency task IDs and statuses, generation, input digest and parent ID |
| Inbox | Open questions across the parent and its children | Questions for the selected execution |
| Evidence | Overall summary by default. Select a child or an evidence section | Manifest, history, frozen spec, execution, diff, reviews or trace |
| Diff, reviews, trace | Final verifier by default | Evidence from the selected child |
| STOP | Records STOP and propagates to active children | Rejected with the parent ID |
| Resume | Reconciles eligible work. A child selector can request a subtree rebuild | Routes a selected resume through the parent |
| Answer | Select the child that owns the question | Records a current question's answer without resuming |
| Accept | Final verifier by default | Records explicit human acceptance for the selected product |
| Resolve | Final verifier by default | Records the resolved commit at the selected integration site |

Commands that offer a selector accept `--child-task-id` or `child_task_id` with
the parent ID. Direct child IDs need no selector. The cluster routes execution
evidence to the frozen execution node. Local child projections identify the execution node as `local`. The retained conflict manifest identifies
the integration node and worktree. Resolve requires a clean committed result
that contains the previous head, incoming dependency and original base.

```sh
ato list --parent-task-id "$PARENT_ID"
ato status "$PARENT_ID" --overview
ato status "$PARENT_ID" --check-history
ato project evidence "$CHILD_ID" --section manifest
ato inbox --task-id "$PARENT_ID"
ato answer "$QUESTION_ID" --task-id "$CHILD_ID" --answer "$HUMAN_ANSWER"
ato resume "$PARENT_ID" --child-task-id "$CHILD_ID"
ato resolve "$CHILD_ID" --commit "$RESOLVED_COMMIT"
ato accept "$FINAL_ID" --product-id "$PRODUCT_ID" --run-id "$RUN_ID" \
  --generation "$GENERATION" --input-sha256 "$INPUT_SHA256" --evidence "$EVIDENCE_FILE"
```

Use `ato status "$PARENT_ID" --overview` for a compact table of child states,
blockers, outstanding dependencies and next steps. The cluster CLI uses
`ato cluster status --config "$CONTROLLER_CONFIG" --task-id "$PARENT_ID" --overview`.
Counts group children by activity. The final verifier appears in its own row.
The overview reports the controller's last durable checkpoint. Use the
full status for live execution observations and check history.

Controllers can request the same overview through
`GET /api/v1/tasks/{task_id}?overview=true` or `ato_status` with
`"overview": true`. The JSON envelope's `data` contains the counts, member
rows and `final_acceptance`. Each row keeps the checkpoint `status` and
provides a `category` for the counts. `next_actions` reflects the caller's
permissions. Omit the option for the standard status JSON.

REST and MCP acceptance take the evidence text inline and require human
authority. The cluster CLI takes inline `--evidence`. The receipt binds the
current product, run, generation and input digest. Answering a question leaves
STOP in place. Unknown execution retains its blocking state and capacity until
reconciled. A child rebuild retains old evidence, invalidates affected
approvals and re-verifies downstream inputs and the final product.

The parent reaches `completed` after every required child and the final
verifier pass for the current products. Use the final verifier's status and
evidence to inspect independent checks, review and any human acceptance.
Parent completion notices from supported local Codex origins use the existing
outbox and are deduplicated by parent and integrated commit.

See the [implementation report](parent-child-tasks-implementation.md) for the
breaking API change, upgrade procedure and verification status.
