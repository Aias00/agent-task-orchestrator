# Parent and child tasks

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/ato-dag-cluster-dark.gif">
  <img alt="Parent-child DAG: A and B can run in parallel. C depends only on A. Final acceptance verifies the integrated result of all three children." src="assets/ato-dag-cluster-light.gif">
</picture>

[Interactive HTML source](diagrams/ato-animated.html#dag-cluster) · [Render the diagrams](diagrams/README.md)

Each child runs in its own worktree with checks and optional review. If a merge conflicts, integration pauses at `integration_conflict`. Once all children pass, `__final__` checks the integrated result. The same CLI, REST, and MCP operations inspect standalone tasks, parents, and children.

Parent overviews include a permission-filtered bidirectional dependency index (`depends_on` and `depended_by`) plus `consumes` deliverable tracking. That index remains available after `failed`, `stopped`, and `completed`. In cluster mode, assign each child, the integration step, and final acceptance to configured execution nodes.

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
  must be acyclic. Set the parent's `max_parallel` to an integer from 1 through
  16 for a fixed ceiling or to the exact JSON string `"auto"` for adaptive
  scheduling.
- A child can declare `deliverables` as a list of interface or artifact IDs.
  A consumer can declare `consumes` as a list of objects such as
  `{"child_key":"generate","deliverable":"api_schema"}`. Each list allows up to
  64 unique entries. Use the same ID syntax as `child_key`. The referenced
  child must be reachable through the consumer's `depends_on` graph. These
  declarations freeze with the parent graph. The scheduler uses `depends_on`
  to determine when a child can run.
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

In the local example, `join` reads the `alpha.txt` interface. It can start
while `beta` and `gamma` are still running. Final acceptance checks all three
files and the README entry derived from `alpha.txt`. [Local spec](../examples/parent-task.json)

For a configured cluster, set the repository alias and the same fixed base
on each participating node. [Two-device spec](../examples/cluster/parent-task-two-devices.json)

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

Parent `validate` responses include a `dependency_graph`. Its `nodes` array
lists children in topological order with their `child_key`, `depends_on`,
`deliverables`, and `execution_node_id` for cluster placements. Its `handoffs`
array identifies the `provider_child_key`, `consumer_child_key`, `deliverable`,
`status`, and planned `available_when` for each handoff.

- `declared` identifies an interface listed by the named provider. The planned
  availability is `provider_passed`, when that child passes with its product.
- `unassigned` identifies an interface missing from the named provider's list.
  The authority accepts the graph with a hint to complete or correct the declaration.
- `coarse` identifies a direct `depends_on` edge without a matching `consumes`
  entry. The edge is valid and its `deliverable` is `null`.

## Automatic parallelism

Use schema version 1 with Go builds that support automatic parallelism.
Check the submitting client and controller with `validate`. For a cluster,
upgrade every participating node before submitting an auto graph. The validation
response for a supported auto spec includes `"max_parallel":"auto"` and
`parallel_plan`. Older integer-only readers reject the frozen auto value.
Existing parents keep their frozen mode. Numeric `1` serializes new child
work and numeric `16` keeps the fixed scheduler and its original ceiling.
Only the parent accepts this setting. Quoted numbers and `"AUTO"` fail validation.

To try the [local example](../examples/parent-task.json), change just the
top-level field in a copy alongside the original, then validate the copy.

```json
{ "max_parallel": "auto" }
```

The example starts with three independent files. Give each of `alpha`,
`beta` and `gamma` a separate writer. Keep `join.depends_on` equal to
`["alpha"]` because the README needs only that file. A dependency on all
three would hold the join until the slowest file finished. Keep genuine
prerequisites explicit. Independent worktrees can still conflict at merge
time. Shared writes, undeclared paths and duplicated full-suite checks can
increase integration and resource costs.

For this graph, `parallel_plan.width` is 3 and `recommended` is 2. The
simulator can finish in two equal-duration rounds with two slots, first
`alpha` and `beta`, then `gamma` and `join`. The recommendation assumes
no contention. At runtime the scheduler can admit all three roots. It favors
long dependency chains, then larger downstream sets, with frozen order for
ties. Declared path overlaps influence priority. Each reservation triggers a
fresh capacity check. Automatic scheduling respects the smaller of the DAG
width and 16. The final verifier runs separately after all child products
have been rechecked.

### Read the checkpoint

Both parent status and overview expose `summary.parallelism` in the JSON
envelope's `data`. The CLI overview includes the same estimate. This field
requires a complete visible auto graph, including the verifier. Numeric and
older graphs omit it. A possible checkpoint for the example has `alpha`
running, `beta` in `unknown`, `gamma` pending and `join` waiting for `alpha`.

```json
{
  "mode": "auto",
  "source": "checkpoint_estimate",
  "width": 3,
  "recommended": 2,
  "graph_limit": 3,
  "occupied": 2,
  "waiting_dependencies": 1,
  "dependency_unknown": 0,
  "ready": 1,
  "capacity_limited": 0,
  "additional_upper_bound": 1,
  "resource_status": "unknown",
  "unknown_signals": ["load", "runtime_parallelism", "worker_quota", "worktree_storage"],
  "final_gate": "waiting_dependencies"
}
```

- `occupied` uses the graph's reservation count. It includes uncertain
  launches, cleanup that still holds a slot and the final verifier. The
  overview reports the same numerator and effective graph ceiling in
  `graph_capacity.occupied` and `graph_capacity.max_parallel`. A lost action
  source can make a member display `unknown`. The checkpoint still determines
  slot use and dependency waits. For example, a member waiting for input holds
  zero slots, while a member recorded as `unknown` holds one.
- `waiting_dependencies` counts pending children with a known unfinished
  prerequisite. A saved pass or matching pin still needs a current upstream
  observation. `dependency_unknown` counts candidates awaiting that evidence.
  `final_gate` reports the verifier's dependency wait separately.
- `ready` counts candidates that clear the observable dependency gate,
  including candidates with zero remaining slots. `capacity_limited` counts
  those already excluded by a known bound. `additional_upper_bound` applies
  only to this ready set. In the example, one more child could fit the graph.
  The scheduler must still verify placement and reserve a slot before launch.
- `resource_status` is `unknown` on a checkpoint read. `unknown_signals` lists
  missing observations for candidates. `last_node_capacity` and
  `last_node_unavailable` count recorded placement errors on those candidates.
  Confirm actual starts from member status and run bindings.

The local scheduler uses its own Go runtime limit. In a cluster, a current
node inventory accounts for existing reservations, including work on other
graphs. A full site can delay its candidates while another site proceeds.
Fresh storage failures or a confirmed worker quota can also restrict starts.
With missing or stale samples the scheduler uses the remaining known bounds
and rechecks admission on reservation. Reducing capacity preserves existing
reservations. Choose a fixed integer when heavy checks or shared write paths
require a predictable lower ceiling.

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

## Repair after final acceptance fails

Run `ato status "$PARENT_ID" --overview`. For a blocked final verifier,
`final_repair` shows the evidence entry and the run and generation when
available. A current failed check can identify candidate children through
their frozen `covers_parent` declarations. The list shows visible candidates
and visible downstream tasks, with a limit of five entries at each level.
Several children can cover one criterion. A `final_only` criterion belongs
to integrated acceptance. A missing mapping, a review finding, or unavailable
current receipts leave child selection to the operator. Use the evidence and
the DAG to make that selection. The overview is a read and reflects the
caller's access.

- **Environment failure.** Restore the execution prerequisites and recheck the
  integrated tree with `ato project recheck "$PARENT_ID"`. This runs the
  frozen checks and any configured reviewer under the existing authorization.
- **Git integration conflict.** Inspect the integration manifest and resolve
  at the integration site. Record the clean merge with
  `ato resolve "$FINAL_ID" --commit "$RESOLVED_COMMIT"` for a conflict in the
  final verifier.
- **Code change.** Inspect the final checks or review findings. Record the
  failing criterion or finding, the final run ID and any receipt ID you cite.
  Select the child whose output should change. The overview links directly to
  findings when it can verify the review's binding to the final product. If it
  reports unverified applicability, match the displayed final run ID to
  `run_id` in the review history. Pass `next_cursor` as `--cursor` to page
  through older review records until you reach that run.

For example, if the final smoke test rejects the output of the export child,
use the child ID from the overview. Run the following commands on the owning
local authority.

```sh
ato project evidence "$FINAL_ID" --section checks
ato resume "$PARENT_ID" --child-task-id "$CHILD_ID"
ato input-add "$CHILD_ID" --request-id "$FEEDBACK_REQUEST_ID" \
  --text "Final run $FINAL_RUN_ID failed smoke (receipt $RECEIPT_ID). Include the CSV header when there are zero rows."
ato status "$PARENT_ID" --overview
```

Set `FEEDBACK_REQUEST_ID` to a fresh key for each new feedback submission.
Reuse the key and the same content only when retrying that submission.
Submit feedback after the selected resume takes effect, while the replacement
can still consume input. An already accepted child requires a rebuild before
new input can be added. Check the replacement status if input arrives after
dispatch. Pending input can block registration until it has been consumed, and
a settled replacement may need another selected resume. In cluster mode use
the corresponding `ato cluster evidence`, `resume`, `input-add`, `recheck`, and `resolve` commands
with the controller config. Each cluster control operation needs a fresh
`--request-id`. Retry the same operation with its original key and arguments.
REST and MCP expose the same task operations.

The selected child and its descendants get new generations. Unrelated runs
and products stay in use. Prior evidence remains in history. Acceptance for a
rebuilt product binds to its new generation, run, product and input digest.
ATO assembles the new integration and runs `__final__` as a verifier. Any
required human approval applies to the new result.

## Local conflict repair

The Python workflow driver and the Go local parent driver can resolve a
dependency conflict before the affected child or final verifier has a run.
With both repair variables unset, every eligible local parent can use the
built-in text repair program. It compares the three Git blobs, locates a
unique changed line range for each side and combines disjoint edits. Adjacent
replacements qualify. Overlapping changes, ambiguous repeated lines and
insertions at a shared boundary require a human decision. The program uses
only the captured text. It starts no external provider and searches no PATH.
The frozen parent and affected node must share nonempty authorization, permit
workspace writes and have no additional writable roots. Cluster integration
uses explicit resolve.

In the **driver's** environment, an explicit `ATO_CONFLICT_REPAIR_PARENTS`
retains the comma-separated allowlist. An empty value disables new automatic
repairs. An explicit `ATO_CONFLICT_REPAIR_WORKER` selects a trusted,
self-contained executable by absolute path outside the task repository and
managed worktrees. This override requires working macOS `sandbox-exec`. An
unusable override leaves the conflict available for manual resolution.

An external worker reads one UTF-8 JSON object from stdin and writes one JSON
object to stdout. The request has `version: 1`, `request_key`, `objective`,
`scope`, and `files`. Each file maps its relative path to the text of `base`,
`ours` and `theirs`. Return `{"status":"resolved","files":{"path":"resolved text"}}`
with the exact input file keys, or `{"status":"needs_input"}` when the changes
need a human decision. The sandbox provides an empty working directory and
denies access to the checkout, provider credentials and network. The proposal
has a two-minute deadline.

The host replays Git's conflict in a separate checkout. Automatic repair covers
up to 32 regular UTF-8 modify/modify conflicts, at most 32 KiB per file and
512 KiB on the wire. The host checks the allowed paths, rejects conflict
markers, creates a commit with both original parents and reruns the
dependencies' frozen command criteria with a combined one-minute budget.
The exact argv `/usr/bin/grep -Fqx -e <literal> -- <relative-file>` runs
against a private, read-only copy of the single bounded regular text file.
Other checks require working macOS `sandbox-exec` and run against the
read-only candidate checkout with private scratch storage and no network.
The DAG records the verified resolution and continues the original node.
In status, `conflict_repair.program` shows `builtin-text-v1` or the selected
external executable path. The `resolved` receipt includes the merge commit
and `checks_sha256`. Actionable exceptions go to the verified Codex origin
through the parent exception outbox. An ambiguous send remains `unknown`
and is never replayed.

To upgrade an instance, quiesce its driver and observer, retain the task and
workflow databases and the integration worktrees, then start the matching
release against the same ATO home. Repair records are additive checkpoints
and require no schema migration. Preserve existing conflicted indexes and
checkouts. A conflict previously blocked by the old allowlist or a missing
worker can enter the new selection path once eligible. The new receipt
retains the prior one under `previous`. An unsuccessful or uncertain repair
keeps its request key and requires operator resolution. Use the manifest and
the normal `ato resolve` command after completing and committing the merge
in the authority worktree.

To disable new repair work for a parent, set an allowlist that excludes it. Before
rolling back the runtime, quiesce the driver and observer and settle any
`running` or `ready` repair with the current release. Preserve the repair and
notification history. A pre-feature binary can use explicit resolve on the
retained conflict worktree.

The parent reaches `completed` after every required child and the final
verifier pass for the current products. Use the final verifier's status and
evidence to inspect independent checks, review and any human acceptance.
Parent completion notices from supported local Codex origins use the existing
outbox and are deduplicated by parent and integrated commit.

See the [implementation report](https://github.com/Aias00/agent-task-orchestrator/blob/8d703524bbf2cb4491aca7dfeca7b351af710732/docs/history/records/parent-child-tasks-implementation.md) for the
breaking API change, upgrade procedure and verification status.
