# Local task history

Task history records operator intent and controls visibility in the default
list. Execution state, manual acceptance, delivery, and checkout removal keep
their existing authorities. A history operation leaves active work and real
blockers visible in `ato status`. Use the existing `ato stop` command when
execution must stop.

## Record intent and visibility

Set these variables to IDs shown by `ato list`.

```sh
old=task-00000000000000000000000000000001
replacement=task-00000000000000000000000000000002

ato withdraw "$old" --reason 'The request was withdrawn'
ato supersede "$old" --by "$replacement" --reason 'Continue under the revised scope'
ato archive "$old" --reason 'Hide from the default list'
ato status "$old"
ato trace "$old"
ato history "$old" --limit 20
ato archive "$old" --restore --reason 'Return to the default list'
# Equivalent to archive --restore
ato restore "$old" --reason 'Return to the default list'
```

A replacement must already exist in the same repository. Both tasks must
resolve through the local authority. Self-links and cycles are rejected. After
a replacement is recorded, its target remains fixed. Withdrawal and
supersession keep the recorded task and its existing evidence available.

Archiving a workflow hides its members in the default list. Restoring the
workflow restores inherited visibility, and each member keeps its own archive
choice. Use `--all` with `--parent-task-id` to see the complete member list.
Visibility changes work even when a checkout is missing. `ato project archive`
has its own checkout migration and restore workflow.

```sh
ato list --history --limit 50
ato list --archived
ato list --all --parent-task-id "$old"
ato list --pending-acceptance
```

The history view includes tasks with history receipts and members currently
hidden by a parent archive. The pending acceptance view includes archived
tasks eligible for a current acceptance decision. Select one view at a time.
Explicit views use task-ID order and accept the returned `next_cursor` as
`--cursor`. History receipts use newest-first order with their own cursor.
Current status and explicit trace queries still use the original task ID.

History writes record an operator, timestamp and short reason. Use a stable
`--request-id` to replay a history write across intervening changes. Repeating
identical arguments returns the original receipt. Reusing the key for another
request returns an idempotency conflict. Without a key, an exact repeat of the
latest receipt on that axis replays it. Enter a short reason suitable for a
local audit record.

## Retire a checkout

```sh
ato retire "$old" --reason 'Reclaim the merged checkout'
# Copy confirmation_token from the returned item.
ato retire "$old" --reason 'Reclaim the merged checkout' --confirm "$token"
ato prune --dry-run --limit 20
```

Retirement previews by default. Confirmation acts on one task checkout and
checks the same operator, reason, checkout registration, ledger binding,
contents, and local integration head. A new preview is required after a
binding change. For a parent, preview the workflow or a member ID and confirm
one checkout token at a time. Current members of completed local workflows
are eligible when the parent cleanup ledger can prove the member binding,
product and process exit. The member ID identifies the retirement receipt.

Retirement uses the protected task and parent cleanup ledgers. A removable
checkout must be clean, unlocked, and free of live or unknown execution.
Its HEAD and recorded product commits must already be reachable from the
repository's local `main`. Ignored and untracked files, Git operations, pending
manual acceptance, unavailable storage, and unresolved execution can all
result in a keep decision. The check is local and uses the available host
process visibility. It performs no fetch, push, force removal, branch deletion,
or product publication. A missing checkout is held unless the existing
removal protocol has a verifiable prepared receipt. Historical workflow
generations and storage-locked checkouts remain held. Retirement keeps the
task entry, evidence, and independent visibility and acceptance state.

`ato prune --dry-run` reports candidates and keep reasons, paginated by task ID.
It supplies no confirmation tokens. Run `ato retire` for the particular
checkout you want to review.

## Compatibility and authorized reads

Existing local ledgers have empty history until the first history write. The
additive receipt table is installed on that write without a schema version
bump. Existing task, run, acceptance, delivery, and parent checkpoint formats
remain authoritative. The dedicated history CLI can read legacy layouts that
the local maintenance readers support. Ordinary status and list retain their
existing schema compatibility rules. Node mirrors and cluster controllers
retain their existing commands and do not accept local history writes.

Downstream Go views can use `ports.TaskHistoryReader.TaskHistory` through
`host.LocalQueries` for authorized receipts, including the outgoing replacement
ID. `ports.TaskQueries.List` accepts `ListRequest.HistoryView`, and task
summaries from list and status can include `TaskHistorySummary`. The local
list gateway accepts the corresponding `history_view` values `history`,
`archived`, `all`, and `pending-acceptance`. A reader must be allowed to see
the source task and the replacement before a replacement receipt is included.
Free-text operator reasons are available to the local CLI. Network projections
omit those reasons and publish only authorized history metadata.

Use [task goals](task-goals.md) to follow an original objective and its
acceptance evidence across local task continuations.
