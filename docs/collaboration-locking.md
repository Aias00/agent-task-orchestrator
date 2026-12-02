# Collaboration write locks

`ScopedProjectRepository` lets a write declare every project whose mutable state
it uses. The repository drops empty IDs, sorts project IDs lexically, and
deduplicates them. An empty scope uses the global write path. `Write` and
`DispatchWrite` remain global, including principal and identity provisioning,
workspace and project creation, and default local project initialization.

A read before a write can identify the project for an issue or dispatch. The
write rechecks that binding under the lock before using it and returns
`ErrBindingChanged` if it moved. Authorization, optimistic revision checks,
issue timeline appends, and idempotency receipt writes still run in the write
transaction. Request keys remain unique per principal across projects.

## PostgreSQL

The collaboration writer uses Read Committed transactions and holds locks
through commit or rollback.

1. A global write takes exclusive advisory lock `817263021` followed by the
   `collab_meta` row lock. Upgrade and mode changes use the same advisory lock.
2. A scoped write takes shared advisory lock `817263021` and then exclusive
   locks for its declared projects. Project advisory keys are negative
   `bigint` values derived from SHA-256. PostgreSQL acquires distinct keys in
   ascending key order, so even hash collisions preserve a common acquisition
   order for overlapping scopes.
3. A scoped write only locks the metadata row when a cursor-bearing insert
   calls `nextPosition()`. The cursor increment holds the row lock until
   commit. A later allocation waits, so its larger cursor cannot become
   visible first. A rolled-back increment is discarded.

Writes with overlapping scopes serialize. Writes in disjoint scopes can
proceed together, subject to shared database constraints such as a request key
or a primary task link. Revision updates and per-issue event appends skip the
global cursor row. A transaction declares its full scope before taking locks.
It acquires all project locks before any cursor allocation.

Drain and upgrade wait for active writers. The repository checks the runtime
mode after locking. Dispatch settlement can continue in draining mode, and
disabled mode rejects writes. The advisory locks require no new table grants
or schema version.

PostgreSQL processes that still use the legacy metadata-row-only write path
need to be stopped before starting writers that use project advisory locks.

## SQLite

SQLite uses its existing `BEGIN IMMEDIATE` transactions to serialize writes and
maintenance across all connections to the sidecar. Scoped writes skip the
redundant metadata-row update at the start of the transaction. Cursor inserts
still increment the stored counter transactionally, and readers continue to
use WAL snapshots.
