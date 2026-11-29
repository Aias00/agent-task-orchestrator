# Parent and child tasks

A task has a role of `standalone`, `parent`, `child` or `final_acceptance`. Submit
a parent once with `children` in its spec. Dependencies in the spec name sibling
`child_key` values. Status resolves those keys to concrete task IDs and states.
A cluster spec adds `execution_node_id` per child and explicit
`integration_node_id` and `final_node_id`. The parent contract constrains all
children and supplies the final checks and reviewer. There is no parent worker.
The final acceptance task has its own task and run IDs.

## Identity and authority

Identity mapping version 1 is a reversible encoding of the immutable UUIDv4
journal key. The UUID version nibble becomes 8 for a local parent, 9 for a
cluster parent. The other 124 bits remain unchanged. The original journal key
and durable backend binding are the source of truth. New records also record
the mapping version. Historical records have version 1 by definition. This
encoding is disjoint from generated standalone IDs (UUIDv4) and existing child
IDs (UUIDv5). A conflicting imported task, membership, or invalid journal key
fails closed. Child, run, product, approval and generation identities remain
exactly as recorded. Resolving an ID never writes an alias row or starts a driver.

Each backend owns its identity resolution and list. A controller uses the
configured cluster authority and routes child evidence to the frozen placement.
A local node mirror is a cache for worker startup and STOP, and directs public
controls to the cluster. Cluster calls never use the controller's local store.
Access to a parent and its children requires the same owner/repo checks and
explicit human scope for answers and acceptance.

## Public operations

The ordinary task commands, REST task routes and MCP tools accept parent and
child IDs. STOP targets the parent. Resume can target the parent or explicitly
select a child, which can invalidate descendants and final acceptance. Evidence,
manual acceptance, answers and conflict resolution take a child ID directly
or a parent ID with `child_task_id`. Acceptance binds the current product, run,
generation and input hash. A submitted parent, an individual passed child and
an acknowledged command are separate from final acceptance.

Task lists return each public task once. `parent_task_id` selects one parent's
children, including its final acceptance task, and pagination applies after
authorization and filtering. Read-only status and evidence preserve unknown
execution instead of asserting liveness from a command receipt.

The legacy request spec and commands are adapters to the same journal. New
specs translate to the historical canonical input before submit digesting. Public
controls use the same internal target and operation for replay. Legacy discovery
is available in the compatibility documentation.
