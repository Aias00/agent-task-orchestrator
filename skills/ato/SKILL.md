---
name: ato
description: Use MCP first to submit, inspect, stop and resume durable ATO tasks; preserve task IDs, independent verification and human authority. Use authorized CLI fallback only when MCP is unavailable.
---

# ATO controller

This skill controls the existing ATO engine. It does not change Worker/Reviewer
adapters, sandbox defaults, retries, independent host checks or notifications.
An already dispatched worker executes its task; it must not dispatch nested ATO work.

For a DeepSeek Harness controller, follow the [DSH profile and recovery guide](references/dsh-controller.md).
Use the discovered `mcp__ato__…` names and retain the private intent store across sessions.

## Choose the work for each request

Start with the requested deliverable, available inputs and how the recipient
will use or verify it. Choose the worker and any handoffs for this task.
Use one worker for a bounded deliverable. Add children when separate outputs
or dependencies justify them, and a reviewer when the task calls for an
independent judgment. Keep the user's authorization with each assignment.

Choose checks that verify the requested result and record which parts need
independent review. ATO currently requires an authorized Git workspace for
file delivery.

## Discover and submit

1. Discover the connected ATO MCP server's tools (`tools/list`, including further
   pages if supplied); inspect their input schemas. Clients may prefix tool names.
   Match the `ato_*` names below to the actual connection. Do not guess a tool,
   server identity, permission or repository from a filesystem path.
   Reconnect or refresh tool discovery after a server schema upgrade; cached
   schemas may describe a prior policy.
2. Call `ato_repositories({})` and select an authorized `data.repositories[].alias`.
   Use that alias as both `repo` and inline `spec.repo`. Specs are objects, not file
   paths or JSON strings. Read [the exact contract](references/controller.md) and
   [example calls](templates/controller-calls.example.json). Include the complete
   objective, scope, authorization and acceptance criteria (command checks when
   authorized, manual criteria when human acceptance is required). Omit legacy
   timeout fields. For a 2–8 member panel give members unique IDs and use
   `policy: all`. See [the panel spec example](templates/joint-review-spec.example.json).
   Optional guardrails are `protected_paths` and `forbid_delete_paths`.
   When an authorized standalone task must deliver a branch commit, set
   `worker_contract.commit_on_completion: true`. Ask the worker for worktree
   files and a truthful `completed` result. The execution host owns Git
   publication. Omit the option for file-only delivery. ATO runs frozen command
   criteria and the configured independent reviewer on the execution host. A
   worker with a finished implementation can return `completed` with an empty
   `blocker` and state what it actually verified. Parent, child and final
   acceptance tasks use the workflow product protocol. [Handoff guide](references/controller.md#worker-handoff-and-host-validation)
3. Call `ato_validate({"repo": ALIAS, "spec": SPEC})`. Require `ok:true` and
   `data.valid:true`. The transport preview returns `repo`, `valid`, `spec_sha256`,
   `base_commit`, `worker_kind`, `sandbox`, `commit_on_completion`,
   `execution_policy: "observer_only"` and `execution_deadline: null`. Inspect
   these settings before submission. Validation starts no worker. MCP
   network/request timeouts govern only the connection or request.
4. Before `ato_submit`, generate a unique operation key, e.g. `submit-` plus a UUID4
   (`node -e "console.log('submit-' + require('node:crypto').randomUUID().replaceAll('-', ''))"` where available).
   Durably save it with the server identity, principal name (no token), operation,
   exact arguments, known task ID and outcome in private controller task state.
   Keep this outside Git and worker prompts; retain it across restarts. If durable
   state is unavailable, stop before a write and explain the missing capability.
5. Call `ato_submit({"repo": ALIAS, "spec": SPEC, "request_id": KEY})` once.
   Save `data.task_id` immediately. An accepted/queued reply is not completion.
   Use fresh status for the execution policy and latest Observer sample.
   A quiet or unavailable sample does not authorize a replacement or STOP.
   All later operations follow that Task ID; do not create a replacement task to
   continue the same objective. New stop/resume actions each get their own key.

Read `structuredContent` (official Python SDK: `structured_content`), or parse the
JSON text content if the client omits structured content. Require the canonical
`{schema_version:1, ok, data, error}` envelope. Inspect `ok` and MCP `isError`
(Python `is_error`); missing/malformed results are not success. Do not retry a
mutation merely because the client could not parse its reply.

## Parent tasks

For a frozen multi-worker scope, submit the overall objective once with
`children` and `max_parallel` through the same `ato_validate` and `ato_submit`
tools. Inventory the authorized project Agent roles and capabilities before
choosing assignments. When the Agent preview operation is available, check the
pinned Agent revision against the repository, required capability and candidate
placement. For a configured project dispatch, use the existing issue dispatch
`agents` selection. Without team configuration, use native `worker_contract.agent`
selections that the task authority validates.

For each child, identify its product and which products it consumes. Put the
producer's child key in the consumer's `depends_on` only when the consumer needs
that product. Leave independent producers free to run concurrently. Record the
role choice and the product consumed by each edge in the child's `objective`
or `scope`. In the parent `objective` and `acceptance`, name the integrated
products and the checks that verify their compatibility. See the concrete
`parent_task_examples.validate` spec in the
[controller calls](templates/controller-calls.example.json). Schedule using the
validated spec and frozen placement.

The Observer policy covers every child, reviewer and final check. On a cluster, set each child's `execution_node_id` and the parent's
`integration_node_id` and `final_node_id` using authorized placement from
`ato_nodes`. Use the returned parent and child task IDs.

Poll parent status and inspect `final_acceptance`. Use `parent_task_id` in
`ato_list` for child pages. Read a child's evidence or inbox using its ID.
Send STOP to the parent. Record an authorized human decision using the exact
question or product identified by that child. For a final acceptance receipt,
use the current product ID, run ID, generation and input digest.

## Observe, handle questions and finish

- `ato_list({"repo": ALIAS})` returns allowed tasks; omitting `repo` lists all
  allowed aliases. `ato_status({"task_id": ID, "check_history": true})` supplies
  current status, reason, execution, checks/history, review, product and pending.
  Use `ato_diff({"task_id": ID, "stat": true})` for the summary, `stat:false`
  for the bounded patch, and `ato_trace({"task_id": ID})` for bounded events.
  Joint panels expose `review_panel` in status. Use `ato_reviews({"task_id": ID})`
  for history and then `group_id`, `member_id`, `section` and `next_cursor` for
  complete evidence. Partial groups, unknown ACP outcomes and a member error
  are not approval. `complete` describes the group; `approval_usable` also needs
  a completed run and matching configuration/product. Check task status and
  manual acceptance separately. Never infer a pass from a truncated trace.
- A `worker_blocker` receipt in status or the run timeline identifies the worker
  as the source and preserves the run and event ID. Check its reported gap and
  affected products against authorized evidence. Route any repair through the
  existing proposal, authorization and independent acceptance steps.
- Poll status/inbox at a bounded cadence only while this controller is executing
  (e.g. 5 seconds, back off to 30 seconds). On a local wait deadline retain the
  Task ID and report current facts; it does not stop the task or authorize a retry.
  No detached poller, webhook or native wakeup is created by this skill.
- For `waiting_input` or nonempty `pending`, call `ato_inbox({"task_id": ID})`.
  Relay each question with its Task ID and inbox `request_id`. That inbox ID is
  the `question_id` for answering; it is NOT the mutation idempotency key.
  Only an actual authorized human's input may be recorded via `ato_answer` using
  separate human authority. Bots must never possess the human token, invent a
  reply, auto-approve, or impersonate a human through CLI. Answering alone neither
  resumes nor accepts. Keep the question/task linkage until the answer is recorded.
- Report verified completion only after a fresh status says `completed`, its
  `reason` contains no unresolved blocker, all required independent checks are
  `passed`, configured review is satisfied, and `pending` is empty. Inspect
  `product.diff_summary` / diff `summary` for `files_deleted`, `tests_deleted`,
  `tests_modified` and scope. Missing evidence is not a pass; inspect check history
  and trace. Distinguish engine completion from human acceptance, merge or deploy.
  Exhausted checks block with `CHECKS_FAILED`. A worker saying “done” is not evidence.
- Report Task ID, verified outcome, check/diff evidence, remaining limitations and
  next step. Read `completion_notification` and `watchdog` as separate facts:
  delivery/queued notification does not establish completion or human approval.

## Append task material and consume parent receipts

Use `ato_input_add` with task ID, request ID and bounded text. Inspect
`ato_input_list` and `ato_status.explanation.input` for stored and run-selected
revisions. Batch adapters expose next-run delivery. If a run settles with
`INPUT_PENDING`, use the normal resume operation once execution is verified
idle and continuation is authorized.

Use `ato_receipts` on the parent with a stable consumer name. Deduplicate on
`receipt_id`, persist the consumer's work, and use `ato_receipt_ack` with the
processed cursor and receipt ID. Use current generation and run evidence for
controls. An ack only advances the receipt cursor.

## STOP, resume and uncertain delivery

Use `ato_stop({"task_id": ID, "request_id": NEW_KEY})` for an authorized STOP.
Poll fresh status for `execution.stop_requested`, execution state/verification,
status/reason, and any `acpx_reviewer` cleanup facts. A STOP receipt alone does not
prove process cleanup; `CLEANUP_BLOCKED`, unknown execution or unresolved reviewer
outcomes need operator reconciliation. A previously completed task may remain
completed after STOP. Do not kill arbitrary PIDs or auto-resume an explicit STOP.

Resume only when authorized, pending human input is resolved and the task is
eligible (`stopped`, `blocked`, `waiting_input`; legacy completion needs inspection).
Call `ato_resume({"task_id": ID, "request_id": NEW_KEY})`. The new run uses
the Observer policy. Task ID, worktree, spec digest and acceptance stay bound.
Read fresh execution status and run history for the actual run.
For opted-in tasks, read `host_finalization` in status, product and trace.
Resume a failed host finalization after resolving its reported error. This run
reuses the original checks and reviews for the verified product and only retries
publication. Human acceptance remains a separate operation.

For disconnects, timeouts, protocol errors or missing replies after any write,
mark outcome unknown. Reconnect/discover and retry only the same operation, same
arguments and same `request_id` with the same principal/server journal. The
journal can return the original (possibly stale) result or `REQUEST_UNRESOLVED`.
Poll any known `error.task_id` via status/trace. A 404 is not proof of no effect.
If still unresolved, retain the key and escalate for host reconciliation; do not
change keys, switch to CLI submission, erase journal rows or infer rollback.
`IDEMPOTENCY_CONFLICT` means the key was used for other arguments/operation; inspect
the saved intent instead of guessing. See [recovery details](references/controller.md).
Historical retries preserve the exact original arguments, including whether
a legacy timeout field was supplied. The shared request journal returns the
original receipt. Check fresh status for the observed run.

## Availability, authority and fallback

Missing tools can mean missing scope, client filtering, policy or version mismatch.
Explain the affected operation and needed capability. `read` permits inspection;
`control` permits validate/submit/stop/resume and integration resolution.
`human` permits actual human answers and acceptance.
`AUTH_REQUIRED`, `FORBIDDEN` and client approval denial are authority failures,
not reasons to bypass controls. Do not upgrade scopes or acquire a human token.

Only when MCP is unavailable AND the existing local CLI is already authorized,
explain that fallback and use [the CLI mapping](references/controller.md#cli-fallback).
A disconnected write is ambiguous, not permission to resubmit through CLI. CLI
has no transport request journal. HTTP API and CLI remain supported for operators
and scripts. Recheck, cleanup, merge and deploy require their own authorization
and operator interface.

New `api`/`mcp` tasks have no native conversation binding. MCP polling is not push
and does not bind or wake Codex, Cursor, AGY, Grok Bot or DSH. Do not synthesize session
IDs, set origin variables to impersonate a client, or replace existing notification
mechanisms. Existing native-origin tasks retain their provenance when controlled
through MCP. See [setup and migration](references/setup.md).

## Runtime reliability operations

Inspect task `runtime_evidence` and `recovery` before recommending a
retry. Reconcile a specific unknown run through the human `recover`
operation using verified external evidence and the status token. Recording
reconciliation preserves STOP. A later authorized resume is separate.

Use `ato system runtime-status` or cluster `runtime-status` to verify
maintenance, process identities and unknown or waiting execution. Drain
changes require explicit operator authority. Use per-task Codex
`agent.transport = "app_server"` only when requested. Treat stored input,
runtime acknowledgement and verified product coverage as separate facts.

## Worker-side test prerequisites

When a worker will run tests that use Unix sockets, loopback TCP or PostgreSQL,
check those capabilities under the same placement, adapter and sandbox policy
as the suite. Select the checks the suite needs.

```sh
ato system check-worker-test-env unix loopback darwin-pg-ipc
```

`darwin-pg-ipc` queries macOS sandbox permission for System V shared memory.
The PostgreSQL fixture still needs to start and pass its tests. For opt-in local
socket access on a workspace-write Codex worker, use the instance setting
`codex_worker_local_socket_dirs` and honor the task's network policy. Put sockets
under the worker's short private `TMPDIR`. Run independent checks on the
execution host using its own environment.
