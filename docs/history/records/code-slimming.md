# Code slimming audit implementation

Historical design or implementation record. The current execution contract is described in the [Observer execution policy](../../observer-execution-policy.md).

**Historical record.** The separate workflow commands, routes, tools and IDs shown here have been retired. Use the [current parent task contract](../../parent-child-tasks.md). Results below apply to the revisions recorded here.

Implemented against `915a6ab` (including workflow hardening after `ccb4ab9`).
**Untested:** source and diffs were manually inspected; no tests, smoke tests,
compilation checks, builds or provider calls were run for this change. Coordinator
source review is complete; implementation is retained in the isolated task branch.

## Changes

1. Removed the audited unused runtime imports and the unused `ExecutionBackend`
   Protocol. `LocalBackend` and Engine's existing backend calls remain intact.
   Retired `time_policy` / `advisory_checks` defaults and system-status fields;
   existing settings files remain readable. Historical advisory completion,
   acceptance and recovery handling remain intact. Dependency-probe imports in
   `server/entrypoints.py` remain intentional.
2. Added three dependency-free projections in `ato/projections.py`: task summary,
   diff metadata and inbox row. CLI keeps filesystem repository paths, its legacy
   list flag and diff status; server keeps aliases and its existing omissions.
   Repository, principal and workflow authorization, row selection, and server's
   task-scoped question lookup remain in their original callers.
3. Server and cluster share host/origin/body-limit and token syntax validation,
   listener options and protocol logging suppression. Token namespaces, digest
   duplicate checks (including node/principal collisions), constant-time digest
   comparison, scope separation and node grants remain in their existing policy
   paths. Cluster retains TLS certificate/key pairing and HTTPS endpoint policy;
   local serve does not acquire new TLS options. Optional imports remain lazy.
4. Base adapter helpers replace seven runtime/tmp initialization copies and three
   raw worker stream-retention copies. Vendor command lines, native sessions,
   parsing and diagnostics are unchanged. Cursor's leakage suppression and
   member-private reviewer redaction/permissions retain their separate policies.
5. Run and recheck share diff/guardrail collection and check/product recording.
   Ordering remains checks → STOP gate → frozen receipts → product construction.
   Main-run timeout forwarding and recheck's default check timeout are retained.
   Separate control flows retain retries/no-progress counters, checks-only review
   reuse, fresh worktree checks, reviewer/product binding and mutation tripwires.
   Calls still pass through `executor.product.*` and `store.save_checks`, retaining
   existing patch points.
6. Added 17 focused regression test methods across `test_code_slimming.py`,
   `test_adapter_boilerplate.py`, `test_cluster_contract.py` and
   `test_verification_settlement.py`; updated the legacy-setting assertion without
   removing check-failure coverage. README now links the historical
   [combined validation evidence](combined-validation.md), with its limits,
   rather than calling the merged workflow/cluster implementation untested.
   That evidence does not validate this refactor or later hardening.

## Runtime size

Physical text lines, including comments/blanks, for every runtime file under
`ato/` (Python plus the existing bridge JavaScript), including the new projection
module; excludes tests/docs. Counted from Git base contents versus edited files,
without importing or executing runtime code.

| Area | `915a6ab` | Edited | Net |
| --- | ---: | ---: | ---: |
| Top-level `ato/` | 5,594 | 5,597 | +3 |
| Adapters | 1,674 | 1,679 | +5 |
| Cluster | 1,460 | 1,424 | -36 |
| Server | 936 | 961 | +25 |
| Workflows | 1,576 | 1,563 | -13 |
| **Total** | **11,240** | **11,224** | **-16** |

Helper definitions add lines in some areas while removing duplicate maintained
operations. No large module was split or formatting compressed to reduce counts.

## Deliberate nonchanges and review risks

- SQLite task/workflow/journal stores and PostgreSQL authority remain independent.
  No migration, backend API extension, schema DSL or mandatory dependency added.
- Server, cluster and workflow environment filters retain their different secret
  sets and inheritance policies; no credential filtering was generalized.
- Worktree leases, ownership checks, STOP/status hardening, read-only reviewers,
  PID identity cleanup and default workspace-write workers remain intact.
- Sensitive review boundaries are exact wire-field omissions, invalid-config
  errors, lazy imports, and STOP before recording checks. One intentional error
  normalization fixes a malformed cluster origin (for example, an integer): the
  shared validator now returns `INVALID_SERVER_CONFIG`, matching the local server,
  rather than leaking `AttributeError`. Valid configuration behavior is unchanged.
  In recheck, a STOP signal from check execution or the post-check gate reaches
  its existing stopped settlement; non-STOP errors still propagate. Runtime
  equivalence remains unverified until the pending suites are authorized.
- There were no live-state edits, installation, deployment, restart, merge or push.

## Pending commands (do not run without separate authorization)

```sh
python3.12 scripts/run_tests.py
python3.12 scripts/run_tests.py --server
python3.12 scripts/run_cluster_tests.py
python3.12 scripts/check_server_transport.py
```

Use temporary ATO_HOME/CODEX_HOME and synthetic providers. Optional suites need
already-available server dependencies and an isolated PostgreSQL test instance;
this task does not authorize installing them. Historical combined validation did
not qualify real models, physical multi-host operation, TLS deployment, power-loss
recovery or PostgreSQL HA. Execution validation remains pending user notice.
