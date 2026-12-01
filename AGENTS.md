# ATO v2 maintenance guidelines

Keep Go runtime code in `cmd/` and `internal/` with package-local Go tests. Keep Python compatibility code in `ato/`, Python tests in `tests/`, and concise docs in `docs/`.
Never commit task state, native conversation history, credentials, or operator evidence.
Preserve isolated Git worktrees, independent host checks, opt-in guardrails, read-only reviewer mutation tripwires, PID-reuse-safe process-group cleanup, and AGY/CLI default `workspace-write` Codex execution.

Keep standalone, parent, child and final acceptance tasks on the shared task
interfaces. The DAG engine owns frozen placement, execution and product
authorization. State upgrades must be explicit and preserve historical records.

Run `ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh` and `python3.12 scripts/run_tests.py` after changes. Both runners use temporary `ATO_HOME` and `CODEX_HOME`. Use synthetic local fixtures for all tests.
