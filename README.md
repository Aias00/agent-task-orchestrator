# <img src="web/workbench/ato-logo.svg" width="40" height="40" alt=""> ATO (`agent-task-orchestrator` v2)

`ato` is a lightweight, Go-native orchestrator for durable agent tasks in isolated workspaces. Software tasks run in isolated Git worktrees; ordinary local tasks can start with an objective and text materials ([ordinary workspaces guide](docs/go/task-workspaces.md)).

One Task ID tracks the frozen task spec, execution runs, independent host acceptance checks, optional read-only technical review, human Q&A inbox, diff and guardrails, watchdog/observer monitoring, and verified Codex completion notifications.

When independent checks still fail after the allowed repair attempts, or fail during a recheck, the task settles as `blocked` with `reason="CHECKS_FAILED"` while retaining the product and check receipts so operators can inspect the failure and recheck after fixing it.

## Highlights (`v2.7.1`)

- Link a replacement task to its predecessor run with `--retry-from-task` and `--retry-from-run`. Inspect the relationship from either task with `ato status`.
- Mute failure notifications for a single task. Observer can also coalesce repeated failures with the same recognized cause, provider, model and destination across linked retries.
- Open a standalone task in the workbench to see the selected run’s acceptance checks, receipts and product commit alongside the worktree state and recorded external delivery evidence.

## Architecture overview

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/ato-architecture-dark.gif">
  <img alt="ATO System Architecture" src="docs/assets/ato-architecture-light.gif">
</picture>

[Interactive HTML source](docs/diagrams/ato-animated.html#architecture) · [Render the diagrams](docs/diagrams/README.md)

## Installation

**English · Send this to your agent:**

```text
Follow the instructions at https://github.com/Aias00/agent-task-orchestrator to install the latest stable release of ATO on this machine and set up the ato skill for your agent environment.
Run `ato --version` to verify the installation and tell me the version.
When I ask you to dispatch a task, submit it with `ato run`, give me the task ID, and use `ato status` to track and report the acceptance results.
```

**中文 · 直接把这段发给 agent：**

```text
请按 ATO 官方仓库 https://github.com/Aias00/agent-task-orchestrator 的说明，在本机安装最新稳定版 ATO，并为你使用的 agent 配好 ato skill。
安装后运行 `ato --version` 验证，告诉我版本号。
之后我让你派发任务时，用 `ato run` 提交，返回任务 ID，并用 `ato status` 跟进验收结果。
```

ATO (`ato`) and its optional webhook listener (`ato-webhook`) are Go executables. Install Git, the Go toolchain declared in [go.mod](go.mod), and the provider CLI(s) for your workers.

### From a local checkout

```sh
sh ./install.sh --skills-dir "$HOME/.codex/skills"
export PATH="$HOME/.local/bin:$PATH"
ato --version
```

- `--skills-dir DIR` (optional) installs controller templates and journal helpers under `DIR/ato`.
- `--bin-dir PATH` (optional) overrides the default `~/.local/bin` target directory for `ato` and `ato-webhook`.
- For prebuilt binary release bundles (Apple Silicon macOS, Linux amd64/arm64) and SHA-256 manifests, see the [Go release installation guide](packaging/go/README.md).

### From GitHub

```sh
# Latest main:
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/main/install.sh | sh

# Pinned stable release (v2.7.1):
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/v2.7.1/install.sh \
  | ATO_INSTALL_REF=refs/tags/v2.7.1 sh
```

During upgrades, the installer checks for active work and loaded launchers (including macOS LaunchAgent aliases, login items, and shell wrappers), drains and unloads selected services, switches binaries, and restores the prior service state. See [v2.7.1 release notes](docs/history/releases/release-v2.7.1.md) and the [Go release, upgrade & rollback guide](docs/go/operator/go-release.md).

## Quick start (CLI & Execution Workbench)

With the execution workbench running, open the board in your browser:

```sh
ato web
# Or print the URL from an SSH session:
ato web --print-url
```

Set `ATO_WORKBENCH_URL` when the workbench is hosted on another host or port ([Workbench URL configuration](docs/cli-and-spec.md#commands)).

```sh
# 1. Validate a task spec (format documented in docs/cli-and-spec.md)
ato project validate --repo /path/to/repo --spec ./task.json

# 2. Submit a task (prefix ATO_SUBMISSION_KIND=agy when invoking from AGY)
ato run --repo /path/to/repo --spec ./task.json

# 3. Inspect tasks, status, check history, and diffs
ato list --repo /path/to/repo
ato status TASK_ID
ato status TASK_ID --check-history
ato project diff TASK_ID --stat

# 4. Handle human questions, recheck, stop, resume, or cleanup
ato inbox
ato answer TASK_ID --question-id REQUEST_ID --occurrence-id OCCURRENCE_ID --answer "..."
ato project recheck TASK_ID
ato stop TASK_ID
ato resume TASK_ID
ato project cleanup TASK_ID --confirm
```

Tasks run without an arbitrary execution timeout by default: workers, reviewers, and acceptance checks run until they finish, fail, or receive `STOP`. Start the Observer daemon to sample live execution state and deliver completion notifications to verified Codex sessions ([Observer execution policy](docs/observer-execution-policy.md)):

```sh
ato system observer-start
ato system status
```

### Task execution and verification flow

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/ato-lifecycle-dark.gif">
  <img alt="ATO Task Lifecycle — Frozen Spec to Verified Delivery" src="docs/assets/ato-lifecycle-light.gif">
</picture>

[Interactive HTML source](docs/diagrams/ato-animated.html#lifecycle) · [Render the diagrams](docs/diagrams/README.md)

## Execution Workbench

ATO serves its packaged React Execution Workbench under `/workbench/board/*`, backed by read/action endpoints at `/workbench/api/v1/*`, acceptance deep links at `/workbench?task_id=...`, and the standalone task browser at `/tasks/{id}`:

- **Five-column execution board** (`Waiting`, `Running`, `Validating`, `Needs Action`, `Ended`) with empty columns preserved and automatic collapse when `Ended` exceeds 10 items.
- **Task & parent detail view** featuring a 4-question top summary (*Who is handling it?*, *What is it waiting on?*, *Who is waiting on it?*, *What has been delivered?*), run evidence timelines, attempt diffs, and usage breakdowns.
- **Conflict-safe operator actions**: concurrent `IssueConflict` / `409` responses preserve in-progress drafts, refresh the latest authorized revision and receipts, and require explicit re-confirmation before submitting.
- **Insights & bilingual UI**: all-page read-only metrics and full English / Simplified Chinese support.

See [Execution Workbench](docs/go/execution-workbench.md) and [Workbench self-hosting](docs/workbench-self-hosting.md).

## Controllers and execution agents

Controllers can use MCP for discovery, validate/submit, list/status/diff/trace/inbox, and STOP/resume, while HTTP REST and CLI remain supported for operators and scripts. See the [MCP controller migration and qualification guide](docs/mcp-controller.md) for Codex, Cursor agent, AGY (Antigravity), DeepSeek Harness (DSH), and Grok Bot setup and boundaries.

New MCP/API tasks do not bind or wake native conversations. Verified Codex-origin completion notifications remain supported; AGY session notifications remain unsupported.

### Task submission origins

| Origin | How it works |
| --- | --- |
| Codex | Submit with `ato run` from a Codex session. The Observer can deliver completion notifications to a verified origin session. |
| DeepSeek Harness (DSH) | Submit through ATO MCP using a dedicated controller profile (enable the `credentials` plugin for headless token resolution). Resume the DSH session to query evidence. |
| AGY (Antigravity) | Prefix submission with `ATO_SUBMISSION_KIND=agy` and inspect progress via `ato status TASK_ID`. Session notifications are currently unsupported. |
| Terminal or script | Use `ato run` and query by Task ID. Set `ATO_SUBMISSION_KIND=cursor` from a Cursor terminal to record the origin. |

### Workers and reviewers

Select a worker via `worker_contract.agent.kind`. Reviewers always execute in read-only mode.

| Kind | Roles | macOS | Ubuntu 24.04 LTS |
| --- | --- | --- | --- |
| `codex` (default) | Worker, reviewer | Native Codex sandbox | Native Codex sandbox |
| `claude` | Worker, reviewer | Seatbelt | Bubblewrap + AppArmor |
| `cursor` (`cursor-agent`) | Worker | Seatbelt | Bubblewrap + AppArmor |
| `dsh` (DeepSeek Harness) | Worker | Seatbelt (workspace-write verified) | Bubblewrap + AppArmor (node qualification pending) |
| `pi` | Worker | Seatbelt | Bubblewrap + AppArmor |
| `agy` | Reviewer | Seatbelt | Bubblewrap + AppArmor |
| `codex_acpx` | Reviewer | ACP launcher | ACP launcher |

Run `ato agent doctor` to verify CLI discovery and sandbox enforcement by mode. See [DSH worker setup](docs/dsh-worker.md), [ACP reviewer setup](docs/acpx-reviewer.md), and [Ubuntu setup](docs/ubuntu.md).

Verified bidirectional DSH ↔ Codex runs on macOS (DSH `0.2.2-rc.2`):

| Controller → worker | Verified flow |
| --- | --- |
| DSH → Codex | DSH validated and submitted a task over stdio MCP; Codex produced the report; DSH resumed and retrieved the passing host check and diff. |
| Codex → DSH | Codex submitted a workspace-write task via CLI; DSH computed output from input data; ATO host checks independently recomputed and verified the result. |

## Parent and child tasks (DAG execution)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/ato-dag-cluster-dark.gif">
  <img alt="Parent-child DAG: A and B can run in parallel. C depends only on A. Final acceptance verifies the integrated result of all three children." src="docs/assets/ato-dag-cluster-light.gif">
</picture>

[Interactive HTML source](docs/diagrams/ato-animated.html#dag-cluster) · [Render the diagrams](docs/diagrams/README.md)

Each child runs in its own worktree with checks and optional review. If a merge conflicts, integration pauses at `integration_conflict`. Once all children pass, `__final__` checks the integrated result. The same CLI, REST, and MCP operations inspect standalone tasks, parents, and children.

- Parent overviews include a permission-filtered **bidirectional dependency index** (`depends_on` and `depended_by`) plus `consumes` deliverable tracking, retained across `failed`, `stopped`, and `completed` outcomes for post-mortem inspection.
- In cluster mode, assign each child, integration step, and final acceptance to configured execution nodes.

See the [parent-child task contract](docs/parent-child-tasks.md), [local parent example](examples/parent-task.json), [two-node cluster example](examples/cluster/parent-task-two-devices.json), and [implementation report](docs/history/records/parent-child-tasks-implementation.md).

## Task collaboration and external delivery boundary

- Append and inspect task material with `ato input-add TASK --request-id KEY --text '...'` and `ato input-list TASK`. Batch workers pick up queued material at the next run boundary; single Codex workers can opt into `agent.transport = "app_server"` for live input delivery.
- Parent controllers consume durable child receipts with `ato receipts PARENT --consumer NAME` and acknowledge processed cursors with `ato receipt-ack`. See [Task collaboration](docs/task-collaboration.md).
- **External scheduling & publishing boundary**: ATO's core focuses on frozen specs, leases, runs, host checks, independent reviews, STOP/resume, DAG coordination, and read-only projections. Built-in trigger/VCS write automation has been retired; external schedulers and release publishers submit ordinary tasks via the authenticated API and record caller-provided delivery links or errors via `deliveries`, while ATO retains historical readback and receipts ([External scheduling and delivery](docs/trigger-vcs.md)).

## Remote entrypoints and optional distributed control plane

### Standalone HTTP REST & MCP listener

HTTP REST (`/api/v1`) and official MCP Streamable HTTP (`/mcp`) share a single listener:

```sh
sh ./install.sh
# Configure repository aliases, scopes, and token environment variables first:
ato serve --config /path/to/server.json
# Or expose local stdio MCP for an explicit configured principal:
ato mcp --stdio --config /path/to/server.json
```

Default loopback addresses: `127.0.0.1:8787` (`ato serve`), `127.0.0.1:8788` (`ato cluster serve`), and `127.0.0.1:8799` (`ato node serve`). All three also support `--uds` behind [one colocated loopback Apache HTTP listener](docs/colocated-http.md).

HTTP endpoints require bearer authentication (with human answers separated from bot control tokens). See [MCP/API deployment and usage](docs/mcp-api.md), the [safe host configuration example](docs/server-config.example.json), [isolated API/MCP validation](docs/history/records/mcp-api-validation.md), and [controller regression report](docs/history/records/mcp-controller-validation.md).

The separate `ato-webhook` binary integrates Feishu commands, status replies, and input acknowledgments ([Feishu webhook operator guide](docs/feishu-webhook.md)).

### Optional distributed cluster mode

Local mode uses SQLite. Cluster mode adds a shared PostgreSQL authority, independent task-lease schedulers, and explicitly targeted HTTP(S) execution nodes—each task's worker, host checks, and reviewers execute on one node with no Tailscale dependency and no local repository mount required on controllers.

- Separate launchers: `ato cluster init/serve/mcp/scheduler` and `ato node serve`.
- `ato cluster submit --node NODE --repo ALIAS --spec FILE --request-id KEY --config FILE` requires a full fixed base commit.
- PostgreSQL v5–v8 schema migrations enforce explicit drain and quiescence before applying DDL.

See [distributed control implementation and limitations](docs/history/records/distributed-control-implementation.md), [cluster deployment templates](examples/cluster/README.md), and the [combined validation report](docs/history/records/combined-validation.md).

## Runtime reliability

Task status and evidence expose structured failure codes, recovery receipts, process identities, and observed worker usage. Operators can persist a drain, inspect runtime inventory, and reconcile runs through standard interfaces. See [Runtime reliability](docs/runtime-reliability.md).

## Development and testing

Prerequisites: the Go toolchain in [go.mod](go.mod), Git, and Node.js 22.16+ (or 24+) for the React workbench and repository scripts.

### Go test suites

```sh
# Isolated Go test runner (creates disposable ATO and Codex homes):
sh scripts/run_go_tests.sh

# Include Git integration fixtures (enabled by CI on macOS and Ubuntu):
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race

# Include PostgreSQL fixtures (requires initdb and pg_ctl on PATH):
ATO_INTEGRATION_POSTGRES=1 sh scripts/run_go_tests.sh
```

> **macOS note**: When running `go test` directly outside `run_go_tests.sh` (especially `./internal/provider`), set `TMPDIR=/private/tmp` so symlinked `/var/folders/...` paths match canonical `EvalSymlinks` paths.

### Execution Workbench frontend (`web/workbench`)

```sh
cd web/workbench
npm test
npm run build
```

### Tracked-artifact & compatibility regression audit

```sh
node scripts/check_tracked_artifacts.mjs
node --test scripts/check_tracked_artifacts.test.mjs scripts/controller_intent.test.mjs
TMPDIR=/private/tmp go test -count=1 ./tests/audit
```

The [regression map](testdata/compat/python-go-regressions.json) and [behavior decisions](testdata/compat/python-go-decisions.json) account for the 415 frozen legacy Python test IDs and are verified in CI via `cmd/check-regression-map`. To run a cross-platform map check locally:

```sh
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race -json > /tmp/ato-macos-events.jsonl
# Combine with Linux + PostgreSQL JSONL logs:
go run ./cmd/check-regression-map --require-both-platforms \
  darwin=/tmp/ato-macos-events.jsonl linux=/tmp/ato-ubuntu-events.jsonl \
  --postgres-results linux=/tmp/ato-postgres-events.jsonl
```

## Documentation

See the full [documentation index](docs/README.md) for Go operator runbooks, project collaboration guides, and design baselines.

- [Task interfaces](internal/ports) and [runtime execution](internal/runtime)
- [CLI & Spec Reference](docs/cli-and-spec.md) — task specification, verification history, retry policy, and CLI commands
- [Execution Workbench](docs/go/execution-workbench.md) & [Workbench Self-Hosting](docs/workbench-self-hosting.md) — React board, views, acceptance deep links, and deployment
- [Worker Handoff & Host Validation](docs/host-validation-handoff.md) — frozen checks, independent review, and recheck evidence
- [Host Git Finalization](docs/host-git-finalization.md) — opt-in host commit for standalone tasks after acceptance
- [Codex ACP Reviewer](docs/acpx-reviewer.md) — optional runtime and launcher setup
- [MCP & HTTP API](docs/mcp-api.md) — authenticated transports, scopes, deployment, idempotency, and polling
- [Deployment Hardening](docs/deployment-hardening.md) — dual-binary Go packaging, systemd/launchd supervision, PostgreSQL least-privilege roles, and online SQLite WAL backups
- [Zero-Downtime Config Reload](docs/config-reload.md) — `SIGHUP` config and `token_file` credential rotation with in-flight snapshot pinning
- [Controller-Proxied Node Authority](docs/node-authority-proxy.md) — execution nodes without direct PostgreSQL credentials via `/controller/v1/node-authority`
- [Per-Project Collaboration Locking](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/collaboration-locking.md) — project-scoped PostgreSQL advisory write locks and multi-project lock ordering
- [HTTP Observability](docs/observability.md) — authenticated Prometheus `/metrics` exposition and structured access logging
- [MCP Controller Migration](docs/mcp-controller.md) — distributable client examples and qualification boundaries
- [Release Notes (`v2.7.1`)](docs/history/releases/release-v2.7.1.md) · [(`v2.7.0`)](docs/history/releases/release-v2.7.0.md) · [(`v2.6.3`)](docs/history/releases/release-v2.6.3.md) · [(`v2.6.2`)](docs/history/releases/release-v2.6.2.md)
