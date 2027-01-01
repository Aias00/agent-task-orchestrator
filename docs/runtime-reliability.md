# Runtime reliability

ATO retains the existing task, run, worktree, product, input, and receipt
interfaces. Independent checks and configured review still verify the product.
Worker claims and provider acknowledgements are separate evidence. The
Observer policy permits long or quiet runs. See [Observer execution policy](observer-execution-policy.md) for sampling, STOP and rollout behavior.

## Failure, STOP, and recovery

Before invoking a worker adapter, the executor writes a durable dispatch intent.
A trusted result closes the intent. Acceptance commands and reviews record a
dispatch fence before execution so abrupt owner loss retains uncertainty. A structured failure records the adapter,
runtime, diagnostic source and code, category, phase, execution and side-effect
certainty, retry eligibility, scheduled retry time and attempt count. The
incidents projection groups these fixed fields without retaining diagnostic text.
Exact launcher diagnostics and typed protocol errors may identify a cause.
An authentication or rate-limit diagnosis alone gives no evidence of replay safety.

| Evidence | Transition |
| --- | --- |
| transient failure, execution and effects both proven absent | retry the same runtime and configuration within the consecutive failure limit and bounded jitter |
| retry delay exceeds the bound | block with evidence and preserve the provider's requested minimum delay |
| known preflight configuration or protocol failure | block for operator action |
| missing trusted terminal after submission, or uncertain input delivery | retain unknown execution and reserve cluster capacity |
| valid implementation result followed by failed host checks or change requests | continue the existing bounded implementation repair path |
| STOP during a native Codex turn | send turn interrupt, wait briefly for the matched terminal, and perform PID-safe group cleanup |

Backoff polls the existing STOP and ownership checks. A spawn EAGAIN is a
pre-execution witness. Typed Codex errors can identify transport, rate limit,
overload, service error, quota, billing, authentication, model availability,
context and session failures. Most batch failures expose less evidence. Unknown
phases or effects remain explicit. The executor neither selects a new model nor
switches runtimes on an uncertain result.

Use status and trace to identify the unresolved operation and verify any
external effects. For example, independently inspect the target of an
authorized push or release. If the local process state is uncertain, request
STOP first and inspect the resulting process evidence. When status supplies a
`recovery` object, a human with the task's repository grant can record
reconciliation for the exact run and token. Supply the SHA-256 of retained
operator evidence. ATO validates the binding and local cleanup. The operator
owns the content of that evidence.

```sh
ato recover TASK --run-id RUN --recovery-token SHA256 --evidence-sha256 SHA256 --request-id KEY
ato status TASK
```

The receipt preserves STOP and does not launch a worker. Resume is a separate
control action. Parent operators can address the child by task ID or use the
parent and `--child-task-id`. On cluster, use `ato cluster recover --config
CONFIG --task-id TASK ...` with a human principal and follow the command
receipt. A missing or inaccessible node leaves its reservations unresolved.

## Inspect local execution issues

Run `ato system runtime-status --issues` from the trusted local CLI to read
the local execution ledger. The report covers blocked tasks, active alerts,
checkout discrepancies, pending command count and separate `unresolved` and
`historical_unresolved` incidents. It omits recovery tokens and incident
details. It does not scan other nodes or change task history.

For a checkout recorded as `worktree_state: present`, `ato status TASK`
also reports `worktree_observation`. A `linked` checkout has matching Git
metadata, backlink and branch. Product verification still requires the
normal checks. For `missing`, check the volume and retained products before
recovery. For `inaccessible`, check access permissions. For `binding_changed`,
inspect the checkout and its registration. An `unavailable` reading leaves
the binding undetermined. The issue report counts all four cases in
`checkout_discrepancies` across the `recorded_present` entries.

### Interpret run history and repeated feedback

Where timestamped evidence exists, `run_history` measures seconds from run
creation to the first recorded owner (`time_to_owner_seconds`), the first
worker start (`time_to_first_worker_seconds`) and settlement
(`run_elapsed_seconds`). `since_blocked_seconds` spans the previous blocked
settlement to the next run's creation. That interval can include scheduling,
approval and manual intervention. Missing or inconsistent timestamps leave
the corresponding durations unset.

For adjacent review rounds, `review_blockers.evidence_changed` counts
repeated blocker keys with different sets of nonempty evidence on both
sides. It leaves retry limits and approval criteria unchanged. A blocker
can disappear from a review before anyone verifies the fix.

A filtered Go check may report that no tests ran in a package. ATO includes
that warning in the check excerpt for direct `go test`, the project test
runner and simple shell wrappers when their output contains the Go
diagnostic. The frozen command's exit code still determines success,
including failures from a subsequent coverage assertion.

## Maintenance and controller handover

A local operator can use `ato system drain --mode drain` and
`ato system runtime-status`. Reopen admission with `ato system drain --mode
open`. Cluster equivalents are `ato cluster runtime-drain --config CONFIG
--mode drain --request-id KEY` and `ato cluster runtime-status --config CONFIG`.
Cluster principals and standalone REST and MCP principals need the `maintain` scope to inspect global runtime inventory, drain admission, or reopen it.

Drain is persistent. It blocks fresh standalone admissions, new worker launch
intents, and DAG dispatch. Existing executor processes continue. Already
admitted cluster commands remain queued or reconcile their node journal.
STOP, evidence reads, input persistence, human answers, reconciliation and
eligible completion work remain available. Inventory reports queued, active,
unknown and human-waiting work. Parent tasks can remain pending while drained.
The quiescent indicator includes these items and is deliberately conservative.

Historical transport reservations attached to completed or stopped tasks are
not handover blockers. They stay in the request journal until retention
cleanup removes them. Runtime status reports unresolved request reservations
for nonterminal tasks, and exposes retained terminal incidents as
`historical_unresolved` for audit and closeout without treating them as live
blockers. Current execution and cleanup incidents remain in `unresolved`.
Status and action-item views also treat completed or stopped tasks as terminal.
Their retained execution uncertainty and failed-check receipts remain available
in history and trace, but cannot reopen recovery or create a live action item.

The report separates the software responding to the request from running
Observer, executor, node and scheduler witnesses. Local identities include PID
and process birth. Cluster heartbeat and scheduler records are observations
with timestamps. They do not establish cross-host process liveness. Older
processes without a matching witnessed identity have unknown version and
handover compatibility. A new controller reconciles the same task and run
through the existing locks, durable execution claim, node journal and authority
fence. It cannot substitute a different PID or start a second worker for a
claimed run. Observer handover keeps the existing lock and outbox. A recorded
delivery remains recorded, and an uncertain delivery stays unknown.
The owner runtime witness identifies the execution policy for a live Run.

The local installer can switch compatible binaries while runs are active.
It briefly drains new admissions and DAG dispatch, restarts the selected
services and Observer, then restores the previous admission state. Each
existing run keeps its executor and version until it finishes. New runs use
the installed version. Compare `Runtime` and `run_owners` in
`ato system runtime-status` to see both versions during the transition.

The candidate's `system upgrade-preflight` checks each live claim against the
ledger, process identity, schema, handover protocol and execution policy.
The installer accepts natural completion during the switch and rejects new
or replaced owners. It also checks whether stopping a service could terminate
an executor in its process group or systemd cgroup. A reviewed closeout
preserves these checks. Pending commands and unreviewed incidents still
block activation.

For an operator-approved upgrade, drain first and inspect process identity,
handover compatibility, pending control intents, workflow reservations and
human waits. Restart only the selected compatible control process and verify
its new startup identity and observations before reopening admission. A schema
change, incompatible process, or unknown handover requires an offline upgrade
window. Cluster reliability state requires the explicit schema 4 to 5 migration
through `ato cluster migrate --config CONFIG --confirm`, with the existing
quiescence checks and old services stopped. Node RPC stays on wire protocol 1.
Local SQLite keeps its existing schema version. The first explicit drain
operation initializes a single additive maintenance table. ATO retains event,
task and run history in both stores. Compatibility does not imply arbitrary
versions or database migrations support rolling upgrades.

## Structured worker handoff

Resume and implementation repair include a bounded machine handoff with source,
time and SHA-256. It binds the task, run, attempt, repository, worktree, current
HEAD, base, branch, input revision and available parent generation and epoch. It
cites product IDs, check/review receipts, pending question IDs, recent events,
the prior failure and operator reconciliation receipts. Absent facts are
unknown. Prior review text is separately tagged and hashed. Handoffs avoid raw
streams and redact credential patterns. Every new worker gets the original
objective, scope, authorization and acceptance. New prompts explicitly direct
the worker to verify prior external writes before attempting them.

## Optional native Codex execution

Set the following in an individual worker contract, including a parent's
worker-bearing child. The default remains batch. Existing specs retain their
canonical digests and request replay semantics.

```json
{"agent": {"kind": "codex", "transport": "app_server"}}
```

The adapter uses stdio and the app-server v2 schema emitted by Codex CLI
0.171.0. It initializes a fresh ephemeral thread, verifies its workspace,
sandbox and approval policy, and starts a turn with the worker result schema.
It uses matched thread and turn notifications for terminal state. An RPC reply,
disconnection, exit or stderr alone cannot settle a submitted turn. The ATO
run owns the app-server process group. Transport or sandbox preflight failure
before delivery is visible. There is no batch fallback after submission.

`input_add` persists material at the task authority first. A local live worker
pulls added revisions from its task store. Cluster node reconciliation and the
fenced parent scheduler synchronize the ordered material and issue a short
run-bound grant on the assigned node. Parent grants include generation and
control epoch. The executor records an offer before sending one
`turn/steer` at a time with the expected turn and input ID. The receipt matches
task, run, thread, turn, revision and authority epoch. Known rejected offers can
be included in a later run. An ambiguous offer requires reconciliation.
Runtime acknowledgement proves only receipt by the runtime. For this release
`covered_revision` advances through the frozen process-start snapshot and
independent settlement. Late live material can affect the turn while remaining
pending for a subsequent run's verified product. The default batch path keeps
next-run delivery. Parent-level controller material and final verification keep
their existing delivery rules.

Doctor reports declared support, CLI installation and unknown provider
verification separately. The startup handshake exercises local protocol and
sandbox policy. A synthetic app-server peer does not establish real provider
authentication or behavior.

## Incidents and usage

Status includes `runtime_evidence`. The task evidence interface offers
`section=runtime` for the summary and `section=usage` or `section=incidents`
for bounded cursor pages. A parent summary counts each child once and keeps
task/event references for each incident. Select the child or final verifier for
its paginated history. Repository and principal bindings apply at the same
task boundaries as other status and evidence operations.

Samples carry provider, run, attempt, source, scope, a hashed thread identity
when known, and a stable event ID. Cumulative observations replace the preceding
total for their scope. Unique deltas are added once. Codex exec reports turn
usage, app-server reports fresh-thread counters, Claude reports invocation
usage and its native USD cost field, and Pi reports assistant deltas and
available CLI cost estimates separately. Unknown components stay null. ATO
does not compute prices, enforce spending limits, or send telemetry.

## Waiting for a registered host check

A command batch started by the host verifier claims its existing verification
dispatch before launching any command. Use the task evidence endpoint to
discover the active run's check ID. Then use that ID to wait on the same
execution from another authorized reader.

```sh
ato project evidence TASK --section checks
ato project evidence TASK --section checks --check-id CHECK --wait-seconds 5
```

The REST endpoint is `GET /api/v1/tasks/TASK/evidence?section=checks` and
accepts `check_id` and `wait_seconds`. MCP uses the same fields with
`ato_evidence`. The cluster CLI uses the same flags and the controller's
configured `--config` and `--task-id`. A wait lasts up to five seconds per
request. Repeat with the returned ID while the state is `running`. A wait
can be canceled independently. Authorized callers receive the same result
event and command receipt IDs for a finished execution.

Each registration belongs to one host dispatch and is bound to its task,
run, attempt, authority and generation, worktree and product, frozen inputs,
check arguments, sanitized environment and execution class. A new run after a
source change executes its own checks. Use an exact check ID to read retained
history. The host reopens the journal on restart and reports `unknown` when
it lacks a terminal receipt and cannot witness the recorded owner. Use the
existing `recover` flow to reconcile that dispatch. A reconciliation is an
operator record and has no command result. An old run without a registration
appears as `unregistered`.

## Foreground takeover

The local `ato project close-foreground` receipt records the operator's
declaration for the stopped run and captures the stored material revision
and frozen spec digest at closure. The task status and workbench identify
the operator receipt with the declared delivery commit. Product checks,
acceptance and native input acknowledgements retain the evidence from their
original producers. See [operator handoff](zh/host-validation-handoff.md).
