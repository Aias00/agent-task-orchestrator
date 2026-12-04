# CLI & Specification Reference

## Commands

| Command | Description |
| --- | --- |
| `ato open [--print-url]` | Open the execution workbench in the default browser on macOS or Linux. Use `--print-url` in a terminal without a desktop. The default is `http://127.0.0.1:8765/workbench/board/`. For a remote workbench, set `ATO_WORKBENCH_URL` or save its full URL in `~/.config/ato/workbench-url` (under `$XDG_CONFIG_HOME/ato/` when set). The environment variable takes precedence. |
| `ato serve --config FILE [--host ADDRESS] [--port PORT]` | Optional authenticated REST and MCP Streamable HTTP listener, default `127.0.0.1:8765`; requires server extra |
| `ato serve`, `ato cluster serve`, `ato node serve` with `--config FILE --uds ABSOLUTE_PATH` | HTTP over a private Unix socket, exclusive with TCP/TLS options. [Colocated Apache example](colocated-http.md) |
| `ato mcp --stdio --config FILE` | Official SDK MCP over local stdio using the host-configured principal |
| `ato run --repo PATH --spec FILE [--request-id KEY] [--foreground]` | Submit a standalone task or a parent with children. Foreground is for standalone tasks |
| `ato run --repo PATH --spec FILE --after TASK_ID [--request-id KEY]` | Queue a standalone task behind another local standalone task in the same Git repository |
| `ato guest-test -- COMMAND [ARG ...]` | Run tests from the current Git worktree in a configured [macOS test VM](macos-guest-test.md) |
| `ato list [--repo PATH] [--parent-task-id ID] [--cursor ID] [--limit N]` | Page through authorized tasks or one parent's children |
| `ato status TASK_ID [--check-history]` | Inspect task state, execution, per-criterion evidence, latest checks, review, product, notifications, and watchdog. Add check history to inspect individual rounds. |
| `ato stop TASK_ID` | Durably request STOP and verify owned execution cleanup |
| `ato resume TASK_ID [--child-task-id ID]` | Continue a task under its recorded contract. Standalone tasks also accept `--foreground` |
| `ato inbox [--task-id ID] [--child-task-id ID]` | List open human questions across tasks or in one task |
| `ato answer REQUEST_ID --answer TEXT` | Record a user reply to an open question |
| `ato accept TASK_ID [--evidence FILE]` | Record human acceptance. Parent/child acceptance binds the product, run, generation and input digest |
| `ato project close-foreground TASK_ID --run-id RUN_ID --operator NAME --delivery-repo REPO --commit OID --static-review EVIDENCE --product-tests RESULT` | Record an operator's external delivery for a stopped local standalone task. [Go CLI procedure](host-validation-handoff.md#登记前台接管结案) |
| `ato project validate --repo PATH --spec FILE` | Preview the normalized spec digest, declared validation scopes, and the parent evidence plan |
| `ato project diff TASK_ID [--stat]` | Show structured diff summary (and unified patch unless `--stat`) |
| `ato project trace TASK_ID` | Show bounded task lifecycle event timeline |
| `ato project reviews TASK_ID [--group-id N] [--member-id ID] [--section NAME] [--cursor N] [--limit N]` | Paginated group/member evidence; see joint-review history below |
| `ato project recheck TASK_ID [--checks-only]` | Re-run frozen host checks (and reviewer unless `--checks-only`) |
| `ato project cleanup PARENT_ID [--confirm]` | Preview parent-owned worktrees, or archive and remove eligible worktrees after confirmation |
| `ato project cleanup TASK_ID --confirm` | Retain the standalone task product and remove its worktree |
| `ato agent doctor [--probe-versions]` | Inspect local Codex, Claude, Cursor, AGY, and Pi CLI availability |
| `ato agent binding TASK_ID` | Inspect task origin, worker adapter, and reviewer config |
| `ato agent reviewer TASK_ID --kind KIND [--reviewer-id ID] [--model M] [--effort E]` | Select or change task reviewer |
| `ato agent ask TASK_ID --kind K --question Q --reason R` | Open a human question in `ato inbox` |
| `ato system status` | Inspect v2 runtime, Observer heartbeat, and notification counts |
| `ato system notification-policy [--repo PATH]` | Inspect global notification and repo mute policy |
| `ato system observer-start` / `observer-stop` | Start or stop the background Observer/Watchdog daemon |

`ato project evidence TASK_ID` reads task evidence, with `--section` to select a
manifest, history, spec, execution, checks, diff, reviews or trace. Use the child ID or
`--child-task-id` on the parent to select the execution. `ato resolve TASK_ID
--commit SHA` records a retained integration conflict resolution.

Use `ato cluster validate` and `ato cluster submit` for the shared cluster, plus
`ato cluster status/list/stop/resume/inbox/answer/accept/resolve/evidence`.
[Parent submissions and control examples](parent-child-tasks.md) cover both backends.

For a local parent, `ato project cleanup PARENT_ID` lists execution, integration,
and repair worktrees with their generations, committed paths, pending changes,
recorded products, and planned actions. Stop a parent before cleaning up
worktrees it can still schedule. Worktrees with active execution or unverified
ownership remain listed with a reason.

Add `--confirm` to archive eligible checkouts. Each receipt gives the path to
a private, standalone Git checkout containing the worktree files, raw index,
and Git objects needed for recovery. Copy the archive directory, including
`.git`, to a new location to recover it, then inspect `git status` and
`git diff --cached` there. The archive includes untracked and ignored files.
The original repository retains bound product commits and historical reads.
Run the confirmed command again after a partial failure to settle prepared
receipts. A checkout that changes after its archive was prepared is kept
alongside the existing receipt. The preview also shows completed receipts.
Cleanup of a current generation supersedes resuming that parent's existing
checkouts.

An `--after` submission freezes its own spec and base at submission. The local
Observer admits it after the predecessor has verified and settled, and after
earlier queued work in the repository can proceed. Use `ato system observer-start`
for automatic dispatch. `status` and `list` show the predecessor, queue order,
and any current wait reason. `stop` cancels pending work. A local `resume` must
pass the same admission checks, and can retry work left waiting for dispatch.
Pending work remains bound to the ATO release that queued it.
Other standalone submissions continue to use their existing isolated worktree
admission.

## Task Specification (`schema_version: 1`)

The CLI reads a spec file with a repository path as shown below. The optional
[MCP/API entrypoints](mcp-api.md) instead take inline JSON with `spec.repo` equal
to an explicitly allowed repository **alias**, and reject extra writable roots.
REST mutations require `Idempotency-Key`; MCP mutations require `request_id`.
They reuse the same validation, executor and durable state. Single-task endpoints do not expose
arbitrary file reads, shell dispatch, accept, cleanup, merge, deploy or recheck.
Recheck runs checks and remains outside API v1. Bot control and human question
answer authority use separate credentials; all task access is repository-scoped.

```json
{
  "schema_version": 1,
  "repo": "/path/to/repo",
  "base_ref": "HEAD",
  "worker_contract": {
    "objective": "Implement feature X with unit tests",
    "scope": "Only files under src/ and tests/",
    "authorization": "Local edits and test execution only",
    "agent": {"kind": "codex"},
    "sandbox": "workspace-write",
    "max_attempts": 3,
    "acceptance": [
      {
        "id": "unit-tests",
        "kind": "command",
        "description": "Test suite passes",
        "checks": [["go", "test", "./..."]]
      }
    ]
  },
  "reviewer": {
    "agent": {"kind": "codex"},
    "max_review_rounds": 10
  },
  "guardrails": {
    "protected_paths": ["README.md"],
    "forbid_delete_paths": ["tests"]
  },
  "worktree": {
    "shared_env_links": [".venv"]
  }
}
```

Supported worker kinds include `codex`, `claude`, `cursor`, `pi`, and [`dsh`](dsh-worker.md).
Supported reviewer kinds are `codex`, `claude`, `agy`, and the opt-in
[Codex ACP Reviewer](acpx-reviewer.md) (`codex_acpx`).
For a Codex worker, an explicit `worker_contract.agent.model` or
`worker_contract.model` takes precedence over the local
`codex_worker_default_model` and the submitting Codex session model, in that
order. Codex-origin runs still inherit applicable session approval, sandbox
and reasoning settings.

To disable user-configured MCP servers for new Codex workers on one host, set
`"codex_worker_disabled_mcp_servers": ["basic-memory"]` in its
`$ATO_HOME/v2/settings.json` (default `~/.local/share/ato/v2/settings.json`).
Both batch and app-server workers apply this at startup. The list refers to
server IDs registered in that worker's `$CODEX_HOME/config.toml`. Remove the
entry to inherit the Codex setting again.

On macOS, set `"codex_worker_local_socket_dirs": []` in the same host settings
to let workspace-write workers run local socket tests. ATO enables Codex's
managed network proxy for the worker, permits loopback connections, and gives
Unix sockets access to the worktree and a short private `TMPDIR`. The worker's
Go temporary files and build cache also use that directory. Additional
absolute directories in the list allow binding and connecting to sockets
throughout those directories. For suites that hard-code macOS `/tmp`, use
`["/private/tmp"]`. The proxy's domain policy controls external destinations.
An explicit task `permissions.network_access` takes precedence. Remove the
setting to restore the default. This uses Codex CLI 0.171.0 proxy configuration.

A standalone spec can authorize a host commit by setting
`worker_contract.commit_on_completion` to `true`. The default is `false`.
Validation reports the effective option. For enabled tasks, status and trace
report the verified product, source run and publication receipt. See
[host Git finalization](host-git-finalization.md).

For new specs, omit `timeout_seconds` on the worker and any reviewer.
Validation and fresh execution status show `execution_policy: "observer_only"`
and `execution_deadline: null`. Resume uses the existing task and worktree.
The deprecated `--timeout-seconds` option can be retained by older clients as
metadata. The run history and trace preserve the frozen value and its source
when present. A historical `repeated_worker_timeout` still summarizes two or
more consecutive settled worker runs with the same recorded timeout. A new
run uses the Observer policy regardless of the frozen value.
[Observer execution policy](observer-execution-policy.md)

The `pi` worker runs `pi --mode json --print` under the [outer sandbox](ubuntu.md) with `pi-path-guard.mjs` (see [internal/provider/assets/pi-path-guard.mjs](../internal/provider/assets/pi-path-guard.mjs)).

Cursor is supported only as a worker (`"agent": {"kind": "cursor"}`), with no
Cursor coordinator/controller or reviewer. Executable lookup uses `ATO_CURSOR_BIN`,
then `CTASK_CURSOR_BIN`, then `cursor-agent` on PATH or in the managed CLI directory;
it does not select a generic `agent` binary or shell alias. Set
`ATO_SUBMISSION_KIND=cursor` for Cursor submissions to suppress ambient Codex origin IDs.
Optional model names support parameter lists, for example
`claude-opus-4-8[context=1m,effort=high,fast=false]` (maximum 256 characters,
no whitespace, quotes, control characters, or leading `-`).

The Cursor worker runs `cursor-agent -p --output-format stream-json` under the
[outer sandbox](ubuntu.md). Read-only tasks also use `--mode plan`; workspace-write tasks use
`--workspace`, `--trust`, and `--force`. The outer sandbox restricts writes to the
worktree (excluding sensitive paths such as `.git`, `.env`, and `.cursor`), task
runtime, and native `~/.cursor` state; read-only tasks cannot write the worktree.
Cursor's nested sandbox is disabled only inside this outer sandbox. Missing sandbox
support blocks the task with `UNSUPPORTED_CAPABILITY`. Final output must contain a
valid worker result JSON object, optionally enclosed in a single JSON code fence.


## Rework, retries, and no progress

`reviewer.max_review_rounds` defaults to **10** (integer range **1..50**), including
reviewers selected with `ato agent reviewer`. This limits review turns, including
the initial review. A `request_changes` verdict continues normal rework while
progress is made; reaching the limit blocks with `REVIEW_CHANGES_REQUESTED`.
Previous blocker findings are supplied to the next reviewer turn.

`worker_contract.max_attempts` (default 3) caps execution failures separately from
review rework. Only a failed worker execution increments `execution_failures`;
exhaustion blocks with `WORKER_FAILED`. Guardrail and independent check failures
use a separate `verification_failures` repair counter with the same cap, reset
once both pass and execution advances to review. Normal review rework consumes
neither failure budget. Exhausted command checks and failed rechecks settle as
`blocked` with reason `CHECKS_FAILED`. Status keeps the product, latest receipts,
and a recovery command. The existing failure notification policy applies.

Set `worker_contract.verification_policy` to `fingerprint_v1` when freezing a task
to enable one automatic rework per verification fingerprint across resumes.
The current run must also have remaining `verification_failures` capacity.
`observe_v1` shows attribution and records dispositions while using the existing
retry rules. Omitting the field has the same behavior and preserves the
original canonical document and digest.

Under `fingerprint_v1`, a structured launch failure from the execution host,
such as a missing check command on its PATH, blocks with
`VERIFICATION_ENVIRONMENT`. Restore the prerequisite and use `recheck` on the
retained candidate. These rechecks count separately from worker rework.
An ambiguous invocation can run one auxiliary probe of the same frozen argv
on the candidate. The original receipt determines the acceptance result.

Optional `worker_contract.max_no_progress_rounds` defaults at runtime to **2**
(integer range **1..10**). Omission adds no field to the normalized contract,
preserving the existing canonical spec and digest. The first failure or blocker
round establishes a baseline (streak 0). Consecutive identical execution, check,
or guardrail failures on an unchanged tree increase the streak. Review rework
also increases it when all previous blockers remain, even if the tree changed;
blockers are matched by file, category, and case/whitespace-normalized title.
Resolving a previous blocker resets the review streak. At streak 1, worker
feedback warns about the repeated issue. At the configured limit the run pauses
with `status=blocked`, `reason=REPEATED_NO_PROGRESS`, an actionable next step, a
trace event, and a failure notice. If command checks reach their repair cap on
the same turn, they settle with `CHECKS_FAILED`. Inspect the issue before resuming.

`stage` exposes the category (`implement`, `execution_failure`, `review_rework`,
`verification_repair`, `verification_environment`, or `repeated_no_progress`), monotonic `turn`/`attempts`,
independent counters and limits, `progress_made`, `repeated_kind`, and
`repeated_items`. Runtime directories use `attempt-{turn}` across all cycles.
Watchdog's advisory `EXECUTION_FAILURE_RETRY` signals repeated execution failures;
healthy review rework produces no failure alert. `REPEATED_NO_PROGRESS` signals a
repeat from streak 1 or a run paused for that reason. `UNHANDLED_FAILURE` includes
the failure category. Watchdog does not itself stop or resume execution.

Once a terminal task has a matching successful sample and no active or pending
alerts, Watchdog reports `state="settled"`. Cached settled samples stay settled
even after the 180-second freshness window; changed tasks require a new sample.

## Worker validation scope

Set the optional `worker_contract.validation_scope` to `focused` for a set of
packages or scenarios, or to `full` when the worker needs the complete suite.
Declare the exact commands as ordered argv arrays in `worker_contract.acceptance`.
For example, a focused Go worker could declare `["go", "test", "./internal/contract"]`.
A workflow can pair focused children with the parent command
`["go", "test", "-race", "./..."]` for final verification of the integrated
product. The same fields work with other toolchains.

`ato project validate`, `ato cluster validate`, and the corresponding REST and MCP operations show
`validation_scope` and `acceptance` when a spec declares a scope. A workflow
with a scope on the parent or any child shows the final acceptance at the top
level and each child's acceptance under `children`, keyed by `child_key`.
Each contract declares its own scope. An omitted scope stays absent from the
frozen spec and preserves its previous execution behavior and digest.

Parent validation also returns an `evidence_plan` in parent criterion order.
Each entry identifies the parent criterion and its verification kind. A
`child_mapped` entry lists every contributing `child_key`, `criterion_id`, and
`kind` declared through child `covers_parent` references. The `children`
summary includes their criterion descriptions and any command argv arrays.
Set `final_only: true` on a parent acceptance criterion to declare that all
evidence for it is planned at final acceptance. Child criteria cannot map to
that ID. With neither declaration, the entry shows `unmapped` and an advisory
hint, including for older specs. Validation reads the plan without executing
checks. Independent final acceptance still applies every parent criterion to
the integrated product.

The worker receives the frozen scope and commands on initial dispatch and
resume. When authorized to self-validate, it can reuse an equivalent check
already running against the same inputs in its worktree. The execution host
applies the existing acceptance rules to every declared command, including a
full-suite command under `focused`, and records its own receipts. Resume,
retry and final verification use the frozen commands.

## Check receipts and recovery

`ato status TASK_ID` lists every frozen acceptance item in `criterion_evidence`
in spec order. Each entry gives `criterion_id`, `kind`, `description`, `state`
(`passed`, `failed`, or `pending`), `reason`, and `evidence`. A recorded result
identifies its source and includes available receipt, run, attempt, product and
base identifiers. A pending entry can reference older evidence with a reason
such as `superseded_check`, `snapshot_mismatch`, or `unbound_receipt`.
ATO observes the snapshot between commands in a criterion. If the snapshot
changes while those commands run, the receipt is retained with
`check_changed_snapshot` and the criterion stays pending.

The latest recorded `checks` round can describe an earlier run or product.
Use `criterion_evidence` to confirm which receipts apply to the current product
and frozen criteria. Review the execution-host diagnostic when a check could
not start. [Worker handoff and host validation](host-validation-handoff.md)

`verification_ledger` reports the policy, the most recent recorded disposition,
and per-fingerprint evidence and counters. Each disposition records the
candidate, input revision, run and verification attempt. Its issues include
the attribution, responsible party, basis, and available receipt references.
`ato status TASK_ID --check-history` includes disposition history and environment
recheck references. The execution host owns the ledger. Cluster status can
display the last reported ledger from the controller's status snapshot.

Use a manual item for a result that must come from another platform. In this
example, `completed` describes execution and Ubuntu still needs verification.

```json
{
  "status": "completed",
  "criterion_evidence": [
    {
      "criterion_id": "macos",
      "kind": "command",
      "description": "Run the local macOS suite",
      "state": "passed",
      "reason": null,
      "evidence": {
        "source": "host_check",
        "state": "passed",
        "receipt_id": "<receipt hash>",
        "run_id": "<run ID>",
        "attempt": 1,
        "product_id": "<product ID>",
        "base_commit": "<base commit>"
      }
    },
    {
      "criterion_id": "ubuntu",
      "kind": "manual",
      "description": "Verify the suite on Ubuntu",
      "state": "pending",
      "reason": "no_evidence",
      "evidence": null
    }
  ]
}
```

`checks` continues to show the latest recorded verification round.
`ato status TASK_ID --check-history` adds `check_history` with criterion states
and receipt IDs grouped by Run and worker attempt. Recheck starts a new Run with
attempt 1. Failed checks also show the command index, process code, and return
code. For older receipts, the attempt and diagnostic can be `null`. The bounded
`ato project trace TASK_ID` timeline identifies each new `checks_finished` event
by Run, attempt, pass marker, and `failed_criteria`.

After correcting a check failure, run `ato project recheck TASK_ID`. A passing
recheck clears `CHECKS_FAILED` when required review also passes.
`--checks-only` can reuse a recorded approval from a completed Run for the same
product fingerprint and effective reviewer configuration. When required approval
is missing or cannot be linked to this product and reviewer, run a full recheck.
An applicable rejection remains a review block. Manual acceptance stays a
separate optional receipt recorded with `ato accept` after completion.
It attests to all frozen manual items for the recorded product. Record it once
the manual requirements are verified, optionally with `--evidence FILE`.
The receipt remains applicable after a recheck of the same product and base.

Historical advisory completions appear as `blocked` with
`legacy_advisory_completion: true` while retaining their recorded Run outcomes
and delivery history. Any previously recorded manual receipt is visible under
`legacy_acceptance`. With the worktree present, recheck or resume to recover.
`time_policy` and `advisory_checks` are retired: they are no longer defaults or
fields in `ato system status`. Existing settings files may still contain these
keys; loading them remains supported, but neither key affects execution.
Independent check failures block completion regardless of old settings.

## Querying an AGY-origin task

Submit with `ATO_SUBMISSION_KIND=agy ato run --repo PATH --spec FILE` and keep
the returned `data.task_id`. In the AGY-origin session, run
`ato status TASK_ID` and read `data.status`, `data.reason`, `data.checks`,
`data.product`, and `data.next_step`. For a lost Task ID, use
`ato list --repo PATH`. For synchronous use, add `--foreground` to submission.
The CLI exit code and JSON `ok` describe the command itself. The Task result
appears in `data.status`. AGY-origin tasks report
`completion_notification.state: unsupported`. See the
[delivery architecture](architecture.md#origin-session-delivery).


## Joint-review configuration and history

ATO sends each read-only reviewer an inline package identifying the Run,
frozen spec, actual base commit, and product. It includes the frozen objective,
scope, authorization and guardrails, acceptance definitions and current
evidence, and a cumulative diff from the base through the working copy. The
diff includes committed changes and non-ignored untracked files. The package
reports gaps such as size limits, binary content, symlinks and redactions,
with read-only inspection methods where the reviewer has access. A worker
repair or a full recheck collects material for the product under review.

New reviewer receipts retain the overall technical `verdict` and also include
`assessments`. Each assessment has a `conclusion` of `pass`, `fail`, or
`needs_evidence` and a `summary`. The overall verdict continues to govern
technical review. Either `needs_evidence` conclusion requires an entry in
`missing_evidence`. Human acceptance is recorded separately.

```json
{
  "requirements": {"conclusion": "needs_evidence", "summary": "The Ubuntu result is pending."},
  "code_quality": {"conclusion": "pass", "summary": "The cumulative changes were inspected."},
  "missing_evidence": ["ubuntu: provide the Ubuntu suite receipt for this product"]
}
```

Read the assessments in the `review` object from `ato status` for a single
reviewer, or in each
member's history for a panel. For cross-review responses, read
`revised_assessments` on the member summary or `assessments` on the member's
`revised_findings` page. Historical receipts may lack assessments.

`reviewer` accepts either the existing single `agent` configuration or a panel
with 2–8 uniquely named `members`; these forms cannot be mixed. See
[the design and implementation mapping](joint-review.md) and
[the complete example](../examples/joint-review.json). All members are mandatory,
execute sequentially and use `policy: "all"`. Shared and member checklists both
apply. `max_review_rounds` counts full panel rounds (default 10, range 1..50).
Each member retains the ordinary reviewer kind/model/effort/session validation.
Each member runs under the Observer execution policy.

Set `reviewer.cross_review: true` with one AGY member and one native Codex CLI
member to exchange findings and collect revised verdicts on the same product.
The two initial reviews and two responses count as one round. See the
[AGY + Codex specification](../examples/cross-review.json) and
[exchange rules](joint-review.md#agy-与-codex-双向回应).

`status.review` keeps its single-reviewer shape. Panels use `review_panel`, with
configuration, legacy timeout metadata, member states, current member, group verdict and
counts. `complete` means the entire group produced valid results, not that the
Task passed. Inspect `run_completed`, `config_matches`, `approval_usable` and the
Task's checks/status/acceptance. Incomplete groups never supply approval.
A crashed group remains durable evidence and is reported as incomplete while
its original member states are retained. Resume creates a new run and reviews
all members again. `recheck --checks-only` can reuse only a complete all-approve
group with identical product/configuration and a successfully completed run.

History defaults to groups in ascending ID order. `limit` is 1..20 (default 20),
`cursor` is a nonnegative integer (default 0). Follow `next_cursor` until null:

```sh
ato project reviews TASK_ID --limit 10
ato project reviews TASK_ID --group-id 12 --section members
ato project reviews TASK_ID --group-id 12 --section findings --cursor 0 --limit 10
ato project reviews TASK_ID --group-id 12 --member-id security --section findings
ato project reviews TASK_ID --group-id 12 --member-id security --section checked_items
ato project reviews TASK_ID --group-id 12 --section residual_risks
ato project reviews TASK_ID --section legacy
ato project reviews TASK_ID --review-id 3 --section findings
ato project reviews TASK_ID --group-id 13 --section responses
ato project reviews TASK_ID --group-id 13 --member-id codex --section revised_findings
```

The groups/legacy cursors are last-seen DB IDs; selected evidence uses array
offsets. Keep the same task, filters and section across pages. Member details
include the complete summary/configuration and evidence counts. Raw member
findings remain separate from the aggregate; aggregate sources contain
`member_id` and the original `finding_id` within that group. To read an incomplete
group's available findings, select its completed/error member explicitly. ACP
members also expose bounded dispatch/delivery/cleanup facts; native sessions and
runtime logs remain private. Findings are never silently truncated.

`ato agent binding TASK_ID` shows every member configuration. Updating an existing
panel requires `--reviewer-id ID`; it cannot silently become a single reviewer.
Updates require idle state and revision/worktree fencing and revalidate the entire
configuration. A changed completed task becomes `REVIEW_REQUIRED`. Member addition
or removal belongs in a new task spec. Full recheck invokes the whole panel.

The implementation is present in source; tests and deployment await separate
user authorization. See [the pending acceptance report](joint-review-implementation.md).

## Runtime controls and worker evidence

Use `ato system runtime-status` to inspect maintenance and running process
identity. `ato system drain --mode drain` pauses new work, and `--mode open`
reopens admission. Existing STOP and status commands remain available.
`ato recover TASK --run-id RUN --recovery-token SHA256 --evidence-sha256 SHA256
--request-id KEY` records a human reconciliation from an unresolved task's
status. An explicitly authorized resume remains separate.

Read worker statistics with `ato project evidence TASK --section runtime`.
Use `--section usage` or `--section incidents` for cursor pages. Select a
child for page-level evidence under a parent. Per-task opt-in Codex stdio is
`worker_contract.agent: {"kind":"codex","transport":"app_server"}`.
See [runtime reliability](runtime-reliability.md) for operating boundaries.
