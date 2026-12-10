# Development and testing

Run these commands from the repository root.

Prerequisites: the Go toolchain in [go.mod](../go.mod), Git, and Node.js 22.16+ (or 24+) for the React workbench and repository scripts.

## Go test suites

```sh
# Isolated Go test runner (creates disposable ATO and Codex homes):
sh scripts/run_go_tests.sh

# Include Git integration fixtures (enabled by CI on macOS and Ubuntu):
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race

# Include PostgreSQL fixtures (requires initdb and pg_ctl on PATH):
ATO_INTEGRATION_POSTGRES=1 sh scripts/run_go_tests.sh
```

> **macOS note**: When running `go test` directly outside `run_go_tests.sh` (especially `./internal/provider`), set `TMPDIR=/private/tmp` so symlinked `/var/folders/...` paths match canonical `EvalSymlinks` paths.

## Execution Workbench frontend (`web/workbench`)

```sh
cd web/workbench
npm test
npm run build
```

## Tracked-artifact and compatibility regression audit

```sh
node scripts/check_tracked_artifacts.mjs
node --test scripts/check_tracked_artifacts.test.mjs scripts/controller_intent.test.mjs
TMPDIR=/private/tmp go test -count=1 ./tests/audit
```

The [regression map](../testdata/compat/python-go-regressions.json) and [behavior decisions](../testdata/compat/python-go-decisions.json) account for the 415 frozen legacy Python test IDs and are verified in CI via `cmd/check-regression-map`. To run a cross-platform map check locally:

```sh
ATO_INTEGRATION_GIT=1 sh scripts/run_go_tests.sh -race -json > /tmp/ato-macos-events.jsonl
# Combine with Linux + PostgreSQL JSONL logs:
go run ./cmd/check-regression-map --require-both-platforms \
  darwin=/tmp/ato-macos-events.jsonl linux=/tmp/ato-ubuntu-events.jsonl \
  --postgres-results linux=/tmp/ato-postgres-events.jsonl
```
