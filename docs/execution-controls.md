# Worker capabilities and execution controls

`ato agent doctor` reports the built-in `worker_capabilities` registry. Each
entry binds a provider and task transport to the adapter's actual protocol
and declares support for live input and quota recovery. The existing
diagnostics report installation and availability on the current host. DSH
still uses the default task transport and reports its headless NDJSON
protocol. Frozen agent selections and legacy capability declarations retain
their existing wire format.

Each newly prepared run records an execution-environment snapshot in the run
ledger transaction. Status exposes it under
`execution_evidence.execution_environment`. Use the existing execution evidence
run selector for a specific retained run. The snapshot records the frozen
spec digest, run kind, host platform and architecture, execution policy,
verification mode, and declared sandbox and network settings. Its digest is
bound to the task, run, node instance, and generation when applicable. Worker
launch and cleanup observations are reported separately as they occur. Older
runs continue to use their existing environment evidence. A malformed or
misbound snapshot is withheld from status and rejected by an explicit
environment evidence request.

## Action policy

Add an optional `action_policy` object to the host's existing `settings.json`.
The CLI loads settings at startup. Restart a long-running controller or
execution node to apply a changed policy.

```json
{
  "action_policy": {
    "version": 1,
    "actions": {
      "task_admission": "ALLOW",
      "host_check": "ASK",
      "git_publication": "DENY"
    }
  }
}
```

- `task_admission` gates fresh standalone and DAG submissions on the local
  host or cluster controller. Existing DAG members and retained submission
  receipts use their original admission.
- `host_check` gates task acceptance commands on the execution host,
  including delegated checks at their destination. Manual acceptance criteria
  keep their existing decision flow.
- `git_publication` gates manual task landing and automatic host finalization,
  including pushes. Configure it on the execution host and on a controller
  that admits manual landing. An existing automatic push claim can still be
  observed and settled without issuing a new push.

Omitted actions default to `ALLOW`, subject to the existing grants, fences,
and acceptance checks. `DENY` returns `FORBIDDEN`. `ASK` returns the same code
with operator-approval guidance and records one exact pending action in the
normal task inbox. Inspect it with `ato inbox --aggregate` or
`ato status TASK_ID --details`, then answer and resume the task.

```sh
ato inbox --aggregate
ato answer REQUEST_ID --task-id TASK_ID --answer approve
ato resume TASK_ID --foreground
```

Use `--answer decline` to persist a refusal for that exact operation. An
approval is bound to the task owner, frozen spec, input snapshot, product and
publication target. A changed candidate creates a new question. Host-check
approval resumes the retained candidate in verification-only mode, so the
worker is not dispatched again. Existing settings files and requests remain
compatible. `ALLOW` and `DENY` keep their prior behavior, and no request field
can approve or override a host rule.
