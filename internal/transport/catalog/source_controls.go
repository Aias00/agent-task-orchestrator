package catalog

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

// SourceControl is the allowlist for forwarding ordinary task writes and
// submission previews to a configured task authority.
func SourceControl(op ports.Operation) bool {
	switch op {
	case ports.OpSubmit, ports.OpValidate, ports.OpAnswer, ports.OpAccept, ports.OpResume,
		ports.OpStop, ports.OpRecover, ports.OpResolve, ports.OpInputAdd, ports.OpReceiptAck:
		return true
	}
	return false
}

// SourceControlNeedsSelector identifies controls that require a destination
// when the caller has enrolled multiple authorities.
func SourceControlNeedsSelector(op ports.Operation) bool {
	switch op {
	case ports.OpAnswer, ports.OpAccept, ports.OpResume, ports.OpStop, ports.OpRecover, ports.OpResolve:
		return true
	}
	return false
}

func SourceControlRoute(op ports.Operation) (Route, bool) {
	if SourceControl(op) {
		for _, route := range LocalRoutes {
			if route.Operation == op && route.Method == "POST" {
				return route, true
			}
		}
	}
	if op == ports.OpNodes {
		for _, route := range ClusterRoutes {
			if route.Operation == op {
				return route, true
			}
		}
	}
	return Route{}, false
}
