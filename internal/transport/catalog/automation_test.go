package catalog

import (
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestRetiredAutomationOperationsStayUnmounted(t *testing.T) {
	retired := []ports.Operation{OpTriggerPut, OpTriggerFire, OpVCSCreate, OpVCSBind, OpVCSRefresh}
	reconcile, ok := Metadata(OpVCSReconcile)
	if !ok || reconcile != HistoricalOperations[OpVCSReconcile] || reconcile.Mutation || reconcile.Scope != ports.ScopeRead {
		t.Fatalf("vcs_reconcile metadata = %+v", reconcile)
	}
	for _, automation := range []bool{false, true} {
		ops := Operations(automation)
		if meta, ok := ops[OpVCSReconcile]; !ok || meta != reconcile {
			t.Fatalf("Operations(%v)[vcs_reconcile] = %+v", automation, meta)
		}
		for _, op := range retired {
			if _, ok := ops[op]; ok {
				t.Fatalf("Operations(%v) exposed retired %s", automation, op)
			}
			if _, ok := Metadata(op); ok {
				t.Fatalf("Metadata(%s) still resolves a retired operation", op)
			}
		}
		for _, authority := range []ports.Authority{ports.LocalAuthority, ports.ClusterAuthority} {
			server := ServerOperations(authority, automation)
			if _, ok := server[ports.OpProjectResourceContent]; ok {
				t.Fatalf("ServerOperations(%s, %v) exposed retired preview content", authority, automation)
			}
			var routes []Route
			for _, route := range RoutesFor(server) {
				if route.Operation == OpVCSReconcile || slices.Contains(retired, route.Operation) {
					routes = append(routes, route)
				}
			}
			want := []Route{{"GET", "/api/v1/vcs/{receipt_id}", OpVCSReconcile}}
			if !slices.Equal(routes, want) {
				t.Fatalf("ServerOperations(%s, %v) routes = %v, want %v", authority, automation, routes, want)
			}
		}
	}
}
