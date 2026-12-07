package postgres

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/jackc/pgx/v5"
)

func TestBoardMigrationInstallsWorkflowCommandIndex(t *testing.T) {
	const current = ports.PGSchemaVersion
	type testCase struct {
		name          string
		version       int
		indexed       bool
		draining      bool
		busy          bool
		quiescenceErr error
		wantBusy      bool
		want          []string
	}
	cases := []testCase{
		{name: "busy legacy upgrade", version: 4, busy: true, wantBusy: true, want: []string{"parent", "quiescence"}},
		{name: "legacy upgrade", version: 4, want: []string{"parent", "quiescence", "inputs", "runtime", "board", "notifications", "version"}},
		{name: "already indexed", version: current, indexed: true, busy: true, want: []string{"index"}},
		{name: "repair without drain", version: current, wantBusy: true, want: []string{"index", "draining"}},
		{name: "repair with active work", version: current, draining: true, busy: true, wantBusy: true, want: []string{"index", "draining", "quiescence"}},
		{name: "repair when quiescence cannot be verified", version: current, draining: true, quiescenceErr: errors.New("quiescence query failed"),
			wantBusy: true, want: []string{"index", "draining", "quiescence"}},
		{name: "drained quiescent repair", version: current, draining: true, want: []string{"index", "draining", "quiescence", "parent"}},
	}
	for _, version := range []int{5, 6, 7} {
		cases = append(cases,
			testCase{name: fmt.Sprintf("v%d upgrade without drain", version), version: version,
				wantBusy: true, want: []string{"draining"}},
			testCase{name: fmt.Sprintf("v%d upgrade with active work", version), version: version, draining: true, busy: true,
				wantBusy: true, want: []string{"draining", "quiescence"}},
			testCase{name: fmt.Sprintf("v%d drained quiescent upgrade", version), version: version, draining: true,
				want: []string{"draining", "quiescence", "parent", "board", "notifications", "version"}},
		)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var steps []string
			tx := boardTestTx{
				query: func(query string, args ...any) pgx.Row {
					var value bool
					switch {
					case query == "SELECT to_regclass('ato_cluster.workflow_commands_workflow_seq') IS NOT NULL":
						steps, value = append(steps, "index"), tc.indexed
					case query == "SELECT draining FROM ato_cluster.meta WHERE singleton":
						steps, value = append(steps, "draining"), tc.draining
					case strings.HasPrefix(query, "SELECT EXISTS("):
						steps, value = append(steps, "quiescence"), tc.busy
						if len(args) != 1 || args[0] != false ||
							!strings.Contains(query, "workflow_commands WHERE state IN ('pending','executing','unknown')") {
							t.Fatalf("wrong quiescence fence: %s %v", query, args)
						}
						if tc.quiescenceErr != nil {
							return boardTestRow(func(...any) error { return tc.quiescenceErr })
						}
					default:
						t.Fatalf("unexpected query: %s", query)
					}
					return boardTestRow(func(dst ...any) error {
						*dst[0].(*bool) = value
						return nil
					})
				},
				exec: func(query string, args ...any) {
					switch query {
					case parentDDL:
						steps = append(steps, "parent")
						if !strings.Contains(query, "CREATE INDEX IF NOT EXISTS workflow_commands_workflow_seq ON ato_cluster.workflow_commands(workflow_id, seq)") {
							t.Fatal("workflow command sequence index is missing")
						}
					case inputsDDL:
						steps = append(steps, "inputs")
					case runtimeDDL:
						steps = append(steps, "runtime")
					case executionBoardDDL:
						steps = append(steps, "board")
					case record.PostgresNotificationSQL(record.BoardNotificationDDL):
						steps = append(steps, "notifications")
					case "UPDATE ato_cluster.meta SET version=$1 WHERE singleton":
						steps = append(steps, "version")
						if len(args) != 1 || args[0] != current {
							t.Fatalf("wrong migration version: %v", args)
						}
						return
					default:
						t.Fatalf("unexpected execution: %s", query)
					}
					if len(args) != 1 || args[0] != pgx.QueryExecModeSimpleProtocol {
						t.Fatalf("migration DDL should use the simple protocol: %v", args)
					}
				},
			}
			err := migrateSchema(t.Context(), tx, tc.version)
			if !slices.Equal(steps, tc.want) || (tc.wantBusy && !record.Is(err, ports.ErrBusy)) || (!tc.wantBusy && err != nil) {
				t.Fatalf("wrong migration decision: steps=%v, want %v, err=%v", steps, tc.want, err)
			}
		})
	}
}
