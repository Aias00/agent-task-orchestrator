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

## Configure storage for new local worktrees

Use the same `ATO_HOME` for these commands and for task dispatch.

```sh
ato system worktree-storage get
ato system worktree-storage set /Volumes/data/ato-local
ato system worktree-storage reset
```

Choose an absolute, symlink-free path with an existing parent. On macOS,
mount the volume before running `set`. ATO can create the final directory.
An existing directory must be private, owned by the ATO account, and empty
on first setup. ATO initializes sibling `worktrees` and `worktree-archives`
directories on that filesystem. `get` reports the selected root and whether
its storage is available.

A running local scheduler reads the setting when it reserves each new
checkout. Restart is unnecessary. Existing checkouts and archives keep
their original locations, including across `reset`. The default root is
`$ATO_HOME/v2` or `$ATO_HOME` for a classic Go layout. ATO keeps its database,
artifacts, runtime and notification state in the instance directory. Keep
`worktree-placements` in the instance backup and keep the storage directory's
`.ato-worktree-storage` identity file with its checkouts and archives.

When a selected volume is unavailable, new reservations for that volume
fail with `WORKTREE_STORAGE_UNAVAILABLE`. Reconnect the volume and retry.
You can select a different root for future checkouts while the old volume is
unavailable. Tasks on the old volume still require it for checkout operations.
ATO locks the Git worktree registrations for custom storage so Git can
preserve them while the volume is disconnected.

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

## Retire completed parent worktrees with legacy observations

Run the release binary from outside the target worktrees on the checkout
host with `ATO_HOME` set to the local instance. The parent must be completed
and its members must have run locally in the same repository. This command
supports task schemas 6, 7, and 8 with workflow schema 3 without store migration
or service restart.

```sh
ato project retire-worktrees PARENT_ID
ato project retire-worktrees PARENT_ID --confirm EXECUTION_TOKEN --confirm INTEGRATION_TOKEN
```

Review the dry-run report's generation, path, changes, and
`descendant_evidence`. Copy the `retirement_token` from each checkout
you authorize. Execution and integration checkouts have separate tokens.
Confirmation checks the reviewed contents and bindings again. Known live
descendants and visible users of the checkout or its private Git directory
block retirement. ATO checks executor and launch groups and checks whether
a sampled PID still names a process group after the leader exits or is
reaped. A surviving group or a group that cannot be ruled out blocks
retirement. Keep the selected paths quiescent during confirmation.
Ordinary cleanup keeps checkouts with incomplete version 1 sampling. The
retirement tokens above authorize those specific legacy checkouts.

The parent records the token, partial evidence, and a verified independent
Git checkout under `artifacts/cleanup/PARENT_ID/` before removal.
Use the receipt's archive path to recover files or the staged index.
For a `prepared` receipt or a lost response, repeat the same confirmation
and check each selected checkout for `receipt.state: removed`. If Git still
lists the exact prepared registration as prunable, retry moves its admin
directory to the receipt's `quarantined_git_dir` and preserves other Git
registrations. A replacement at the original path or Git admin directory
blocks recovery. If the checkout contents changed after its archive was
prepared, review a fresh dry-run
report and confirm its new token. The replacement receipt lists the earlier
archive and its authorization under `prior_retirements`.

## Recheck completed local workflows

Run `ato project cleanup PARENT_ID` to preview. For a completed local parent
whose members and final acceptance passed, cleanup can recheck version 2 gaps
caused by short-lived leaders, missing live samples, unavailable command
metadata, or a changing process topology. The recheck requires matching
generation admissions, launch reservations and claims, run ownership, child
starts, reaps and closeouts. Members with manual criteria also need an approval
bound to the current run, product, generation and input. Cleanup checks the
actual executor, including the process in an applied launch receipt, and the
recorded child and sampled processes and their groups. The scheduler that
requested a confirmed launch may remain running. Live or unverifiable execution
processes, missing evidence and other coverage gaps keep the affected checkouts
in place.

Run `ato project cleanup PARENT_ID --confirm` to repeat the checks and remove
eligible checkouts. A checkout or private Git directory in use blocks removal.
Cleanup verifies an independent recovery archive before removing a checkout.
The report and removal receipt retain `coverage_gaps` and record `recheck`.

A separately archived current execution checkout appears as
`already_archived` once its archive receipt and recovery files are verified.
Cleanup leaves that archive in place and can remove its eligible historical
execution and integration checkouts. An archive or restore in progress keeps
the related checkouts in place. If removal stops after preparing a receipt,
repeat the same cleanup command to recheck and finish it.
