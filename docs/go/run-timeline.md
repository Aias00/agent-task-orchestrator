# Run timeline

Use the existing trace or evidence operation to read a run from its first retained event.

```sh
ato project evidence "$task" --section trace --trace-version 1 --run-id "$run" --limit 20
ato project trace "$task" --page-cursor "$next_cursor"
ato project trace "$task" --page-cursor "$checkpoint_cursor"
ato project evidence "$task" --section trace --run-id "$run" --event-id "$event" --source-instance "$source_instance"
```

Cluster CLI calls use `ato cluster evidence --config … --task-id …` with the same options. REST accepts the corresponding snake-case query parameters on `GET /api/v1/tasks/{task_id}/trace` and `GET /api/v1/tasks/{task_id}/evidence?section=trace`. MCP accepts them on `ato_trace` and `ato_evidence`. Use the existing `child_task_id` selector or address the member task directly.

- The first page fixes a task event watermark. Pages contain at most 20 events in ascending ID order. A run filter selects that run throughout the window. Copy `next_cursor` to `page_cursor` until the response gives a `checkpoint_cursor`. The checkpoint opens a fresh window after the watermark. Keep the checkpoint after an empty window to poll again.
- Cursors are opaque and expire after 24 hours. A continuation carries its run filter, which may be omitted on the request. Each read checks current access. Replaying a page continuation as the same authorized principal returns the same window and event rows at the same page size. A different principal, task, repository, member generation or requested run cannot use that continuation.
- A point read uses `event_id` and optionally `run_id` and `source_instance` from the event's `evidence_ref`. It can locate older events beyond the recent 200. Within the authorized task, a mismatched run or another task's event ID returns `NOT_FOUND`. A changed expected source calls for resynchronization. Point reads take no paging parameters.
- `source` identifies the execution node or local ledger. For run-filtered windows, `lifecycle` reports recorded dispatch and start references, the run ledger's settled outcome when present, and which facts are unobserved. For member tasks, `generation` identifies the authorized member binding. The event projection carries IDs, kinds, times and references. Private, transient native-input grant records stay out of this timeline.
- A run-filtered window includes `execution_environment_ref` when the source recorded that run's policy declaration within the window. Pass its `task_id`, `section`, `run_id` and `source_instance` to evidence to read the run's process and cleanup observations. [Run environment evidence](../zh/go/run-environment.md)
- A temporarily unavailable source returns `gap.reason=source_unavailable` with the node's last observation time when available. Retry the same cursor once the source reconnects. A registered node with no local task evidence returns `source_unobserved`. For `resync_required`, discard the cursor and open a new window after refreshing task status.

Requests with only the historical numeric `cursor` and/or `limit` keep the numeric response. Requests without trace options keep recent-200 behavior. In a versioned request, a numeric `cursor` sets a new initial lower bound. It cannot be combined with `page_cursor`.

Versioned reads use two private files alongside the SQLite ledger. `<database>.timeline-key` identifies the ledger source. `<database>.timeline-cursor-key` authenticates cursors and is created on the first versioned read by a writable process. Keep both across ordinary restarts. After upgrading from a version that used only `.timeline-key`, open a versioned timeline page before the first restore so existing cursors can still be authenticated.

File replacement and a changed or missing watermark invalidate continuations. When restoring SQLite **in place**, stop services using the ledger, keep `<database>.timeline-cursor-key`, and remove `<database>.timeline-key` before reopening the restored database. This also invalidates continuations whose watermark is present in the restored image. A fresh first-page request recreates the source file. Authorized, authentic old cursors receive an empty `source_changed` response with `resync_required=true` and no continuation, even if another client already opened a fresh page.

Use [stall diagnosis and the takeover brief](stall-diagnosis.md) for a read-only summary bound to one run.
