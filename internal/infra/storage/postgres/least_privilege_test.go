package postgres

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestLeastPrivilegeRolesCoversSchemaV7AndCollaboration(t *testing.T) {
	aclBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "examples", "deploy", "postgres", "least-privilege-roles.sql"))
	if err != nil {
		t.Fatal(err)
	}
	acl := string(aclBytes)
	compact := strings.Join(strings.Fields(acl), " ")

	// Trigger function must be SECURITY DEFINER with pinned search_path, owned by ato_migrator.
	if !strings.Contains(executionBoardDDL, "SECURITY DEFINER SET search_path = pg_catalog") {
		t.Fatal("execution_board.sql record_board_phase() must use SECURITY DEFINER SET search_path = pg_catalog")
	}
	for _, want := range []string{
		"REVOKE ALL ON FUNCTION ato_cluster.record_board_phase() FROM PUBLIC, ato_controller, ato_node;",
		"ALTER FUNCTION ato_cluster.record_board_phase() OWNER TO ato_migrator;",
		"ALTER FUNCTION ato_cluster.record_board_phase() SECURITY DEFINER SET search_path = pg_catalog;",
		"ato_cluster.board_observation",
		"ato_cluster.notification_routes",
		"ato_cluster.notification_outbox",
		"GRANT INSERT, UPDATE ON ato_cluster.board_observation TO ato_node;",
		"GRANT USAGE ON SEQUENCE ato_cluster.board_revision TO ato_node;",
		"GRANT UPDATE (heartbeat, binding) ON ato_cluster.nodes TO ato_controller;",
		"GRANT SELECT (node_id, capacity, repositories, binding, instance_id, heartbeat, capabilities) ON ato_cluster.nodes TO ato_node;",
		"GRANT UPDATE (receipt) ON ato_collaboration.collab_requests TO ato_controller;",
		"GRANT INSERT, DELETE ON ato_collaboration.collab_resource_pending TO ato_controller;",
	} {
		if !strings.Contains(compact, want) {
			t.Fatalf("least-privilege-roles.sql missing required clause: %s", want)
		}
	}

	// Verify ato_node SELECT includes workflow_tasks and board_observation, and has no direct write to board_authority_phase.
	nodeSelect := regexp.MustCompile(`GRANT SELECT ON ([^;]+) TO ato_node;`).FindStringSubmatch(compact)
	if len(nodeSelect) < 2 || !strings.Contains(nodeSelect[1], "ato_cluster.workflow_tasks") || !strings.Contains(nodeSelect[1], "ato_cluster.board_observation") {
		t.Fatalf("ato_node SELECT missing workflow_tasks or board_observation: %v", nodeSelect)
	}
	ctrlWrite := regexp.MustCompile(`GRANT INSERT, UPDATE ON ([^;]+) TO ato_controller;`).FindStringSubmatch(compact)
	if len(ctrlWrite) < 2 ||
		!strings.Contains(ctrlWrite[1], "ato_cluster.board_observation") ||
		!strings.Contains(ctrlWrite[1], "ato_cluster.notification_routes") ||
		!strings.Contains(ctrlWrite[1], "ato_cluster.notification_outbox") {
		t.Fatalf("ato_controller INSERT, UPDATE missing v6/v7 tables: %v", ctrlWrite)
	}
	if regexp.MustCompile(`GRANT[^;]*(INSERT|UPDATE|DELETE)[^;]*board_authority_phase[^;]*TO ato_node`).MatchString(compact) {
		t.Fatal("ato_node must not receive direct write grants on board_authority_phase")
	}

	// Verify every ato_cluster and ato_collaboration table created by SQL DDLs is explicitly accounted for.
	tableRe := regexp.MustCompile(`CREATE TABLE (?:IF NOT EXISTS )?([a-z0-9_.]+)`)
	pgSQL, err := filepath.Glob("*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range pgSQL {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range tableRe.FindAllStringSubmatch(string(raw), -1) {
			name := m[1]
			if name == "ato_cluster.board_authority_phase" {
				// Written only by SECURITY DEFINER trigger record_board_phase(); read via GRANT SELECT ON ALL TABLES.
				continue
			}
			if !strings.Contains(compact, name) {
				t.Fatalf("table %s from %s not mentioned in least-privilege-roles.sql", name, f)
			}
		}
	}
	collabSQL, err := filepath.Glob(filepath.Join("..", "projectsql", "*.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range collabSQL {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range tableRe.FindAllStringSubmatch(string(raw), -1) {
			name := "ato_collaboration." + m[1]
			if !strings.Contains(compact, name) {
				t.Fatalf("collaboration table %s from %s not mentioned in least-privilege-roles.sql", name, f)
			}
		}
	}
}
