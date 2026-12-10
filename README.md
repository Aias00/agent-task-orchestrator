# <img src="web/workbench/ato-logo.svg" width="40" height="40" alt=""> ATO (`agent-task-orchestrator` v2)

`ato` is a lightweight, Go-native orchestrator for durable agent tasks in isolated workspaces. Software tasks run in isolated Git worktrees; ordinary local tasks can start with an objective and text materials ([ordinary workspaces guide](docs/go/task-workspaces.md)).

One Task ID tracks the frozen task spec, execution runs, independent host acceptance checks, optional read-only technical review, human Q&A, diffs, and observer notifications. When checks still fail after the allowed repair attempts, the task stays blocked with its receipts so an operator can inspect and recheck it ([CLI and spec](docs/cli-and-spec.md)).

## Highlights (`v2.7.1`)

- Link a replacement task to its predecessor run with `--retry-from-task` and `--retry-from-run`. Inspect the relationship from either task with `ato status`.
- Mute failure notifications for a single task. Observer can also coalesce repeated failures with the same recognized cause, provider, model and destination across linked retries.
- Open a standalone task in the workbench to see the selected run’s acceptance checks, receipts and product commit alongside the worktree state and recorded external delivery evidence.

[Release notes](docs/history/releases/release-v2.7.1.md) · [earlier notes](docs/history/README.md#发行说明)

## Architecture

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/ato-architecture-dark.gif">
  <img alt="ATO System Architecture" src="docs/assets/ato-architecture-light.gif">
</picture>

[Interactive HTML source](docs/diagrams/ato-animated.html#architecture) · [Render the diagrams](docs/diagrams/README.md)

## Installation

**Send this to your agent**

```text
Follow the instructions at https://github.com/Aias00/agent-task-orchestrator to install the latest stable release of ATO on this machine and set up the ato skill for your agent environment.
Run `ato --version` to verify the installation and tell me the version.
When I ask you to dispatch a task, submit it with `ato run`, give me the task ID, and use `ato status` to track and report the acceptance results.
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

Upgrades drain active work, switch binaries, and restore selected launchers. See the [v2.7.1 release notes](docs/history/releases/release-v2.7.1.md) and the [upgrade and rollback guide](docs/go/operator/go-release.md).

## Quick start

Open the execution board:

```sh
ato web
# Or print the URL from an SSH session:
ato web --print-url
```

Set `ATO_WORKBENCH_URL` when the workbench is hosted on another host or port ([Workbench URL configuration](docs/cli-and-spec.md#commands)).

```sh
ato project validate --repo /path/to/repo --spec ./task.json
ato run --repo /path/to/repo --spec ./task.json
ato status TASK_ID
```

Inbox, recheck, stop, resume, and cleanup are in the [CLI and spec reference](docs/cli-and-spec.md). Runs have no arbitrary execution timeout; start the Observer to sample live state and deliver verified Codex completion notifications ([Observer execution policy](docs/observer-execution-policy.md)):

```sh
ato system observer-start
ato system status
```

## Guides

- [Execution workbench](docs/go/execution-workbench.md) and [self-hosting](docs/workbench-self-hosting.md)
- [Controllers](docs/mcp-controller.md), [workers and reviewers](docs/workers.md)
- [Parent and child tasks](docs/parent-child-tasks.md)
- [Task collaboration](docs/task-collaboration.md), [HTTP and MCP](docs/mcp-api.md), [cluster mode](docs/go/operator/README.md#cluster-controller)
- [Runtime reliability](docs/runtime-reliability.md)
- [Development and testing](docs/development.md)
- [Documentation index](docs/README.md)
