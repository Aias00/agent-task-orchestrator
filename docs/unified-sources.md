# Unified task reads

Ordinary commands use the local authority by default. To opt in, set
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

`local` names the existing standalone ledger selected by the ordinary local
layout. It can be omitted for a controller-only client. A node journal excludes
the worker ledger. Retained cluster execution rows also stay under their
controller's authority. Each controller ID must match the authenticated
`/health` cluster identity. Keep IDs stable across endpoint moves. Configure
each authority once. A second controller for the same cluster shares that ID.

Use an HTTPS origin with a host allowed by the controller. A private CA can
be selected by absolute `ca_file`. Choose one existing server-principal
credential mechanism, an `ATO_SERVER_TOKEN_*` variable or a private absolute
`token_file`. Give that principal read scope and the required repository
grants. TLS verification applies to every GET. The client rejects redirects
and ignores proxy environment variables. The controller applies its own grants
on each request. The local source uses the trusted CLI caller. Its execution
board reads an existing collaboration database in read-only mode with the
local project control ID. Guest membership and issue and task sharing apply
to standalone overviews. A collaboration database that fails to open or
verify its control binding makes that source unavailable. Standalone ledgers
without a collaboration database need no migration.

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

The surface stage can compose readers scoped to the incoming principal and
reuse the task reference and paging rules with the authorized execution board
and HTTP/MCP projections. The CLI's local identity and operator credentials
are private to this composition root. Controls must submit explicitly to the
owning service with its request keys and fences. Notices must retain the
decision occurrence and original authority. Storage and DAG stages own
controller persistence and placement. The board consumes authorized views,
qualified references and availability metadata. Existing local commands and
`ato cluster ... --config FILE` remain the control entry points.
