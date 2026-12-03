# Controller contract and recovery

Discovery is defined by `internal/transport/catalog` and
`internal/contract`. The same execution policy applies to CLI, REST, MCP
and cluster. Reconnect or rediscover tools after an authorized upgrade.

| Tool | Exact arguments | Scope | Successful `data` |
| --- | --- | --- | --- |
| `ato_repositories` | `{}` | read | `repositories:[{alias}]` |
| `ato_validate` | `repo`, `spec` object | control | `repo, valid, spec_sha256, base_commit, worker_kind, sandbox, execution_policy, execution_deadline` |
| `ato_submit` | `repo`, `spec` object, `request_id` | control | admission receipt with `task_id, status`; poll status |
| `ato_list` | optional `repo`, `parent_task_id`, `cursor`, `limit` | read | `tasks`, `next_cursor` |
| `ato_status` | `task_id`, optional `check_history` (false) | read | status/execution/checks/review/product/pending and notification facts |
| `ato_diff` | `task_id`, optional `stat` (false) | read | `task_id, base, branch, worktree_state, summary, files`; bounded `patch` unless stat |
| `ato_reviews` | `task_id`; optional `group_id`, `member_id`, `review_id`, `section`, `cursor`, `limit` | read | paginated `items`, `total`, `next_cursor`; full member/aggregate evidence |
| `ato_trace` | `task_id` | read | `task_id, events` (bounded) |
| `ato_inbox` | `task_id` | read | `requests, count` (open questions for this task only) |
| `ato_stop` | `task_id`, `request_id` | control | status receipt; poll fresh cleanup facts |
| `ato_resume` | `task_id`, `request_id` | control | new-run receipt; poll fresh status |
| `ato_answer` | `task_id`, `question_id`, `answer`, `request_id` | human | question answer receipt; no implicit resume/accept |

`task_id` matches `task-[0-9a-f]{32}`; `question_id` matches
`request-[0-9a-f]{32}`. `answer` must be nonblank and at most 8192 UTF-8 bytes.
Mutation `request_id` matches `[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}` and identifies
an operation, not an MCP JSON-RPC message. UUID4-based keys avoid collisions;
never use the illustrative keys in the example calls for real work.

`spec.repo` must exactly equal the selected repository alias. No filesystem root,
external writable root, spec/evidence path or shell-dispatch argument is accepted.
A spec can contain executable acceptance checks: control access is trusted code
execution authority, not a multi-tenant sandbox. Never include credentials in it.

For an authorized standalone task whose deliverable includes a task-branch commit,
set `spec.worker_contract.commit_on_completion` to `true` on the initial request.
Use the effective value in validation and the bound `host_finalization` receipt
in status and trace. The host publishes after worker completion and verification.
The same option is supported by the bound node for cluster standalone tasks.
DAG roles use the workflow product protocol. A retry uses the exact historical
request arguments, including whether the option was present.

Omit legacy timeout fields in new specs and resume requests. Validation
exposes `execution_policy: "observer_only"` and `execution_deadline: null`.
A reviewer can be configured with `"reviewer":{"agent":{"kind":"codex"}}`.
Inspect the actual nested schema for agent, acceptance, reviewer, worktree and
guardrail fields and limits. ATO executes until a trusted terminal result,
STOP or a concrete fault. Read fresh status for the latest Observer sample.
Network and per-request timeouts govern only transport.

Every business result is `{schema_version:1,ok:true,data:...,error:null}` or
`{schema_version:1,ok:false,data:null,error:{code,message,task_id}}`; error task ID
can be null. MCP errors additionally set `isError:true`; protocol/transport errors
may have no envelope. Tool visibility is scope-filtered and calls independently
authorized. `read` and `control` are separate scopes, usually both on a coordinator.
A `human` principal must not also have `control`.

## Worker handoff and host validation

In task text, identify frozen checks as execution-host work and manual criteria
as human acceptance. Ask the worker to report verification it actually ran.
A finished implementation can return `completed` with an empty blocker while
host acceptance is pending. Use task status, trace, check history and review
receipts to verify the host's outcome for the current run and product.

## Task material and parent receipt clients

`ato_input_add` takes `task_id`, `request_id`, `text` and optional
`materials` containing repository-relative `path` or full `commit`
descriptors. The receipt reports storage. Inspect `ato_input_list` and
`ato_status.explanation.input` before taking the normal resume path.
Final acceptance material is scoped to the final task and its configured
reviewer or manual acceptance.

`ato_receipts` takes a parent `task_id`, `consumer`, and optional `cursor`
and `limit`. Omit cursor on reconnect to use the saved acknowledgement.
After processing, pass the same parent and consumer with `cursor`,
`receipt_id` and `request_id` to `ato_receipt_ack`. Only the parent owner
can consume remotely, and ack requires control scope. Stale generations
remain readable as history. Use the separate human or control operations
for acceptance and resume.

## Durable intent and recovery

Before each new mutation persist a private record, for example:

```text
server = deployment identity (including persistent ATO store/journal)
principal = coordinator name (never bearer token)
operation = submit
request_id = submit-<fresh UUID4 hex>
arguments = exact repo/spec payload sent, without credentials
outcome = prepared | unknown | resolved | unresolved
task_id = receipt/error task ID when known
```

Use the controller's existing durable task store or a private file written and
flushed before sending; do not store this under a tracked repository or workers'
readable prompts. Record response and task ID before considering another action.
For DSH, the [private SQLite helper workflow](dsh-controller.md#persist-the-intent-before-a-write)
provides prepare, receipt recording and recovery commands.
After controller restart load the saved record, never regenerate its key. If the
record was lost, reconcile with the host; matching a list entry by title is not
proof that a submission did or did not happen.

The host journal keys on principal name plus a hash of the key, and checks the
operation/argument digest and repository binding. Cross-MCP/HTTP replay works
only with the same principal and persistent journal; HTTP uses `Idempotency-Key`
instead of the tool argument. Local CLI keys use the host operator namespace. Do not
change identity, server store or transport to evade a denial or unresolved write.

On unknown delivery a same-key retry cannot execute a second effect. It returns
cached data or `REQUEST_UNRESOLVED`; it does not guarantee exactly-once execution
across a crash. Successful replay is historical, so always read fresh status.
Unresolved intent requires host inspection of task trace, run/worktree/process
state and journal. A reserved task ID can precede task persistence; `NOT_FOUND`
does not authorize a replacement. No timeout/lease expiry, reset or automated
recovery endpoint exists. Never delete the journal to force a retry.

Historical intents are replayable with the exact original principal, key and
arguments. Preserve the presence and value of any legacy timeout field.
Use fresh status for the current run and sample. Keep the saved intent for
operator reconciliation when the outcome remains unknown.

## CLI fallback

Use `ato --help` for the installed CLI version. Only use an already authorized
CLI when MCP is unavailable, with a verified local repo path mapped by the operator
to the intended alias. Explain the fallback. Do not infer host paths from aliases.

| MCP operation | Existing CLI equivalent |
| --- | --- |
| repositories | No equivalent alias discovery; obtain operator's authorized local mapping |
| validate | `ato project validate --repo PATH --spec FILE` |
| submit | `ato run --repo PATH --spec FILE` |
| list | `ato list --repo PATH` |
| status | `ato status TASK_ID --check-history` |
| diff | `ato project diff TASK_ID --stat` (omit `--stat` for patch) |
| trace | `ato project trace TASK_ID` |
| inbox | `ato inbox` (filter returned questions by Task ID before relaying) |
| stop | `ato stop TASK_ID` |
| resume | `ato resume TASK_ID` |
| human answer | Authorized human only: `ato answer QUESTION_ID --answer TEXT` |

For CLI spec files use the real authorized repository path, not the MCP alias.
CLI submissions from AGY use `ATO_SUBMISSION_KIND=agy`; from Cursor terminals
use `ATO_SUBMISSION_KIND=cursor`. Do not apply these variables to MCP. Codex CLI
origin binding remains subject to existing verification. CLI and service previews report the execution policy. Independent verification and STOP rules are the
same. CLI `project recheck`, `accept`, `project cleanup`, merge and deployment
remain separate operator actions requiring their own authorization.

Legacy timeout fields are metadata on upgraded executors. Review
rework (`max_review_rounds`, default 10, 1..50), worker failure (`max_attempts`,
default 3), guardrail/check repair and repeated-no-progress counters remain
separate. `max_no_progress_rounds` defaults to 2 (1..10); `REPEATED_NO_PROGRESS`
and `REVIEW_CHANGES_REQUESTED` are blockers to inspect, not reasons to resubmit.
Watchdog alerts are advisory; healthy review rework is not execution failure.


## Joint panels and complete evidence

Use either the existing single `reviewer.agent` shape or `reviewer.members`
(2..8); never combine them. Members require a unique stable `id` and an `agent`. Supported kinds remain codex,
claude, agy, codex_acpx; ACP remains fresh-only with host defaults. Shared and
member checklists apply together. `policy` supports only `all`; execution is
sequential and max rounds counts entire groups. See
[the panel example](../templates/joint-review-spec.example.json).

`ato_reviews` requires read scope and the task's repository authorization. Default
`section: "groups"` lists groups; `limit` is 1..20, default 20. Follow `next_cursor`
until null while retaining task/filters/section. Listings use ascending DB ID
cursors, detail arrays use offsets. With `group_id`, use `section: "members"` for
complete summaries, configs and bounded ACP facts. `findings`, `checked_items`,
`residual_risks` return aggregate evidence or, with `member_id`, the original
member's evidence. An incomplete group has no aggregate; select a member.
Aggregate sources reference member ID and original finding ID within the group.
`section: "legacy"` lists old single reviews; `review_id` plus an evidence section
reads them. Neither native sessions nor raw runtime logs are public.

Do not equate one member's approve, a historical group, `complete`, or STOP
acknowledgment with task completion. Inspect `review_panel.state`, `verdict`,
`config_matches`, `run_completed`, `approval_usable`, and task checks/pending.
A failed member stops remaining execution; blocked/request_changes receipts are
collected from every member. Rework addresses all blockers and the next round
reviews everyone again. Full recheck reviews everyone. Checks-only reuse requires
a complete same-product/same-config all-approve group from a completed run.

No control mutation tool was added. Authorized local editing uses
`ato agent reviewer TASK_ID --reviewer-id ID --kind KIND` for an existing member;
it requires idle/revision fencing and invalidates changed approvals. Add/remove
members in a new task spec. Capacity errors retain all findings: inspect history
and resolve the capacity/scope issue, never discard blockers or blindly resume.
This extension is implemented in source; tests and deployed-server updates still
require separate authorization. Refresh discovery only after the actual update.

## Optional cluster discovery

When connected to a cluster endpoint, use its discovered schema: submit/validate
require a logical repo alias and a full fixed base commit. Standalone tasks
use `node`; parent tasks supply placement inside the spec. `ato_nodes`
lists allowed node/repo combinations; the controller does not resolve host paths.
The same shared task/request IDs work across endpoints in that cluster. Submission
returns a pending command receipt, not completion. Inspect `ato_status` shared
status, snapshot, observed_at, remote IDs and paginated commands; use reviews/inbox
pagination and artifact/artifact_read for bounded verifiable exports.

Never turn RPC timeout/lease expiry/unknown execution into a new submit or a new
node selection. STOP is durable desired state; its acknowledgement and verified
process exit are separate. Resume creates a new run only after the original is
known idle. Human answer/accept require actual human authority. See the source
checkout's `docs/distributed-control-implementation.md` for the v1 protocol,
known unknown-launch window and migration/rollback boundaries. This cluster
implementation and its tests have not yet been runtime-qualified.

## Parent task details

Use `children` with unique `child_key` values and sibling-key dependencies in
`depends_on`. Supply `max_parallel`. Parent, child and final acceptance share the Observer policy.
The parent contract controls authorization and final acceptance. Each child
worker runs in its own worktree. Keep the submitted graph fixed.

Use the authorized Agent catalog when a project has team configuration. Read
`body.role` and `body.capabilities` from the selected Agent revision using
`ato_team_resources` with `kind: "agent"`, `name` and `revision`. When
available, call the project `agent-preview` with the same pinned
`{name, revision}` as `agent` and the authorized `repo`. Check candidates,
the required `start` or `read_only_review` capability, and any reasons a
candidate is unavailable. The issue dispatch
accepts pinned choices in `agents`, keyed by `child` for workers on a DAG.
The same graph can use native `worker_contract.agent` when the team catalog
is unavailable. In both cases, ATO validates contracts and freezes placement.

The controller call example uses native Codex workers. The interface producer
owns `alpha.txt` and its single-line format. Two independent content authors
can prepare `beta.txt` and `gamma.txt` in parallel. The documentation
integrator consumes the single-line `alpha.txt` interface, so `join` names
`alpha` in `depends_on` and can start while the independent authors are
still working. Final acceptance checks all three source files and verifies
the correspondence between `README.md` and `alpha.txt`. The role rationale
and each consumed file appear in the worker objectives.

The parent status contains `children` and `final_acceptance`. Pass the child
`task_id` to the normal status, inbox, diff, reviews and trace tools. Use
`ato_evidence` with `section` for the input manifest, history or execution.
Use `ato_list` with `parent_task_id` and follow `next_cursor`. Parent STOP
covers all children. A selected `ato_resume` takes a child ID or
`child_task_id` on the parent and uses the frozen contract.

Use `ato_resolve` with a task ID, exact resolved `commit` and durable mutation
key when the retained integration state has been explicitly resolved.
`ato_accept` requires a separate human principal. Pass the current
`product_id`, `run_id`, `generation`, `input_sha256` and actual `evidence`
for the selected child or final verifier. Retain the task IDs and inspect
fresh parent status after answering, resolving or accepting.

In a cluster, supply an `execution_node_id` for every child, and specify
`integration_node_id` and `final_node_id` on the parent spec. All placements
must be configured and authorized. Evidence follows the recorded execution
node. Use the [common call examples](../templates/controller-calls.example.json) and
the [Go call examples](../templates/go-controller-calls.example.json) for task surfaces, action items, and decision receipts.
