# Application boundaries

The first boundary phase keeps the existing package layout and wire contracts
while making the application seams explicit.

## Core

`ports.CoreService` is the Core service face. It combines `TaskCommands` and
`TaskQueries`, which cover task submission, lifecycle control, runtime reads,
validation, evidence, verification, parent/child operations, and acceptance.
`application.Core` is the composition facade for that face. Core state owners
remain the task rows and material stores, run ledger, parent authority, runtime
executor, and verification records. Core owns task and run state transitions.

Core depends on ports and the task, parent, runtime, contract, and storage
implementations. It does not depend on transport adapters or collaboration
presentation code.

## Optional control plane

Project capabilities are injected independently through `ports.ProjectCommands`,
`ports.ProjectQueries`, `ports.ProjectResources`,
`ports.ProjectWorkbenchService`, and `ports.ProjectAutomationService`.
`ports.ProjectDispatchService`, `ports.ProjectProvisioningService`, and
`ports.ProjectIdentityService` cover background settlement, trusted bootstrap,
and authenticated identity resolution. `ports.ExecutionBoardService` owns the
board read model over Core-owned task state. `ports.BoardNotificationService`
owns notification routes, delivery receipts, and intervention delivery policy.

These services depend on Core through ports-level task authorities and queries.
They are optional in a composition root and can be absent without changing Core
task behavior.

## Adapters

CLI, REST, MCP, node, and webhook packages are adapters. The gateway resolves
the minimum capability interface for each operation through the injected
Backend fields and its Core, board, and notification helpers. Validation,
authorization, ingress receipts, and envelope encoding stay in transport.
Presentation assembles public DTOs from authorized Core and control-plane views.

The task source registry lives in transport. Joined reads use authorized
projections. A routed control resolves one task authority before dispatch,
then uses its existing command interface or authenticated controller route.
The source registry owns no task state or command ledger. Controller admission
continues to own placement, membership, occurrence and idempotency checks.

| Gateway capability | Minimum injected interface | Main callers |
| --- | --- | --- |
| Project and issue mutations | `ports.ProjectCommands` | Workbench dispatch |
| Project and issue reads | `ports.ProjectQueries` | Workbench dispatch and insights |
| Team, issue effects, drafts, views, and inbox | `ports.ProjectWorkbenchService` | Workbench and collaboration dispatch |
| Project environments | `ports.ProjectResources` | Resource operations |
| Triggers and VCS delivery | `ports.ProjectAutomationService` | Automation dispatch and issue delivery |
| Board projection | `ports.ExecutionBoardService` | Execution-board calls and intervention checks |
| Notification delivery | `ports.BoardNotificationService` | Notification calls and intervention delivery |

The remaining concrete coupling is confined to composition roots. Host and CLI
keep an `application.Projects` value to configure repository-specific hooks and
background dispatch, then inject its capability interfaces into Backend. Host
notification polling type-asserts the configured notification implementation to
apply delivery policy hooks. Gateway code has no concrete application fallback.

## State ownership

| State | Unique owner |
| --- | --- |
| Task status, commands, inputs, evidence, and acceptance | Core task application and task stores |
| Run preparation, launch, settlement, and runtime evidence | Core runtime and run ledger |
| Parent DAG admission, child bindings, and final acceptance | Core parent authority |
| Projects, issues, team resources, drafts, triggers, and VCS receipts | Optional project control plane |
| Board grouping and insight projections | Optional execution-board service |
| Notification routes, delivery attempts, and intervention policy | Optional notification service |
| JSON envelopes, HTTP/MCP/CLI decoding, and ingress metadata | Transport adapters |

## Cluster storage

The controller and node proxy use the cluster authority interfaces for
placement, command admission, input prefixes, and execution fences. The
composition root selects an explicit database independently of node placement.
The SQLite controller keeps controller receipts and checkpoints in a dedicated
host-local file. Nodes keep their own execution state and journals. The
PostgreSQL controller continues to own the shared multi-controller authority.
[SQLite controller setup](sqlite-controller.md)

## Migration status

Gateway and composition roots now inject ports-level capability interfaces.
Concrete application services remain in composition roots and tests only, where
they are split across the corresponding command, query, workbench, resource,
automation, dispatch, provisioning, identity, board, and notification fields.
No database schema, public operation name, task state value, or wire JSON shape
changes in this phase.

## Automated dependency guardrail

`scripts/check_core_dependencies.sh` runs the `scripts/coredeps` AST checker on
production Go files. The checker evaluates direct imports without loading build
tags, so a platform-specific file cannot bypass the boundary.

The guarded Core layer is `internal/core` (`ports`, `contract`, `task`, `parent`, `runtime`, `application`, `verification`, and `gitops`). Core files cannot add direct imports of transport, concrete storage, provider, webhook, or control-plane packages (`internal/controlplane`). Contract keeps its stricter rule against importing runtime and other Core implementations.

Control-plane packages (`internal/controlplane`: `cluster`, `projectenv`, `observer`, and `presentation`) cannot import concrete storage implementations (`internal/infra/storage` outside `record`). Every storage package is checked for reverse imports from transport or presentation. `internal/transport/host` is the production composition root and may assemble concrete implementations.

The checker keeps compatibility edges as a file-and-import allowlist. Existing
record helpers, provider wiring, presentation projections, and the documented
cluster query edges stay explicit in `scripts/coredeps/main.go`, while a new
file or a new import still fails with a source path, line number, and imported
module path. `main_test.go` has both accepted compatibility/composition-root
fixtures and rejected fixtures for every boundary family, including nested
storage packages and imports written with raw string literals.

The storage-independent optional-value and API-error helpers now live in
`ports.Equal` and `ports.Is`. Runtime, parent, verification, task, and
application code uses these Core/Ports helpers without importing the storage
codec for comparisons or error matching. Tests for nil-safe comparison and
wrapped `APIError` matching are in `internal/ports/helpers_test.go`.

`storage/record` still owns persistence concerns such as ID and digest
generation, timestamp and JSON encoding, decoding stored documents, and the
cluster publication fence. Its `Equal` and `Is` functions remain thin
compatibility wrappers for callers outside this migration slice. New Core
business code should use `ports.Equal` and `ports.Is` so database codecs do not
spread into domain logic.

## Runtime composition guardrail

The runtime package owns `Executor`. In production code outside that package,
`newExecutor` in `internal/transport/host/executor.go` constructs the executor
with a struct literal. Supply new dependencies there. Other consumers can read
the executor's fields but must leave its wiring to the host.

`Bootstrap` in `internal/transport/host/bootstrap.go` sets `ActionPolicy`,
`GuestTestConfigured`, and `HostCheckLauncher` after creating the application.
It also sets `ParentStopped` when parent storage is available. The checker
allows each of these four assignments once.

Test files directly in `internal/core/runtime` and `internal/testkit/integrationtests` may
construct executors and swap adapters to simulate failures or reopen a store
between runs. This includes the external `runtime_test` package. Tests in
other consumer packages follow the production rules.

Run `go run ./scripts/runtimecomposition` to check the Go packages under
`internal/` for the current build configuration. CI runs the check on macOS
and Linux. The checker uses the Go AST and type information to report executor
literals, field writes, and field address-taking by file and line. It resolves
aliases, dot imports, and fields reached through wrapper structs or inferred
values.
