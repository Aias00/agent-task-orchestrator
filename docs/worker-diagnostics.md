# Worker diagnostics

Run `ato agent doctor` in the local execution environment. Read
`data.worker_diagnostics` for Worker rows, `data.repository_access` for the
repository selected by `ATO_REPO_ROOT`, and `data.worktree_storage` when external
worktree storage is configured. `data.worker_receipts` contains recent
observations from local runs when the local ledger can be read.

Use `ato agent doctor --probe-versions` to run the existing bounded CLI help
and version probes on that host. Plain doctor reads candidate metadata and
runs the existing platform sandbox checks. A discovered executable stays
`unverified` until the help preflight checks its provider identity and
protocol. Version probing can execute CLI candidates during preflight, so run
it in an environment whose Worker candidates you trust.

For a cluster, read `GET /api/v1/nodes` or call `ato_nodes` with the
existing cluster read grant. Each visible node can return
`worker_diagnostics.workers`, `worker_diagnostics.repositories`, and
`worker_diagnostics.run_receipts`. The startup snapshot uses the node
service's sanitized Worker launch environment and existing preflight. The
`worktree_storage` fact reports access to the service's worktree directory.
Each node exposes up to 64 authorized repository access rows and 64 recent
run receipts. Reading
the inventory uses the saved heartbeat. It issues no CLI probes, provider
requests, account reads, refreshes, logins, or Git fetches. Node and repository
grants determine which rows are visible. Run receipts also require access to
the task and a matching node and generation. Older nodes may omit the
diagnostics object.

## Worker selection

`provider` and `protocol` identify a Worker row. Codex batch and app-server
have independent preflights. DSH reports its headless NDJSON protocol.
`declared` comes from ATO's adapter declarations. `installation`,
`preflight`, and the per-mode `sandbox` facts report local observations.
A `run_receipts` entry refers to one run and event. A native initialization
or an applied batch receipt can witness the protocol for that run.

`selection` is `selected`, `unverified`, `rejected`, or `unavailable`.
`selection_reason` describes the decision. The ordered `candidates` list
contains up to 16 inspected candidates. Each entry has a source category,
state, reason, and optional layout version. An identity or protocol mismatch
can reject a PATH entry and let discovery continue. An explicit pin
(`pinned: true`) stops discovery at its own result, including a rejected
identity, rejected protocol, or inaccessible executable. Later candidates
that discovery did not reach do not appear in the list.
`candidates_truncated` marks a candidate or probe limit. See the
[discovery rules and budgets](workers.md#worker-executable-discovery).

`selected_version` records the selected installation's version label when
the layout provides one. `selected_version_source` is `layout` or
`cli_version`. `measured_version` records the CLI version probe result or,
on a run receipt, the protocol version measured in that run. The two can
differ. `minimum_version` is reserved for an enforced CLI minimum.
`required_version` records an exact pin such as the DSH CLI package version.
DSH reports `minimum_node_version` and, when measured, `measured_node_version`.
Fields without supporting version evidence are omitted.

## Evidence and freshness

Each fact contains `state`, optional `source`, `observed_at` and
`expires_at` timestamps, and a `next_step` action code.

| State | Meaning |
| --- | --- |
| `unknown` | Evidence is insufficient to establish a result |
| `not_checked` | The available diagnostic did not attempt this check |
| `unsupported` | The adapter or host does not offer that check or mode |
| `passed` | The indicated source confirmed the narrow check |
| `failed` | The indicated source recorded an explicit failure |
| `expired` | The timestamped observation is historical |

Local observations and run receipts expire after 15 minutes. A quota receipt
expires earlier if its recorded reset falls within that interval. The node
view also ages out facts from a non-current node and receipts from a non-ready
node. A heartbeat preserves the probe timestamps.

Before dispatching a standalone command or a graph member, the node checks
the cached installation, preflight, sandbox and worktree storage timestamps.
If any has expired, it runs the existing bounded Worker version probes and
checks storage again. Concurrent refreshes on the node share the same probe.
This can add dispatch latency and uses the caller's deadline. There is no
background refresh process. A failed refresh leaves expired evidence in
place for the next attempt. Existing placement and launch checks still apply.

For an immediate check, run
`ato cluster worker-versions --config controller.json --node edge --refresh`.
The next heartbeat carries updated facts. A `refresh_hint` of
`check_node_heartbeat` calls for checking node connectivity first.
See [Worker version management](worker-version-management.md) for access requirements.

In `repository_states`, `ref_source: local_refs` means the node read HEAD
and the locally stored remote-tracking HEAD. The optional `base_fetch`
reports the last automatic fetch attempt for the configured repository
during this node process. Its `at` and optional `last_success` are UTC
timestamps. The `fetched` result requires successful base resolution.
`base_unavailable` means the requested commit was still unavailable after
fetching. A successful fetch of a pinned commit can leave the tracking ref
unchanged. Use the requested commit to validate a specific dispatch.

CLI login starts `unknown` for account-backed CLIs. Cursor desktop login
does not establish authentication for a background Cursor CLI. A structured
authentication failure is reported with its run and event reference. Model
configuration does not prove model access. Model and quota failures require
specific existing adapter receipts. Access to the repository and configured
external worktree storage are separate filesystem facts. A local Git
repository may be readable while a remote-tracking ref is missing. A
repository on an unavailable external volume can fail its access check
independently of CLI installation and authentication.

`next_step` values include `check_override`, `inspect_probe`,
`verify_cli_login`, `verify_model`, `check_quota`, `check_sandbox`,
`check_repository`, and `check_storage`. For example, `check_override`
points to the operator's pin configuration. `verify_cli_login` points to
the CLI's authentication in the execution service environment. The diagnostics
carry source categories and opaque references. They omit raw paths, commands,
output, account and model names, credentials, and provider session identifiers.

## Example

A node selected a Cursor candidate from its versioned install after rejecting
a same-name PATH entry. The latest visible run recorded a CLI login error.

```json
{
  "workers": [
    {
      "provider": "cursor",
      "protocol": "batch",
      "declared": true,
      "pinned": false,
      "selection": "selected",
      "selection_reason": "identity_and_protocol_match",
      "candidates": [
        {"source": "path", "state": "rejected", "reason": "identity_mismatch"},
        {"source": "cursor_versions", "state": "selected", "reason": "identity_and_protocol_match", "layout_version": "2026.12.9-abcdef0"}
      ],
      "selected_version": "2026.12.9-abcdef0",
      "selected_version_source": "layout",
      "cli_login": {"state": "unknown", "next_step": "verify_cli_login"}
    }
  ],
  "run_receipts": [
    {
      "provider": "cursor",
      "protocol": "batch",
      "kind": "cli_login",
      "task_id": "task-00000000000000000000000000000001",
      "run_id": "run-00000000000000000000000000000001",
      "event_id": 42,
      "fact": {
        "state": "failed",
        "source": "worker_failure_receipt",
        "observed_at": "2026-12-14T00:00:00Z",
        "expires_at": "2026-12-14T00:15:00Z",
        "next_step": "verify_cli_login"
      }
    }
  ]
}
```
