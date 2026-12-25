# Protecting host acceptance files

Set `check_files` on a local Git task to freeze the repository files that
define its host checks. ATO resolves `base_ref` to a commit and reads the
selected Git blobs before the first worker dispatch. It stores the original
commit and an ordered list of paths, SHA-256 hashes, and Git file modes in
the frozen spec. A dirty submitting checkout has no effect on these hashes.

Save this example as `task.json` in the repository root. Commit the script,
test, and configuration before submitting the task.

```json
{
  "schema_version": 1,
  "repo": ".",
  "base_ref": "HEAD",
  "check_files": ["tests/acceptance.test.js", "tests/check-config.json"],
  "worker_contract": {
    "objective": "Implement the requested change and pass the existing acceptance tests.",
    "scope": "Application source in the task worktree.",
    "authorization": "Edit application files and run the repository checks locally.",
    "acceptance": [
      {
        "id": "acceptance",
        "kind": "command",
        "description": "Run the reviewed acceptance suite.",
        "checks": [["sh", "scripts/check.sh"], ["npm", "test"]]
      }
    ]
  }
}
```

```sh
ato project validate --repo . --spec task.json
ato run --repo . --spec task.json
```

This spec freezes `scripts/check.sh` and the root `package.json` from the literal
command entries, alongside the two listed files. An empty `check_files` array
uses inference alone and requires at least one inferred file. For `npm test` and
`npm run test`, ATO reads the base `scripts.pretest`, `scripts.test`, and
`scripts.posttest` values and follows static references to supported local
runners, test paths, fixtures, configuration, and shell wrapper files. Product
source imported by a test is outside this inferred set. Dynamic imports, shell
expansion or concatenation, environment loader options, unknown runners, and
unresolved paths fail normalization with a request to provide an explicit
manifest. Explicit paths and safely inferred paths are merged, and an explicit
manifest does not disable these safety checks. Omitting the field keeps the
existing command-only behavior, which allows tasks to develop new tests as part
of their deliverable.

## Selecting files

- Use literal paths relative to the repository root. Each manifest accepts up
  to 64 regular tracked files and up to 1 MiB per file. The base must contain
  every selected file. Directories, symlinks and submodule entries are invalid.
- ATO infers literal `./path` executables and the script operand of
  `sh`, `bash`, `dash`, `zsh`, `python`, `python3`, `node`, `ruby`, and `perl`
  when a relative script path is the first argument. Literal `npm test`
  and `npm run test` select the root `package.json` and statically inspect its
  lifecycle test commands. Literal `go test` selects the root `go.mod` when it
  exists at `base_ref`. Runs using `-C`/`--C`, `-modfile`/`--modfile`, or
  `-overlay`/`--overlay` before the `-args`/`--args` test-argument boundary are
  not inferred; the root file is skipped in workspaces without it and `go.sum`
  is never inferred. Supported local
  runners include Node's test mode, Jest, Mocha, Vitest, AVA, Tap, Karma,
  Playwright, Cypress, and coverage wrappers. Test and fixture globs expand
  against regular files in `base_ref`.
- Declare tests, fixtures, configuration, lockfiles, and helper scripts
  explicitly when they influence acceptance. This includes files loaded by
  wrapper commands, shell expressions, imports, package-manager lifecycle
  scripts, and tool discovery. For example, add `package-lock.json` and
  `.npmrc` when they define the acceptance environment for your npm invocation.
  ATO reports `coverage: "selected_files_only"` in validation and status.

## Execution and evidence

The host compares the candidate's actual files with the frozen list before
acceptance and again between invocations and before saving or settling evidence.
Missing files, content or Git executable-mode changes, special files, hard links
and symlink traversal fail the check. Each selected file must also be included
in the Git tree ATO retains. For example, removing a script from the index and
ignoring it fails even when its original bytes remain in the worktree.
The trace records the guardrail, the repository-relative path and the type of
change when the candidate fails the pre-check gate. The check record carries
the manifest SHA-256 after ATO verifies the execution and receipt bindings.
The receipt ID covers the invocation results, frozen spec, candidate, run,
and attempt. Before reusing a protected batch, ATO validates the execution
registration, invocation records, and the full set of receipts against the
recorded result. `ato project evidence TASK_ID --section checks` rejects a
batch with missing or mismatched bindings. Run comparison, delivery evidence,
and the execution board omit invalid check results. If a command changes the
candidate, the check execution still reports the original failure for diagnosis.

During repair, restore selected files to their original bytes and executable
mode, and correct the product. A recheck executes the commands again against
the same frozen list. To change the acceptance standard, review and commit
the new files, then submit a new task against that commit.

| Execution path | Behavior |
| --- | --- |
| Local Git standalone task | Opt in through `check_files`. Resume and recheck retain the original list. |
| Local Git DAG child | Set `check_files` on the child. The parent submission's original commit supplies the trusted bytes, including for children launched on an integrated base. |
| Local Git DAG final checks | Set `check_files` on the parent. Final commands run on the integrated candidate and compare it with the original list regardless of mapped child evidence. |
| Automatic local DAG conflict repair | If a dependency has protected checks, automatic repair stops before running any dependency checks and reports `REPAIR_PROTECTED_CHECKS_UNSUPPORTED` for manual resolution. |
| Manual acceptance, goal coverage, export, and landing | ATO rechecks protected files in the current checkout before accepting, counting goal evidence, or exporting. Landing checks the Git tree it will publish, including changes carried forward from the target branch. A later push checks the original landing commit, including after cleanup. |
| Local command requiring loopback | The execution host must witness loopback before running the protected command locally. |
| Workspace-only task or cluster placement | Protected mode is unavailable. |
| Delegated command execution and delegated receipts | Protected mode requires execution and evidence on the local host. |
| Existing spec without `check_files` | Historical spec and receipt digest formats remain valid. These receipts carry no manifest binding. |

## Trust boundary

The execution host controls the frozen spec, baseline hashes, and receipt store.
Checks run from the candidate worktree under the usual host execution policy.
This file integrity gate depends on exclusive control of the worktree after
worker cleanup. A concurrent process can change and restore a file between
observations. OS permissions, process isolation, and the host's own toolchain
and environment are separate controls. Changes to unlisted inputs, such as
discovered tests, Git metadata, network responses, or installed dependencies,
can still affect results. Git checkout filters or line-ending conversions that
change the selected bytes also fail the comparison.
