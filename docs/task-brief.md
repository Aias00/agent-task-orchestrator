# Read a task brief and replay changes

`ato brief` starts with visible questions, manual acceptance, and blockers.
Workflow rows group their visible members and point to the member that needs
attention. Other rows report the current task state, any available activity
observation, the original goal when the visible lineage identifies one, the
latest visible event reference, and a query to run next. An observed standalone
run can also report its recorded stage and attempt.

```sh
ato brief
ato brief --repo .
ato brief --repo . --expand
ato brief --limit 3
```

The default JSON response targets 3,072 bytes, including its ATO envelope.
`--expand` shows longer objective excerpts and up to 32 rows within a larger
budget. Identifiers remain whole. `considered` counts authorized, unarchived
groups examined. `omitted` counts examined groups left out of the output and
`unknown` counts examined groups with unresolved state or activity.
`partial: true` means discovery reached the local scan limit and the counts are
lower bounds. Discovery examines up to 512 standalone tasks and 512 workflows.
Use `ato list` to browse the full local ledger. An activity of
`quiet` means a fresh, matching Watchdog sample recorded a stall.
`unknown` means the brief lacks a matching observation. Read the task's status
for a fuller view of worker activity. Pending actions describe recorded task
state. Existing grants still govern any answer, acceptance, or recovery.

The local CLI uses the trusted OS operator. `--repo .` resolves the current Git
checkout root to its canonical repository and selects tasks bound to it.
Repository briefs include original goals from that repository. With an
existing server configuration, `ato brief --config FILE` uses its stdio
principal and `--repo ALIAS` independently checks a named repository grant.
The same `--config FILE` option applies to changes and single-event reads.
Read-only startup uses existing local ledgers. Cluster controllers and remote
execution nodes keep their current query interfaces.

## Follow one task

```sh
TASK_ID=$(ato brief | jq -er '.data.tasks[0].task_id')
ato status "$TASK_ID"
page=$(ato status "$TASK_ID" --since 0 --limit 20)
printf '%s\n' "$page" | jq '.data | {events, next_cursor, has_more, gap}'
cursor=$(printf '%s\n' "$page" | jq -er '.data.next_cursor')
ato status "$TASK_ID" --since "$cursor" --limit 20
```

`--since 0` starts a replay. Each page contains events strictly after its
cursor, in the authoritative sequence's ascending order. The default limit
is 50 and the maximum is 100. Persist `next_cursor` after applying the page.
An empty page preserves the supplied cursor, including when polling after
catching up. `has_more` reflects the same read as that page. Concurrent inserts
can appear on the next page or poll. A retry of a cursor can include events
appended since the prior call, so consumers should key entries by
`event_id`. Run changes and equal or earlier wall-clock timestamps do not
reset the sequence. Internal coordination rows and events beyond the caller's
grants are filtered before pagination.

Standalone task and member status use the local runtime ledger
(`sqlite:TASK_ID:SEQUENCE`). Workflow status uses the workflow checkpoint ledger
(`dag:PARENT_ID:SEQUENCE`). That stream includes the visible checkpoints for
its members and preserves each checkpoint's subject in `task_id`. Query a
member separately for its execution events. The runtime and workflow ledgers
have independent sequences.

A missing, out-of-range or wrong-scope cursor yields `resync_required`, a
`gap.reason`, and a query in `next`. Read current status and replay from zero
to rebuild the local event view. Existing cursors still present in the owner
ledger remain valid across runs. An older workflow ledger without checkpoint
recording can return `history_unavailable`. A valid anchor confirms presence in
the current local ledger. After restoring or replacing a ledger, replay from
zero to rebuild state. Numeric IDs from the legacy runtime trace require a
known task binding and source. Use qualified IDs for persisted cursors.

## Open the evidence behind a change

```sh
event=$(printf '%s\n' "$page" | jq -er '.data.events[0].event_id')
ato evidence "$event"
seq=$(printf '%s\n' "$page" | jq -er '.data.events[0].cursor')
ato evidence "$seq" --task-id "$TASK_ID"
ato project evidence "$TASK_ID" --section checks
```

`ato evidence` selects one authorized event, with its sequence, timestamp,
task, run when known, and allowed fields such as a check outcome or workflow
generation. The task flag is required for a bare numeric ID. Gap and evidence
responses omit command arguments, paths, prompts, credentials, and free-text
decision content. Historical receipts with unfamiliar kinds retain their
sequence and use `unclassified_event`. For existing section-level reads, see
[CLI and specification reference](cli-and-spec.md#commands).

The existing `ato status TASK_ID`, `ato trace`, and `ato project evidence`
forms keep their previous contracts.

## Read the same view from the workbench

`ports.TaskBriefReader` is implemented by the local query backend and takes an
existing caller on each read.

```go
brief, err := reader.TaskBrief(ctx, caller, ports.TaskBriefRequest{Repo: &alias})
page, err := reader.TaskChanges(ctx, caller, ports.TaskChangesRequest{
    Task: taskID, Since: "0", Limit: 20,
})
entry, err := reader.TaskEvent(ctx, caller, ports.TaskEventRequest{
    Task: taskID, Event: page.Events[0].EventID,
})
```

Check for a nonempty page before selecting its first event. The JSON endpoints
use the normal ATO envelope with the corresponding result in `data`.
The signed-in workbench uses the same paths with `/workbench` prepended.

```sh
curl --fail --silent --show-error -H "Authorization: Bearer $ATO_TOKEN" \
  "$ATO_URL/api/v1/brief?repo=$REPO_ALIAS&expand=true"
curl --fail --silent --show-error -H "Authorization: Bearer $ATO_TOKEN" \
  "$ATO_URL/api/v1/tasks/$TASK_ID/changes?since=$cursor&limit=20"
curl --fail --silent --show-error -H "Authorization: Bearer $ATO_TOKEN" \
  "$ATO_URL/api/v1/tasks/$TASK_ID/events/$event"
```

Use the task that owns the stream in the URL. For a DAG event this is the
parent identifier contained in the event ID. Reuse a cursor with the same
principal and task scope. Replay after a grants change so that newly visible
older events can be applied.
