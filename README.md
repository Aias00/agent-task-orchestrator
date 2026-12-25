# <picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg"><img src="docs/assets/logo.svg" width="40" height="40" alt=""></picture> agent-task-orchestrator

[简体中文](README.zh-CN.md) · [Installation](#installation) · [Quick start](#quick-start) · [Release notes](docs/releases/README.md) · [CLI reference](docs/cli-and-spec.md) · [Documentation](docs/README.md)

**ATO dispatches tasks to local or remote agents and tracks each acceptance criterion.** Give a worker a goal, a scope, and a way to check the result. For code changes, ATO creates an isolated Git worktree and records each attempt, diff, review, and host check under one task ID.

![The ATO execution board showing example search and CSV export tasks across five phases](docs/assets/ato-board-en.png)

*Sample tasks in the workbench. One export task needs an answer, while the new search layout awaits acceptance.*

## Where ATO helps

- **Delegate a change.** Ask a worker to fix a bug, have the execution host run your regression test, and optionally request an independent [read-only review](docs/workers.md).
- **Split a larger project.** Run independent [child tasks](docs/parent-child-tasks.md) in parallel, pass their outputs to dependent tasks, and check the integrated result against the parent goal.
- **Repair a rejected integration.** Use `ato status PARENT_ID --overview` to inspect final evidence and candidate children. After choosing a child, run `ato resume PARENT_ID --child-task-id CHILD_ID` to rebuild it and its downstream tasks before final verification. [Repair instructions](docs/parent-child-tasks.md#repair-after-final-acceptance-fails)
- **Pick up work later.** Run `ato brief --repo .` to find questions, blockers, and results awaiting acceptance. Open **Goals & brief** on the local board to trace a follow-up task back to the original criteria.
- **Work from text.** For a report or summary, submit a goal and source materials. ATO creates a [private local workspace](docs/zh/go/task-workspaces.md) without requiring an existing repository.

## Installation

ATO is written in Go. The installer verifies and activates the latest stable release for Apple Silicon macOS, Linux amd64, or Linux arm64. Prebuilt packages require no Go toolchain.

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/main/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
ato --version
```

Install and sign in to your [worker CLI](docs/workers.md) separately. The example below uses Codex, the default worker. Run `ato agent doctor` to check which executable and sandbox ATO found.

<details>
<summary>Send these instructions to your agent</summary>

```text
Follow https://github.com/Aias00/agent-task-orchestrator to install the latest stable ATO release on this machine.
Set up the controller templates for my agent environment, check my worker CLI with ato agent doctor, and report the version from ato --version.
When I ask you to dispatch a task, validate it first, submit it with ato run, give me the task ID, and report the acceptance results from ato status.
```

</details>

### Upgrading on macOS with an external drive

If a background service needs removable-volume access, you can opt into local signing starting with [v2.9.1](docs/releases/release-v2.9.1.md). Run this once as the installation owner in a desktop session with the login keychain unlocked.

```sh
curl -fsSL https://raw.githubusercontent.com/Aias00/agent-task-orchestrator/main/install.sh \
  | sh -s -- --macos-local-sign
```

The installer creates a signing identity on this Mac. No paid Apple developer account or system trust change is required. Point LaunchAgents at the fixed `ato` and `ato-webhook` paths in the installation directory. Future upgrades in that directory reuse the identity and need access to the same keychain. macOS may still ask for volume access. [Signing, backup, and recovery](packaging/go/macos-local-sign.md#english)

<details>
<summary>Installer options and rollback</summary>

Run the installer again to upgrade. From a checkout, use `sh ./install.sh`. For a standalone installation, the installer can repair database file permissions, back up and migrate a schema 7 database, and restore services and task admission.

- `--version X.Y.Z` selects a release. Use `X.Y.Z-rc.N` for a release candidate.
- `--bin-dir PATH` overrides the default `~/.local/bin` launcher directory.
- `--skills-dir DIR` installs bundled controller templates and journal helpers.
- `--from-source` builds with Git and the Go toolchain declared in [go.mod](go.mod). Set `ATO_INSTALL_REF` to select a source ref.
- `ATO_RELEASE_BASE_URL` selects an HTTPS mirror or a local `file://` fixture. Specify `--version` explicitly.

See [installation and activation](packaging/go/README.md) for service discovery and `--no-services`, and the [upgrade and rollback guide](docs/zh/go/operator/go-release.md) for existing deployments.

</details>

## Quick start

Initialize the local store once on a fresh installation.

```sh
ato system initialize --target local --confirm
```

In a Git repository with at least one commit, save the following as `task.json` at the repository root. The worker writes one file and the host checks its contents.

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

Preview the specification, then submit it from the same directory. Submission starts a real worker.

```sh
ato project validate --repo . --spec ./task.json
ato run --repo . --spec ./task.json
```

Replace `TASK_ID` with the returned `data.task_id`.

```sh
ato watch TASK_ID
ato status TASK_ID
ato project diff TASK_ID --stat
```

Look for `data.status` equal to `completed` and the `greeting` entry in `data.criterion_evidence` marked `passed`. The change stays in the task worktree. If a check fails, inspect its evidence and [recheck the same task](docs/cli-and-spec.md) after correcting the cause.

## Execution workbench

With a [workbench service](docs/zh/workbench-self-hosting.md) running and `execution_board_enabled` set to `true`, run `ato web` to open the board and sign in with your personal credentials. The command opens the configured URL. Start the server separately with `ato serve` or `ato cluster serve` and a server configuration.

Open a task directly with `ato web --task-id TASK_ID`. For a child, pass its parent as `--task-id` and add `--child-task-id CHILD_ID`. Add `--run-id RUN_ID` to inspect a specific run.

Over SSH, add `--print-url` to print the link. The default board address is `http://127.0.0.1:8765/workbench/board/`. Set `ATO_WORKBENCH_URL` to the full board root URL for a remote deployment. [Board setup and permissions](docs/zh/go/execution-workbench.md)

## Everyday commands

| What you want to know | Command |
| --- | --- |
| Which local tasks need attention? | [`ato brief --repo .`](docs/task-brief.md) |
| What changed since the last check? | [`ato status TASK_ID --since 0`](docs/task-brief.md) starts at the beginning. Pass `next_cursor` to `--since` to continue. |
| Which original criteria still need evidence? | [`ato goal show TASK_ID`](docs/task-goals.md) follows linked local tasks. |
| Which tasks have been archived? | [`ato list --archived`](docs/task-history.md) shows hidden tasks. `ato archive` and `ato restore` change visibility and preserve the worktree. Use `ato stop` to stop execution. |
| Which notifications will I get? | [`ato system notification-policy`](docs/notification-modes.md) reports the active policy. Set `notification_mode` in `$ATO_HOME/v2/settings.json` to `quiet` for decisions and results, `normal` for milestones, or `verbose` for periodic progress. |
| Which worker versions are available? | [`ato agent worker-versions`](docs/worker-version-management.md) inspects local CLIs. Use `ato cluster worker-versions --config controller.json` for nodes. Preview an upgrade before applying it. |

The default settings file is `~/.local/share/ato/v2/settings.json`. If you omit `notification_mode`, ATO keeps the existing `verbose` behavior.

ATO sets no fixed time limit on a run. Start the [Observer](docs/observer-execution-policy.md) with `ato system observer-start` to sample activity and deliver completion notifications to verified Codex sessions. Check its heartbeat with `ato system status`.

## Architecture

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/ato-architecture-dark.gif">
  <img alt="agent-task-orchestrator system architecture" src="docs/assets/ato-architecture-light.gif">
</picture>

[Interactive HTML source](docs/diagrams/ato-animated.html#architecture) · [Render the diagrams](docs/diagrams/README.md)

## Guides

- [Controllers](docs/mcp-controller.md) · [Workers and reviewers](docs/workers.md) · [Parent and child tasks](docs/parent-child-tasks.md)
- [Task collaboration](docs/task-collaboration.md) · [HTTP and MCP](docs/mcp-api.md) · [Cluster mode](docs/go/operator/README.md#cluster-controller)
- [Runtime reliability](docs/runtime-reliability.md) · [Development and testing](docs/development.md) · [中文文档](docs/zh/README.md)
