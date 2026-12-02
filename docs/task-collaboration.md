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

## Storage and rollout

SQLite uses existing event storage and the DAG checkpoint format. PostgreSQL
stores standalone input in authority and copies it to the pinned host at an
existing fenced boundary. The node journal, lease and generation fences continue
to govern effects. Neither controller makes an execution-host filesystem edit.
Upgrade PostgreSQL explicitly with the existing offline cluster migration command
before bringing upgraded controllers and nodes online.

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

Receipt pages return `next_cursor`, `has_more`, `current_generation`, and
`current_run`. For reconnect, omit `cursor` to start at the principal and
consumer's durable acknowledgment. Ack is cumulative through the supplied
cursor and requires the receipt ID at that position. The principal must own the
parent for remote receipt reads; ack also requires control scope. Keep the same
consumer name and deduplicate effects by `receipt_id`. Old generations remain
available for audit.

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
