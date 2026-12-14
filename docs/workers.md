# Workers and reviewers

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

DSH requires explicit CLI and Node paths, a compatible package fingerprint, a
configured model and credential, and a verified sandbox mode. See
[DSH worker setup](zh/dsh-worker.md).

## Verified DSH and Codex

Verified bidirectional DSH ↔ Codex runs on macOS (DSH `0.2.2-rc.2`):

| Controller → worker | Verified flow |
| --- | --- |
| DSH → Codex | DSH validated and submitted a task over stdio MCP; Codex produced the report; DSH resumed and retrieved the passing host check and diff. |
| Codex → DSH | Codex submitted a workspace-write task via CLI; DSH computed output from input data; ATO host checks independently recomputed and verified the result. |
