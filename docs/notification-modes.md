# Notification modes

Set `notification_mode` in the instance's `$ATO_HOME/v2/settings.json`. Use
`quiet` for a new configuration. With `ATO_HOME` unset, the settings file is
`~/.local/share/ato/v2/settings.json`.

```sh
ato_state_dir="${ATO_HOME:-$HOME/.local/share/ato}/v2"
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
the explanation. Two `WORKER_BLOCKED` reports for the same parent stage can call
for different actions.

- A worker reports that installer changes touch a protected area. The controller
  checks the frozen scope and alternatives. You decide whether to expand the
  scope if a change is essential.
- A worker reports missing PostgreSQL verification receipts. The controller can
  arrange an independent check in an authorized environment and keep the receipt.
  No decision is currently requested.

The topic comes from the current structured gap and its category. Observations
may describe finished work. Ambiguous, masked or oversized details fall back to
a broader explanation. Only host receipts bound to the product establish that
checks passed. A commit or push retry can use the verifying run of that product.
Oversized review feedback can still block the handoff to the repair worker.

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

## Compatibility and precedence

An absent setting keeps the legacy periodic behavior, reported as `verbose`
from `legacy_default`. An unrecognized mode or invalid value keeps the same
behavior and reports `invalid_settings`. Installations without a mode have no
reliable marker that distinguishes a new instance from a legacy instance.
Selecting any of the three values explicitly reports `settings` as the source.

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
normal checkpoint. Changes within a window may be coalesced. Cluster parent
summaries require current permission to read the frozen placements.

Only the current progress window is eligible after a restart. A mode change is
read during sampling and again before the Observer records send intent. A
pending optional push can be recorded as `muted` with reason
`NOTIFICATION_MODE_SUPPRESSED`. Each window already recorded for a run or parent
at the same interval stays consumed across mode changes. Existing `sent` and
uncertain `unknown` attempts stay in delivery history. After send intent, later
settings changes apply to future delivery decisions.

Quiet or unavailable observations remain available in status, trace and Watchdog
evidence. The policy changes delivery while preserving execution state and event
history. When rolling back to an older authority binary, a queued `normal` summary
may expire because its progress key includes a checkpoint marker. Existing
terminal and decision notices use their original keys.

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

```sh
ato system notification-policy | jq '.data | {
  notification_mode, notification_mode_source, notifications_enabled,
  progress_notifications_enabled, progress_notification_interval_minutes,
  stall_notification_minutes, completion_notification_ttl_hours
}'
ato system notification-policy --repo "$REPO_ROOT"
ato system notification-policy --task-id "$TASK_ID"
```

Downstream tools should read these fields from the CLI JSON envelope's `data`
object. `notification_mode` is the effective mode. `progress_notifications_enabled`
reports whether the instance can generate periodic progress before repository,
task, and destination checks. For repository and task queries, use `repo_muted`
and `task_failure_mute_reason` for the applicable mute evidence. Use status,
trace, and the authorized outbox or route receipts to inspect execution or
individual delivery outcomes. [Observer execution policy](observer-execution-policy.md)
