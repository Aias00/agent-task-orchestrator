# Observer execution policy

ATO sets no wall-clock deadline on a task run. This covers standalone and
child workers, Codex app-server turns, single and panel reviewers including
ACP and AGY, and each independent host acceptance command, including final
verification and recheck. A run can continue until a trusted result, explicit
STOP, or a concrete runtime, permission or protocol failure. Retry counts,
repeated failure/no-progress round limits, product checks, reviewer tripwires,
child generations and human acceptance still apply.

## Submit, resume and read history

Omit `timeout_seconds` from worker and reviewer specs and from resume arguments
on CLI, REST, MCP and cluster. Validate and fresh status report
`execution_policy: "observer_only"` and `execution_deadline: null` at the
appropriate execution scope. `timeout_seconds` and `--timeout-seconds` remain
deprecated metadata inputs. If supplied, values are retained where the
interface records legacy metadata. They never become a runner, reviewer or
check deadline. Parent/child resume accepts the old field without altering the
frozen contract or scheduling parameters. The integer storage bound applies
only to the metadata.

New normalization does not synthesize the former defaults. Existing frozen
documents, SHA-256 values, request arguments and receipts, run columns and
historical `TIMEOUT` events retain their recorded values. For a cluster task
frozen before the policy change whose worktree has yet to be prepared, the
execution node reproduces the historical normalization and checks its digest
before using the frozen document. A replay with the original key returns the
original receipt. Use fresh status for current facts. A separately authorized
resume creates a run on the upgraded executor under this policy.

For standalone Codex app-server and Pi batch runs, `run_history` shows recognized
failure causes and records the delivery disposition for each run. Pi uses the
final assistant error in a settled event stream to recognize model-not-found,
upstream HTTP 502 and TLS connection reset errors. Earlier runs without recorded
cause and binding evidence remain unclassified for delivery. When the same
destination already has a witnessed send attempt for the same provider, model,
and cause within the retry episode, the next notice records `FAILURE_COALESCED`.
The lookup follows the task's own runs and the predecessor chain up to each
explicitly linked source run. Observer fallback uses the same rule. A different cause or destination, or
missing provider evidence, remains eligible for delivery. A successful worker
run or confirmed STOP ends the episode. Manually reconciling uncertain
execution records the operator's evidence and permits a resume.
[Link an explicit replacement task](cli-and-spec.md#replace-a-standalone-task).

## Read observations

The existing Observer drives Watchdog on the execution host. Start it with
`ato system observer-start`. The node launcher starts the same Observer under
its own ATO home. Each ATO home serves one Observer database. Set
`"observer_sample_seconds": 60` in the host's `$ATO_HOME/v2/settings.json` to
change the target interval for each task (whole seconds, 1–3600, default 60).
The setting is read at Observer startup. Samples are serialized and bounded,
so a busy host can deliver them later than the target cadence.

Read `watchdog.observation` for standalone tasks, and `observation` on cluster
status and parent child/final views. These fields qualify the time and source
of the sample.

| State | Evidence |
| --- | --- |
| `active` | A matching run owner was observed alive. There is no comparable recent sample. |
| `progressing` | Two comparable samples show a changed phase, output or correlated tool event timestamp, check receipt, or worktree summary. Output activity alone does not establish progress toward acceptance. |
| `quiet` | A matching run owner was still alive, with no measured change between samples. Silent tools or long model calls can legitimately do this. |
| `exited` | The run is settled or the recorded owner incarnation is gone. Check `execution_verified` and the run state before concluding that the outcome or subprocess cleanup is known. |
| `unknown` | The current sample or a required process witness is absent, stale or mismatched. |
| `observer_unavailable` | Observer is stopped, mismatched, or its heartbeat is stale. |
| `node_unreachable` | The control plane has no fresh node heartbeat or node RPC failed. The last sample remains historical evidence. |

Samples record the Run ID, phase, stage, owner and subprocess startup identities
and disposition, available ACP bridge/peer and Codex turn facts, activity time
and sample time. The output marker is a throttled timestamp with no captured
text. Elapsed time and accumulated sampled activity remain diagnostic fields.
Cluster status also records the node ID, node observation timestamp and
heartbeat. PID probes occur on the execution node.

Watchdog may persist a deduplicated alert when it finds an actual fault or
unverified ownership. It can also alert on a sustained quiet interval with a
verified live owner. Long elapsed time, quiet samples, and an Observer outage
do not issue STOP, start a replacement, clear unknown execution, or release
capacity. The Observer can exit or restart while execution continues.
It resumes sampling current runs and reuses stored alert and delivery receipts.
An ambiguous alert send stays `unknown`. Unsettled dispatches with a lost owner
use the existing STOP, cleanup and human recovery flow. Elapsed time alone
cannot prove that a live process is deadlocked.

## Short operations and provider behavior

Connection and individual control RPC timeouts, startup/handshake,
dispatch approval, STOP grace, cleanup, locks and lease fencing remain bounded.
A node RPC timeout leaves the same run and its reservation unresolved. The
native Codex start/terminal stream and ACP prompt can remain open for model
generation. Native steering acknowledgements and interruption have separate
short deadlines. The ACP bridge supplies a short setup timeout and disables the
prompt timer using the audited fork's zero timeout value. Fast diagnostics, observation subprocesses, Git metadata operations and
artifact transport retain their own bounded waits.

ATO omits AGY's `--print-timeout`. The installed AGY CLI's defaults and the
limits of model providers, adapters and transport peers still apply.
Context limits, quotas, credentials, provider failures and external policy
can end an invocation. ATO records the reported failure and keeps the existing
evidence-based retry and recovery gates.

## Upgrade and compatibility

A source or package update cannot change an execution deadline already held
by an older live process. A compatible controller can inspect it, and the
owner witness identifies whether it declares `observer_only`. An older owner
may still enforce its original limit. Finish that run or use authorized STOP
and reconciliation before resuming under the new executor.

In an authorized rollout, update the installed CLI/executor package, Observer,
local REST/MCP services and cluster control, scheduler and node services that
launch work. Check their runtime identities and rediscover MCP tools. New
cluster dispatch requires a node that advertises the policy. Coordinate any
prerequisite migrations from older releases using the [runtime handover
procedure](runtime-reliability.md#maintenance-and-controller-handover). This
policy adds no database schema change and does not migrate frozen records.

## Running-task notifications in the Go runtime

With the Observer running and an eligible Codex origin, ATO sends one status
summary per running task every 10 minutes by default. In the instance's
`$ATO_HOME/v2/settings.json`, set `"progress_notification_interval_minutes": 20`
for a 20-minute cadence, or set it to `0` to turn off periodic summaries.
Missing settings use the default. The Observer reads changes during sampling
and delivery. Inspect the effective interval with `ato system notification-policy`.
Global notification and repository mute settings also apply.

Use the full local Task ID to mute, inspect, or unmute failure notifications.

```sh
ato system notification-policy --task-id "$TASK_ID" --mute-failures
ato system notification-policy --task-id "$TASK_ID"
ato system notification-policy --task-id "$TASK_ID" --unmute-failures
```

The response reports the saved setting in `task_failure_muted` and the first
applicable policy in `task_failure_mute_reason`. The setting applies to
the local Observer's origin failure notice and its `UNHANDLED_FAILURE` watchdog
fallback. It persists across Observer restarts and later runs of the same task.
Other task IDs, questions, completions, stops, and ordinary progress follow
their existing policy. Failure diagnostics remain available in status and trace.

Muting records pending and claimed failures as `muted` up to the point where
the outbox commits send intent. Receipts already marked `sent` or `unknown`
retain their delivery history. Unmuting allows new failures under the current
repository and global settings. Suppressed notices stay muted in history.

When a local standalone task from a Codex session reaches `stopped`, ATO
queues one stop notice for its originating session. The notice identifies
the task and its run when one exists. Repeated STOP requests share the
same notice. A recovery that confirms a previously unresolved STOP queues the
notice in the same transaction as the recovery receipt. This also works with
periodic summaries disabled.

A standalone run's first summary is due after a full interval. Local and
cluster parent authorities send one aggregate with passed and running child
counts and final acceptance status while the parent is running. The parent
cadence is measured from parent creation. Cluster delivery requires the
scheduler's parent notification loop on the controller. Each host uses its
own instance settings. Sampling, dispatch, and queue availability affect
delivery time. Only the current interval is eligible after downtime. A new
standalone run has its own clock, and a settled run's queued summary expires.

Set `"stall_notification_minutes": 30` in the execution host's
`$ATO_HOME/v2/settings.json` to configure when Watchdog reports that a run is
still alive and has shown no visible progress. The default is 30 minutes.
The setting accepts positive whole minutes and uses the default for invalid
values. It applies while `progress_notification_interval_minutes` is `0`.
Check the effective local settings using `ato system notification-policy`.

Watchdog requires at least two consecutive quiet intervals with comparable
live-owner, phase, output, check receipt, and worktree observations. A gap
greater than twice the sample interval, an unavailable sample, or a restart
requires fresh observations before the duration can qualify again. After an
alert, a gap alone preserves that quiet occurrence. Observed activity or a
stage change can end it and allow one reminder for a later quiet period in
the same run. Watchdog records `EXECUTION_STALLED`. For a bound destination
select `stalled` in the [notification route](zh/go/board-notifications.md).
