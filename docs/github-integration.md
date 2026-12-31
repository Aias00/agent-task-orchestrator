# GitHub integration

[简体中文](zh/github-integration.md)

ATO natively tracks GitHub repositories, projects their activity into the execution workbench, opens tasks from GitHub events, and reports task state back to GitHub. The integration lives in the ATO server, the `web/workbench` frontend, and the official `ato-webhook` receiver. The former stand-alone desktop dashboard is retired; browsers use the workbench.

## Scope

In scope:

- Repository management: tracking GitHub repositories that are bound to authorized ATO repositories.
- Dashboard data: cached pull requests, issues, Projects v2 items, the yearly activity heatmap, and daily activity records.
- GitHub-driven dispatch: Issue labels, Issue/PR comment commands, and pull request events open ATO tasks.
- Writeback: task state changes are reported as issue/PR comments and labels.
- Associations: GitHub issues/pull requests stay linked to the ATO tasks created from them.

Not in scope for this version:

- Contributor rankings and ASF role badges.
- GitHub Enterprise Server and GitHub App installation tokens. The first version uses one server-side token for `https://api.github.com`.
- Task operations from GitHub comments. Answers, acceptance, STOP, and resume stay in the workbench, REST, and MCP.

## Credentials and authorization

The ATO service holds one GitHub token and binds GitHub repositories to ATO repository aliases in the server configuration:

```json
{
  "github": {
    "token_env": "ATO_GITHUB_TOKEN",
    "repositories": { "demo": "example-org/example-repo" }
  }
}
```

- The token is read from the environment named by `token_env`; it is never stored in the state database, returned by operations, or written to logs.
- The GitHub API origin is fixed to `https://api.github.com`. ATO does not fetch user-supplied URLs for this integration.
- Every dashboard read and repository change is authorized against the bound ATO repository alias. A principal sees only GitHub data for aliases it may access.
- `github_board` requires `read`; `github_sync` and repository changes require `control`. Mutations use the existing `request_id` / `Idempotency-Key` rules.

Restart `ato serve` after changing GitHub repository bindings or the service token. The listener creates the GitHub client at startup. A reload that changes these settings returns `BINDING_CHANGED` and keeps the previous configuration.

## Operations

| Operation | REST | Scope | Purpose |
| --- | --- | --- | --- |
| `github_board` | `GET /api/v1/github/board` | `read` | Authorized dashboard snapshot with optional `year`, `date`, and `repo` (ATO alias) filters. |
| `github_pr_evidence` | `GET /api/v1/github/pr-evidence?repo=demo&number=42` | `read` | Read the cached sample for a tracked PR. |
| `github_pr_evidence_refresh` | `POST /api/v1/github/pr-evidence` | `read` + `control` | Refresh one PR with `{"repo":"demo","number":42,"refresh":true}` and an idempotency key. |
| `github_sync` | `POST /api/v1/github/sync` | `control` | Refresh cached GitHub data for one tracked repository or all tracked repositories. |
| `github_repo_add` | `POST /api/v1/github/repositories` | `control` | Start tracking a bound repository and record its optional color tag. |
| `github_repo_update` | `POST /api/v1/github/repositories/{repo}/update` | `control` | Change the enabled flag or color tag of a tracked repository. |
| `github_repo_remove` | `POST /api/v1/github/repositories/{repo}/remove` | `control` | Stop tracking a repository and drop its cached dashboard rows. |

The same operations are exposed as MCP tools (`ato_github_board`, `ato_github_pr_evidence`, `ato_github_pr_evidence_refresh`, `ato_github_sync`, `ato_github_repo_add`, `ato_github_repo_update`, `ato_github_repo_remove`) and through the workbench API under `/workbench/api/v1/github/...`. `github_board` returns tracked repositories with their sync state, tracked pull requests and issues, Projects v2 items, and the activity heatmap and daily record for the requested year and date.

`github_sync` follows GitHub pagination for pull requests, issues, commits since January 1 UTC of the current year, Projects v2 and their cards. ATO updates each repository snapshot only after all its pages load. Projects have a separate snapshot. A failed page leaves the previous snapshot in place and the sync reports the failure.

Retry a mutation with the same request ID to retrieve its recorded result. Use a new ID for a new action, including a fresh sync. Reusing an ID with different arguments or changed repository bindings returns `REQUEST_CONFLICT`. If an alias is rebound to another GitHub repository, the dashboard hides the old repository and stops syncing it. Add the new binding to start tracking it.

### PR evidence and ATO acceptance

Open **Tracked items → PR evidence**. The board and the detail GET use the local GitHub snapshot. Supply the configured ATO alias and a positive PR number. GET rejects `refresh=true`. Use POST for **Refresh PR** with `Idempotency-Key`, or call `ato_github_pr_evidence` with the same two selectors and explicit `refresh: true` and `request_id`. The separate control tool `ato_github_pr_evidence_refresh` requires the same mutation arguments. Retrying a key reads the current authorized snapshot after checking the refresh receipt. Use a new key for a new sample. Browser refresh also requires enabled board actions.

The response carries the sampled `head_sha`, `evidence_synced_at`, raw GitHub decision and rollup, evaluated reviews and checks, previous samples and observed history. Incomplete evidence makes both summaries unknown. Individual blockers and older opinions remain visible. A cancelled job needs proof of execution or non-execution, timestamps alone leave the stage unknown. Missing attempt order stays unknown. `history_complete` is independent of current coverage. Refresh updates the local GitHub cache and request receipt. Branch protection and ATO task state retain their own authority.

For optional task comparison, set `github.webhook_port` to the co-located receiver's loopback port and `github.webhook_principal` to the configured ATO principal used by that receiver for status reads. Restart the service after changing the binding. The host uses that principal's bearer on the fixed loopback management route only. It calls `GET /manage/github/associations?repo=demo&full_name=acme%2Fdemo&pr=42` (up to 200 recent matches), then checks the requesting user's task status access and repository binding for every task. A missing receiver, missing association and inaccessible task all yield the same empty `internal` list. Only completed, accepted products with a full commit OID can match or differ from the sampled head. A product ID, branch, tree or patch alone yields `incomparable`.

An internal acceptance requires applicable host checks, usable required approval and any manual acceptance bound to the current product, run and base. A task that finished with failed checks remains blocked. A missing or unconfirmed head disables commit comparison. `internal_partial` identifies a truncated or interrupted result when some tasks are visible.

Refresh works on tracked open PRs. Rejected targets retain the error under the same key, including after a PR reopens. Use a fresh key to sample it. If the connection closes after the cache records an incomplete sample, replay reads the authorized cache. An indeterminate storage outcome remains unresolved.

If a detail read or refresh returns 401, the workbench clears open evidence and waits for **Retry**. On 403 or 404 it clears the details and reloads the visible repositories. A control denial also hides refresh actions. Expand a visible PR to read its task evidence again. Responses from requests that began before the denial are discarded.

## Storage

Cached GitHub data is derived state kept in a dedicated SQLite file, `github-cache.db`, under the ATO state directory (`ATO_HOME`, `~/.local/share/ato/v2` by default). The cache is local-server state: cluster controllers do not advertise the GitHub operations and PostgreSQL parity is not part of this version.

Tables:

- `github_tracked_repos`: alias, full name, owner, name, default branch, color tag, enabled flag, last sync time, open PR/issue counters.
- `github_tracked_items`: pull request and issue snapshots per repository (state, draft, author, labels, URLs, timestamps).
- `github_pr_reviews` and `github_pr_checks` store sampled review and CI evidence. The tracked PR row carries the head SHA, GitHub review decision, sample time, completeness, and version. A migration leaves existing items unverified until sync.
- `github_project_items`: Projects v2 cards (project, repository, content type and number, status, priority, iteration, URL, timestamp).
- `github_daily_activities`: dated activity records used by the heatmap and the daily record view.
- `github_sync_state`: per-scope sync status, last sync time, and error message.

Removing tracking deletes the repository's cached rows; the next sync rebuilds them. The cache file is created owner-only beside the task ledger, and mirrors the existing standalone state layout.

### Pull request evidence

Sync selects open PRs in groups of 20. For each PR it matches the REST head, GraphQL head and last commit. Reviews and contexts each start with 50 records and allow three additional pages. Rechecks share the repository's 20-request evidence budget. Further evidence requests stop below 200 remaining points. Each incomplete PR carries a reason. A repository fetch failure makes the previous details historical, and a superseded write leaves newer evidence in place.

The Go service exposes the board summary under `Item.Evidence`. `Service.PREvidence` reads a tracked PR from the cache. `Service.RefreshPREvidence` accepts independently authorized visible and control aliases and samples one open PR. The caller resolves both grants. Only this explicit refresh requests Actions jobs and cancellation annotations. History contains observed records and has its own completeness flag. An unknown attempt order leaves `is_latest` null. The cache reports visible opinions independently of GitHub's branch protection and ATO task acceptance.

The rate-limit stop applies to all remaining repositories in the same sync. The request counter resets per repository. `sample_scope` identifies a repository sample (`repo`) or a targeted refresh (`pr`). After a repository failure, a successful targeted sample restores just that PR. Other PRs retain their gaps and the repository receipt still describes the bulk operation.

A verified run attempt and logical key follow the same head, source, workflow, run and check through queue, execution and completion. Each poll supplies the current status and timestamps. A delayed success missing a known newer attempt yields `attempt_order_unknown`. Jobs seen only in Actions history retain their references without a latest flag. A changing connection can yield a second state for one ID. The incomplete sample keeps the blocker and records the alternate state in `conflicting_state`.

## Workbench

`web/workbench` gains a GitHub view with three areas:

- Overview: yearly activity heatmap and the daily activity record for the selected repository and date.
- Tracked items: pull requests, issues, and Projects v2 cards for the selected repository.
- Repository management: add, enable, disable, and remove tracked repositories, set color tags, run `github_sync`, and read the last sync status.

The view follows the existing workbench conventions: same-origin session authentication, the existing CSP, locale strings in Chinese and English, and the same API envelope as other task views. Repository changes (sync, track, update, remove) honor the execution board `can_act` action flag; read-only boards keep the reads available and disable the write controls.

## Webhook receiver

`ato-webhook` gains a `github` adapter served on the loopback listener at `POST /webhooks/github`. See [examples/github-webhook.json](../examples/github-webhook.json) for a complete configuration.

- Verification: every delivery must carry `X-Hub-Signature-256`, an HMAC-SHA256 of the raw body keyed by the secret named in `github.webhook_secret_env`. Missing or invalid signatures are rejected with `401` without reading task state. Requests with an `Origin` header are rejected.
- Delivery identity: `X-GitHub-Delivery` is required. The ATO submission uses the idempotency key derived by `contract.InboundKey` from `ato-webhook-v1`, `github`, the repository full name, and the delivery ID. The receiver's SQLite journal deduplicates replays. `ping` deliveries are acknowledged without creating work.
- Client identity and rate limits: source quotas are keyed by route and client address, and sender quotas by repository and verified sender. The `ato-webhook` command listens only on loopback TCP. Set top-level `trusted_proxies` to the proxy IP addresses or CIDRs. The parser accepts `"unix"`, which has no effect on TCP connections. Only from a listed proxy peer does `ato-webhook` parse `X-Forwarded-For` right-to-left or fall back to a single `X-Real-IP`; other peers ignore forwarding headers and use the peer address. Behind a reverse proxy, set `trusted_proxies` to the proxy address and make the proxy overwrite `X-Real-IP` or strip and append the real client address to `X-Forwarded-For`.
- Routes: `github.repositories` maps `<owner/repo>` to a route with an ATO repository alias (`repo`), a required `senders` allowlist, optional triggers, an optional writeback policy, and a task specification template.

### Triggers

Each route may enable any of the following triggers:

| Trigger | GitHub event | Configuration | Task spec source |
| --- | --- | --- | --- |
| Issue label | `issues` with action `labeled` | `triggers.issue_label.labels` (label allowlist) | `triggers.issue_label.spec` |
| Comment command | `issue_comment` with action `created` on an issue or pull request | `triggers.comment_command.command` (for example `/ato run`) | `triggers.comment_command.spec` |
| Pull request | `pull_request` with actions from the configured list | `triggers.pull_request.actions` (for example `opened`, `synchronize`, `reopened`) | `triggers.pull_request.spec` |

The comment command must be the prefix of the first non-empty line of the comment body. Remaining text after the command is available to the template as `{command_args}`. The sender login of every trigger must appear in the route's `senders` allowlist.

### Task specification templates

A trigger carries a task specification object like the ones accepted by `POST /api/v1/tasks`. String values in the template may contain these placeholders:

- Issue context: `{issue.number}`, `{issue.title}`, `{issue.body}`, `{issue.url}`, `{issue.labels}`.
- Pull request context: `{pr.number}`, `{pr.title}`, `{pr.body}`, `{pr.url}`, `{pr.head_sha}`, `{pr.head_ref}`, `{pr.base_ref}`.
- Delivery context: `{sender}`, `{command_args}`, `{comment_url}`.

Placeholders are replaced with JSON-escaped values, and text bodies are truncated to a bounded UTF-8 length before substitution. `{pr.head_sha}`, `{pr.head_ref}` and `{pr.base_ref}` are available only to pull request event triggers; an Issue/PR comment command on a pull request provides the PR number, title, body and URL, and rejects the event when a template requires an unavailable placeholder. A template that does not produce a valid task specification is rejected and recorded without calling ATO. `base_ref` in the template is passed through unchanged; `HEAD` resolves to the ATO repository HEAD, while `{pr.head_sha}` requires that commit to exist in the ATO repository.

### Associations and writeback

When ATO accepts a task, the receiver stores an association (repository, subject kind and number, task ID, status comment ID, last known state) in its SQLite journal (`github_tasks`) and exposes read access at `GET /manage/github/associations`, authorized with the receiver's ATO bearer token. A background worker polls `GET /api/v1/tasks/{task_id}` with backoff and, when the task state changes, applies the route's `writeback` policy:

- `writeback.comments`: create or update a single status comment on the issue or pull request. The comment carries a hidden `<!-- ato-association:<task_id> -->` marker and is edited in place for later state changes.
- `writeback.labels`: add the configured label for the current state (`running`, `passed`, `failed`) and remove the other mapped state labels.

Task statuses `completed` and `passed` map to `passed`; `failed`, `stopped`, `cancelled`, `canceled`, `invalidated`, and `rejected` map to `failed`. All other statuses (including `blocked`, `waiting_input`, and `awaiting_acceptance`) keep the `running` label and keep polling until the task settles. When `task_web_url` is configured, the status comment links to `<task_web_url>/tasks/<task_id>`, the same task page used by other channel messages.

Writeback uses the token from `github.token_env`, a fixed GitHub API origin, bounded responses and bounded retries with backoff. Explicit permanent rejections are recorded on the association. A `404` while editing a deleted comment uses the creation flow for its replacement.

**New deliveries.** The receiver journals each comment creation before sending the POST. A second hidden marker identifies the delivery, frozen request, task, destination, status text and any replaced comment. The receiver saves the ID before it applies labels. If the response is lost or truncated, or the receiver exits before saving the receipt, subsequent polls use the same credential to read `/user` and enumerate the original issue's comments. Only one exact match for both publisher ID and original body across a complete result permits recovery. The receiver then resumes unfinished steps, editing the recovered comment if the task state has changed.

If identity is unavailable (including tokens without `/user`), access is denied, pagination is incomplete, or the match is absent or ambiguous, creation stays on hold. A partial identity response, missing author ID on a matching body, empty advertised page or inconsistent last page also leaves the receipt pending. Inspect the unfiltered `GET /manage/github/associations` with the receiver bearer token. An unresolved receipt shows `comment_receipt_pending: true` and `done: false` even after automatic checks reach the normal retry limit. Check the original repository, issue, delivery and task before intervening. No task replay is required. Existing deliveries keep their original policy across upgrades and redeliveries.

## Security

- GitHub requests are verified before any state is read: HMAC-SHA256 with constant-time comparison, a single signature header, body size limits, strict JSON decoding, and required delivery IDs.
- Secrets (webhook secret, GitHub token, ATO bearer) come from the environment; they are never logged and are covered by existing redaction.
- The GitHub API origin is fixed; ATO never fetches URLs supplied by events or templates. Links from events are stored as text only.
- Authorization is enforced twice: ATO checks the receiver principal's scopes and repository bindings for submissions and status reads, and the workbench checks the signed-in principal's repository access for dashboard reads and repository changes.

## Testing

- Unit tests cover signature verification vectors, missing and duplicated headers, body limits, replay deduplication, route allowlists, template substitution and escaping, and invalid template rejection.
- Sync tests use an injected HTTP transport against `httptest` GitHub GraphQL and REST fixtures and a fake ATO API, following existing provider and webhook test patterns.
- Storage tests cover both SQLite and PostgreSQL backends through the shared record layer.
- Workbench tests cover the new view's data mapping and run `tsc --noEmit`, `npm test`, and `vite build`.
- Repository guardrails (`check_core_dependencies.sh`, `check_tracked_artifacts.mjs`, `check_doc_links.mjs`, and the operation matrix) remain green.

## First-version limitations

- One server-side token; no per-user GitHub credentials and no GitHub App flow.
- The dashboard cache is local standalone state; cluster controllers and PostgreSQL parity are not included.
- Projects v2 data requires a token with Projects read access; without it the project item list stays empty and the sync state reports the missing capability.
- `github_sync` runs within one request (90 second deadline); very large repositories may need smaller tracked sets or a future background sync worker.
- The legacy `gh-dash` desktop `config.yml` section rules are not imported; repository tracking is managed through the operations above.
