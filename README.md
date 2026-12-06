# <img src="web/workbench/ato-logo.svg" width="40" height="40" alt=""> ATO (`agent-task-orchestrator` v2)

`ato` is a lightweight orchestrator for durable agent tasks in isolated workspaces. Software tasks can use existing Git repositories. Ordinary local tasks can start with a goal and text materials. [Submit and retrieve an ordinary task](docs/go/task-workspaces.md).
One Task ID tracks the task spec, execution runs, independent host checks, optional read-only technical review, human Q&A inbox, diff/guardrails, watchdog monitoring, and Codex completion notifications.

When independent checks still fail after the allowed repair attempts, or fail during a recheck, the task is `blocked` with `reason="CHECKS_FAILED"`. ATO keeps the product and check receipts so you can inspect the failure and recheck after correcting it.

## Controllers and execution agents

Controllers can use MCP for discovery, validate/submit,
list/status/diff/trace/inbox and STOP/resume. HTTP API and CLI remain supported for
operators and scripts. See the [migration and qualification guide](docs/mcp-controller.md)
for Codex, Cursor agent, AGY (Antigravity) and Grok Bot setup and limitations.
DeepSeek Harness (DSH) can act as either the controller or the worker. Both
directions passed independent file-content checks on a Mac mini with DSH
`0.2.2-rc.2`, Magpie for DSH model access, and `gpt-6.2-sol` for Codex.

| Controller → worker | What ran on the Mac mini |
| --- | --- |
| DSH → Codex | DSH validated and submitted a task over stdio MCP. Codex wrote a report. After resuming its session, DSH retrieved the passing check and the report diff. |
| Codex → DSH | Codex submitted a workspace-write task through the ATO CLI. DSH read a batch of numbers and wrote the sum and count. ATO recomputed both from the input. |

To dispatch from DSH, configure the ATO MCP client in a dedicated controller
profile. For a headless controller, explicitly enable the `credentials` plugin
so the MCP token reference resolves. To dispatch **to** DSH, configure the
execution node's provider and model alias, then select `"agent": {"kind": "dsh"}`
in the worker contract. See the [controller setup](docs/mcp-controller.md)
and [worker setup](docs/dsh-worker.md).

Workers and reviewers run on the execution host. See the platform matrix
below and the [ACP setup](docs/acpx-reviewer.md) for `codex_acpx`.
MCP does not introduce a Grok Bot worker or change sandbox/retry/check behavior.
New MCP/API tasks do not bind or wake native conversations. Existing verified
Codex-origin notifications remain supported; AGY notifications remain unsupported.

## Supported agents

### Task submission

| Origin | How it works |
| --- | --- |
| Codex | Submit with `ato run` from a Codex session. The Observer can send completion notifications to a verified origin session. |
| DeepSeek Harness | Submit through ATO MCP. Resume the DSH session to query the task and its evidence. |
| AGY (Antigravity) | Prefix submission with `ATO_SUBMISSION_KIND=agy` and query the result with `ato status TASK_ID`. Session notifications are currently unsupported. |
| Terminal or script | Use `ato run` and query by Task ID. Set `ATO_SUBMISSION_KIND=cursor` from a Cursor terminal to record the source. |

### Workers and reviewers

Select a worker using `worker_contract.agent.kind`. Reviewers use read-only mode.

| Kind | Roles | macOS | Ubuntu 24.04 LTS |
| --- | --- | --- | --- |
| `codex` (default) | Worker, reviewer | Native Codex sandbox | Native Codex sandbox |
| `claude` | Worker, reviewer | Seatbelt | Bubblewrap + AppArmor |
| `cursor` (`cursor-agent`) | Worker | Seatbelt | Bubblewrap + AppArmor |
| `dsh` (DeepSeek Harness) | Worker | Seatbelt; workspace-write verified | Bubblewrap + AppArmor; DSH node qualification pending |
| `pi` | Worker | Seatbelt | Bubblewrap + AppArmor |
| `agy` | Reviewer | Seatbelt | Bubblewrap + AppArmor |
| `codex_acpx` | Reviewer | ACP launcher | ACP launcher |

Run `ato agent doctor` to check CLI discovery and sandbox enforcement by mode.
See the [Ubuntu setup](docs/ubuntu.md) for optional sandbox installation and
the [ACP reviewer setup](docs/acpx-reviewer.md) for launcher requirements.

## Contributing

Install the Go toolchain declared in [go.mod](go.mod), Git, and Node.js 22.13 or newer.
Run the native Go suites with `sh scripts/run_go_tests.sh`. Set
`ATO_INTEGRATION_GIT=1` to include the Git integration fixtures that CI enables
on macOS and Ubuntu. The runner creates disposable ATO and Codex homes and
keeps the build paths from `go env`.

For database integration, put the local PostgreSQL server tools on `PATH`
and run `ATO_INTEGRATION_POSTGRES=1 sh scripts/run_go_tests.sh`. The Go storage
package also starts disposable fixtures when `initdb` and `pg_ctl` are present.

The [regression map](testdata/compat/python-go-regressions.json) and
[behavior decisions](testdata/compat/python-go-decisions.json) account for the
415 frozen Python test IDs. The checker verifies their count and SHA-256 digest.
Run the checker tests with `go test -count=1 ./tests/audit`. The Go race suite in CI also runs these tests.
The final legacy suite also had 29 later default tests outside this inventory.
The map cites Go regressions. The decisions also identify retired Python distribution and launcher tests.

Capture real test events with the isolated runner. Save the output in a
temporary directory with the platform in the filename.

```sh
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race -json > /tmp/ato-macos-events.jsonl
```

On Linux, capture the native log and a separate fixture log with `initdb`
and `pg_ctl` on `PATH`.

```sh
sh scripts/run_go_tests.sh -race -json \
  -run '^TestClusterClaimSkipsIdleAndLockedParentsAndReleasesRowLock$' \
  > /tmp/ato-postgres-events.jsonl
go run ./cmd/check-regression-map --require-both-platforms \
  darwin=/tmp/ato-macos-events.jsonl linux=/tmp/ato-ubuntu-events.jsonl \
  --postgres-results linux=/tmp/ato-postgres-events.jsonl
```

The checker requires the exact test and its package to pass on each applicable
platform and fixture. The Tests workflow runs the audit on pushes, pull requests
and manual runs by default. Manual runs retain the `regression_audit` input.

## Installation

ATO and its webhook listener are Go executables. Install Git, the Go toolchain specified in [go.mod](go.mod), and the provider CLI for your workers. To install from a local checkout:

```sh
sh ./install.sh --skills-dir "$HOME/.codex/skills"
export PATH="$HOME/.local/bin:$PATH"
ato --version
```

The optional `--skills-dir` installs the controller templates and journal helper under `DIR/ato`. Upgrades remove the old packaged skill manifest and references.

The installer places `ato` and `ato-webhook` in `~/.local/bin`. Use `--bin-dir PATH` to choose another directory. For a versioned binary bundle, follow the [Go release installation guide](packaging/go/README.md).

To build from GitHub:

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/main/install.sh | sh
```

Set `ATO_INSTALL_REF` on the installer process to select a Go release tag or commit. To pin the installer too, use the same revision in the URL. For the stable release use `v2.6.1/install.sh` with `ATO_INSTALL_REF=refs/tags/v2.6.1`. On upgrade the installer checks for active work, drains, unloads the selected services, switches the launchers and restores the previous service state. See [v2.6.1 release notes](docs/release-v2.6.1.md).

## Optional distributed control plane

ATO uses SQLite locally. Cluster mode adds a shared PostgreSQL authority, multiple independent task-lease schedulers,
and explicitly selected HTTP(S) execution nodes. Each task's worker, host checks
and all reviewers run on one node; controllers need no local repository mount.
No Tailscale dependency is required.

`ato cluster init/serve/mcp/scheduler` and `ato node serve` are separate launchers;
`ato cluster submit --node NODE --repo ALIAS --spec FILE --request-id KEY --config FILE`
requires a full fixed base commit. Cluster CLI, REST and MCP share task IDs,
request idempotency, STOP/resume, human authority, review evidence and verifiable
patch export. See the [implementation and limitations](docs/distributed-control-implementation.md)
and [two-controller/two-node deployment templates](examples/cluster/README.md).
The [combined validation report](docs/combined-validation.md) records isolated
PostgreSQL, synthetic-node and REST/MCP coverage of the merged implementation.
It does not qualify real providers, multiple physical hosts, TLS deployment or
PostgreSQL HA. The subsequent [code slimming changes](docs/code-slimming.md)
remain untested pending separate authorization.

## Remote coordinator entrypoints

Optional HTTP REST (`/api/v1`) and official MCP Streamable HTTP (`/mcp`) share one
listener and the existing ATO engine. On the later deployment host:

```sh
sh ./install.sh
# Configure repository aliases, scopes and token environment variables first:
ato serve --config /path/to/server.json
# Local MCP clients may instead use an explicit configured stdio principal:
ato mcp --stdio --config /path/to/server.json
```

The Go listeners default to `127.0.0.1:8787` (`ato serve`), `127.0.0.1:8788` (`ato cluster serve`), and `127.0.0.1:8799` (`ato node serve`). Both HTTP entrypoints require bearer
authentication; human answers use a separate token from bot control. Submission
is for trusted controllers because task specs authorize executable work/checks.
See [MCP/API deployment and usage](docs/mcp-api.md) and the
[safe host configuration example](docs/server-config.example.json) for
TLS proxy policy, REST/SDK examples and crash-safe
idempotency limitations. Poll task status and inbox through the management API.
The separate Go webhook listener accepts Feishu commands and can reply with task receipts, status and input acknowledgments.
See the [Feishu webhook operator guide](docs/feishu-webhook.md).
The [prior isolated API/MCP validation](docs/mcp-api-validation.md) and
[controller regression report](docs/mcp-controller-validation.md) distinguish SDK
verification from native client and deployment checks still pending.

For colocated roles, `ato serve`, `ato cluster serve`, and `ato node serve`
accept `--uds` behind [one loopback Apache HTTP listener](docs/colocated-http.md).

## CLI quick start (operators and authorized fallback)

With the execution workbench running, use `ato web` to open the task board in
your default browser. From an SSH session, use `ato web --print-url` to print
the address. If the workbench runs on another host or port, set
`ATO_WORKBENCH_URL` to its full URL. [Workbench URL configuration](docs/cli-and-spec.md#commands)

```sh
# 1. Validate a task spec using the format in the CLI & Spec Reference
ato project validate --repo /path/to/repo --spec ./task.json

# 2. Submit a task (prefix ATO_SUBMISSION_KIND=agy when invoking from AGY)
ato run --repo /path/to/repo --spec ./task.json

# 3. Inspect tasks, current status, check history, and the diff
ato list --repo /path/to/repo
ato status TASK_ID
ato status TASK_ID --check-history
ato project diff TASK_ID --stat

# 4. Handle human questions, recheck, stop, resume, or cleanup
ato inbox
ato answer REQUEST_ID --answer "..."
ato project recheck TASK_ID
ato stop TASK_ID
ato resume TASK_ID
ato project cleanup TASK_ID --confirm
```

Submit and resume without an execution timeout. Workers, reviewers and acceptance commands can run until they finish, fail or receive STOP. The Observer samples execution state periodically and can deliver notifications to verified Codex sessions. Inspect `ato status TASK_ID` for all origins. Quiet or unavailable observations leave the task running. [Observer execution policy](docs/observer-execution-policy.md)

```sh
ato system observer-start
ato system status
```

## Task collaboration

Use `ato input-add TASK --request-id KEY --text 'Additional context'` and
`ato input-list TASK` to append and read task material. Status shows the
selected run revision and any queued input. Batch workers take material at the
next run boundary. Parent controllers can page durable child receipts with
`ato receipts PARENT --consumer NAME` and acknowledge processed cursors.
[Task collaboration](docs/task-collaboration.md) describes the interfaces and
continuation rules.

External schedulers and Git integrations use the authenticated task API. The Go
control plane retains historical trigger and delivery receipts and records
external results. [External scheduling and delivery](docs/trigger-vcs.md)

## Documentation

See the [documentation index](docs/README.md) for Go operator guides, project collaboration, and versioned design references.

- [Task interfaces](internal/ports) and [execution](internal/runtime)
- [CLI & Spec Reference](docs/cli-and-spec.md) — task specification, verification history, retry policy, and CLI commands
- [Worker handoff and host validation](docs/host-validation-handoff.md) — frozen checks, independent review, and recheck evidence
- [Host Git finalization](docs/host-git-finalization.md) — opt-in host commit for standalone tasks after acceptance
- [Codex ACP Reviewer](docs/acpx-reviewer.md) — optional runtime and launcher setup
- [MCP & HTTP API](docs/mcp-api.md) — authenticated transports, scopes, deployment, idempotency and polling
- [Deployment Hardening](docs/deployment-hardening.md) — dual-binary Go packaging, systemd/launchd supervision, PostgreSQL least-privilege roles, online SQLite WAL backups, and Wave 2 hardening
- [Zero-Downtime Config Reload](docs/config-reload.md) — `SIGHUP` config and `token_file` credential rotation with in-flight snapshot pinning
- [Controller-Proxied Node Authority](docs/node-authority-proxy.md) — execution nodes without direct PostgreSQL credentials via `/controller/v1/node-authority`
- [Per-Project Collaboration Locking](https://github.com/Aias00/agent-task-orchestrator/blob/bf9bb704623c655814e430d8274da9eb89fec4bd/docs/collaboration-locking.md) — project-scoped PostgreSQL advisory write locks and multi-project lock ordering
- [HTTP Observability](docs/observability.md) — authenticated Prometheus `/metrics` exposition and structured access logging
- [MCP controller migration](docs/mcp-controller.md) — distributable client examples and qualification boundaries

### Parent and child tasks

Submit a task with `children` to run a bounded dependency graph in isolated
worktrees. The parent owns the overall objective and final acceptance. The same
CLI, REST and MCP task operations submit and inspect standalone tasks, parents
and children. In a cluster, assign each child, integration and final acceptance
to configured nodes.

See the [task contract](docs/parent-child-tasks.md), [local example](examples/parent-task.json)
and [two-node example](examples/cluster/parent-task-two-devices.json).
The [implementation report](docs/parent-child-tasks-implementation.md) records
the breaking API change, upgrade boundary and pending runtime verification.

### Runtime reliability

Task status and evidence include structured failures, recovery receipts, and
observed worker usage. Keep batch as the default or opt one Codex worker into
`agent.transport = "app_server"` for live inputs. Operators can persist a
drain, inspect process identities, and reconcile existing runs through the
same task interfaces. See [runtime reliability](docs/runtime-reliability.md)
for commands, schema migration and the verification boundary.
