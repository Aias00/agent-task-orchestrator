# Notification modes

Set `notification_mode` in the instance's `$ATO_HOME/v2/settings.json`. Use
`quiet` for a new configuration. The default `ATO_HOME` is `~/.local/share/ato`.
If only the legacy `tasks.db` is present, the sender uses `$ATO_HOME/settings.json`.

```sh
ato_home="${ATO_HOME:-$HOME/.local/share/ato}"
ato_state_dir="$ato_home/v2"
if [ -f "$ato_home/tasks.db" ] && [ ! -e "$ato_state_dir/ato.db" ]; then
  ato_state_dir="$ato_home"
fi
mkdir -p "$ato_state_dir"
(umask 077; set -C; printf '%s\n' '{"notification_mode":"quiet"}' > "$ato_state_dir/settings.json")
ato system notification-policy
```

The creation example preserves an existing settings file. To change an existing
configuration, edit its JSON object and add or replace the `notification_mode`
property. For example, this configuration permits one milestone summary per
20-minute window.

```json
{
  "notification_mode": "normal",
  "progress_notification_interval_minutes": 20,
  "completion_notification_ttl_hours": 48
}
```

| Mode | Push delivery |
| --- | --- |
| `quiet` | Questions, manual acceptance, confirmed blocks or failures, and final results, including stopped tasks. Routine progress, inactivity reminders, other advisory Watchdog diagnostics, and parent execution-unknown notices are suppressed. |
| `normal` | Also reports running-task milestones and existing Watchdog notices. A standalone summary reports the observed stage, attempt and latest recorded check result. A parent summary reports aggregate child counts and final acceptance status. |
| `verbose` | Also sends periodic progress when the checkpoint stays the same. Standalone summaries include elapsed time and observed activity. Parent summaries can include fresh, bounded activity and check counts. |

## Reading a blocker notice

Read the affected step, impact and suggested owner first. Task references follow
the explanation. Two `WORKER_BLOCKED` reports for the same parent stage can call for different
actions. For example, a permission gap calls for the controller to check the
frozen scope and the available options. A missing verification receipt calls
for independent verification in an authorized environment.

The notice uses the category and any structured facts bound to the current run
and issue. Version 1 worker reports supply a category and free-form details.
They lack a structured reference that identifies the object of the gap. The
notice marks that object as unknown and directs the controller to the current
receipt. Only host receipts bound to the product establish that checks passed.
A commit or push retry can use the verifying run of that product. Oversized
review feedback can still block the handoff to the repair worker.

A pending review budget request asks an authorized person to decide whether
to add rounds and how many. Resuming requires a separate action. Manual
acceptance also requires the appropriate grant. Before delivery, the authority
rechecks pending questions and acceptance against the current decision record.
After the send intent, a matching late receipt can still confirm that attempt.
A suggestion grants no authority to take over or retry.

Workbench routes may include a bounded `summary`, also used for Codex and
Feishu delivery. The sender uses the verified intent, so an older listing can
omit the summary. Fixed templates omit question text, paths, logs and worker
instructions. Missing or mismatched evidence leaves the relevant facts unknown.
Handle member requests through their parent.

## Controller wake hints and reconnect

To opt in, set `"controller_wakeup": true` in the sender's existing
`$ATO_HOME/v2/settings.json`. If `$ATO_HOME/tasks.db` exists and
`$ATO_HOME/v2/ato.db` is absent, the legacy store reads `$ATO_HOME/settings.json`.
For a distributed workflow, edit the parent controller's settings.
Set the boolean to `false` or remove it to restore the default text for future
sends. Existing mode, mute, destination, reminder and retry rules still apply.

- With a local desktop or legacy task store, run `ato system notification-policy`
  on the sender and inspect `data.controller_wakeup`, `notifications_enabled`
  and `notification_mode`.
- On a standalone cluster controller with only a controller configuration and
  ledger, inspect those settings in the scheduler's existing `settings.json`.
  With its actual state directory, the following reads the format switch, whose
  default is `false`.

  ```sh
  ato_state_dir="${ATO_HOME:-$HOME/.local/share/ato}/v2"
  if [ -f "$ato_state_dir/settings.json" ]; then
    jq '.controller_wakeup // false' "$ato_state_dir/settings.json"
  else
    printf '%s\n' false
  fi
  ```

  The scheduler must run with `--parent-notifications` for parent push.
  When push is disabled, run
  `ato cluster inbox --config FILE --aggregate --controller` with the original
  controller file. Use the unconfigured `ato inbox --aggregate --controller`
  for the local desktop or legacy authority.

For an eligible controller-owned failure, stall, workflow exception or
follow-up, a verified Codex route with an available slot can carry a version 1
`controller.wakeup` hint. Its `payload.action_required` is `refresh_status`.
Treat the payload as lookup coordinates. Refresh on the owning authority even
if the message arrived late or twice. Other notices keep their ordinary format.
For an unavailable route, an offline session or a pull-only inbox, use the
read-only catch-up below. Resume the original controller session when available.

Use `ato status TASK_ID --controller-wake` for an explicit preflight, or
`ato cluster status --config FILE --task-id PARENT_ID --controller-wake` on the
controller host. Supply its native ID. The top-level `controller_wake` reports
`source`, `observed_at`, `reachability` and `capabilities`. Check the queue-read
and notification commands separately. An installed binary can still lack a
working queue API. A point-in-time `can_attempt` still requires the Observer to
recheck every send gate. The diagnostic reads the verified route without sending.
Both `capabilities.native_wake_ack` and `capabilities.read_ack` are
`unsupported` on the queue route. Only an explicit owner receipt establishes
a read on the authority.
The command host can differ from a remote execution host. Use the source and
timestamp of each observation and leave unobserved hosts unknown.

Ordinary status and catch-up use stored evidence. Inspect
`notice_follow_through[].controller_wake` in status or `items[].controller_wake`
in catch-up alongside the same occurrence's `responsible`, `reason` and handling
timestamps. Follow `next_step` after verifying the current binding.

| Evidence | What to check next |
| --- | --- |
| `queue_occupied_before_send` | `pending` with `CODEX_QUEUE_OCCUPIED` records an occupied slot before send intent. Check the original controller inbox. A later probe describes a different moment. |
| `delivery_unknown` | Inspect the authority. An ambiguous send stays `unknown` across restart. A matching late receipt may settle it. Avoid replaying that send. |
| `queued_read_unconfirmed` | A matching queue receipt establishes admission. Native wake and read acknowledgment are unsupported on this route. Refresh the occurrence. If its authority supports handling receipts, record an explicit read. |
| `read_unclaimed` | An explicit `read_at` exists. Verify the assigned controller and current user decisions before claiming. |
| `claimed_waiting_progress` | A handling claim exists. Record diagnosis when it starts and verify the current execution evidence. |
| `diagnosing` | Check for authorized progress, open questions and a verified replacement product. A diagnosis receipt records the start of investigation. |
| `resolved`, `superseded`, historical rows | Check the current binding and any `resolution`. Discard obsolete hints. |

The initial `delivery` and `reminder` have separate evidence. A busy reminder can
coexist with a confirmed initial delivery. `native_wake_ack` stays `unknown`.
An explicit owner receipt sets `read` to `explicit`. A claim may exist without
a read. The legacy `controller_takeover` and `read` notification statistics stay
null. `timing` reports seconds for ordered evidence on this occurrence only.
Missing, zero-date, reversed or incomparable evidence yields JSON `null`.
Parent checkpoint time may come from another machine, so the controller omits
that interval. The projection uses the original delivery and handling receipts
independently of the observation time, reminders and later runs.

## Controller follow-through

When the original controller receives a hint, reconnects or restarts, refresh on
the original authority. The following queries also work without a hint.

1. Run the controller inbox scan. Use the same durable consumer for parent
   receipt history. Check the source, `partial`, `missing_sources` and
   `source_errors`. Follow each item's `inspect` coordinates on its own host.
2. Inspect root status. For a member or `__final__`, look up the exact child ID
   through its parent. Match the current occurrence, task, parent, run,
   generation and control epoch. Discard obsolete messages and reconcile gaps.
3. Use the handling commands below only when the original authority supports
   them and the current occurrence is assigned to you. Record `read` after
   inspection, `claim` when you take responsibility, and `diagnose` when
   investigation starts after claiming. Use a distinct request key per action
   and occurrence, and keep that key for retries.
4. Inspect status again. Verify the replacement run, product, checks and review
   before reporting a resolution. Relay decisions to the authorized person.

```sh
ato inbox --aggregate --controller
ato inbox --aggregate --controller --parent-task-id PARENT_ID --consumer coordinator --limit 50
ato status TASK_ID
ato status PARENT_ID --child-task-id CHILD_ID
```

- For a standalone task in a trusted legacy local task ledger, run as the local
  operator and use that task's ID. For a local or enrolled desktop workflow,
  use the parent ID as the owner, including for `__final__`.

  ```sh
  ato receipt-ack TASK_OR_PARENT_ID --follow-through read --occurrence-id OCCURRENCE --request-id read-1
  ato receipt-ack TASK_OR_PARENT_ID --follow-through claim --occurrence-id OCCURRENCE --request-id claim-1
  ato receipt-ack TASK_OR_PARENT_ID --follow-through diagnose --occurrence-id OCCURRENCE --request-id diagnosis-1
  ```

- For a workflow on an explicitly configured controller, use the original file
  and the submitting principal with the required scope and task grants.

  ```sh
  ato cluster inbox --config FILE --aggregate --controller --parent-task-id PARENT_ID --consumer coordinator
  ato cluster status --config FILE --task-id PARENT_ID --child-task-id CHILD_ID
  ato cluster receipt-ack --config FILE --task-id PARENT_ID --follow-through read --occurrence-id OCCURRENCE --request-id read-1
  ato cluster receipt-ack --config FILE --task-id PARENT_ID --follow-through claim --occurrence-id OCCURRENCE --request-id claim-1
  ato cluster receipt-ack --config FILE --task-id PARENT_ID --follow-through diagnose --occurrence-id OCCURRENCE --request-id diagnosis-1
  ```

- For a standalone task admitted to an enrolled desktop or configured cluster,
  use status and the original controller inbox to inspect authorized execution,
  delivery and outstanding decision evidence. Their handling receipt authority
  covers workflows. The standalone task's explicit read, claim and diagnosis
  remain unsupported through that authority. Treat missing handling evidence
  as unknown and use the task's authorized control entry points for any action.

See [Controller reconnect](task-collaboration.md#controller-reconnect) for
receipt cursors and replay.

Status, receipt paging and inbox inspection leave handling evidence and the
consumer cursor intact. An explicit handling receipt records one phase. Every answer,
review budget change, approval, resume, recovery and publication requires its
own current binding and authorization. Preserve STOP and uncertainty fences.
Refresh status again after any stale response.

An unclaimed issue is `pending_confirmation`. Check `responsible` before
claiming. A stale cluster observation can leave responsibility unconfirmed while
the original delivery remains visible. An open question or pending manual
acceptance is `waiting_user`. A recorded answer can return responsibility to the
controller for explicit resume. A live host-check lease, authorized quota wait,
or active conflict repair shows who is handling recovery. When a newer run
replaces the old binding, a late acknowledgment returns `STALE_REQUEST`. The
delivery receipt for an earlier message can still settle. A verified resolution
keeps its original run and product binding through later standalone rechecks.

A parent resume can exhaust its launch attempts before a new run is created.
Status shows `LAUNCH_FAILED` as a separate occurrence linked to the source run,
with the launch attempts consumed. Receipts for the earlier block remain tied
to that earlier occurrence.

The Observer uses `stall_notification_minutes` to space a reminder for an unclaimed
issue and an escalation after a claim has gone quiet. The existing origin and
delivery policy govern both. The Observer rechecks the interval before starting
delivery. A late delivery of the initial notice can defer a queued reminder.
Duplicate claims keep the original timestamp. The task failure mute also
consumes unsent failure reminders. Active execution stall reminders follow the
stall policy. The execution host uses its existing backoff and attempt limit for
witnessed pre-execution transient failures. Once the retry is running, the
Watchdog can still detect a stall. The parent scheduler can retry a read that
revalidates a pinned product. Status shows the recorded retry and remaining
limit. Exhaustion returns the issue to the controller. STOP, unresolved effects,
manual approval and additional review rounds keep their existing controls.

## Compatibility and precedence

An absent setting uses milestone summaries and reports `normal` from
`legacy_default`. The default also suppresses inactivity and routine retry
reminders while work is running. Status and Workbench retain those observations.
Set `"notification_mode": "verbose"` to keep periodic diagnostic pushes, or
explicitly select `normal` to keep milestone summaries and Watchdog reminders.
An unrecognized mode or invalid value retains the `verbose` fallback from
`invalid_settings`. Explicit modes report `settings` as their source.

The progress interval remains 10 minutes when omitted, and an explicit positive
interval still applies to `normal` and `verbose`. Zero disables those summaries.
The separate stall threshold still governs Watchdog observations. Global
notification enablement, repository mutes, destination permissions, and the
existing local per-task failure mute continue to apply. Quiet mode also suppresses
stall pushes through configured notification routes. Workbench and DSH inboxes
remain readable under their existing authorization and inbox filters.

## Sampling and delivery

The execution host applies its own configuration to a standalone task. The local
parent authority or designated cluster controller applies its configuration to
the parent. The first eligible summary follows a full interval measured from run
start or parent creation. For `normal`, the first confirmed checkpoint is eligible,
and subsequent summaries require a change from the last delivered or uncertain
normal checkpoint. Changes within a window may be coalesced. Elapsed time, process samples, test
counts and review response format retries alone do not create milestones. A
parent reports host checks passed and review pending when the check receipt
and review stage are bound to the same member run and turn. A different
verified product can trigger a new summary even when counts stay the same.
The default waits for the current verification receipt. Before sending, the
Observer checks the active stage and task revision against its sample. The
execution ledger rechecks the claimed checkpoint when it records send intent.
Cluster parent summaries require current permission to read the frozen placements.

Only the current progress window is eligible after a restart. A mode change is
read during sampling and again before the Observer records send intent. A
pending optional push can be recorded as `muted` with reason
`NOTIFICATION_MODE_SUPPRESSED`. Each window already recorded for a run or parent
at the same interval stays consumed across mode changes. Existing `sent` and
uncertain `unknown` attempts stay in delivery history. After send intent, later
settings changes apply to future delivery decisions. An upgrade recognizes
the previous normal summary digest for the same destination and checkpoint.
When a legacy parent summary matches, the authority saves the current member
checkpoint so a later run change can trigger a summary even with the same counts.

Quiet or unavailable observations remain available in status, trace and Watchdog
evidence. The policy changes delivery while preserving execution state and event
history. When rolling back to an older authority binary, a queued `normal` summary
may expire because its progress key includes a checkpoint marker. Historical terminal and decision receipts remain readable. Parent exception
delivery compares the bound issue, decision requests and responsible party
when available. A host check lease that expires without a receipt requires
reconciliation and supersedes earlier waiting instructions. A new occurrence
can be delivered after recovery. A send with
an uncertain outcome remains in the outbox for receipt reconciliation.

## Standalone completion backlog

Standalone completion pushes to the originating Codex session expire after 24
hours by default. Set `completion_notification_ttl_hours` to a positive whole
number of hours to override the default. Omitted or invalid values use 24
hours. The Observer reads the setting during polling and before send intent, so
changes take effect without a restart. Age starts when the completion notice is
created and continues to advance while the queue is occupied or a send is retried.

The Observer cancels expired unsent completions with
`COMPLETION_NOTIFICATION_EXPIRED`, even while a session queue is busy. After
recovery or a later poll, it queues one short summary for the expired batch per
repository and originating session. The summary gives the count and UTC time
range. Large backlogs are processed across polls, up to 32 notices per
repository and session in each pass. The summary waits for the scan to finish.
It can absorb additional expirations until the Observer records send intent,
including after an interruption between claiming the summary and beginning
delivery. Global enablement, repository mutes, and destination verification apply
to the summary. A summary with a send intent follows the same receipt and
uncertain-delivery rules as other pushes.

Failures, blocks, open questions, and completions still awaiting manual
acceptance keep their usual delivery rules. Previously sent, uncertain and
cancelled notices keep their recorded dispositions. Use
`ato system status` and read `expired_completion_notifications` for the retained
expiry count. Use `ato list --repo PATH` to find tasks and `ato status TASK_ID` to
read the original result, artifacts, checks and delivery history. Add
`--archived` to the list command to find archived tasks.

## Reading the effective policy

These commands require a local desktop or legacy task store. On a controller
with only a cluster ledger, inspect the sending scheduler's settings and use
the configured preflight described under [Controller wake hints and reconnect](#controller-wake-hints-and-reconnect).

```sh
ato system notification-policy | jq '.data | {
  controller_wakeup, notification_mode, notification_mode_source, notifications_enabled,
  progress_notifications_enabled, progress_notification_interval_minutes,
  stall_notification_minutes, completion_notification_ttl_hours
}'
ato system notification-policy --repo "$REPO_ROOT"
ato system notification-policy --task-id "$TASK_ID"
```

Downstream tools should read these fields from the CLI JSON envelope's `data`
object. `notification_mode` is the effective mode. `progress_notifications_enabled`
reports whether the instance can generate progress summaries before repository,
task, and destination checks. For repository and task queries, use `repo_muted`
and `task_failure_mute_reason` for the applicable mute evidence. Use status,
trace, and the authorized outbox or route receipts to inspect execution or
individual delivery outcomes. [Observer execution policy](observer-execution-policy.md)

## Following a result through delivery

A result can include the settled run, the current product, host checks and the
review verdict. The host resolves those facts against the verifying run and
product. A host-only publication retry can settle the checkout using an earlier
run's verification receipts. Its manual decision binds the active publication
run and the same product. A passed member stage leaves final acceptance to the
parent checkpoint. The parent result uses the final stage's applicable checks,
review and manual approval. Missing evidence appears as unverified.

While a host retry is pending or blocked, status can still show applicable checks
from the verification run. The manual decision opens only after a matching
publication settles successfully. Each successful recheck needs its own decision,
including a checks-only recheck of the same published product. An incomplete
receipt for the current run asks the controller to verify the evidence.
For example, a missing receipt ID or an uncovered manual criterion keeps the
task out of the pending acceptance list and the brief's acceptance actions.
Status points to the evidence, the board shows an unknown phase, and delivery
reminders show manual acceptance as unknown. The existing receipt still
protects the worktree and the unsent result while the controller investigates.

Use `ato status TASK_ID` for the product, checks, review and manual decision.
The `completion_outcome` section includes the latest local landing target, head
and event when available. Use `ato trace TASK_ID` for receipt history. A local Git publication receipt
can establish a task commit and local landing. A bound push receipt can also
confirm the push or an observed remote result. An existing `ato project land`
command can record a later landing or push. For targets previously registered
with `ato project remote-delivery intent`, a reconciliation can establish that
the target contains the product, lacks the commit, or is absent. The first
conclusive observation and later changes can update the notice while manual
acceptance is still open. A transport failure leaves the previous conclusive
observation in the notice and appears separately in the reconciliation history.

Only configured Git steps and explicitly recorded delivery actions appear. Remote
ancestry establishes presence on the target branch. Hosted PR merge, push, and
deployment each require their own evidence. The task contract has no deployment
step. Keep deployment receipts in the system that performed the deployment.
These notices initiate no publication action. [Local remote delivery receipts](go/remote-delivery.md)

Example before the change

> ATO task finished. Check status for artifacts and results.

Example with a pending decision

> Run settled. Host checks and review passed for the current product. One manual acceptance item remains. Delivery is pending. An authorized reviewer needs to accept the product. Use `ato status TASK_ID` for the receipt.

Example after a later reconciliation

> Manual acceptance recorded. The registered remote target contains the product's commit. No decision is needed. Use `ato status TASK_ID` for the product and delivery history.

Polling again with the same material result retains one delivery per route. The
native Codex origin and a subscription to that session share coverage for the
same parent result or member decision. An unsent old prompt can become stale
after acceptance, a new run, or a delivery update. A receipt for an already
issued send can still settle that attempt. Legacy rows remain readable and their
recorded delivery states are retained. A Feishu receipt from polling covers the
original result and later delivery updates have their own send intents.
If a landing or remote update arrives during manual acceptance, a destination
subscribed to both events can receive the prompt and the subsequent accepted
result once each. A late receipt still belongs to its original attempt.

## Measuring notification activity

```sh
ato system notification-stats
ato system notification-stats --since 2027-01-01T00:00:00Z --until 2027-01-02T00:00:00Z
```

The read-only command uses the current local task notification outbox. It counts
retained rows once, by their latest disposition in the half-open UTC interval
`[since, until)`. The default is seven days through the current time. The
figures cover the local SQLite ledger, with no aggregation of board routes,
external delivery journals, cluster authorities, or other hosts. `sent` requires
a stored channel receipt. It measures channel confirmation. `read` and
`controller_takeover` are null in this report.

Categories cover decisions, exceptions, delivery, progress, and unclassified
legacy rows. An open, run-bound request for more review rounds counts as a
decision for local parent members and the final stage. An old completion row without its decision category
is unclassified. `confirmed_duplicate_suppressions` counts retained explicit
cancellations due to a coalesced failure or an already covered origin delivery.
It is null when the window has no such evidence. Suppressions that left no
disposition are outside the measure, including progress candidates coalesced
before enqueue. Expirations and mutes retain their own dispositions.

In the synthetic result replay, an acceptance is replayed twice and the same
remote result is observed twice. The opened decision, the accepted result and
the remote result each have one origin outbox row. The decision is cancelled
before send when acceptance arrives, and the two material results are retained.
Five follow-up inputs yield two result updates. Forwarding every input in this
fixture would yield five messages, including one with no decisive evidence.
The comparison measures fixture behavior. Historical savings require separate
delivery evidence.

`reconcile_uncertain_delivery_receipts` points to uncertain channel evidence.
Open the affected task's status or its authorized route receipts before retrying.
`consider_milestone_or_quiet_mode` appears when confirmed progress is at least
as frequent as all other confirmed notices combined. Compare `notification-policy`
with the intended audience and select `normal` for milestone summaries or
`quiet` for decisions and results. The command leaves settings as they are.
