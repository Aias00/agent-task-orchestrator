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

`ports.ProjectControlPlane` is the optional project and workbench service. It
owns projects, issues, team placement, drafts, triggers, VCS delivery, and
project resource state. `ports.ExecutionBoardService` owns the board read model
over Core-owned task state. `ports.BoardNotificationService` owns notification
routes, delivery receipts, and intervention delivery policy.

These services depend on Core through ports-level task authorities and queries.
They are optional in a composition root and can be absent without changing Core
task behavior.

## Adapters

CLI, REST, MCP, node, and webhook packages are adapters. The gateway resolves
the interface services through `Backend.projectService`, `Backend.coreCommands`,
`Backend.coreQueries`, `Backend.executionBoardService`, and
`Backend.notificationService`. Validation, authorization, ingress receipts,
and envelope encoding stay in transport. Presentation assembles public DTOs
from authorized Core and control-plane views.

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

## Remaining coupling

The repository keeps compatibility fields on `gateway.Backend` for the current
host composition code. Gateway handlers use the interface helpers, while host
bootstrap and a few tests still populate concrete `application.Projects`,
`application.ExecutionBoard`, and `application.BoardNotifications` values.
Those fields can be removed after composition roots are migrated to
`ProjectService`, `Board`, `Notification`, and `Core`. No database schema,
public operation name, task state value, or wire JSON shape changes in this
phase.
