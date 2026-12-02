# ATO v2 Architecture

ATO uses the same task IDs and operations for standalone tasks, parents, children,
and final acceptance. The Go executable includes the CLI, REST and MCP transports, and PostgreSQL cluster support.

## Task contracts and execution

```mermaid
flowchart TD
    CLI["Host CLI"]
    API["Local REST and MCP"]
    Cluster["Cluster CLI, REST and MCP"]
    Arguments["Task contracts and operation arguments"]
    Local["Local task application"]
    Parent["Parent task interfaces and DAG engine"]
    SQLite["Local DAG backend and SQLite"]
    PG["Cluster DAG backend and PostgreSQL"]
    Node["Node-local execution and command journal"]
    Run["Task executor, product checks and review"]
    Adapters["Provider adapters"]

    CLI --> Arguments
    API --> Arguments
    Cluster --> Arguments
    CLI --> Local
    API --> Local
    CLI --> Parent
    API --> Parent
    Cluster --> Parent
    Local --> Run
    Parent --> SQLite
    Parent --> PG
    SQLite --> Run
    PG --> Node
    Node --> Run
    Run --> Adapters
```

- Task normalization binds the worker, reviewer, and repository and enforces
  UTF-8 byte limits and semantic constraints. Discovery schemas count string
  characters and use the same task limits and defaults. Operation arguments
  define tool and request shapes and shallow validation. Workers, reviewers and
  independent checks use the same Observer policy across all entrypoints.
  [Observer execution policy](observer-execution-policy.md) · [Specification](../internal/contract/spec.go) ·
  [Discovery](../internal/contract/schema.go) · [Arguments](../internal/contract/operations.go)
- The local task application prepares and applies standalone submit, resume,
  STOP, answer, and acceptance. The CLI supplies files, foreground options,
  and optional injected runners. REST and MCP authorize repository aliases,
  enforce scopes and body size, scrub worker environments, and render public
  receipts. Both use the same local request journal when a key is present.
  Scope and binding checks precede receipt replay. The journal checks recorded
  requests before new-intent preflight, records intent before effects, and
  keeps uncertain writes unresolved. [Application](../internal/application) ·
  [Request journal](../internal/storage/sqlite)
- Parent task interfaces resolve child selectors, prepare control arguments,
  and project evidence. The DAG engine owns dependency order, frozen placement,
  capacity, and product authorization. Local controls use the SQLite workflow
  journal and host locks. Cluster controls enqueue fenced commands in the
  PostgreSQL authority. Remote reads go to the frozen execution node and may
  report unavailable evidence or unknown execution. [Interfaces](../internal/ports) ·
  [DAG engine](../internal/parent/engine.go) · [Parent and child tasks](parent-child-tasks.md)
- The task executor runs the worker, independent checks, guardrails, review,
  and settlement for one execution. The final verifier checks and reviews the
  integrated product directly. Adapters handle each provider's invocation,
  sandbox, and protocol. The Observer and Watchdog manage notifications and
  liveness evidence. An opted-in standalone task freezes a verified product
  before publishing a Git commit. Local execution uses the same task/run store
  as verification. For cluster execution the bound node reconciles publication
  under the shared task lease. [Task executor](../internal/runtime/executor.go) ·
  [Host Git finalization](host-git-finalization.md)

## State storage

The host runtime defaults to `$ATO_HOME/v2/` under `~/.local/share/ato/v2/`.

- `ato.db` stores tasks, runs, checks, review groups and members, ACP receipts,
  questions, events, notifications, and Watchdog state in SQLite WAL.
- `ato-workflows.db` and `ato-workflows-locks/` retain local parent and child
  bindings, graph state, and OS locks. `transport-requests.db` holds local client
  intents and receipts. The host CLI uses its own actor namespace for keyed writes.
- PostgreSQL holds cluster task and graph state, request receipts, leases, capacity
  reservations, and queued controls. Each execution node uses a separate
  `node-journal.db` for command intent, fencing, local run bindings, and outcomes.
- `worktrees/` holds isolated Git worktrees. `runtime/` retains per-run logs,
  schemas, and sandbox profiles. Observer heartbeat and settings use the existing
  host state files. Legacy v1 state remains under `~/.local/share/ato/unified-v1/`.

## Safety & Reliability Invariants

1. **Worktree isolation**. Workers operate in the isolated checkout. An explicit
   standalone `commit_on_completion` lets the execution host publish onto
   `ato/<task_id>` while retaining the worktree. Cleanup retains the verified
   commit for opted-in tasks and uses the existing retention flow otherwise.
2. **AGY/CLI default writable sandbox**: Codex workers default to `--sandbox workspace-write -c approval_policy="never"` unless overridden by a verified Codex controller session; read-only reviewers enforce `--sandbox read-only` or the [host outer sandbox](ubuntu.md).
3. **Mutation tripwire**: `internal/runtime/review.go` hashes the full worktree before and after every review turn and fails closed with `MUTATION_VIOLATION` if any file changed.
4. **PID-reuse-safe termination**: `internal/platform` records process birth identities and probes child exit without reaping before signaling process groups.
5. **Non-blocking advisory Watchdog & notifications**: Completion, question, failure, and watchdog notices use independent deduplication keys in SQLite so advisory alerts never head-of-line block business notifications.

## Verification evidence

Within each Run, the executor records a complete host verification round and
its bounded trace event in one SQLite transaction. A round is identified by Run
and attempt. Each criterion has a state, receipt ID, and compact failure
diagnostic. The latest round supplies the status checks and product check
digest. Public check history and `checks_finished` trace events omit command
arguments, output, and environment contents. The v2 migration adds nullable columns and a unique
index for new receipt rows. Legacy receipts retain unknown attempt identity
and their original stored evidence.

Review verdicts are bound to the product fingerprint and effective reviewer
configuration. Checks-only recheck and the local DAG's product gate use the same
approval rules for completed runs. A panel approval reconstructs the result from
all configured member receipts, including response receipts for cross-review.
Fresh review retains worktree mutation checks, STOP and ACP ownership, delivery
and cleanup gates. A checks-only recheck uses the task revision at settlement.
Historical advisory completions are interpreted at read time and can recover
through a new Run.

Worker timeout streaks are derived from settled Run records with explicit worker
timeout evidence. The status diagnostic adds no notification stream. The
Watchdog retains its advisory alert and suppresses a second outgoing notice when
a failure notice already covers that check failure or timeout Run. Those notice
records are committed in the same transaction as the blocked settlement.

## Origin session delivery

The Observer dispatches session notices to verified Codex origins through the
Codex-specific `codex queue --thread … --message …` transport. AGY-origin
notices record `unsupported` and the session can query ATO status by Task ID.
[Observer routing](../internal/transport/host/observer.go) · [Codex queue](../internal/observer) · [Origin receipt](../internal/runtime/executor.go)

The dispatch audit observed that AGY's `--conversation` with `--print` starts an
agent turn. The existing AGY reviewer uses that active route to submit prompts.
The audit found daemon lifecycle operations in AGY's `remote-control` CLI and
no verified passive inbox transport. Passive same-session delivery requires a
supported AGY enqueue operation that verifies the target session, returns a
delivery receipt, and can enqueue without starting an agent turn. ATO would
need an adapter for that operation under its existing notification policy.
[AGY reviewer invocation](../internal/provider/reviewer.go) · [Origin detection](../internal/transport/host/codex_session.go)


## Joint review

`internal/provider/team.go` coordinates 2–8 named sequential members through the existing
read-only adapters. `review_groups` and `review_members` preserve partial results;
a transaction writes the complete host aggregate to `reviews`. All-approve is
required, together with matching product/configuration, owner identity, STOP and
ACP cleanup checks. Schema version 3 transactionally replaces ACP's old unique
`(run_id, round)` key with `(run_id, round, member_id)`; old rows use the empty legacy
identity. No fake rounds or concurrent child management are introduced.
See [joint-review.md](joint-review.md) for the implementation map and unexecuted
acceptance plan.
