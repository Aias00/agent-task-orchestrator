# Workers and reviewers

Use [Worker CLI version management](worker-version-management.md) to inspect, preview, and install a managed release.

Select a worker with `worker_contract.agent.kind`. Reviewers always execute in read-only mode.

| Kind | Roles | macOS | Ubuntu 24.04 LTS |
| --- | --- | --- | --- |
| `codex` (default) | Worker, reviewer | Native Codex sandbox | Native Codex sandbox |
| `claude` | Worker, reviewer | Seatbelt | Bubblewrap + AppArmor |
| `cursor` (`cursor-agent`) | Worker | Seatbelt | Bubblewrap + AppArmor |
| `dsh` (DeepSeek Harness) | Worker | Seatbelt (workspace-write verified) | Bubblewrap + AppArmor (node qualification pending) |
| `pi` | Worker | Seatbelt | Bubblewrap + AppArmor |
| `agy` | Reviewer | Seatbelt | Bubblewrap + AppArmor |
| `codex_acpx` | Reviewer | ACP launcher | ACP launcher |

Run `ato agent doctor` to inspect CLI discovery and sandbox enforcement by mode.
See [Worker diagnostics](worker-diagnostics.md), [DSH worker setup](zh/dsh-worker.md),
[ACP reviewer setup](acpx-reviewer.md), and [Ubuntu setup](ubuntu.md).

## Worker executable discovery

On macOS and Linux, ATO selects Codex, Claude, Cursor, and Pi on the execution
host. Pin a worker with the host adapter's `Config.Executables`, then
`ATO_<KIND>_BIN`, then `CTASK_<KIND>_BIN` in descending precedence. Use an
absolute path (for example, `ATO_CURSOR_BIN` pointing to the vendor CLI) or a
bare executable name resolved to the first executable on absolute PATH entries.
A rejected pin blocks the worker until the override is corrected or removed.

Without a pin, ATO tries absolute PATH entries in order, then the configured
managed CLI directory (default `~/.local/share/ctask-agent-clis/node_modules/.bin`),
then `~/.local/bin`. The executable names are `codex`, `claude`, `cursor-agent`,
and `pi`. The remaining locations depend on the provider.

| Worker | Additional locations in order |
| --- | --- |
| Codex | `~/.codex/packages/standalone/current/bin/codex`, then `~/.codex/packages/standalone/releases/<version-or-version-target>/bin/codex`, then npm bins |
| Claude | `~/.local/share/claude/versions/<version>` |
| Cursor | `~/.local/share/cursor-agent/versions/<date-hash>/cursor-agent` |
| Pi | npm bins |

The npm bin locations are `$NPM_CONFIG_PREFIX/bin` (or `$npm_config_prefix/bin`)
and `~/.npm-global/bin`. ATO checks versioned installs newest-compatible first.
Codex and Claude use numeric semantic-version precedence, including stable
releases ahead of pre-releases with the same version. Cursor uses numeric
year, month, and day, with the directory name as a deterministic same-date
tie-breaker.

Worker startup and `ato agent doctor --probe-versions` apply the same provider
identity and transport checks. Plain `ato agent doctor` reports the filesystem
candidate and leaves protocol compatibility unverified.
Discovery skips broken links, duplicate symlink targets, incomplete standalone
Codex packages, and incompatible implicit candidates. It examines at most 128
PATH entries, skips version directories larger than 512 entries, and checks up to
16 distinct executables per selection. Help probes use a five-second deadline and
a 32 KiB output limit, within a 15-second selection deadline. Doctor reports
candidate sources and decisions. The version probe measures the selected CLI.

Missing executables report `EXECUTABLE_UNAVAILABLE`. A mismatched provider can
report `PROVIDER_EXECUTABLE_MISMATCH`. Failed capability probes report
`PROVIDER_PROBE_FAILED` or `PROVIDER_PROBE_TIMEOUT`. Probes send no task prompt.
Authentication failures are reported by the selected provider during execution.

Codex batch loop-guard and provider-turn interruptions are recorded as typed
termination diagnostics. The loop guard can surface a worker result beginning
`This turn was stopped before it reached the model`, followed by the repeated
tool-call explanation. The task remains `EXECUTION_UNKNOWN` because a
submitted turn does not prove whether a tool side effect completed. Inspect
the `worker_finished` and `worker_failure_evidence` trace entries for the
redacted termination reason, runtime, and bounded stdout/stderr context.
Retries are not marked safe unless the adapter includes an explicit
no-side-effect witness. Ordinary malformed output continues to report
`INVALID_PROTOCOL`.

DSH requires explicit CLI and Node paths, a compatible package fingerprint, a
configured model and credential, and a verified sandbox mode. See
[DSH worker setup](zh/dsh-worker.md).

## Worker evidence in the execution workbench

In a cluster, open **Worker environment** in **Create task** or **Dispatch
preflight** and enter the execution node. The view reads the saved node
inventory using the caller's grants. The heartbeat time shows when the node
was seen. Each diagnostic has its own source, observation time and expiration.
An executable may match its provider and protocol while CLI authentication
remains unknown. Repository and worktree access are separate disk checks.
The selected version may come from the installation layout. A measured CLI
version and a run's protocol receipt are separate observations.

| Worker protocol | Environment evidence | Activity in a run | Additional input |
| --- | --- | --- | --- |
| Codex `batch` | Batch identity and protocol preflight, with optional CLI version | Tool events from the outer JSON stream. Extra turn boundaries can leave partial coverage. | Stored revisions await a later selection. A dispatch receipt can show the revision provided. |
| Codex `app_server` | App-server preflight, with native initialization evidence when recorded | Bound turn items, with associated native sub-agent tokens when the protocol supplies them | With an existing grant, a bound turn can receive an offer. Provider acknowledgement, explicit rejection and unknown delivery have distinct evidence. |
| Claude `batch` | CLI identity and protocol preflight, with optional CLI version | Existing process, output time and task evidence | Live steering unsupported. A later run can select saved input. |
| Cursor `batch` | CLI identity and protocol preflight, with optional versioned installation label. CLI and desktop authentication are independent. | Existing process, output time and task evidence | Live steering unsupported. A later run can select saved input. |
| Pi `batch` | CLI identity and protocol preflight, with optional CLI version | Existing process, output time and task evidence | Live steering unsupported. A later run can select saved input. |
| DSH `headless_ndjson` | Required CLI package `0.2.2-rc.2` and Node.js minimum `24.9.0`, with measured versions and sandbox evidence when available | Existing process, output time and task evidence | Live steering unsupported. A later run can select saved input. |

**Worker activity evidence** shows the last recorded watchdog sample for the
selected run when available. The Trace shows tool categories, call tokens and
associated native sub-agent tokens. **Input receipt history** shows the recorded
revision and attempt for each receipt in the selected run. Product coverage
receipts come from verified settlement. The retained product can also carry
its own input revision. A save confirms storage, and provider
acknowledgement confirms acceptance of the steer request. Older nodes and
disconnected sources can leave evidence unavailable or incomplete. Local
execution has no saved cluster inventory. [Worker diagnostics](worker-diagnostics.md)
[Worker activity](worker-activity.md) [Native input receipts](task-collaboration.md#native-codex-input-receipts)

The [Workbench test notes](../web/workbench/README.md#worker-证据浏览器验收)
document the packaged Chromium tests and which vendor behavior they simulate.

## Verified DSH and Codex

Verified bidirectional DSH ↔ Codex runs on macOS (DSH `0.2.2-rc.2`):

| Controller → worker | Verified flow |
| --- | --- |
| DSH → Codex | DSH validated and submitted a task over stdio MCP; Codex produced the report; DSH resumed and retrieved the passing host check and diff. |
| Codex → DSH | Codex submitted a workspace-write task via CLI; DSH computed output from input data; ATO host checks independently recomputed and verified the result. |
