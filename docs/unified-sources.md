# Compatibility with existing task sources and controls

Use [ordinary task commands and enrollment](sqlite-controller.md) to add
execution nodes to a deployment. The same controller authorizes admissions,
commands, questions and acceptance across all its nodes. Use an unqualified
task ID, or `--node west` for placement. Keep the same listener and credentials.

The registry below supports historical qualified links and explicit queries
across separately operated deployments. A joined read owns no admissions,
leases or command receipts. Removing a registry entry can break old links.
Inventory those links and verify their [migration mappings](zh/single-control-migration.md)
before withdrawing the compatibility entry. A missing or conflicting mapping
must be reconciled at the original authority.

On an enrolled desktop, ordinary task calls use the installation's
[controller](sqlite-controller.md). A bare task ID resolves in that
deployment. Explicit legacy selectors and qualified links use the configured
registry and must agree. A missing binding fails the lookup. A node filter
on a list applies to that read alone.

For compatibility with an existing registry, set
`ATO_SOURCES_FILE` in the operator's CLI session to the absolute path of a
private JSON file. The file must belong to the current user with mode 0600
or 0400. Use a physical path without symlinks. Keep this operator setting
outside task repositories. The launcher, worker, reviewer and host check
environments filter the registry variable and copies of its path using
the existing controller credential rules.

```json
{
  "local": "desk",
  "clusters": [
    {
      "id": "team",
      "origin": "https://controller.example.invalid",
      "token_env": "ATO_SERVER_TOKEN_TEAM"
    }
  ]
}
```

`local` names the deployment selected by the ordinary local layout. It can be omitted for a controller-only client. A node journal excludes
the worker ledger. Retained cluster execution rows also stay under their
controller's authority. Each controller ID must match the authenticated
`/health` cluster identity. Keep IDs stable across endpoint moves. Configure
each authority once. A second controller for the same cluster shares that ID.

Use an HTTPS origin with a host allowed by the controller. A private CA can
be selected by absolute `ca_file`. Choose one existing server-principal
credential mechanism, an `ATO_SERVER_TOKEN_*` variable or a private absolute
`token_file`. Give that principal read scope and the required repository
grants. TLS verification applies to every request. The client rejects redirects
and ignores proxy environment variables. The controller applies its own grants
on each request. The local source uses the trusted CLI caller. Its execution
board reads an existing collaboration database in read-only mode with the
local project control ID. Guest membership and issue and task sharing apply
to standalone overviews. A collaboration database that fails to open or
verify its control binding makes that source unavailable. Standalone ledgers
without a collaboration database need no migration.

## Choose a deployment

| Scheduling | Storage and placement |
| --- | --- |
| One person on one computer | Use the automatically enrolled SQLite controller and its local execution node. Open the default board. |
| One controller host with remote nodes | Choose [controller SQLite](sqlite-controller.md). Keep the scheduler and database on that host. Workers connect over HTTPS. |
| Multiple controller hosts sharing one cluster | Use one PostgreSQL authority with the same cluster ID and policy on each host. Register that cluster once at its service origin. |

A task source identifies its owner. A node names the execution site.
Choose the storage binding at initialization and preserve it across restarts.
Only separately registered deployments participate in compatibility reads.
The source-qualified examples below assume that historical registry.

## Reading tasks and decisions

```sh
ato list --limit 20
ato list --repo @demo
ato list --source team --node east --repo @demo
ato list --source team --cursor "$TEAM_PAGE" --limit 10
ato status "team:$PARENT_ID" --child-task-id "$CHILD_ID"
ato status "$TASK_ID" --source desk --check-history
ato list --parent-task-id "desk:$PARENT_ID"
ato inbox --aggregate --limit 20
ato inbox --aggregate --parent-task-id "desk:$PARENT_ID"
ato inbox --aggregate --source team --node east
ato inbox "desk:$PARENT_ID" --child-task-id "$CHILD_ID"
```

The JSON envelope and native task IDs are preserved. Unified results add
`task_source`, `task_ref` (`source:task-id`) and, where applicable,
`parent_task_ref`. Dependency links include both the native ID and the qualified reference.
Keep the authority with dependent IDs, runs and occurrences.
The native `source` in an action item identifies the original observation
site. A node assignment, checkpoint, or local replica ID cannot change task
ownership. Two independent authorities may have the same task ID. A bare ID
must resolve uniquely among authorized responses. On `TASK_ID_COLLISION`,
supply a qualified ID or `--source`. This also applies to `--parent-task-id`
when an authorized standalone task has the same ID as a parent elsewhere.
Parent and member selectors must agree.
Use a qualified target during an outage.

A repository path and local history views select the standalone source.
`--repo @ALIAS` checks the alias in each authority's namespace. On unified
`list` and `inbox --aggregate`, `--node` selects controllers and filters
by execution node within each controller. Plain
`inbox` without a target keeps the local question view. Targeted inbox
preserves question text, kind (including `review_budget`), occurrence,
member binding and the original numeric cursor. Use aggregate inbox for
cross-authority pending decisions and inspect parent status for the blocker.
`status --config` and `status --since` retain their local principal and
event semantics.

Unified lists use task ID then source ID order. Use the returned opaque
`next_cursor` with the same selectors. Pages default to 50 rows and accept
1–100. Each list continuation advances only the consumed IDs per source.
Each continuation reauthorizes the read and checks the principal, credential
and effective controller grants at every contributing source, including a
successful empty repository page. Changing a source type, the resolved local
ledger or repository, or any of these authorization bindings invalidates the
cursor. Replacing a SQLite file or redirecting a home symlink to another
ledger also invalidates it. The cursor carries a combined digest and
per-source positions.
Aggregate paging rereads the authorized action pages and binds continuation
to the principal, credential, effective grants, visible items, freshness and
gaps at each contributing source. On `STALE_REQUEST`, restart from
the first page. Concurrent changes remain governed by each authority's
read consistency.

Check `partial`, `source_errors` and the original `missing_sources` or
`unavailable` fields before interpreting results. A partial count covers the
available observations. Transport failures suppress continuation. Retry or
select a healthy authority. An empty page with a failed authority returns an
error. A stale observation retains its original freshness and decision binding.
Inspect the owning service before acting.

## Integration boundary

`internal/transport/sources.Select` resolves source qualifiers and filters before
the CLI opens local storage or loads controller credentials. `Set.Query` applies
that selection to preauthorized readers. CLI composition
binds the standalone Gateway and authenticated controller REST readers. The
Gateway retains validation, presentation and redaction. Status overviews use
the existing execution board projection. Aggregate inbox uses each authority's
ActionItems reader. For list pagination the client sends `ATO-List-View: v1`
on the list GET. The controller returns a keyed `view_digest` over the caller,
effective grants and selectors, independent of the row limit and cursor.
Controllers supporting aggregate continuations accept
`ATO-Action-View: v1` on the action-items GET and return an opaque
`view_digest` even for empty pages. The digest uses the native cursor's
authorized observation and a separate HMAC label. Both headers are opt-in.
Older controllers can contribute single-page results. A merged result
requiring a continuation
returns `UNSUPPORTED_CAPABILITY` if any participating controller lacks
this binding. The join has no ledger, dispatch, or mutation capability.

## REST, MCP and execution workbench reads

For cross-deployment compatibility only, an operator can enroll an individual reader by adding `task_sources`
inside that reader's existing `principals` entry. The object has the same
format as the example above. Name the local authority and reserve `all` for
the aggregate selector. Give each remote its own read credential for the
**same principal name** on the controller. The controller owns the grants
for that identity, including repository and node visibility. The gateway
checks the incoming principal and tool profile first. Each local read uses the
incoming caller. The server loads credentials only from its own configuration.
Use the existing private credential files or separate server token variables.
After a policy or token change, reload the server configuration.

Controllers must support the identity check. The gateway checks authenticated
health against the configured cluster and sends `ATO-Task-Principal` on task
GETs. A controller compares that value with the authenticated principal and
echoes it on success. A mismatched token fails closed. Browser reads also
carry `ATO-Board-Read: v1` for the controller's workbench projection.
Enable the execution board on both services to join board pages.

Use `source=all` to combine authorized sources. Use one ID to select an
authority. A qualified task reference selects its owner. Unqualified reads
without a selector retain the native routes, IDs and cursors. REST and MCP
discovery describe the extra fields for enrolled callers. For example:

```text
GET /api/v1/tasks?source=all&limit=20
GET /api/v1/tasks?source=team&node=east
GET /api/v1/tasks/team:{task_id}
GET /api/v1/tasks/desk:{parent_id}?child_task_id={member_id}
GET /api/v1/tasks/team:{task_id}/trace
GET /api/v1/tasks/desk:{task_id}/activity
GET /api/v1/tasks/desk:{task_id}/inbox
GET /api/v1/action-items?source=all
GET /api/v1/execution-board?source=all
GET /api/v1/execution-board?source=team&node=east
GET /api/v1/execution-board?root_task_id=desk:{parent_id}
```

Replace placeholders with native IDs. A targeted inbox returns the owning
authority's original question evidence and occurrence. Use action items
for the aggregate inbox. Keep trace, activity, project and member cursors
at one selected source. Use a root's qualified reference for the next member
page. Project IDs are authority-local. The workbench session API accepts the
same selectors on its enabled task reads under `/workbench/api/v1/`.
Its board capabilities report only the caller's configured IDs in
`task_sources`. Board groups, roots, members, final acceptance, public
dependencies and observation gaps carry source-bound references.
Keep the native IDs, run, generation and decision evidence together.
For example, read the member named by `task_ref` under its `root_task_ref`
using the root in the URL and the member in `child_task_id`.

The board's source menu and node filter scope reads together. For example,
`/workbench/board/?source=team&node=east` selects one controller and node.
A task link uses `/workbench/board/tasks/{root}/{member}?source=team`.
A detail opened from a filtered board can carry `board_source` for the
return link. Each detail, parent checkpoint and member page uses the task's
own source. Unqualified links retain native resolution. Equal IDs at different
authorities select independent cards and histories.

For MCP use the same argument names on existing tools including `ato_list`,
`ato_status`, `ato_trace`, and `ato_action_items`. The execution board
tool is `ato_execution_board` when enabled. These read selectors grant access only to an authorized view. Controls use
the original authority through the routing described below.

The status tool accepts `command_cursor` and `command_limit` for a selected
controller. The gateway applies the original MCP restrictions before
forwarding. A controller confirms that it served the requested MCP status
format, including its authorized `live_activity` summary.

Joined boards use the native order with the source ID breaking ties.
Counts and insights include each visible authority's authorized facts.
`node_sources` relates node aliases to their authorities. Observation gaps
keep the original timestamps and codes. A missing authority results in
`partial` and `source_errors` when other data is available. Partial counts
reflect only available observations. Restart pagination after a source
error, a policy change, or `STALE_REQUEST`. A scoped failure returns the
owner's error, including 401 or 403. Each poll and conditional GET performs
fresh authorized reads. ETags bind the principal, policy, selectors, sources
and rendered observations. A failed source has no cached fallback.
Discard earlier cards on access loss, expired continuations or query changes.
On recovery read the first page again.

Board continuations bind every owner's authorized root set and effective
policy, including owners still at the beginning or already at the end.
Temporal views also bind the chosen timestamp. Treat the joined cursor as an
opaque string and URL-encode it on GET. Its size grows with the registry and
is bounded at 512 KiB. Native cursors retain their 1024-byte bound. A root
lookup across several authorities requires positive evidence of each board
route's capability and principal before interpreting a missing root.
Controllers serving joined board reads must support the authority view digest.

The controller refreshes open decisions from current node status bound to
the placed task, run and member generation. An empty current set replaces
the prior observation. After contact loss, `pending_current: false` marks an
unconfirmed question set. A confirmed set has `pending_current: true` and
`pending: []` records a confirmed empty set. Decision references retain the original occurrence
ID and use the public task ID at the controller boundary.

A current open `review_budget` decision is reported as
`awaiting_review_budget` with human responsibility. The blocker,
review evidence, question reference and next step identify the outstanding
decision. An operator can inspect the inbox for the original findings and
question. Active review follows the current execution stage. Answering,
resuming or stopping still requires the original authorization and occurrence.

The workbench checks status again for a detail or preview. A decision can
open or close without changing the run or generation. Status supplies the
current owner, reason, guidance and observation time. A settled review stage
can remain in run history after the operator answers. Losing contact clears
the decision instructions until a bound current read confirms them again.
Workbench answer references require both the personal inbox grant and the
owner's grant. A reader can still inspect the blocker without an inbox read.

The main board, member continuations, details and activity share revocation
signals. A 401 from the activity fallback retires the session's cached pages,
validators and outstanding reads. A 403 retires the affected source and any
aggregate containing it. An activity 404 can also mean that repository
access was revoked. The page clears the same data, then checks the task
with its original source. Only a fresh authorized read can restore details.
A delayed response, including a conditional 304, cannot restore the retired page.
The default collection and the registered local source share the same authority.
When a detail is open, the collection pauses its background polling. The
visible detail rechecks its own authority every 15 seconds and when the tab
becomes visible again. A denied read cancels this timer. After repository
access returns, a manual refresh reconnects the activity stream. If status
succeeds on a server without activity support, the page shows the newly
authorized detail with an activity-unavailable notice.

Each authenticated workbench page receives an opaque login identifier.
The workbench sends it in `ATO-Board-Session` on API requests, including
capability checks and writes. EventSource uses the `board_session` query
parameter because it cannot set headers. The service checks the session
cookie and rejects a mismatched identifier before executing the request.
The identifier grants no access by itself. Older clients can omit it.
Opening a new login invalidates the old page on its next session check.
Reload the page to start a fresh view with the new login.

During a review refresh the workbench hides the previous guidance and
disables submission. It retains drafts and request keys for both answers
and additional task inputs, together with pending receipt lookups, across
a transient read failure within the same login, source, task, run and generation.
After a successful refresh it can verify the original receipt even when the
question has closed. In direct and expanded member views, an additional input
stays bound to its parent and member while the board is unavailable. The editor
reappears with the original request key after a fresh authorized read confirms
the binding. A binding change, access denial, or confirmed loss of input
permission clears the draft and retry, even if the login can still read the
task. Focus checks and automatic and manual detail refreshes apply the same
answer grant. Losing that grant cancels receipt reads and clears the answer
transaction, including when the login still has read access.

For personal workbench reads of status, action items and the execution
board, the gateway sends the controller an `ATO-Board-Access` header.
The header uses `v2-read` or a `v2-` prefix followed by the granted
permissions in order (`answer`, `control`, `recover`), separated by hyphens.
For example, `v2-answer-recover` carries the two human permissions.
Standalone and member status request and publish node recovery evidence
only when both authorities permit recovery. The controller checks
its own grants and echoes the requested limit. A missing or mismatched
acknowledgment returns `UNSUPPORTED_CAPABILITY` for that source. Upgrade
controllers before enabling these joined workbench reads. Ordinary REST
and MCP clients need no additional headers.

The effective grant applies before filtering, counting or paging assignments.
A reader without answer access sees `pending_restricted: true` alongside
`pending_current: true` for a confirmed set. The response omits `pending`
and retains the verified review state and responsibility. An omitted set
does not imply that all questions have been answered. This restriction also
covers children and final acceptance inside parent status. Remote command
history retains command state while omitting restricted decision receipts.


## Dispatch and controls

Use `ato nodes`, `ato run --node east --repo @demo --spec task.json` and
`ato status TASK_ID` for a peer enrolled here. The examples below address a
separately operated deployment through an existing registry.

```sh
ato nodes
ato nodes --source team
ato project validate --repo @demo --spec task.json --node team:east
ato run --repo @demo --spec task.json --node team:east --request-id "$SUBMIT_KEY"
ato trace "team:$PARENT_ID" --child-task-id "$MEMBER_ID"
ato answer "team:$PARENT_ID" --child-task-id "$MEMBER_ID" --question-id "$QUESTION_ID" \
  --occurrence-id "$OCCURRENCE_ID" --answer '2' --request-id "$ANSWER_KEY"
ato decision-receipt "team:$PARENT_ID" --child-task-id "$MEMBER_ID" --occurrence-id "$OCCURRENCE_ID"
ato resume "team:$PARENT_ID" --request-id "$RESUME_KEY"
ato stop "desk:$TASK_ID" --request-id "$STOP_KEY"
```

An enrolled desktop dispatches an ordinary unqualified task to its local
node. Selecting a remote node keeps the same task authority. The following
routing details apply to explicit compatibility selectors on a registry client. `ato nodes` lists visible
controller nodes as `node_ref` values, with failures under `missing_sources`.
A bare node alias selects the only configured controller when there is one.
Use `source:node` to identify a controller explicitly. Supply a repository
alias from that controller, together with the spec and the intended base ref.
Preflight resolves the ref on the selected node and reports the commit.
Set `base_ref` to that commit when submitting against the exact previewed
baseline. The owner normalizes and validates the spec again at admission.

For a parent spec, `--node team:east` places integration, all children and
final acceptance on east. Every explicit placement must agree with that node.

To distribute a workflow, choose the controller with `--source team`. Set
`execution_node_id` on each child and set `integration_node_id` and
`final_node_id` on the parent. A placement can be a bare alias or a
qualified reference under the same controller. The controller checks grants
and freezes the repository and commit at every site before admission.

```sh
ato project validate --source team --repo @demo --spec workflow.json
ato run --source team --repo @demo --spec workflow.json --request-id "$SUBMIT_KEY"
```

REST and MCP accept the same fully placed spec with `source` and `repo`.
Retry an interrupted submission at the same source with the same key and
spec. Use the qualified parent ID for subsequent status and decisions.

An enrolled REST or MCP principal can pass `node` to submit or validate.
REST accepts `source` in the JSON body alongside a bare node alias, or a
qualified node in `node`. MCP accepts those fields on `ato_submit` and
`ato_validate`. Select nodes with `GET /api/v1/nodes?source=all` or
`ato_nodes` with the same selector. Workbench task creation and preflight
use the same node selector. A controller must support the `ATO-Control-Source`
identity check for forwarded controls. The Workbench also requires applicable
action settings and scope at the serving interface and owner. These checks
apply to remote creation from both the board and collaboration URLs.

When a principal has configured controllers, select one authority before
answering, approving, resuming or stopping an existing task. Bare input
updates and receipt acknowledgments keep their native routing. Use a qualified task ID or provide `--source` on
CLI controls, `source` in the REST body, or `source` in MCP tool arguments.
The parent and any qualified member must belong to the same source. Review
budget answers include a question occurrence ID, and the parent can resume
after the answer is recorded. Resuming from a current observation can include
`expected_binding` with the run, generation and control epoch. STOP targets
the workflow root or a standalone task. Acceptance uses a current occurrence
or a complete product, run, generation and input digest binding. A human
grant remains required for answers and approval. The workbench retains its
existing manual-acceptance access rules.

Use the same authority, arguments and request key when retrying a write.
The owner records and reconciles the original action under that key.
If the connection drops after the request may have reached the owner,
`REQUEST_UNRESOLVED` includes the selected source and key, plus the qualified
node for remote creation. The Workbench qualifies a bare node before its first
submission and keeps the original destination and request key for retries.
Read the original task, trace or decision receipt there, or replay the same
request at that owner. A controller or node outage never selects another
authority or node.

## Workbench walkthrough

1. Sign in with the enrolled personal account at `/workbench/board/`. Start
   with the native view, then choose **All sources**. Check **Task source**
   and the execution node beside the title. The node filter lists each
   alias with its owners. Select one source before filtering by project.
   Switching sources clears the prior node, project and page cursor.
2. In a blocked workflow, use the parent link naming the member awaiting a
   decision on additional review rounds. The dependency count covers the
   visible member page. Inspect that member's current question and evidence.
   **My inbox** keeps the chosen source. Answer and control require the
   existing action switch and grants at each service.
3. Enter `team:east` and the repository alias on that node in preflight and
   task creation. Leaving placement blank on the standalone gateway selects
   local execution even when viewing remote tasks. Follow the returned link.
   The notification route records eligibility at admission. Task properties
   show later delivery evidence for the current execution.
4. If one source fails, check the source error and use a reachable owner for
   current counts. On recovery, refresh from page one. A new run, generation
   or control epoch retires the old editors. Read the new evidence before acting.

## Upgrade and rollback

Back up each authority and retain its configuration, node journals and previous
binaries. Upgrade the controllers first. Check the identity handshake and
board view digest before enrolling a reader. Deploy the matching gateway and
browser assets together. Compare `ato status "team:$TASK_ID"` and
`GET /api/v1/execution-board?source=team&node=east` with the qualified
workbench detail using a read-only account. Verify the original grants and
action settings before resuming writes.

For native reads, remove the principal's `task_sources` entry, reload the
gateway, sign in again and reopen the board without selectors. Unset
`ATO_SOURCES_FILE` in CLI sessions. Preserve the original mapping and
request keys for pending operations. The original owner keeps each task,
its history and its command ledger. Switching a storage setting selects
another database. For a software rollback restore a matching binary and
asset set with a compatible schema. Follow the [SQLite upgrade procedure](sqlite-controller.md)
when the controller schema has changed.

## Blocker notifications and receipts

Validation and submission include `intervention_destination`. When the
origin or an existing subscription is unavailable, `intervention_next_step`
points to My inbox in the workbench and `ato inbox --aggregate` for questions,
manual acceptance and reconciliation. For a blocker with no open action, use
`ato status "team:$TASK_ID"` with the task's original source qualifier. A preflight
reports the origin for the proposed submission. On receipt replay, the owner
can also see an existing authorized route for the admitted task. A route
marked `available` is eligible under the current policy. The notification
outbox records the later delivery result. An available subscription can coexist
with `intervention_origin_warning` or `intervention_submitter_warning` when
the originating session could not be verified.

A local Codex CLI binds its origin after matching the thread in the
submitting process's `CODEX_HOME` index and rollout. A missing index, missing
rollout or mismatched thread reports `ORIGIN_SESSION_UNVERIFIED`.
A verified CLI thread on the submitting host reports
`ORIGIN_ON_SUBMITTING_HOST` for a remote submission that lacks an eligible
controller destination. The remote execution node's Codex environment is
unrelated to the submitting session. To enable push delivery there, use the
owning controller's existing notification subscription interface with an
authorized destination. Submission retries retain the first admission's
origin.

For a routed MCP parent submission, the controller uses its authenticated
principal's DSH registration after checking it matches the submitting
gateway's registration for the same principal. The registered client can
pull current parent exceptions through routed `ato_status`. Registration
changes are checked on every read. Unverified or changed registrations
leave the task accessible through the ordinary authorized task inbox.

The owning service retains subscriptions, mute settings and delivery
receipts. A rolled-up parent blocker and its visible triggering member share
an `incident_id` derived from the visible execution selected by the checkpoint.
An actionable review-budget question for that run shares the same reservation.
If a member settles before the scheduler records its blocker, the question is
visible in the inbox immediately. Subscription delivery waits for the checkpoint
so the first attempt respects the original session and the shared reservation.
The question route retains the authorized occurrence link. Answering it closes
that occurrence. A new blocked run owns a separate reservation.

The policy check uses the admitted node's repository binding, including on
replay and the last check before sending. Native Codex delivery gets priority
while its current outbox row is eligible, in progress, confirmed or uncertain.
If target verification fails before a send, an existing authorized subscription
can deliver after the target recovers. The outbox allows one attempted push per
incident, channel and destination. A send
with an unconfirmed result retains its reservation. The current route,
stop fence and bound occurrence must still pass verification before the
Observer or an authorized channel consumer sends. Waiting dependencies
retain their own execution states.

Use a qualified task ID when reading or acknowledging parent receipts.

```sh
ato receipts "team:$PARENT_ID" --consumer "$CONSUMER"
ato receipt-ack "team:$PARENT_ID" --consumer "$CONSUMER" --cursor "$CURSOR" --receipt-id "$RECEIPT"
```

The MCP equivalents are `ato_receipts` and `ato_receipt_ack`. Acknowledgement
advances the named consumer's cursor in the parent ledger. Sending,
reading and acknowledging have separate receipts from answering or
approving. Resume uses its own authorized command after a decision.
