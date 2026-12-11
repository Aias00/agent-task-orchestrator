# Developer guide

Use the existing task interfaces.

## Architecture

- `cmd/ato` and `cmd/ato-webhook` are the executable entry points.
- `internal/transport` adapts CLI, REST, and MCP requests. The HTTP and MCP adapters use the shared gateway to dispatch operations with the caller's authority.
- `internal/contract` defines wire schemas and validates task specifications. `internal/ports` defines the Go types and interfaces shared by the layers.
- `internal/task` owns task rules. `internal/application` coordinates use cases, and `internal/runtime` manages execution.
- `internal/storage` implements persistence. `internal/provider` adapts worker agents. Keep transport and presentation dependencies out of new storage code.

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
