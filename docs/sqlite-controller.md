# SQLite controller storage

Use a host-local SQLite controller database when one controller host manages
remote standalone tasks. The existing local ATO service continues to use its
own SQLite task stores. A controller with `dsn_env` uses the existing
PostgreSQL authority. Use that configuration when multiple controller hosts
must share one authority.

1. Start with the [cluster controller example](../examples/cluster/control.json).
   Replace the `dsn_env` property with `"sqlite_path": "/srv/ato/controller/control.db"`.
   Configure the same node URLs, per-node tokens, repository grants and
   allowed hosts as for a PostgreSQL controller. The service account needs
   a private directory on a local filesystem for the database and its WAL
   and lock files. Keep this directory off network filesystems.
2. Run `ato cluster init --config controller.json` to create the controller
   authority. Subsequent startup checks its schema, cluster ID and pinned
   policy. Keep the file and policy together when restarting. Storage
   selection takes effect when a process starts.
3. Run `ato cluster serve --config controller.json` and
   `ato cluster scheduler --config controller.json` with that configuration
   on the same host. One process per role holds a lock beside the database.
   CLI and MCP stdio use the same configuration.
4. On each execution node use `controller_url` with the matching node token
   and HTTPS, following the [node proxy setup](node-authority-proxy.md).
   The node uses its own local task store and journal. It needs no database
   credential or access to the controller file.
5. Submit a standalone task with an explicit execution node and a request key.
   For example, run
   `ato cluster submit --config controller.json --node worker-a --repo application --spec task.json --request-id example-1`.
   Query the result with `ato cluster status --config controller.json --task-id TASK_ID`.
   Retry an interrupted submission with the same request key and arguments.

The controller retains placement, node incarnation, command receipts,
reservations, input revisions, lease epochs and the latest witnessed execution
checkpoint. The node retains execution evidence, worktrees and effect
receipts. Keep both authorities when restarting after an interrupted
dispatch. Use SQLite-aware backups or stop both controller processes before
copying the authority files. Select a fresh file when provisioning an
independent authority.

Controller drain keeps accepted submit, resume and recheck commands queued
across restarts. Reopening dispatches the same commands. Observation, input
synchronization and STOP continue during drain. A node that drains after
preparing a run checks admission again when it records launch intent. If the
node journal and run ledger prove the launch never issued, reconciliation
closes the preparation and releases the reservation. Use an explicit resume
after reopening the node. An uncertain launch retains its reservation.

STOP on a verified, idle completion returns a durable acknowledgement. If the
node completes before it receives STOP, the controller checks the final run
and input revision before exposing completion and manual acceptance. Later
inputs fence the old product from acceptance and normal landing.

This release supports standalone remote tasks with checks on the execution
node. Remote workflows, cross-node check delegation, cluster project
collaboration, and PostgreSQL lifecycle export use the PostgreSQL controller.
SQLite initializes the current schema explicitly and requires the same pinned
policy on restart. The existing PostgreSQL migration and policy reconfiguration
commands apply to PostgreSQL controllers.

