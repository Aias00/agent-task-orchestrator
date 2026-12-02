# ATO v2 maintenance guidelines

Scope new core features and acceptance criteria to task dispatch, interaction
with agents, and tracking task execution. ATO should be able to report which
run accepted a request and what it delivered. Provider-specific business
operations such as reconciling GitHub PRs or GitLab MRs belong to the agent
or tool performing that task.

Keep the existing issue and project workbench, cost reports, and operator
channels in this scope change. External schedulers and Git event handlers
submit ordinary authorized task requests. Execution dependencies, delivery
receipts, artifact handoff, and independent acceptance remain task concerns.

Go (`cmd/` and `internal/`) is the primary active runtime. Keep concise docs in `docs/`, Go tests alongside packages and in `internal/integrationtests/`, and legacy v2.4.0 Python compatibility code in `ato/`.
Never commit task state, native conversation history, credentials, or operator evidence.
Preserve isolated Git worktrees, independent host checks, opt-in guardrails, read-only reviewer mutation tripwires, PID-reuse-safe process-group cleanup, and AGY/CLI default `workspace-write` Codex execution.

Keep standalone, parent, child and final acceptance tasks on the shared task
interfaces. The DAG engine owns frozen placement, execution and product
authorization. State upgrades must be explicit and preserve historical records.

Run `go vet ./...` and `ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race` after Go changes. Use the same isolated Go runner for compatibility and shared contract regressions. Run `go test -count=1 ./tests/audit` after changing the regression audit. The audit tests require Python 3.12 or newer and also run in the full Go suite. Use temporary `HOME`, `ATO_HOME`, and `CODEX_HOME` and synthetic local fixtures for tests.
