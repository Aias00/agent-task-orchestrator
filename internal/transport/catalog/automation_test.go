package catalog

import (
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestHistoricalVCSReceiptRoute(t *testing.T) {
	meta, ok := Metadata(OpVCSReconcile)
	if !ok || meta.Mutation || meta.Scope != ports.ScopeRead {
		t.Fatalf("vcs_reconcile metadata = %+v, want read-only", meta)
	}
	want := []Route{{"GET", "/api/v1/vcs/{receipt_id}", OpVCSReconcile}}
	for _, authority := range []ports.Authority{ports.LocalAuthority, ports.ClusterAuthority} {
		for _, automation := range []bool{false, true} {
			ops := ServerOperations(authority, automation)
			if got := ops[OpVCSReconcile]; got != meta {
				t.Errorf("ServerOperations(%s, %t) vcs_reconcile = %+v, want %+v", authority, automation, got, meta)
			}
			var routes []Route
			for _, route := range RoutesFor(ops) {
				if route.Operation == OpVCSReconcile {
					routes = append(routes, route)
				}
			}
			if !slices.Equal(routes, want) {
				t.Errorf("ServerOperations(%s, %t) routes = %v, want %v", authority, automation, routes, want)
			}
		}
	}
}
