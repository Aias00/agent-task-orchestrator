# <picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg"><img src="docs/assets/logo.svg" width="40" height="40" alt=""></picture> agent-task-orchestrator

[简体中文](README.zh-CN.md)

agent-task-orchestrator is a lightweight, Go-native orchestrator for durable agent tasks in isolated workspaces. Software tasks run in isolated Git worktrees; ordinary local tasks can start with an objective and text materials ([ordinary workspaces guide, Chinese](docs/zh/go/task-workspaces.md)).

One Task ID tracks the frozen task spec, execution runs, independent host acceptance checks, optional read-only technical review, human Q&A, diffs, and observer notifications. When checks still fail after the allowed repair attempts, the task stays blocked with its receipts so an operator can inspect and recheck it ([CLI and spec](docs/cli-and-spec.md)).

## Architecture

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/ato-architecture-dark.gif">
  <img alt="agent-task-orchestrator system architecture" src="docs/assets/ato-architecture-light.gif">
</picture>

[Interactive HTML source](docs/diagrams/ato-animated.html#architecture) · [Render the diagrams](docs/diagrams/README.md)

## Installation

**Send this to your agent**

```text
Follow the instructions at https://github.com/Aias00/agent-task-orchestrator to install the latest stable release of agent-task-orchestrator on this machine and set up its skill for your agent environment.
Run `ato --version` to verify the installation and tell me the version.
When I ask you to dispatch a task, submit it with `ato run`, give me the task ID, and use `ato status` to track and report the acceptance results.
```

The installer verifies and activates the latest stable prebuilt release for Apple Silicon macOS, Linux amd64, or Linux arm64. Install the provider CLI(s) for your workers separately.

### From a local checkout or GitHub

```sh
sh ./install.sh
export PATH="$HOME/.local/bin:$PATH"
ato --version
```

- `--skills-dir DIR` (optional) installs controller templates and journal helpers from releases that include the skills archive. For an older release, select the matching source ref with `ATO_INSTALL_REF`.
- `--bin-dir PATH` (optional) overrides the default `~/.local/bin` directory for the command and the webhook listener.
- `--version X.Y.Z` selects a release. An explicit `X.Y.Z-rc.N` selects a release candidate.
- `--from-source` builds with Git and the Go toolchain declared in [go.mod](go.mod). `ATO_INSTALL_REF` selects a source ref.
- `ATO_RELEASE_BASE_URL` overrides the asset download root for an HTTPS mirror or a local `file://` test fixture. Set `--version` to select the mirror version explicitly.

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/main/install.sh | sh -s -- --no-services
```

Omit `--no-services` to allow the installer to manage existing launchers. Run the same installer to upgrade. For standalone Go installations, it can repair database file permissions, back up and migrate a schema 7 task database, and restore services and task admission. See the [upgrade and rollback guide, Chinese](docs/zh/go/operator/go-release.md).

## Quick start

Initialize the local store on a fresh install, then open the execution board.

```sh
ato system initialize --target local --confirm
ato web
# Or print the URL from an SSH session:
ato web --print-url
```

Set `ATO_WORKBENCH_URL` when the workbench is hosted on another host or port ([Workbench URL configuration](docs/cli-and-spec.md#commands)).

Save this example as `task.json` in the root of a Git repository with at least one commit.

```json
{
  "schema_version": 1,
  "repo": ".",
  "base_ref": "HEAD",
  "worker_contract": {
    "objective": "Write Hello, world! on its own line in hello.txt.",
    "scope": "Only hello.txt",
    "authorization": "Create or edit hello.txt in the task worktree.",
    "acceptance": [{
      "id": "greeting",
      "kind": "command",
      "description": "hello.txt contains the requested greeting.",
      "checks": [["grep", "-Fxq", "Hello, world!", "hello.txt"]]
    }]
  }
}
```

Run these commands from that repository. Replace `TASK_ID` with the `data.task_id` returned by `ato run`.

```sh
ato project validate --repo . --spec ./task.json
ato run --repo . --spec ./task.json
ato status TASK_ID
ato watch TASK_ID
```

After a successful run, `ato status` shows `"status": "completed"` under `data` and `"state": "passed"` for `greeting` in `data.criterion_evidence`.

Inbox, recheck, stop, resume, and cleanup are in the [CLI and spec reference](docs/cli-and-spec.md). Runs have no arbitrary execution timeout; start the Observer to sample live state and deliver verified Codex completion notifications ([Observer execution policy](docs/observer-execution-policy.md)):

```sh
ato system observer-start
ato system status
```

## Guides

- [Execution workbench, Chinese](docs/zh/go/execution-workbench.md) and [self-hosting, Chinese](docs/zh/workbench-self-hosting.md)
- [Controllers](docs/mcp-controller.md), [workers and reviewers](docs/workers.md)
- [Parent and child tasks](docs/parent-child-tasks.md)
- [Task collaboration](docs/task-collaboration.md), [HTTP and MCP](docs/mcp-api.md), [cluster mode](docs/go/operator/README.md#cluster-controller)
- [Runtime reliability](docs/runtime-reliability.md)
- [Development and testing](docs/development.md)
- [Documentation index](docs/README.md) · [中文文档](docs/zh/README.md)
