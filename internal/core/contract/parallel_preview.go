package contract

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

func parallelPlanPreview(parent ports.ParentDefinition, comparisons []ChildComparison) (object, error) {
	plan, err := AnalyzeParallelPlan(parent.Children)
	if err != nil {
		return nil, err
	}

	// Use the strongest status of each independent pair even when the path
	// samples have been truncated. Keep the witnesses in scope_comparisons.
	var conflicts, unknown int
	for _, pair := range comparisons {
		switch pair.Status {
		case "potential_write_overlap":
			conflicts++
		case "scope_unknown":
			unknown++
		}
	}
	diagnostics := []object{}
	if plan.Width == 1 && plan.CriticalPath > 1 {
		diagnostics = append(diagnostics, object{"code": "serial_bottleneck",
			"hint": "Review the dependency chain for work that can proceed independently."})
	}
	if conflicts > 0 {
		diagnostics = append(diagnostics, object{"code": "potential_write_overlap", "pairs": conflicts,
			"source": "scope_comparisons", "hint": "Review shared writes and consider splitting ownership across independent children."})
	}
	if unknown > 0 {
		diagnostics = append(diagnostics, object{"code": "scope_unknown", "pairs": unknown,
			"source": "scope_comparisons", "hint": "Declare expected_write_paths to assess independent writes."})
	}
	return object{
		"mode": ports.ParentParallelAuto, "hard_limit": parent.MaxParallel,
		"width": plan.Width, "recommended": plan.Recommended,
		"initial_ready": plan.InitialReady, "critical_path": plan.CriticalPath,
		"assumptions": "Equal-duration children with no resource contention. " +
			"The recommendation uses the fewest slots achieving the shortest simulated schedule within the hard limit.",
		"constraints": "Width is the largest set of independent children under depends_on. Critical path counts children on the longest dependency chain. " +
			"Both exclude final acceptance. Actual concurrency depends on readiness and available local or site capacity. Scope hints are advisory.",
		"diagnostics": diagnostics,
	}, nil
}
