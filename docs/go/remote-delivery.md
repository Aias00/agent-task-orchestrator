# Local remote delivery receipts

Use these commands on the local ATO host after a standalone Git task completes
host verification. The source comes from the completed task's bound product and
run. A completed, matching `host_finalization` receipt can supply the published
commit when the product has no top-level commit. A checkout head or a commit
recorded solely by cleanup cannot supply source evidence.

The examples use `refs/heads/main`. Use the full target branch ref on the primary
repository's preconfigured `origin`, and replace `TASK_ID` with the ATO task ID.

```sh
ato project remote-delivery intent TASK_ID refs/heads/main
# The authorized controller publishes independently and performs any required CI checks.
ato project remote-delivery reconcile TASK_ID refs/heads/main main-1
ato status TASK_ID
ato trace TASK_ID
ato project trace TASK_ID
```

`intent` records the task, accepted run, product, source commit, configured
origin fingerprint, and target branch. It can be repeated safely and makes no
remote request. `reconcile` requires a matching intent. ATO reads the branch head from origin. A disposable bare repository first tries
to prove ancestry from existing local Git objects. If that cannot prove inclusion,
it fetches the branch and checks that its head still matches the observation
before evaluating the fetched history. This
leaves the primary and task repositories' refs, index, and worktree alone.

Use a stable request ID per observation, such as `main-1`. An interrupted
reconciliation appears as `reconciling` in status. Repeat the command with the
same request ID to resume it or retrieve its settled observation. Use a new
request ID for a fresh observation, including after a temporary remote failure.
A changed source binding, origin URL, or target branch requires its own intent
and a fresh request ID. Reusing a request ID for a different binding on the
same task returns `IDEMPOTENCY_CONFLICT`.
These operations leave task completion and notification delivery independent.

Local status includes an optional `remote_delivery` array. Each entry covers
one binding and target. `latest_observation` records the most recent observation
with its time and, when available, the observed head. `last_verified` retains
the latest successful observation and its timestamp even if a later check
finds a rewrite, missing branch, or unavailable remote. Treat that field as
historical evidence at the stated head and time. The receipts and lifecycle
events live in the task ledger and survive worktree cleanup.

| Observation | Meaning |
| --- | --- |
| `verified` | The source is the observed branch head or an ancestor of it |
| `not_contained` | The complete fetched branch history excludes the source |
| `target_absent` | Origin responded without the requested branch |
| `remote_unavailable` | Git could not reach or read origin successfully |
| `proof_unavailable` | A consistent ancestry check could not be established, for example because the ref moved during the read or history was shallow |

A successful CLI envelope means the observation was recorded or retrieved.
Check the observation state for ancestry verification. Missing or conflicting
source evidence returns `INVALID_EVIDENCE` before the observation. Delivery
receipts cover fast-forward and merge ancestry. Squash and rebase integrations
that replace the source commit cannot establish it. PR state, CI results, and
branch protection are checked independently by the controller.

This interface is for trusted local CLI operators and standalone tasks.
Configure exactly one `remote.origin.url` directly in the primary repository's
common Git config. It supports local paths, `file://` URLs, HTTPS without
embedded credentials, and SSH URLs or scp-style addresses. SSH uses standard
keys, an available agent, and known hosts with interactive prompts and SSH
config disabled. The observer ignores Git URL rewrites, includes, configured
credential helpers, and HTTPS redirects. Use an accessible origin under those settings.
For a GitHub repository at `https://github.com/OWNER/REPO` (default port or
explicit `:443`), the delivery host can use its existing GitHub CLI login or
macOS Git Keychain entry. Other HTTPS hosts and ports stay anonymous. See [HTTPS authentication for host delivery](../zh/host-git-finalization.md#https-认证).
The CLI and receipts expose the origin fingerprint and stable states without
publishing the URL or raw Git diagnostics.
