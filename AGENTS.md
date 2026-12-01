# ATO v2 maintenance guidelines

Go (`cmd/` and `internal/`) is the primary active runtime. Keep concise docs in `docs/`, Go tests alongside packages and in `internal/integrationtests/`, and legacy v2.4.0 Python compatibility code in `ato/` with isolated tests in `tests/`.
Never commit task state, native conversation history, credentials, or operator evidence.
Preserve isolated Git worktrees, independent host checks, opt-in guardrails, read-only reviewer mutation tripwires, PID-reuse-safe process-group cleanup, and AGY/CLI default `workspace-write` Codex execution.

Keep standalone, parent, child and final acceptance tasks on the shared task
interfaces. The DAG engine owns frozen placement, execution and product
authorization. State upgrades must be explicit and preserve historical records.

Run `go vet ./...` and `go test -race -count=1 ./...` after Go changes, and `python3.12 scripts/run_tests.py` when changing `ato/`, `tests/`, or shared contracts. All tests must use temporary `ATO_HOME` / `CODEX_HOME` and synthetic local fixtures, never the live user state or external providers.
