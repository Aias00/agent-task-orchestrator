# Go ATO lifecycle trace

A Go CLI command, REST operation, or MCP tool call can return an opaque `ingress_id` in its JSON envelope. REST also sends `X-ATO-Ingress-ID`. MCP HTTP and stdio include the reference in tool results, including validation failures. An HTTP authentication rejection can return a reference without any principal attribution. Repeating an idempotency key for the same authorized submission creates another ingress attempt and keeps the original operation, task, and run or cluster command.

## Queries

```sh
ato trace --ingress INGRESS_ID
ato project trace TASK_ID --full
ato project trace TASK_ID --full --source runtime --cursor 120 --limit 25
ato trace --run-id RUN_ID
ato trace PARENT_ID --source receipts --consumer CONSUMER
ato cluster trace --config controller.json --ingress INGRESS_ID
ato cluster trace --config controller.json --task-id TASK_ID --full
ato cluster trace --config controller.json --task-id PARENT_ID --source streams --cursor 40
ato cluster trace --config controller.json --task-id TASK_ID --source node:42 --cursor 120
ato cluster trace --config controller.json --run-id RUN_ID
```

Use the cursor returned by the source you’re paging. Available sources include local `runtime`, parent `dag` and `receipts`, distributed `controller` and `commands`, and `ingress`. A cluster trace lists the node streams for an authorized task or parent. Use `node_streams_next_cursor` with `--source streams`, or select a stream by its ID to page its events. Parent results also link to each child and final task. A member’s ingress page includes requests for the member and its parent. The original `ato project trace TASK_ID` and cluster trace without full-trace options still use the legacy event response.

The local OS operator can look up local rejected attempts. Cluster lookup uses the configured CLI principal, requires read scope, and checks current task or repository visibility. The cluster operator can use `--ingress ID --internal` with read and maintain scopes. Ingress records store bounded error codes and references. They exclude request bodies, prompts, answers, credentials, native session IDs, and user-supplied correlation headers.

## Reading the evidence

- Ingress outcome describes the transport request. An accepted submission can remain queued or unresolved. A pending attempt has a durable start without a retained response. The lookup can recover a task or run link from an owner record without settling that response.
- DAG checkpoints and command transitions record scheduling, STOP, and reconciliation. Node command reservation and run preparation precede pickup. `runtime_run_owner` witnesses the executor claiming a run. `worker_process_observed` requires the worker adapter’s process-start hook. Native turn events require that adapter’s native turn report. Check-only runs can have verification evidence without a worker.
- Notification dispatch intent records an unresolved send. `notification_sent` records a witnessed queue receipt. Parent receipt acknowledgement is tracked independently for the selected actor and consumer. Neither source supplies evidence that a person read a notification.
- The controller polls each node incarnation’s command journal and runtime events. PostgreSQL stores each page and advances its acknowledgement cursor in one fenced transaction. A retry starts at the last committed cursor. A stream cursor spans generations on the same task and node incarnation. A newer generation invalidates outstanding poll claims. Use the DAG checkpoints and run IDs to attribute individual events. Cached pages remain queryable when the node is offline. `not_reported` means no evidence has arrived, `absent` is a report from the bound node, and `unknown` means the latest observation failed or the previously observed source is unavailable. `observed_idle` describes the last node sample. It does not claim a complete lifecycle.

## Storage and limits

The Go entry points install additive diagnostics tables on the existing request, workflow, node, and cluster stores. Existing business journals remain authoritative. There is no historical backfill. New activity may add evidence to an existing task. A failed diagnostic write cannot authorize or replay an effect.

The ledgers retain up to 20,000 attributed and 1,000 unattributed attempts. Each bucket evicts its oldest finished entry first and preserves pending reservations. Each principal and authority is limited to 300 new attempts per minute, or 60 for unauthenticated traffic. A new task submission or mutation returns `BUSY` before execution when its ingress reservation cannot be recorded. Reads and protocol rejections can lack an ingress reference. A protocol error before an ATO operation is identifiable may have only a transport-level response.

When the business operation has already returned but recording its final ingress outcome fails, the envelope preserves the business result and returns `ingress_state: unconfirmed` with its ingress ID. Look up that reference before retrying. Use the same business idempotency key when retrying a keyed request. An unkeyed local command is a distinct action on every invocation.

The controller cache retains up to 20,000 events per node stream and reports its pruning floor. Offline evidence is limited to the last acknowledged page until the bound node incarnation reports again.
