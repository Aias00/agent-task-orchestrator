# <picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg"><img src="docs/assets/logo.svg" width="40" height="40" alt=""></picture> agent-task-orchestrator

[简体中文](README.zh-CN.md) · [Installation](#installation) · [Quick start](#quick-start) · [Local and remote tasks](#local-and-remote-tasks) · [Workbench](#execution-workbench) · [CLI reference](docs/cli-and-spec.md) · [Documentation](docs/README.md)

**ATO is a self-hosted task manager for coding agents.** Run Codex, Claude Code, Cursor, Pi, or DeepSeek Harness on your machine or a remote node. You define the goal, scope, and acceptance criteria. For Git tasks, the worker edits an isolated worktree and the execution host runs your checks independently. Follow each attempt, diff, review, and result under one task ID.

**[v2.13.0](https://github.com/Aias00/agent-task-orchestrator/releases/tag/v2.13.0)** brings local and cluster tasks into one view, adds SQLite for single-host controllers, and keeps re-reviews focused on the original findings. [Release notes](docs/releases/README.md)

![The ATO execution board showing example search and CSV export tasks across five phases](docs/assets/ato-board-en.png)

*Sample tasks in the workbench. One export task needs an answer, while the new search layout awaits acceptance.*

## Where ATO helps

- **Delegate a change.** Ask a worker to fix a bug, have the execution host run your regression test, and optionally request an independent [read-only review](docs/workers.md).
- **Protect existing tests.** In a local Git task, add `"check_files": ["tests/acceptance.test.js"]` at the top level of the spec. The host checks the selected files against the base commit and rejects changes even if the test command passes. [How ATO selects files for npm and Go](docs/verification-integrity.md)
- **Split a larger project.** Run independent [child tasks](docs/parent-child-tasks.md) in parallel, pass their outputs to dependent tasks, and check the integrated result against the parent goal.
- **Follow a fix through review.** The first request for changes sets the review plan. The worker reports evidence for each fix. Missing or duplicate entries go back to the worker within the execution limits, without spending another review round. [Review coverage](docs/cli-and-spec.md#reading-review-coverage)
- **Pick up work later.** Run `ato brief --repo .` to find questions, blockers, and results awaiting acceptance. Open **Goals & brief** on the local board to trace a follow-up task back to the original criteria.
- **Track GitHub repositories.** Bind authorized repositories to view PRs, issues, Projects v2 items, and activity heatmaps inside the workbench, or dispatch tasks and write back status through `ato-webhook`. [GitHub integration](docs/github-integration.md)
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

For local Git tasks, `--repo` selects the checkout. The spec still requires a `repo` label, but a path saved on another machine cannot redirect the task. The first command resolves `base_ref` and previews the task. The second starts a worker.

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

## Local and remote tasks

Start locally with SQLite. Add a controller when you want to dispatch work to other machines.

| Deployment | Storage |
| --- | --- |
| One machine running its own tasks | Built-in SQLite task store |
| One controller host managing remote nodes | [SQLite on the controller host](docs/sqlite-controller.md) or PostgreSQL |
| Multiple controller hosts sharing one cluster | [Shared PostgreSQL database](docs/go/operator/README.md#cluster-controller) |

A **source** owns the task history. A **node** runs the work. Set `ATO_SOURCES_FILE` to the absolute path of a [private sources file](docs/unified-sources.md) to query several sources from the CLI. Each source keeps its own history and permissions.

Suppose the `team` controller has a node named `east` and you have access to the `demo` repository. Set `base_ref` to a branch or commit available there. These commands list nodes and preview the task without starting a worker.

```sh
ato nodes --source team
ato project validate --node team:east --repo @demo --spec ./task.json
```

To run against the exact commit you previewed, copy the returned `base_commit` into `base_ref` before submitting. Set `SUBMIT_KEY` to a unique request ID. Reuse it only when retrying the same submission.

```sh
ato run --node team:east --repo @demo --spec ./task.json --request-id "$SUBMIT_KEY"
```

With no `--node` or `--source`, `ato run` defaults to local execution. Browsing remote tasks does not change that default. Use `ato status team:TASK_ID` to check progress on the `team` controller.

## Execution workbench

Set `execution_board_enabled` to `true` in the [service configuration](docs/zh/workbench-self-hosting.md) and start `ato serve` or `ato cluster serve`. The `ato web` command opens a browser and expects the service to be running.

**Connect to the local board.** The standalone server listens on `127.0.0.1:8787` by default. Without a configured URL, `ato web` points the browser to port `8765`. To use the server's default port, run these commands in a second terminal and sign in with your personal credentials.

```sh
export ATO_WORKBENCH_URL=http://127.0.0.1:8787/workbench/board/
ato web
```

For a remote service, use the full board URL, including any deployment prefix. For direct HTTPS, pass both `--tls-cert` and `--tls-key` to `ato serve` and use an `https://` URL. [Connection settings](docs/cli-and-spec.md#open-a-workbench-task)

- **Create a task.** With `execution_board_actions` enabled and permission to submit, choose Codex (default), Claude, Cursor, Pi, or DSH, optionally set a model override or command check, and select the review mode separately. Form drafts persist if you close and reopen the sheet. On a standalone host, **Add local repository** guides you through [`ato repository add` and access grants](docs/cli-and-spec.md#register-an-existing-local-checkout).
- **Browse execution nodes.** One deployment shows all tasks and inbox items you can access, including work on the local node and enrolled remote nodes. **All nodes** filters the list. The create form has its own node selection and defaults to local execution on a host with a local execution node. [Execution workbench](docs/zh/go/execution-workbench.md)
- **Pick up a blocked task.** Open **My inbox** to see questions and decisions assigned to you. Follow the parent link to the affected child and inspect its review findings before granting more rounds.
- **Review a run.** Open **Execution result** to compare the worker's report with the changes recorded by the host, check results, and reviewer findings. Use **Evidence** and **Delivery** to inspect what was handed off and accepted.
- **Navigate the board.** Press `/` to search, `r` to refresh, or `Esc` to return to the list. Drag-select cards to copy their task IDs.
- **Inspect GitHub activity.** Open the **GitHub** workspace tab to browse yearly heatmaps, daily records, PRs/issues, and tracked repositories for authorized bindings. [GitHub integration](docs/github-integration.md)
- **Open a specific task.** Use `ato web --task-id TASK_ID`. For a child, pass its parent's ID and add `--child-task-id CHILD_ID`. Use `--run-id RUN_ID` to select a run or `--print-url` to print the link over SSH. [Board permissions](docs/zh/go/execution-workbench.md)

## When a parent task is blocked

Start with `ato status PARENT_ID --overview` and `ato inbox --aggregate --parent-task-id PARENT_ID`. Even after every child passes, the integrated result still needs final acceptance.

- **Final checks failed.** Inspect the failing check and select the child that needs repair. `ato resume PARENT_ID --child-task-id CHILD_ID` rebuilds that child and its dependents. [Repair steps](docs/parent-child-tasks.md#repair-after-final-acceptance-fails)
- **A local child was invalidated.** If its product was retained, use `ato project recheck` through the parent to verify the original evidence. If the child stopped before producing a product, `ato project resume-worktree` can continue from its existing edits. [Required IDs and recovery checks](docs/cli-and-spec.md#check-receipts-and-recovery)

## Everyday commands

| What you want to know | Command |
| --- | --- |
| Which local tasks need attention? | [`ato brief --repo .`](docs/task-brief.md) |
| Which decisions are pending across sources? | [`ato inbox --aggregate`](docs/unified-sources.md#reading-tasks-and-decisions) lists authorized items. Check `missing_sources` and, for multiple sources, `partial` and `source_errors` before relying on the count. |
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
- [Task collaboration](docs/task-collaboration.md) · [GitHub integration](docs/github-integration.md) · [HTTP and MCP](docs/mcp-api.md) · [Cluster mode](docs/go/operator/README.md#cluster-controller)
- [Config reload](docs/config-reload.md) · [Observability](docs/observability.md) · [Runtime reliability](docs/runtime-reliability.md)
- [Development and testing](docs/development.md) · [中文文档](docs/zh/README.md)
