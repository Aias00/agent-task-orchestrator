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

## CI test shards

The test workflow runs `fast`, `cluster-pg`, `sqlite`, and `integration` on both
macOS and Ubuntu. Each runner verifies that the combined package lists match
`go list ./...` exactly. The SQLite package runs in its own job so its longer
race suite can start alongside the other jobs. The regression audit combines
all four JSON event streams for each platform and retains its dedicated Linux
PostgreSQL stream.
Each Go job reports the race-test command's wall time and uploads its raw
events immediately after the test step. The per-platform `checks` jobs run in
parallel and cover Workbench, vet, builds, and installer and release fixtures.

To select packages locally, pass them after `--` or set the whitespace-delimited
`ATO_TEST_PACKAGES`. With no selection the runner tests `./...`. Race tests
default to package parallelism 1. Set `ATO_TEST_PARALLEL` to override it.

```sh
ATO_TEST_PARALLEL=4 sh scripts/run_go_tests.sh -race -- ./internal/observer/...
node scripts/check_doc_links.mjs
```

Keep collaboration-specific data and narrow interfaces with the feature that
owns them. Use `internal/storage/record` for encoding and validation shared by
the SQLite and PostgreSQL backends. The core dependency check guards the
task, parent, runtime, verification, and Git operation packages against
transport and collaboration imports.
