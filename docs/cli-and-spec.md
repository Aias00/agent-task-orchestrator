# CLI & Specification Reference

## Commands

On a new desktop the first ordinary run enrolls `local` in SQLite. Use a
checkout path on this host or an alias granted at the selected site. Keep
the returned `data.task_id` for the entire lifecycle. A node filter on the
Workbench or in `list` affects only the query. Retry an interrupted submission
with the same principal, key, spec, repository and node. For an optional
preview on a completely empty desktop, run `ato system initialize --target local --confirm`
before `ato project validate --repo . --spec task.json`. Existing installations
follow the [inventory and cutover procedure](zh/single-control-migration.md).

```sh
ato run --repo . --spec task.json
ato nodes
ato run --node east --repo @demo --spec task.json --request-id "$SUBMIT_KEY"
ato list --node east --limit 10
ato list
ato status TASK_ID
ato inbox --aggregate
```

After enrollment the same deployment answers the ordinary commands, REST,
MCP and the default Workbench. Use `GET /api/v1/tasks/TASK_ID` and
`ato_status` with `task_id` to inspect the returned task. For a separate
controller, append the deployment's `--config FILE` and explicitly select the
authorized site at submission. Only a trusted in-process binding supplies a
local default. [Node setup and grants](sqlite-controller.md)

| Command | Description |
| --- | --- |
| `ato web [--task-id ID [--child-task-id ID] [--run-id ID]] [--print-url]` | [Open the Workbench or a specific task](#open-a-workbench-task) in the default browser on macOS or Linux. Use `--print-url` in a terminal without a desktop. |
| `ato repository add --config ABSOLUTE_PATH --alias NAME --repo ROOT [--confirm]` | Validate a standalone checkout and optionally register it without granting access |
| `ato serve --config FILE [--host ADDRESS] [--port PORT] [--tls-cert FILE --tls-key FILE]` | Serve authenticated REST and MCP Streamable HTTP on `127.0.0.1:8787` by default. Supply both TLS files for HTTPS. |
| `ato serve`, `ato cluster serve`, `ato node serve` with `--config FILE --uds ABSOLUTE_PATH` | HTTP over a private Unix socket, exclusive with TCP/TLS options. [Colocated Apache example](colocated-http.md) |
| `ato mcp --stdio --config FILE` | Official SDK MCP over local stdio using the host-configured principal |
| `ato run --repo PATH --spec FILE [--request-id KEY] [--foreground]` | Submit a standalone task or a parent with children. Foreground is for standalone tasks |
| `ato run --repo PATH --spec FILE --after TASK_ID [--request-id KEY]` | [Local Git tasks](#standalone-queue-and-replacement) can queue a task behind another task in the same Git repository |
| `ato guest-test -- COMMAND [ARG ...]` | Run tests from the current Git worktree in a configured [macOS test VM](macos-guest-test.md) |
| `ato list [--config FILE] [--repo PATH] [--parent-task-id ID] [--cursor ID] [--limit N]` | Page through authorized tasks or one parent's children |
| `ato status SOURCE:TASK_ID`, `ato list --source ID` | [Compatibility selectors for older links and independent deployments](unified-sources.md) |
| `ato nodes`, `ato run --node NODE --repo @ALIAS --spec FILE` | List authorized sites or select one for this submission. [Placement and recovery](sqlite-controller.md#ordinary-task-commands) |
| `ato brief [--repo .] [--expand]` | Read the prioritized local task brief. [Task brief](task-brief.md) |
| `ato status TASK_ID [--check-history]` | Inspect task state, execution, per-criterion evidence, latest checks, review, product, notifications, and watchdog. Add check history to inspect individual rounds. |
| `ato status TASK_ID [--child-task-id ID] --controller-wake` | Add a read-only diagnostic for the original controller to full status. Run on the owning host with a native ID. [Controller evidence](notification-modes.md#controller-wake-hints-and-reconnect) |
| `ato status TASK_ID --since EVENT_ID [--limit N]` | Replay local task changes after a sequence cursor. [Task brief](task-brief.md#follow-one-task) |
| `ato evidence EVENT_ID [--task-id TASK_ID]` | Open one local runtime or workflow event. [Task brief](task-brief.md#open-the-evidence-behind-a-change) |
| `ato watch TASK_ID [--interval 1s] [--json]` | Follow worker activity, checks and review rounds. Use `--json` for one event per output line. |
| `ato stop TASK_ID` | Durably request STOP and verify owned execution cleanup |
| `ato resume TASK_ID [--child-task-id ID]` | Continue a task under its recorded contract. Standalone tasks also accept `--foreground` |
| `ato inbox [--task-id ID] [--child-task-id ID]` | List open human questions across tasks or in one task |
| `ato inbox --aggregate [--parent-task-id ID] [--cursor CURSOR] [--limit N]` | Read authorized action items and observation gaps. [Multiple sources](unified-sources.md) |
| `ato inbox --aggregate --controller [--parent-task-id ID [--consumer KEY]] [--limit N]` | Read all current pages and optionally replay one parent's receipt history from its saved position. [Reconnect](task-collaboration.md#controller-reconnect) |
| `ato receipt-ack TASK_ID --follow-through read\|claim\|diagnose --occurrence-id OCCURRENCE --request-id KEY` | Record one explicit owner receipt on a parent, or on a standalone task held by the trusted legacy local task ledger. Enrolled desktop and configured cluster authorities support these receipts for parents. [Handling steps and authority](notification-modes.md#controller-follow-through) |
| `ato answer REQUEST_ID --answer TEXT` | Record a user reply to an open question |
| `ato accept TASK_ID [--evidence FILE]` | Record human acceptance. Parent/child acceptance binds the product, run, generation and input digest |
| `ato project close-foreground TASK_ID --run-id RUN_ID --operator NAME --delivery-repo REPO --commit OID --static-review EVIDENCE --product-tests RESULT` | Record an operator's external delivery for a stopped local standalone task. [Go CLI procedure](zh/host-validation-handoff.md#登记前台接管结案) |
| `ato project validate --repo PATH --spec FILE` | Preview the normalized spec digest, dispatch readiness, path overlaps, and the parent evidence plan |
| `ato merge-preview TASK_ID [--child-task-id ID] [--mode MODE] [--cached]` | Inspect declared path overlaps or preview committed merge inputs |
| `ato project diff TASK_ID [--stat]` | Show structured diff summary (and unified patch unless `--stat`) |
| `ato project remote-delivery intent TASK_ID refs/heads/BRANCH` | Record an accepted local standalone product and its delivery target. [Remote delivery receipts](go/remote-delivery.md) |
| `ato project remote-delivery reconcile TASK_ID refs/heads/BRANCH REQUEST_ID` | Observe configured origin and record whether the accepted source is in the target branch history |
| `ato project trace TASK_ID` | Show bounded task lifecycle event timeline |
| `ato project reviews TASK_ID [--group-id N] [--member-id ID] [--section NAME] [--cursor N] [--limit N]` | Paginated group/member evidence; see joint-review history below |
| `ato project land TASK_ID [--push] [--force-review]` | Land a verified standalone product on local `main` and optionally push it to `origin` |
| `ato project recheck TASK_ID [--checks-only]` | Re-run frozen host checks (and reviewer unless `--checks-only`) |
| `ato project recheck PARENT_ID --child-task-id CHILD_ID --run-id RUN_ID --product-id PRODUCT_ID` | Verify an invalidated local member against its retained product and existing receipts without starting a run |
| `ato project resume-worktree PARENT_ID --child-task-id CHILD_ID --run-id RUN_ID --request-id KEY` | Resume an invalidated, stopped local child in its existing checkout |
| `ato project cleanup PARENT_ID [--confirm]` | Preview parent-owned worktrees, or archive and remove eligible worktrees after confirmation |
| `ato project cleanup TASK_ID --confirm` | Retain the standalone task product and remove its worktree |
| `ato agent doctor [--probe-versions]` | Inspect local Codex, Claude, Cursor, AGY, and Pi CLI availability |
| `ato agent binding TASK_ID` | Inspect task origin, worker adapter, and reviewer config |
| `ato agent reviewer TASK_ID --kind KIND [--reviewer-id ID] [--model M] [--effort E]` | Select or change task reviewer |
| `ato agent ask TASK_ID --kind K --question Q --reason R` | Open a human question in `ato inbox` |
| `ato system status` | Inspect v2 runtime, Observer heartbeat, and notification counts |
| `ato system notification-policy [--repo PATH]` | Inspect global notification and repository mute policy on a local desktop or legacy task store |
| `ato system notification-policy --task-id TASK_ID [--mute-failures \| --unmute-failures]` | Inspect or change failure muting for one local task |
| `ato system observer-start` / `observer-stop` | Start or stop the background Observer/Watchdog daemon |

`ato project evidence TASK_ID` reads task evidence, with `--section` to select a
manifest, history, spec, execution, checks, diff, reviews or trace. Use the child ID or
`--child-task-id` on the parent to select the execution. `ato resolve TASK_ID
--commit SHA` records a retained integration conflict resolution.

Existing automation can keep `ato cluster validate`, `ato cluster submit` and
`ato cluster status/list/stop/resume/inbox/answer/accept/resolve/evidence`
with its pinned configuration. A failed explicit controller lookup terminates
that request. Historical source-qualified links require their original mapping,
and conflicting selectors fail closed. [Compatibility rules](unified-sources.md)
[Parent submissions and control examples](parent-child-tasks.md) cover both backends.


### Open a Workbench task

Enable `execution_board_enabled` in the server configuration. The default TCP
port is `8787` for `ato serve` and `8788` for `ato cluster serve`. The browser
launcher `ato web` uses `http://127.0.0.1:8765/workbench/board/` when no URL
is configured. To connect to a standalone server on its default port, run
the following in the terminal where you use `ato web`.

```sh
export ATO_WORKBENCH_URL=http://127.0.0.1:8787/workbench/board/
ato web --print-url
```

To save the address across sessions, put the full board URL in
`~/.config/ato/workbench-url` (or `$XDG_CONFIG_HOME/ato/workbench-url`).
`ATO_WORKBENCH_URL` takes precedence. Include any deployment prefix, such as
`/cluster/workbench/board/` for `--base-path=/cluster`.

For direct HTTPS, start `ato serve` with both `--tls-cert FILE` and
`--tls-key FILE`. Use the certificate's hostname in the HTTPS board URL
and match `allowed_hosts` and `allowed_origins` to the browser's address.
The [Unix socket option](colocated-http.md) excludes TCP and TLS flags.

Once the address is set, use task and run IDs from `ato status` to open a
specific view.

```sh
ato web --task-id "$TASK_ID"
ato web --task-id "$TASK_ID" --run-id "$RUN_ID"
ato web --task-id "$PARENT_ID" --child-task-id "$CHILD_ID" --run-id "$RUN_ID" --print-url
```

Use the standalone or parent task ID as `--task-id`. When selecting a child,
use the child's task ID and its own run ID. Omit `--run-id` to follow the
current run. Task links omit any query string and fragment from the board
address. The CLI validates ID formats locally. The Workbench checks access
and resolves the selected task and run when you open the link.

### Register an existing local checkout

In **Create task** on a standalone Workbench, choose **Add local repository**.
Leave the draft open. If you do not manage the ATO host, ask its operator to
register the alias and grant your account access.

On the host, use the service account and its credential environment. From the
primary Git checkout root, set `ATO_CONFIG` to the absolute, symlink-free path
of the JSON file passed to `ato serve`. Preview the mapping, then save it.

```sh
ato repository add --config "$ATO_CONFIG" --alias my-project --repo .
ato repository add --config "$ATO_CONFIG" --alias my-project --repo . --confirm
```

The command records a path and checks the configuration for duplicate aliases
and paths. The repository can be offline during registration. Choose the
checkout root so Git can read its metadata when a task requests a commit.
Saving replaces the service-owned file atomically after validation and requires
write access to its directory. For managed or read-only configurations, make the
equivalent change to the top-level `repositories` map in the configuration source.

Grant access separately by adding the alias to the intended principal’s
`repositories` list. See the [local example](../examples/workbench/local.json).
Restart `ato serve` because SIGHUP cannot change repository bindings. Choose
**Refresh and select** in the open draft. Only aliases visible to your account
can be selected. **Back to draft** leaves your selection unchanged.

### Managed cluster repositories

To let an operator register repositories, create a private directory owned by
the execution node's service account. Set `managed_repository_root` to its
canonical absolute path in the node configuration. Keep this directory separate
from configured checkouts. On the controller, give the principal the
`maintain` scope and set `managed_repository_nodes` to the exact node IDs
where that principal may provision. The `control` and `read` scopes still
govern task submission and reads. Apply controller policy changes with the
existing `ato cluster configure` flow. An empty static repository list grants
access to zero static repositories.

```sh
ato cluster repository-provision --config controller.json --node edge \
  --remote https://git.example.invalid/team/repo.git --request-id register-team-repo
```

Set `ATO_REPO_ALIAS` to the returned `alias` and use it in the task spec.

```sh
ato cluster validate --config controller.json --node edge --repo "$ATO_REPO_ALIAS" --spec task.json
ato cluster submit --config controller.json --node edge --repo "$ATO_REPO_ALIAS" --spec task.json --request-id submit-team-task
```

REST provides `POST /api/v1/repositories/provision` and MCP provides
`ato_repository_provision`. Both accept `node`, `remote`, and `request_id`.
Use a literal credential-free HTTPS URL or an SSH URL with the optional
`git` user. SSH authentication and trusted host keys come from the node.
The node derives the checkout path from the alias. The controller binds that
alias to the node identity, checkout, origin and registering principal. Reusing
the request key with the same arguments returns the original registration.
Other principals continue to use their own grants. A managed checkout uses
its bound origin under the default auto-fetch policy. An explicit
`auto_fetch.repositories` list still restricts fetches to its listed aliases.
The [rollout and backout checklist](go/operator/managed-repository-rollout.md)
covers the controller, execution nodes, PostgreSQL roles, and default CLI.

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

### Standalone queue and replacement

The trusted local CLI supports standalone Git tasks in both existing
installations and the embedded desktop. Use tasks from the same repository
and local execution instance. These flags cannot join a workflow, select a
remote node, or transfer queued work between installations. The
[migration inventory](zh/single-control-migration.md) reports pending
follow-ups as `queued_followup`. Keep the original scheduler in charge until
that queue has settled and the history has been reconciled.

An `--after` submission freezes its spec, base and ATO release. It waits
without reserving an execution slot until the predecessor has verified and
settled and earlier queued work in the repository has cleared. The embedded
controller scheduler recovers the queue on restart. Installations using the
original ledger use `ato system observer-start` for automatic dispatch.
Use `status` or `list` locally to see the predecessor, sequence and wait
reason. Use `stop` to cancel pending work or `resume` to retry dispatch
after the same checks pass. A follow-up cannot use `--foreground` or
`--retry-from-*` in the same submission.

On the embedded desktop, `ato list --config FILE` and `ato status --config FILE`
use the configured stdio identity and its current grants. A cluster configuration
with `cluster_id` selects that controller. Use the trusted local CLI without
an account config for private queue and replacement details.

### Replace a standalone task

Use `ato resume TASK_ID` for another run under the same frozen task. For a new
local task with its own spec, pass the predecessor task and its exact settled
run to both validation and submission.

```sh
ato project validate --repo "$REPO" --spec replacement.json \
  --retry-from-task "$TASK_ID" --retry-from-run "$RUN_ID" --retry-from-commit "$WIP_COMMIT"
ato run --repo "$REPO" --spec replacement.json --request-id "$REQUEST_ID" \
  --retry-from-task "$TASK_ID" --retry-from-run "$RUN_ID" --retry-from-commit "$WIP_COMMIT"
```

Both tasks must belong to the same local Git repository. The optional full
`--retry-from-commit` must match the replacement's resolved `base_ref` and a
commit witnessed for that exact run. A retained worker snapshot or product
receipt can supply that evidence. Omit the commit flag when linking only the
task and run. Reuse the same request ID and arguments to replay the submission.
The replacement is admitted immediately. `ato status` shows the predecessor on
the replacement and authorized replacements on the predecessor under
`retry_lineage`. Each task retains its own `run_history`.

## Task Specification (`schema_version: 1`)

The CLI selects the repository with `--repo`. [MCP/API entrypoints](mcp-api.md)
use the authorized repository alias from the request. The required `spec.repo`
string is descriptive. An old path or alias in the spec cannot redirect the task
or block submission. ATO reads the commit and tree together from the selected
repository to freeze the task. A missing checkout or revision can still cause
that Git operation to fail.
REST mutations require `Idempotency-Key`; MCP mutations require `request_id`.
They reuse the same validation, executor and durable state. Single-task endpoints do not expose
arbitrary file reads, shell dispatch, accept, cleanup, merge, deploy or recheck.
Recheck runs checks and remains outside API v1. Bot control and human question
answer authority use separate credentials; all task access is repository-scoped.

Start from the [standalone task](../examples/task-spec.json) or [joint review](../examples/joint-review.json) example. Validate the edited file with `ato project validate --repo PATH --spec FILE`.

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
`["/private/tmp"]`. With task `permissions.network_access: false`, local tests retain loopback
and allowlisted Unix sockets, and the managed proxy denies external destinations.
An omitted network permission uses the host proxy policy. Explicit `true` uses
the task's network grant. Remove the host setting to restore the default. This uses Codex CLI 0.171.0 proxy configuration.

Host verification commands inherit the executor service's `PATH`. Add absolute
tool directories to that service's `PATH` for checks that invoke programs such
as PostgreSQL's `initdb` and `pg_ctl`.

On a local Git task, set `"check_files": ["tests/acceptance.test.js", "tests/check-config.json"]`
at the spec's top level to freeze those files at `base_ref`. With command entries
like `["sh", "scripts/check.sh"]`, `["npm", "test"]`, or `["go", "test", "./..."]`,
ATO also selects the script, root `package.json`, or root `go.mod` when it exists at
`base_ref`. Go runs that use `-C`/`--C`, `-modfile`/`--modfile`, or `-overlay`/`--overlay`
before the `-args`/`--args` test-argument boundary are not inferred; in a `go.work` workspace
without a root `go.mod`, declare `go.work` and module files explicitly. The npm `pretest`, `test`, and `posttest`
scripts are statically followed for supported runners and local test, fixture,
and configuration paths. Dynamic imports, shell expansion, environment-based
loader options, unknown runners, and unresolved paths fail normalization. Set
`"check_files": []` to use inference alone.
Omit the field when the task needs to develop its acceptance files. For a local
DAG, set it on the parent for final checks and on each child that needs its own
protected checks. [Full example and execution support](verification-integrity.md)

Cluster nodes resolve branch names such as `main` or `origin/main` against the
configured remote and freeze the resulting commit. With no explicit `auto_fetch`
policy, nodes use `origin` for registered repositories. Explicit policies retain
their repository allowlist. If the remote is unavailable, a locally resolvable
base still works.

Git-backed tasks accept up to 16 absolute directory paths in
`worker_contract.permissions.writable_roots`. The default is an empty list.
Use normalized paths without control characters. The filesystem root is invalid.
Parent and child contracts retain their own lists. Outer workspace-write workers
use the authorized directories directly on macOS. On Linux, each directory is
mounted at `/run/ato/writable/N`, in list order starting at zero, and
`ATO_WRITABLE_ROOT_N` names its mount. Linux hosts need the updated
`ato-agent-v1` AppArmor profile for these mounts.

A standalone spec can authorize a host commit by setting
`worker_contract.commit_on_completion` to `true`. The default is `false`.
After verification, the host commits the product to `refs/heads/ato/<task_id>`
and lands it on local `main`. If `main` is absent, the host uses the branch
checked out in the primary repository. An empty product diff creates no commit.
The target must contain the frozen base. A target checked out in another
worktree requires the operator to release that checkout before retrying.
If the target advances during automatic finalization, the host prepares the
latest target and the task delta in the task worktree. The configured worker
receives the original objective, authorization and staged text conflicts. The
host runs the frozen checks and any configured review on the resulting product.
It preserves its product and target history across retries. An unsafe primary
checkout update preserves the operator's changes and blocks publication.
If the host stops before checkout synchronization, recovery preserves overlapping
local edits, including deleted files. If synchronization stops partway through,
retry checks the affected files against the old and landed trees and finishes
the same commit. A later task targeting that checkout can retry once the prior
task finishes synchronizing. The host records the landing protocol in its
task artifacts before updating the target. This also covers a candidate prepared
by an older host and landed after upgrade. Recheck requires the original landing
record for these publications. Tasks completed by a pre-upgrade host use their
original task ref for recheck.
Set `worker_contract.push_on_completion` to `true` with `commit_on_completion: true`
to push the landed branch to the execution host's validated `origin`. Push defaults
to `false`. The host pushes the exact verified landing with an ordinary
fast-forward push. Empty products and landings with no tree change skip the push.
The host records the target ref, landed commit and endpoint before sending.
A slow push leaves other tasks free to write to SQLite. While the send is
unresolved, the publishing task rejects STOP, new inputs, and reviewer changes.
The cluster controller returns busy for STOP while it holds the automatic push
reservation, so a replacement lease can reconcile the original send.
Retrying checks the original receipt or whether the original remote target
contains the landed commit. Before completing, the host checks the task ref,
landing witness, checkout synchronization and verified product again. If the
checkout has drifted, the host retains the remote result for retry after the
original ref and product are restored. This also applies to a historical push
receipt recovered after an upgrade. If the task ref update cannot be witnessed,
retry leaves the original publication pending.
A non-fast-forward rejection schedules a worker continuation
under the original contract. The host fetches the current target again and
preserves remote commits. Repairs have a durable limit of three or
`max_attempts`, whichever is lower. A non-text conflict, unresolved markers,
or an exhausted budget reports `LANDING_REPAIR_BLOCKED`. A confirmed rejection
such as a protected-branch rejection reports `HOST_PUSH_FAILED`. A connection
failure with no definitive receipt leaves the send pending.


For an already completed standalone task, run `ato project land TASK_ID` or
`ato project land TASK_ID --push`. The operator command requires an existing
`main` that contains the frozen base, including for an empty product. After
cleanup, `--push` still sends the original witnessed landing.
The cluster interface is `ato cluster land --config CONFIG --task-id TASK_ID [--push]`
or `POST /api/v1/tasks/{task_id}/land` with an idempotency key and optional
boolean `push`. It requires `maintain` and the task's repository and node grant.
The controller queues the command for the execution node and binds it to the verified run.

For a blocked or stopped standalone task, `ato project land TASK_ID --force-review`
confirms operator review of the retained product. The execution host requires the
worktree to match that product and verifies the passing command receipts for its
run and frozen base before landing. Foreground-closed tasks are ineligible.
The cluster CLI accepts the same flag and the REST field is `force_review`
(boolean, default `false`). The PostgreSQL controller binds this override to an
idle, verified run with no reserved execution or pending command. The execution
node still verifies the retained product and passing command receipts.
The checked product must cover the current input revision and digest. After
adding material, run verification against the updated inputs before landing.
A queued cluster landing reserves that input version until settlement. A local
landing also prevents concurrent edits to the same task's inputs.

Cluster status reports the published commit in `product.commit`. When available,
`host_finalization` identifies the task branch and commit. A push receipt adds
`target_ref`, `target_commit`, and `push_state`. For a worker-blocked run,
`worker_blocker` and `next_step` carry the latest available worker guidance.
The host can act on a blocked worker's acceptance suggestions only when
that dispatch changed the product. For host publication, the comparison uses
the indexed submodule commits. Use an explicit recheck to verify a retained
product from an earlier attempt.
See [host Git finalization](zh/host-git-finalization.md).

Omit legacy timeout metadata on new runs. Inspect historical values in `ato status TASK_ID --check-history`. [Observer execution policy](observer-execution-policy.md)

The `pi` worker runs `pi --mode json --print` under the [outer sandbox](ubuntu.md) with `pi-path-guard.mjs` (see [internal/provider/assets/pi-path-guard.mjs](../internal/infra/provider/assets/pi-path-guard.mjs)).

Cursor is supported as a worker (`"agent": {"kind": "cursor"}`). See
[worker executable discovery](workers.md#worker-executable-discovery) for lookup,
pinning, and diagnostics.

Set `ATO_SUBMISSION_KIND=cursor` for Cursor submissions to suppress ambient Codex origin IDs.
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

Set `reviewer.max_review_rounds` to 1–50 for a single reviewer or a panel (default 10). The Workbench offers presets of 1, 2 and 5 rounds. If the last review requests changes, inspect the findings in `ato inbox`. Answer the review-budget question with `+N` and run `ato resume TASK_ID` to grant N additional rounds, or use `ato stop TASK_ID` to end rework. Both decisions are available in Workbench task details.

An optional `reviewer.auto_rework_limit` (1–50) lowers the automatic limit when it is smaller than `max_review_rounds`. Omitting it keeps the configured maximum. Each final `request_changes` verdict consumes one round, including a panel verdict. Individual panel responses, format retries and verification-only rechecks do not consume automatic rounds. A repair review focuses on previous blockers and affected behavior. A new blocker needs evidence of a direct repair regression or a material security, authorization or data integrity failure.

For the same task generation and reviewer configuration, `stage.review_rework_rounds` counts rejections across resumed runs until approval. Each review receipt keeps its original run and round. A human-approved standalone team repair bound to a specific run and product starts a new series. A stop, a supplemental message, an interrupted repair or a worker change preserves the remaining allowance, including any unused part of an explicit grant. For example, after two rejections with a limit of three, a resume has one round left. When existing receipts already exhaust the limit, a resume requests a budget decision before dispatching a worker. Historical findings guide the repair. The new product still needs its own checks and approval.

Inspect `stage` and `criterion_evidence` in `ato status TASK_ID` to see which failure budget or review limit stopped a run. For `REPEATED_NO_PROGRESS`, inspect the repeated findings before resuming. For `CHECKS_FAILED`, correct the cause and run `ato project recheck TASK_ID`. The task settles as `blocked` with `reason="CHECKS_FAILED"` after the allowed repair attempts, or when a recheck fails, and keeps the product and check receipts.

Set `worker_contract.verification_policy` to `fingerprint_v1` to limit automatic rework for the same verification failure across resumes. For `VERIFICATION_ENVIRONMENT`, restore the missing prerequisite on the execution host and recheck the retained candidate.

## Expected file access

Each worker contract can declare up to 128 entries each in
`expected_write_paths` and `expected_read_paths`. Use repository-relative POSIX
paths. A trailing slash selects a directory subtree, so `src/api/` covers
`src/api/router.go` and excludes `src/apiary/`. Omission leaves the set unknown.
An empty array declares an empty set. The host rejects null, absolute paths,
parent traversal and Git metadata components. It sorts and deduplicates
normalized paths before freezing each contract independently.

These declarations describe intended access for overlap analysis. Sandbox
permissions, guardrails and dependency order still govern execution.

Project validation and dispatch preflight show `scope_comparisons` for children without a
direct or transitive dependency on each other. Each row identifies the two child keys
and their overlapping declarations. `potential_write_overlap` takes priority over
`read_write_overlap` and `read_only_overlap`. Broad directory overlap is marked
separately. Omitted write declarations give `scope_unknown`. Omitted read
declarations set `read_scope_unknown`, including when the known sets have no hit.
Every eligible pair retains its status. The comparison list shares a 512 KiB
budget for path examples. A positive `omitted_overlaps` counts additional hits
for that pair, including when a single path exceeds its share of the budget.
Only the two structured declarations contribute. The hints carry no dispatch authority.

## Merge preview

Open **Merge preview** in the current Workbench task details or use the CLI.

```sh
ato merge-preview "$PARENT" --mode scope
ato merge-preview "$PARENT" --mode pair --left "$FIRST" --right "$SECOND"
ato merge-preview "$PARENT" --child-task-id "$CHILD" --mode ordered_dependencies
ato merge-preview "$PARENT" --child-task-id "$CHILD" --mode ordered_dependencies --cached
```

- `pair` accepts exactly two full commit OIDs or workflow child task IDs with current
  registered commit and tree pins. It uses the task's frozen baseline by default.
  Supply `--base-oid` with a full commit OID to select a common ancestor. Each report
  covers that pair at that baseline.
- `ordered_dependencies` follows the selected member's integration manifest. A
  parent selection uses its final member. Before the manifest is saved, the host
  can derive the same ordered plan from the current passed dependency pins if
  all of them are present. The preview starts at the frozen base or accepted
  resolution commit, reports covered inputs and stops at the first conflict.
  Remaining inputs have status `not_previewed`.
- `scope` returns the declared path comparison and member IDs for a workflow.

The REST and MCP evidence operation uses `section=merge_preview`,
`preview_mode`, `left`, `right`, `base_oid` and `preview_cache=only`. Omit an
optional selector to use its default. Explicit empty strings are invalid,
including through Issue task reads. For local project evidence, use
`ato project evidence TASK_ID --section merge_preview` with the same
hyphenated selectors. For a
cluster, use `ato cluster evidence --config FILE --task-id ID --section merge_preview`
with the corresponding hyphenated flags. Workflow Git reads run at the
frozen integration placement. Missing objects, an unavailable execution host
or an unverified binding yield `unavailable`.

The host computes previews with a private Git object directory. Each report
includes its base, ordered candidates, fingerprint, preview time and per-step
shared, conflicting and auto-mergeable paths. An incomplete path list is
marked explicitly. The host also attempts an ordered preview before dependency
integration. Git status and merge decisions still come from the normal
integration and acceptance path.

The derived cache keeps the latest report for each task target and mode
separately from task state. A bound `unavailable` report replaces an earlier
success. Ordered reports retain the executed prefix and identify the failed
and unexecuted steps. `--cached` reauthorizes the request, checks the selected
inputs and merge policy, and verifies the evidence against the step sequence.
The policy includes the contents of effective external Git attribute files.
Ordered reads reconstruct the temporary ancestry to verify each persistent
intermediate merge base, including after an accepted resolution.
A changed or unverifiable binding yields `stale: true` without publishing
the prior path details. Re-run the preview to calculate evidence for the
current snapshots.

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
not start. [Worker handoff and host validation](zh/host-validation-handoff.md)

Protected tasks show the original base, selected files, and manifest digest in
`check_files`. Each applicable protected command receipt has
`check_files_sha256`. The selected files must also be present in the retained
Git tree. If a selected file changes or is omitted from the product, inspect
the `guardrail_violation` event in the trace, restore it from the original base
and include it in the product before resuming or rechecking. Landing also
checks the resulting commit when the target branch has moved since acceptance.

`verification_ledger` reports the policy, the most recent recorded disposition,
and per-fingerprint evidence and counters. Each disposition records the
candidate, input revision, run and verification attempt. Its issues include
the attribution, responsible party, basis, and available receipt references.
`ato status TASK_ID --check-history` includes disposition history and environment
recheck references. The execution host owns the ledger. Cluster status can
display the last reported ledger from the controller's status snapshot.

Use a manual item for a result that must come from another platform. Inspect that item’s evidence before recording acceptance.

`checks` continues to show the latest recorded verification round.
`ato status TASK_ID --check-history` adds `check_history` with criterion states
and receipt IDs grouped by Run and worker attempt. Recheck starts a new Run with
attempt 1. Failed checks also show the command index, process code, and return
code. For older receipts, the attempt and diagnostic can be `null`. The bounded
`ato project trace TASK_ID` timeline identifies each new `checks_finished` event
by Run, attempt, pass marker, and `failed_criteria`.

For a blocked local parent with a member invalidated by `PRODUCT_CHANGED`, supply all three selectors in the parent form of `project recheck`. Use the run and product IDs from the original member. This local CLI operation verifies the dependency chain, current worktree, frozen inputs, checks, review, applicable manual decisions and retained Git export. A recorded product difference or missing evidence prevents restoration. Success restores only the selected member to `passed` in its existing generation and records the previous state. The parent remains blocked for separate handling of downstream work. This form excludes the final gate and cannot be combined with `--checks-only`.

Use `ato inbox --aggregate --parent-task-id PARENT_ID` to inspect `product_changed` items. These are read-only and identify the affected run. Never-started dependents have no separate item.

If a stopped child has no product, use `project resume-worktree` with its original run ID and a stable request key. This local command verifies the accepted upstream products, dependency manifest, stopped run and checkout before queuing a new run in the same generation. Replaying the key does not schedule another run. Only untouched dependents return to dependency waiting. A changed worktree snapshot before dispatch stops the launch. Normal checks, review and final acceptance still apply. Ordinary `resume` on an invalidated member can rebuild it in a new generation.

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
`completion_notification.state: unsupported`.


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

Use the [panel spec](../examples/joint-review.json) to configure mandatory reviewers.

Set `reviewer.cross_review: true` with one AGY member and one native Codex CLI
member to exchange findings and collect revised verdicts on the same product.
The two initial reviews and two responses count as one round. See the
[AGY + Codex specification](../examples/cross-review.json).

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
ato project reviews TASK_ID --group-id 12 --section checked_items
ato project reviews TASK_ID --group-id 12 --member-id security --section findings
ato project reviews TASK_ID --group-id 12 --member-id security --section checked_items
ato project reviews TASK_ID --group-id 12 --section residual_risks
ato project reviews TASK_ID --section legacy
ato project reviews TASK_ID --review-id 3 --section findings
ato project reviews TASK_ID --review-id 3 --section checked_items
ato project reviews TASK_ID --group-id 13 --section responses
ato project reviews TASK_ID --group-id 13 --member-id codex --section revised_findings
ato project reviews TASK_ID --group-id 13 --member-id codex --section revised_checked_items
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

### Reading review coverage

For each frozen criterion, first trace the rule to every affected result,
including unchanged callers and consumers. Check realistic combinations of
triggers, prior state, identity changes and timing that could change the
outcome. After finding a failure, finish checking the related paths. For
example, a login expiry and a repository losing access can both leave an
open form visible, even when the details panel closes.

Keep one four-line `checked_items` string per criterion. Use the `original`
line for the baseline and the `variant` line for all comparisons. For example,

```text
criterion access
rule Denied reads withdraw protected details and actions.
original case pass | login expired | details | browser replay hid the panel
variant case fail | login expired | ui/form.go#clear | replay retained draft || case fail | repository access revoked | ui/form.go#clear | replay retained draft || case unverified | late response | cache | trace unavailable
```

Each case gives an outcome, conditions, affected path and evidence or reason.
Separate fields with ` | ` and comparisons with ` || `. Use `pass` or `fail`
for observed results, `unverified` for a gap and `not_applicable` for a
scenario that cannot occur. List missing evidence by criterion in
`assessments.missing_evidence`. The review details page exposes these rows in
`reported_coverage[].cases` when the entire entry follows the notation.
On the first request for changes, each blocking failure must have one
`case fail` row and one matching fix item. Use the same condition and
`file#operation` in both. Use a distinct condition for each transition.
For instance, revocation before a child checkout and before a standalone
checkout need separate rows, even if they share one authorization rule.
Name an existing file and a single operation. Do not combine sites in one
label. ATO checks this correspondence for reported failures. It cannot
discover unreported paths from a description. Keep optional suggestions
in advisory findings. Historical free text stays readable.

A first-pass `request_changes` must include a `blocker`. If it also reports
an observed failure on a `major`, `minor` or `nit` finding, use the same
structured `required_fix` format below. Match each failed case once. A blocker
takes precedence if a suggestion mentions the same path and condition.
Only blockers create mandatory repair items
and rechecks. An approval cannot contain a failed case.

On a format retry, ATO includes the last parsed draft for the same reviewer,
phase and product when it fits alongside the required evidence. ATO redacts
the draft and omits it entirely if it cannot fit. The draft has no effect
on acceptance or the repair budget. Only a validated verdict can settle.

The first settled rejection fixes the plan for that series.
The worker and reviewer receive the same first-pass checks and outstanding
blockers on each repair, including after a stop or budget extension. Later
recheck reports cannot replace the plan. Existing receipts are preserved.
Where legacy records lack named cases, the existing fix instructions and
frozen criteria remain the reference.

Report all substantiated blockers together, grouping failures by root cause.
Give every independently testable failure its own `item` line in
`required_fix`, even when there are more than two. End with two distinct,
single-line case names.

```text
item login expired | ui/form.go#clear | Discard the open budget form.
item repository access revoked | ui/form.go#clear | Discard the open budget form.
original expired login
variant repository access revoked
```

ATO numbers these obligations in order, for example `access:1`, `access:2`,
`access:original` and `access:variant`. Advisory findings are optional.
For older findings, ATO derives items from the existing lines and punctuation
without editing saved receipts or inventing comparison cases. The original text
remains authoritative.

Only repair candidates include `repair_checks` in the worker result. Each
current ID needs a separate observation, including the two named cases when
present. A single entry looks like this.

```json
{"item_id":"access:2","verified":true,"path":"tests/access.go","lines":"L12-L16","observation":"ui/form.go#clear | After denial and reauthorization the form opened empty."}
```

For a numbered item, prefix the observation with `operation | ` when
citing the affected file itself, or `file#operation | ` when citing another
file, such as a test. Use a distinct observation for each path. The two
named scenarios and legacy items do not require this prefix.
The host checks IDs, verification flags, repository file references, line
ranges against actual file lengths, and observations before verification. Missing, repeated,
unknown or invalid entries return to the worker within the existing execution
failure and no-progress limits. This also covers a changed candidate submitted
as blocked with verification suggestions. A genuine blocker or input request
keeps its normal handling. An incomplete report consumes no review round.
Stopping and resuming the same outstanding review carries forward both
execution failures and the consecutive no-progress streak. A review budget
extension does not replenish execution attempts. A different missing item
can break the streak, but the failure still counts. A complete report breaks
the streak and the cumulative count remains until the review series ends.
At either limit, resuming reports `WORKER_FAILED` or `REPEATED_NO_PROGRESS`
before dispatching another worker. Each dispatch with a repair receipt counts
once. A stopped attempt with no receipt adds nothing. Older runs without
these receipts do not acquire inferred failures.

The `worker_repair_coverage` event records evidence per attempt. The public
trace summary omits paths and observation text. Each new attempt must report
against its own worktree. The reviewer independently evaluates the claims.

Each recheck reports every previous blocker ID exactly once. In the
`rule` line, provide one result for every numbered item in order. Copy
the condition and target verbatim and give independent evidence. Use
`pass`, `fail` or `gap`. For an older item with no structured target,
use `1 pass | legacy | observation` with its actual ordinal. Keep the two
named scenarios on their own lines. A recheck can look like this.

```text
recheck access variant
rule 1 pass | login expired | ui/form.go#clear | no draft after login || 2 fail | repository access revoked | ui/form.go#clear | old title still visible
original expired login | Browser replay cleared the draft and closed the form.
variant repository access revoked | The form still displayed a protected title.
```

Use `resolved` when both cases and all items pass. Use `variant` for a failure
of the fixed comparison case and `unresolved` for other outstanding items.
Keep the same blocker ID, file, category, title and fix instructions.
Start the repeated finding's `evidence` with a line listing exactly the
failed item numbers in order, for example `remaining 2` or `remaining 2,4`.
Give the evidence on the following lines. This list carries forward across
resumes. A later rejection under this ID may only retain failures from
that list. A newly discovered problem or a regression in a previously
passed item follows the separate exception rules below. The host rejects
inconsistent reports for format correction before saving a verdict. It
never converts invalid evidence into approval. Use `unverified`
with a blocked verdict and list the gap in `assessments.missing_evidence`.
When a gap and a failure coexist, keep the confirmed blocker and its
`remaining` list alongside the blocked, unverified result.
If a closed path fails again, report `fail` with an observation starting
with `exception F03 | ` and provide a separate, substantiated blocker F03
for that same condition and target. Count this failure only under F03.
If only the new exception fails, the old ID can be resolved while the
new blocker prevents approval.
A blocked recheck needs an unverified case or a substantiated blocker.
An approval cannot silently
drop checks. The `checked_items` and `revised_checked_items` pages retain raw
`items` and expose parsed entries in `reported_coverage`, including member IDs.

Record ordinary first-pass omissions as advisory findings or residual risks.
For a new blocker, use a fresh ID and four lines in `evidence`, for example,

```text
exception regression access
cause The repair removed the clear call in the edited handler.
reproduction Open the existing fixture and replay a denied read.
impact The previously cleared title now stays visible.
```

The last token of the first line must identify a frozen criterion. A
`regression` must cite the causal file in the verified change from the last
reviewed product. A cumulative patch alone cannot establish this link.
The other allowed kinds are `security` and `authorization` (category
`security`) and `data_integrity` (category `correctness` or `security`).
The runtime checks the receipt structure and available file evidence.
The reviewer remains responsible for the truth of the explanation.
Invalid reports follow existing protocol correction rules before settlement.
Corrections consume no rework round and cannot grant approval automatically.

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
