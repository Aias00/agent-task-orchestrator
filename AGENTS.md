# Developer guide

Use the existing task interfaces.

## Architecture

- `cmd/ato` and `cmd/ato-webhook` are the executable entry points.
- `internal/core` owns domain contracts, types, task rules, orchestration, execution, verification, and gitops (`ports`, `contract`, `task`, `parent`, `runtime`, `application`, `verification`, `gitops`).
- `internal/controlplane` holds cluster coordination, observer, presentation projections, and project environments (`cluster`, `observer`, `presentation`, `projectenv`).
- `internal/infra` implements persistence (`storage`), worker adapters (`provider`), OS/platform probes (`platform`), GitHub API client (`github`), credentials (`credential`), and metrics (`telemetry`). Keep transport and presentation dependencies out of new storage code.
- `internal/transport` adapts CLI, REST, and MCP requests, with `internal/transport/host` as the composition root; `internal/webhook` handles inbound webhooks.
- `internal/testkit` holds integration suites (`integrationtests`) and shared test helpers (`testfixture`).

## Editing boundaries

- Follow the frozen task's scope, authorization, and protected paths. Check callers when changing a shared interface.
- Keep credentials, private hostnames, and machine-specific paths out of examples and fixtures.
- Keep generated artifacts, dependency files, and deployment changes within the task's authorized scope.

## Verification

Run the repository guardrails from the checkout root.

```sh
sh scripts/check_core_dependencies.sh
node scripts/check_tracked_artifacts.mjs
```

For MCP and HTTP changes, vet both packages and run their tests with the race detector.

```sh
go vet ./internal/transport/mcpbridge/... ./internal/transport/http/...
go test -race -count=1 ./internal/transport/mcpbridge/... ./internal/transport/http/...
```

Use `sh scripts/run_go_tests.sh` for the full isolated Go suite. [Development and testing](docs/development.md)
