-- PostgreSQL 14+ and psql. Use a dedicated database and new, unshared role names.
-- Run as the database administrator with -v bootstrap=1 before the ATO migrations.
-- Run again without that variable after the migrations to apply the runtime ACLs.
-- The DBA provisions authentication separately. This file contains no credentials.
\set ON_ERROR_STOP on
BEGIN;

\if :{?bootstrap}
CREATE ROLE ato_migrator LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
CREATE ROLE ato_controller LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
CREATE ROLE ato_node LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;

REVOKE ALL ON DATABASE :"DBNAME" FROM PUBLIC, ato_controller, ato_node;
REVOKE ALL ON SCHEMA public FROM PUBLIC, ato_controller, ato_node;
GRANT CONNECT, CREATE ON DATABASE :"DBNAME" TO ato_migrator;
GRANT CONNECT ON DATABASE :"DBNAME" TO ato_controller, ato_node;

\else
-- The migrator owns the schemas and tables. Neither runtime login can create
-- objects or run DDL on meta, including ALTER TABLE and DROP TABLE.
REVOKE ALL ON SCHEMA ato_cluster FROM PUBLIC, ato_controller, ato_node;
REVOKE ALL ON ALL TABLES IN SCHEMA ato_cluster FROM PUBLIC, ato_controller, ato_node;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA ato_cluster FROM PUBLIC, ato_controller, ato_node;
GRANT USAGE ON SCHEMA ato_cluster TO ato_controller, ato_node;

REVOKE ALL ON FUNCTION ato_cluster.record_board_phase() FROM PUBLIC, ato_controller, ato_node;
ALTER FUNCTION ato_cluster.record_board_phase() OWNER TO ato_migrator;
ALTER FUNCTION ato_cluster.record_board_phase() SECURITY DEFINER SET search_path = pg_catalog;

REVOKE ALL ON FUNCTION ato_cluster.reload_decision_policy(text, text, text) FROM PUBLIC, ato_node;
ALTER FUNCTION ato_cluster.reload_decision_policy(text, text, text) OWNER TO ato_migrator;
GRANT EXECUTE ON FUNCTION ato_cluster.reload_decision_policy(text, text, text) TO ato_controller;

GRANT SELECT ON ALL TABLES IN SCHEMA ato_cluster TO ato_controller;
-- The delivery journal belongs exclusively to the execution host.
REVOKE SELECT ON ato_cluster.budget_delivery FROM ato_controller;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ato_cluster TO ato_controller;
-- Runtime drain may change these fields. Policy, cluster ID and version are
-- writable only by the migrator.
GRANT UPDATE (draining, maintenance_changed_at) ON ato_cluster.meta TO ato_controller;
-- Admission locks node rows, and managed repository registration writes binding.
GRANT UPDATE (heartbeat, binding) ON ato_cluster.nodes TO ato_controller;
GRANT INSERT, UPDATE ON ato_cluster.tasks, ato_cluster.commands,
    ato_cluster.workflows, ato_cluster.workflow_commands, ato_cluster.runtime_instances,
    ato_cluster.lifecycle_stream, ato_cluster.board_observation,
    ato_cluster.notification_routes, ato_cluster.notification_outbox TO ato_controller;
GRANT INSERT ON ato_cluster.requests, ato_cluster.task_inputs,
    ato_cluster.workflow_tasks, ato_cluster.lifecycle_dag TO ato_controller;
GRANT INSERT, DELETE ON ato_cluster.workflow_slots, ato_cluster.lifecycle_node_event TO ato_controller;
GRANT INSERT, UPDATE, DELETE ON ato_cluster.lifecycle_ingress TO ato_controller;

-- Successor authority (schema 9). The execution outbox stays on the node.
GRANT SELECT, INSERT ON ato_cluster.budget_group, ato_cluster.budget_member,
    ato_cluster.budget_dimension, ato_cluster.budget_preparation,
    ato_cluster.budget_action, ato_cluster.budget_event, ato_cluster.budget_issue,
    ato_cluster.budget_grant, ato_cluster.budget_repair, ato_cluster.budget_receipt,
    ato_cluster.budget_contract, ato_cluster.budget_recheck TO ato_controller;
GRANT UPDATE (head_key, ledger_version, source_cursor, snapshot) ON ato_cluster.budget_group TO ato_controller;
GRANT UPDATE (cap, consumed, reserved, version, last_event) ON ato_cluster.budget_dimension TO ato_controller;
GRANT UPDATE (action_doc, phase, version, outcome_ref, result_sha) ON ato_cluster.budget_action TO ato_controller;
GRANT UPDATE (state, version, outcome_ref, delta, settled_series) ON ato_cluster.budget_event TO ato_controller;
GRANT UPDATE (detail) ON ato_cluster.budget_issue TO ato_controller;
GRANT UPDATE (applied_event) ON ato_cluster.budget_grant TO ato_controller;
GRANT UPDATE (claimed_by) ON ato_cluster.budget_repair TO ato_controller;
-- End successor authority.

-- Node startup, heartbeat, task/command fencing and settlement, input
-- publication, parent fencing/command reads, board observations, and lifecycle stream verification.
GRANT SELECT (singleton, version, cluster_id, policy_sha256, policy, draining)
    ON ato_cluster.meta TO ato_node;
GRANT SELECT (node_id, capacity, repositories, binding, instance_id, heartbeat, capabilities)
    ON ato_cluster.nodes TO ato_node;
GRANT UPDATE (binding, instance_id, heartbeat, capabilities) ON ato_cluster.nodes TO ato_node;
GRANT SELECT ON ato_cluster.tasks, ato_cluster.commands, ato_cluster.task_inputs,
    ato_cluster.workflows, ato_cluster.workflow_tasks, ato_cluster.workflow_slots,
    ato_cluster.workflow_commands, ato_cluster.lifecycle_stream,
    ato_cluster.board_observation TO ato_node;
GRANT INSERT, UPDATE ON ato_cluster.board_observation TO ato_node;
GRANT USAGE ON SEQUENCE ato_cluster.board_revision TO ato_node;
GRANT UPDATE (state, result) ON ato_cluster.commands TO ato_node;
GRANT UPDATE (desired, status, error, snapshot, observed_at, reserved, input_publish_run, updated_at)
    ON ato_cluster.tasks TO ato_node;
-- PostgreSQL requires UPDATE on at least one column for SELECT ... FOR UPDATE.
-- Node parent fences lock the workflow row; only the controller changes parent state.
GRANT UPDATE (updated_at) ON ato_cluster.workflows TO ato_node;

-- All collab_* tables live here. This schema is optional and reserved for
-- the migrator and controller. The node has neither schema nor object grants.
DO $grants$
BEGIN
    IF to_regnamespace('ato_collaboration') IS NOT NULL THEN
        REVOKE ALL ON SCHEMA ato_collaboration FROM PUBLIC, ato_controller, ato_node;
        REVOKE ALL ON ALL TABLES IN SCHEMA ato_collaboration FROM PUBLIC, ato_controller, ato_node;
        REVOKE ALL ON ALL SEQUENCES IN SCHEMA ato_collaboration FROM PUBLIC, ato_controller, ato_node;
        GRANT USAGE ON SCHEMA ato_collaboration TO ato_controller;
        GRANT SELECT ON ALL TABLES IN SCHEMA ato_collaboration TO ato_controller;
        GRANT UPDATE (position) ON ato_collaboration.collab_meta TO ato_controller;
        GRANT INSERT ON ato_collaboration.collab_workspaces, ato_collaboration.collab_projects,
            ato_collaboration.collab_events, ato_collaboration.collab_requests,
            ato_collaboration.collab_team_resources, ato_collaboration.collab_trigger_versions,
            ato_collaboration.collab_workbench TO ato_controller;
        GRANT UPDATE (receipt) ON ato_collaboration.collab_requests TO ato_controller;
        GRANT INSERT, DELETE ON ato_collaboration.collab_resource_pending TO ato_controller;
        GRANT INSERT, UPDATE ON ato_collaboration.collab_principals, ato_collaboration.collab_identities,
            ato_collaboration.collab_members, ato_collaboration.collab_issues, ato_collaboration.collab_issue_shares,
            ato_collaboration.collab_task_links, ato_collaboration.collab_dispatch, ato_collaboration.collab_resources,
            ato_collaboration.collab_issue_workflow,
            ato_collaboration.collab_trigger_deliveries, ato_collaboration.collab_vcs_intents TO ato_controller;
    END IF;
END;
$grants$;
\endif

COMMIT;
