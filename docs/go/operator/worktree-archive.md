# Archive and restore local task worktrees

Use the Go `ato` CLI on the host that owns the checkout. Set `ATO_HOME` to
the task's local instance for both commands.

```sh
ato project archive TASK_ID --confirm
ato project archive PARENT_ID --child LOGICAL_TASK_ID --confirm

ato project archive TASK_ID --restore --confirm
ato project archive PARENT_ID --child LOGICAL_TASK_ID --restore --confirm
```

For a parent member, use its task ID from parent status. A replacement
generation can have a different checkout basename. The parent and its
member must be completed, and the member must match its current local
placement and run. The standalone form also accepts a stopped task with
a recorded foreground closure.

The response includes the original and archive paths, HEAD, and branch ref.
ATO moves the checkout into the private `worktree-archives` directory beside
`worktrees` on the same filesystem. The move preserves staged and unstaged
changes, ignored and untracked files, and symlinks. ATO removes the checkout from Git's worktree list.
It moves the original
Git admin directory and index into the repository's private
`ato-worktree-archives` directory under the common Git directory. ATO
pins HEAD under `refs/ato/worktree-archives/` and privately preserves
staged blobs that Git garbage collection could otherwise discard, including
blobs from unresolved merge conflicts. A private copy of the index beside the
checkout also supports recovery if the vaulted index is missing.
Keep the original repository and its task branch at the recorded HEAD while
the checkout is archived. Run the restore command before using the checkout
again. Restore requires the original path to be vacant. It writes and
verifies the staged blobs in Git's object store before removing the private
copies and releasing the protections created by ATO.

Archive operates independently of product cleanup and acceptance. It uses
the existing task database and leaves frozen specs, product records, checks,
acceptance, and run outcomes intact, including legacy and mismatched
products. It works with the current local SQLite schemas and task schema 5
and parent schema 2 without upgrading either ledger.

## Unknown external execution

When archive reports `EXECUTION_UNKNOWN`, independently verify that the
external provider execution for the indicated run ended. Retain the provider
receipt or the operator's observation and supply a private JSON file
referencing that evidence.

```json
{
  "task_id": "task-0123456789abcdef0123456789abcdef",
  "run_id": "run-0123456789abcdef0123456789abcdef",
  "state": "canceled",
  "reference": "Provider execution 123, terminal cancellation receipt 456"
}
```

Pass `--execution-ended /path/to/evidence.json` alongside `--confirm`.
Use an absolute path with no symlink components.
Accepted states are `completed`, `failed`, and `canceled`. The operator
verifies the external receipt. ATO verifies the task and run binding and
records the file's SHA-256. It separately checks recorded local process
identities and groups. Pending input delivery or review-bridge operations
require their own reconciliation. A single evidence file can account for one
unresolved run. The archival receipt leaves the execution outcome as recorded.

## Interrupted operations

Repeat the same command after an interruption. The states `archiving` and
`restoring` indicate a durable intent that still needs its completion receipt.
If the original command recorded the evidence digest, a retry can use that
intent without rereading the file. The archive event commits only after the
checkout is in its private location. The restore event commits only after
it is back at its original path. Task trace records `worktree_archived` and
`worktree_restored`.

If a path is occupied or a binding has changed, verify the original paths and
Git registration before retrying. Preserve the SQLite ledgers, archive
directory, and Git worktree metadata together for recovery.
