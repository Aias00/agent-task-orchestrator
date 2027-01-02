# Task collaboration

Task input, child receipts and status use the existing task interfaces. The frozen
spec, authorization, placement, DAG and acceptance criteria continue to govern
execution. This document describes the source implementation and its verification
boundary.

## Input and execution

Worker, review and final verification runs can continue without an execution
deadline. Parent and child status link to the phase's execution-node
observation. Input revision, STOP, generation and evidence binding continue to
control resume and acceptance. [Observer execution policy](observer-execution-policy.md)

An append stores ordered, bounded task material under one task ID. It records the
authenticated actor, transport, request key, timestamp, revision and digest.
Path and commit references are descriptors for the task's existing repository
binding. ATO does not fetch, open or expand references at admission. Workers read
material through their existing sandbox and repository permissions.

Standalone tasks and named children freeze a material revision for each run.
Batch workers receive that snapshot at startup, with runtime acknowledgement
and model consumption unknown. An opt-in native Codex worker can also receive
later material during its current turn. An append cannot clear STOP, resolve
unknown execution, answer a question, or launch a run. A successful run with
uncovered input pauses completion. Explicit resume is the continuation once
execution is known idle. Completed tasks reject new material. Use a new task
for further work.

Parent input is controller material visible only on that parent. Named child
input stays on that child, including across explicit rebuild generations.
Appending to a child with a pinned product requires the existing explicit child
resume/rebuild first, which also invalidates descendants. Final acceptance has
no implementation worker. Final material is scoped to its configured reviewer
or frozen manual criteria. A final verifier with neither has no material consumer.

## Targeted repair after a final rejection

An authorized human can save a proposal on the primary linked issue. Choose an
existing member using the current final failure evidence and its native task
binding. The board uses the same `propose_repair` and `apply_repair` operations
as `POST /api/v1/issues/{issue_id}/workflow` and `ato_team_workflow_action`.
The first operation records feedback and returns `repair.preview`. Inspect
`affected`, including the final run, and compare the products and approvals in
`withdrawn` and `retained`.

The task owner confirms separately with a new request key, the current issue
revision, a reason and the preview's `impact_sha256` at the top level.
The engine rechecks authority, the graph, runs, material, products, approvals
and the original check receipt or review. A stale proposal requires a fresh
review of the evidence. Retry an uncertain response with the original key and
body. The graph receipt records the scope of the rebuild. Completion still
requires a fresh final verification. See the
[request examples](zh/go/team-workflow.md#根据最终失败定向返工).

## Receipts and reconciliation

The scheduler persists child reconciliation and a uniquely keyed receipt together
in the DAG checkpoint. Until that checkpoint, the pinned generation and run
retain the evidence for recovery. Receipts carry generation, run, product and
material revision, lifecycle reason and an evidence locator. The existing DAG
driver observes and advances dependencies under its lease. Only the current
generation may authorize a dependency. An external acknowledgment cannot
advance the DAG, clear STOP, approve a product or authorize a new task.

Controllers page receipts for an authorized parent with a named consumer. The
cursor is a monotonically increasing receipt position scoped to that parent.
Persist the controller's effects and deduplicate on receipt ID before explicitly
acknowledging the processed cursor. Reconnect using the durable acknowledged
position. A pull has no delivery side effect, so any unacknowledged receipt may
be read again. Retrying pulls provide at-least-once delivery to the consumer.
Consumers make their effects idempotent using the receipt ID. Native notices
continue through the existing notification outbox
and verified session binding. A native delivery of uncertain outcome remains
unknown. No controller-native session push is implied by the pull protocol.

## Controller reconnect

After an offline interval or a `controller.wakeup` hint, reopen the original
authority as the submitting principal. Use the same configuration and source
as the submission. For a standalone task, inspect the current action items
and status. For a parent, include the receipt history for its consumer.

```sh
ato inbox --aggregate --controller
ato inbox --aggregate --controller --parent-task-id PARENT --consumer coordinator --limit 20
ato status PARENT
ato status PARENT --child-task-id MEMBER
```

The CLI reads all authorized pages from the current head. `--limit` sets page
size. The optional parent history starts at the consumer's saved cursor. Keep
the same source and consumer on reconnect. Check `partial`, `missing_sources`,
`source_errors` and each item's freshness. On snapshot drift, repeat the
read. An offline worker can leave one member unverifiable while the parent
still has a current handling record for another member.

For a configured authority, keep the original controller file and run these
commands on its controller host. The unscoped scan works with parent push
disabled and can show authorized current items for standalone tasks.

```sh
ato cluster inbox --config FILE --aggregate --controller
ato cluster inbox --config FILE --aggregate --controller --parent-task-id PARENT --consumer coordinator
ato cluster status --config FILE --task-id PARENT
ato cluster status --config FILE --task-id PARENT --child-task-id MEMBER --controller-wake
```

Match the `occurrence_id`, task, parent, member, run, generation and control epoch.
For `__final__`, use its public task ID from `final_acceptance`. Compare the
authorized root's current handling record to the member view. A member lookup
uses only that member's matching handling record. Keep resolved history for
audit. Drop old hints on replacement, revocation or `STALE_REQUEST`.

Handle the [explicit read, claim and diagnosis](notification-modes.md#controller-follow-through)
on the parent or on a standalone task in the trusted legacy local ledger,
using a separate request key per action. For standalone tasks admitted through
an enrolled desktop or configured cluster, inspect the available evidence on
that authority. Standalone handling receipts are unsupported there. Handling
receipts leave the consumer position intact. The inbox's `receipts.last_observed` records
only the end of the scan. Read the actual entries with the same consumer.
Omit `--cursor` on the first page, then pass `--cursor NEXT_CURSOR` while
`has_more` is true.

```sh
ato receipts PARENT --consumer coordinator --limit 20
ato cluster receipts --config FILE --task-id PARENT --consumer coordinator --limit 20
```

Deduplicate by `receipt_id` and persist the results. Advance the consumer
explicitly using the `cursor` and `receipt_id` of the last contiguous entry
you processed.

```sh
ato receipt-ack PARENT --consumer coordinator --cursor CURSOR --receipt-id RECEIPT --request-id ack-4
ato cluster receipt-ack --config FILE --task-id PARENT --consumer coordinator --cursor CURSOR --receipt-id RECEIPT --request-id ack-4
```

The next pull can return zero historical entries and still list an outstanding
action. Inspect decisions and handling on the authority again before taking
any authorized action. Queue content, history, read, claim and diagnosis carry
no approval, resume, takeover or launch authority.

## Storage and rollout

SQLite uses existing event storage and the DAG checkpoint format. PostgreSQL
stores standalone input in authority and copies it to the pinned host at an
existing fenced boundary. The node journal, lease and generation fences continue
to govern effects. Neither controller makes an execution-host filesystem edit.
Upgrade PostgreSQL explicitly with the existing offline cluster migration command
before bringing upgraded controllers and nodes online.

Run `go vet ./...` and `ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race`
for the Go regressions. The cluster receipt detail test uses the opt-in
socket-only PostgreSQL fixture (`ATO_INTEGRATION_POSTGRES=1`).

## Interfaces

MCP uses the same fields as the REST JSON body and query parameters. REST
mutations carry the MCP `request_id` value in the `Idempotency-Key` header.

| CLI | MCP | REST |
| --- | --- | --- |
| `ato input-add TASK --request-id note-1 --text 'Use the existing helper' --materials '[{"path":"src/helper.py"}]'` | `ato_input_add` | `POST /api/v1/tasks/{task_id}/inputs` |
| `ato input-list TASK --limit 20` | `ato_input_list` | `GET /api/v1/tasks/{task_id}/inputs` |
| `ato receipts PARENT --consumer coordinator` | `ato_receipts` | `GET /api/v1/tasks/{task_id}/receipts?consumer=coordinator` |
| `ato receipt-ack PARENT --consumer coordinator --cursor 4 --receipt-id RECEIPT --request-id ack-4` | `ato_receipt_ack` | `POST /api/v1/tasks/{task_id}/receipts/ack` |

Use `ato cluster input-add --config CONFIG --task-id TASK ...` for an explicitly
configured cluster principal. The other cluster commands use the same argument
convention. Use the actual final-acceptance task ID to scope final material. A
parent request with `child_task_id` addresses exactly that child. Input text can
contain up to 8 KiB of UTF-8. Each task retains up to 64 records and 24 KiB of
material payload, with at most eight repository-relative path or full commit
references per record. An append receipt reports storage only.

`input.snapshot` records the selected run revision and digest. The latest
`input.offered` records prompt preparation, including the recipient, attempt
and digest. `covered_revision` identifies the revision tied to the product
evidence. Manual verification still uses the frozen criteria. Execution
history preserves the selected revision and digest of each run. A late input
blocks standalone completion with `INPUT_PENDING`. An uncovered child result
cannot authorize any dependent product. Its explicit resume rebuilds through
the existing generation gates when execution already produced a settled result.
Appending to a stopped task leaves the STOP in force until explicit resume.

The Go receipt list returns `receipts` and includes `next_cursor` and
`has_more` when another page is available. Omit `cursor` to start at the
principal and consumer's durable acknowledgment. Ack is cumulative through
the supplied cursor and requires the receipt ID at that position. Cluster
reads require the parent's owner and its repository grants. Local HTTP and
MCP reads use the principal's read scope and repository visibility. Ack
requires control scope. Keep the same consumer name and deduplicate effects
by `receipt_id`.

### Read one receipt

Set `PARENT` to the parent task ID and `RECEIPT` to the full `receipt_id`
from a receipt list. Use the consumer whose acknowledgment you want to see.

```sh
ato receipts "$PARENT" --consumer coordinator --receipt-id "$RECEIPT"
ato cluster receipts --config "$CONFIG" --task-id "$PARENT" \
  --consumer coordinator --receipt-id "$RECEIPT"
curl --get "$ATO_URL/api/v1/tasks/$PARENT/receipts" \
  -H "Authorization: Bearer $ATO_TOKEN" \
  --data-urlencode 'consumer=coordinator' --data-urlencode "receipt_id=$RECEIPT"
```

For MCP, call `ato_receipts` with `task_id`, `consumer` and `receipt_id`.
Omit `cursor` and `limit` in detail mode. Either parameter together with
`receipt_id` returns `USAGE`, including `cursor=0`. The ID is looked up
within the authorized parent. A missing receipt returns `NOT_FOUND`.
Detail reads work after ack and have no effect on the consumer cursor or DAG.

The response contains `parent_id`, `consumer` and one `receipt` object.

| Fields | Meaning |
| --- | --- |
| `receipt_id`, `cursor`, `kind`, `at` | Persistent receipt ID, position, event type and Unix timestamp in seconds. |
| `child_task_id`, `child_key`, `role`, `generation`, `run_id`, `product_id` | Task, generation, run and product recorded when the event occurred. The role is `child` or `final_acceptance`. |
| `input_revision`, `input_material_sha256`, `input_sha256` | Recorded material revision, material digest and integration manifest digest. |
| `reason`, `run_outcome`, `run_error` | Recorded lifecycle reason, run outcome and run error code. |
| `current_generation`, `current_run`, `acknowledged` | The binding's currentness in the checkpoint and whether this principal and consumer have acknowledged through this receipt. Currentness requires a known matching binding. |
| `evidence` | Arguments for the existing evidence read. `execution` selects run environment evidence by run ID. `history` selects a retained checkpoint row by child, section, cursor and limit. |

Unknown historical bindings and optional recorded values appear as `null`.
`kind`, `child_key` and `role` are omitted when unavailable. Evidence can be `null`
when the receipt lacks a usable locator. For an earlier delivery, use
`evidence.history` when present. Pass its fields to `ato_evidence`, or use
its `task_id` in `GET /api/v1/tasks/{task_id}/evidence` and pass the remaining
fields as query parameters. `evidence.execution` uses the same entry point
and requires the execution authority to retain that run. Historical values
come from the selected receipt.

The native parent completion outbox uses a recoverable `claimed` lease before
sending. It records `unknown` before crossing the external send boundary. An
expired claim can be acquired again with a fresh token. A send with a verified
native queue receipt is `sent` (delivery confirmed), while a missing receipt
stays `unknown`. A pull receipt is `pending` until its consumer explicitly
acknowledges it. A successful pull response or a delivered native notice carries
no human acceptance.

`status.explanation` adds execution evidence, phase, responsibility, the
reason code and category, input, verification states and available action
targets. Shared snapshots expose the last reported execution state and evidence
time. They cannot establish live process state. Historical `AUTH_BLOCKED`
values require a matching auth witness before the explanation classifies them
as authentication failures.

An empty reviewer error detail previously selected the strict JSON fallback
even for a non-protocol result code. ATO now applies that fallback to invalid
protocol responses and retains an adapter witness for authenticated error
diagnostics. The historical report for task `task-34b4422f` alone establishes
neither the provider's auth state nor the original failure category.

PostgreSQL schema v4 adds ordered standalone input and a durable publication
seal. The seal fences admission during possible host Git ref publication
until the same run is observed idle and settled. Stop controllers and nodes
and quiesce reservations before running
`ato cluster migrate --config CONFIG --confirm`. Then bring up matching nodes
and controllers. Migration is re-entrant and preserves earlier records.

## Native Codex input receipts

An opt-in Codex `app_server` worker can receive stored material before its
turn ends. `input_add` first records the material at the authorized task
authority. The execution node then offers ordered input against the
current run, thread, turn and epoch. Use status to distinguish queued
material, offers, runtime acknowledgements and the revision covered by the
verified product. Late acknowledgements do not advance product coverage.
An unresolved offer requires human reconciliation before a new execution.
Batch, parent-controller input and final verification keep their existing
delivery modes. See [native execution and recovery](runtime-reliability.md).

## Withdrawing and superseding material

Use the ID returned by `input-add` or shown by `input-list` and the workbench.
The task accepts an amendment as a new ordered revision. Earlier records and
frozen snapshots remain readable.

```sh
ato input-add TASK --request-id withdraw-1 --withdraw-input-id INPUT
ato input-add TASK --request-id revise-1 --supersedes-input-id INPUT --text 'Use the revised requirement'
ato task-surface TASK --details
```

REST and MCP use `withdraw_input_id` or `supersedes_input_id` on the existing
input-add operation. Withdrawal takes only an input ID. Supersession takes the
replacement text and can carry the usual references. The workbench exposes
both operations in the material form. A later amendment must address the active
record for that task. The frozen revision counts the whole amendment history.
Prompts assembled from that revision include the active material. The same
record format is stored in the SQLite event log and PostgreSQL JSON records.

For a local standalone task, withdrawal and the offer fence use the same
SQLite transaction boundary. If withdrawal wins before the prepared prompt
crosses that boundary, the stale prompt is rejected. Withdrawal is available
after a correlated native rejection. A prepared prompt offer or a native offer
with possible delivery requires supersession. The controller can withdraw
parent-level material and material for a member before its first dispatch.
Once a member has been dispatched, node delivery may have crossed the authority
boundary. Use supersession when the authority cannot prove the record was
unoffered. Cluster standalone withdrawal is available while the initial task is
queued before its first host claim. This rule preserves node-owned
delivery decisions during a disconnect.

`task-surface --details` shows stored revisions and historical selection,
preparation, offer, runtime acknowledgement, reconciliation and product coverage
receipts. `status` shows the delivery mode and the latest native outcome.
`batch_next_run` uses the next snapshot. `live_unsupported` indicates an
adapter or protocol without live steering. `turn_not_steerable` identifies
a known rejection by the provider. An unresolved native offer is
`delivery_unknown`. Acknowledgement means the native runtime accepted the
steer request. Product coverage advances only with independent settlement of
the selected revision.
