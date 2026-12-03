# Recover, unknown, and human paths

## Unknown execution

When status shows `execution_unknown` or checkpoint reasons such as `EXECUTION_UNKNOWN`, the controller has not verified process disposal. **Unknown is not retried automatically** and IDs are not replaced.

Recover is explicit:

```bash
ato recover <task-id> \
  --run-id <run> \
  --recovery-token <sha256> \
  --evidence-sha256 <sha256> \
  [--request-id <idempotency>]
```

The command maps to `ports.OpRecover` (human scope). It records the operator reconciliation against the specific run evidence; it does not start a new attempt. A stopping local parent can reconcile an invalidating child whose own STOP is recorded. The request must match the current epoch, generation, child and run. The scheduler can then finish the pending invalidation.

## Worker temporary directory cleanup

For macOS Codex workers using a private socket directory, inspect the
`worker_finished` event in `ato project trace <task-id>`. If removal fails,
`temp_cleanup.state` is `failed`, `temp_cleanup.reason` describes the failure,
and `temp_cleanup.directory` identifies the original directory by basename.
The event retains the worker's reported
status and exit code, and host checks proceed on a completed result.
Confirm the directory still belongs to the run before manual cleanup.

## Human questions and acceptance

```bash
ato inbox <task-id>
ato answer <task-id> --question-id <q> --answer "…" [--request-id …]
ato accept <task-id> [--request-id …]
```

Child/final acceptance requires product binding fields supplied by the integration codec; standalone acceptance follows SQLite product witnesses.

## Check-history and UP-07A

`ato status --check-history` and `GET /api/v1/tasks/{id}?check_history=true` attach check receipts and shadow `verification_plan` rows. Shadow rows are **read-only**; they do not skip host checks or authorize reuse.

## Time limits

Durable runs do not inherit HTTP/MCP request deadlines. Transport calls use short bounded contexts; long work continues under observer_only policy with activity files and PID/birth witnesses.
