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

Run `ato agent doctor` to verify CLI discovery and sandbox enforcement by mode. See [DSH worker setup](zh/dsh-worker.md), [ACP reviewer setup](acpx-reviewer.md), and [Ubuntu setup](ubuntu.md).

## Verified DSH and Codex

Verified bidirectional DSH ↔ Codex runs on macOS (DSH `0.2.2-rc.2`):

| Controller → worker | Verified flow |
| --- | --- |
| DSH → Codex | DSH validated and submitted a task over stdio MCP; Codex produced the report; DSH resumed and retrieved the passing host check and diff. |
| Codex → DSH | Codex submitted a workspace-write task via CLI; DSH computed output from input data; ATO host checks independently recomputed and verified the result. |
