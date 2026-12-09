package presentation

import (
	"maps"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type RunCompareProjection struct {
	TaskID   ports.TaskID                    `json:"task_id"`
	Left     RunCompareSideProjection        `json:"left"`
	Right    RunCompareSideProjection        `json:"right"`
	Criteria []RunCompareCriterionProjection `json:"criteria"`
	Changes  RunCompareChanges               `json:"changes"`
	Metrics  RunCompareMetrics               `json:"metrics"`
}

type RunCompareSideProjection struct {
	RunID         ports.RunID                 `json:"run_id"`
	Kind          ports.RunKind               `json:"kind"`
	State         string                      `json:"state"`
	InputRevision *ports.Revision             `json:"input_revision"`
	InputSHA256   *ports.SHA256               `json:"input_sha256"`
	ProductID     *ports.ProductID            `json:"product_id"`
	Commit        *ports.GitOID               `json:"commit"`
	ChecksPassed  *bool                       `json:"checks_passed"`
	ChecksFailure *ports.ErrorCode            `json:"checks_failure"`
	ChecksEventID *ports.EventID              `json:"checks_event_id"`
	Checks        []RunCompareCheckProjection `json:"checks"`
}

type RunCompareCheckProjection struct {
	CriterionID string         `json:"criterion_id"`
	State       string         `json:"state"`
	Receipt     map[string]any `json:"receipt"`
}

type RunCompareCriterionProjection struct {
	CriterionID  string         `json:"criterion_id"`
	LeftState    *string        `json:"left_state"`
	RightState   *string        `json:"right_state"`
	Change       string         `json:"change,omitempty"`
	LeftReceipt  map[string]any `json:"left_receipt"`
	RightReceipt map[string]any `json:"right_receipt"`
}

type RunCompareChanges struct {
	InputRevision string `json:"input_revision"`
	InputSHA256   string `json:"input_sha256"`
	ProductID     string `json:"product_id"`
	Commit        string `json:"commit"`
	ChecksPassed  string `json:"checks_passed"`
}

type RunCompareMetric[T int64 | float64] struct {
	Left          ports.RunMeasurement[T] `json:"left"`
	Right         ports.RunMeasurement[T] `json:"right"`
	Delta         *T                      `json:"delta"`
	Comparability string                  `json:"comparability"`
}

type RunCompareMetrics struct {
	DurationSeconds RunCompareMetric[float64] `json:"duration_seconds"`
	InputTokens     RunCompareMetric[int64]   `json:"input_tokens"`
	OutputTokens    RunCompareMetric[int64]   `json:"output_tokens"`
	TotalTokens     RunCompareMetric[int64]   `json:"total_tokens"`
	CostUSD         RunCompareMetric[float64] `json:"cost_usd"`
}

func ProjectRunCompare(view ports.RunCompareView) RunCompareProjection {
	left, right := view.Left, view.Right
	return RunCompareProjection{
		TaskID: view.TaskID, Left: projectRunCompareSide(left), Right: projectRunCompareSide(right),
		Criteria: compareCriteria(left, right),
		Changes: RunCompareChanges{
			InputRevision: compareRunValue(left.InputRevision, right.InputRevision),
			InputSHA256:   compareRunValue(left.InputSHA256, right.InputSHA256),
			ProductID:     compareRunValue(left.ProductID, right.ProductID),
			Commit:        compareRunValue(left.Commit, right.Commit),
			ChecksPassed:  compareRunValue(left.ChecksPassed, right.ChecksPassed),
		},
		Metrics: RunCompareMetrics{
			DurationSeconds: compareRunMetric(left.DurationSeconds, right.DurationSeconds),
			InputTokens:     compareRunMetric(left.InputTokens, right.InputTokens),
			OutputTokens:    compareRunMetric(left.OutputTokens, right.OutputTokens),
			TotalTokens:     compareRunMetric(left.TotalTokens, right.TotalTokens),
			CostUSD:         compareRunMetric(left.CostUSD, right.CostUSD),
		},
	}
}

func projectRunCompareSide(side ports.RunCompareSide) RunCompareSideProjection {
	checks := make([]RunCompareCheckProjection, 0, len(side.Checks))
	for _, check := range side.Checks {
		checks = append(checks, RunCompareCheckProjection{
			CriterionID: check.CriterionID, State: check.State, Receipt: proofRef(&check.Receipt),
		})
	}
	return RunCompareSideProjection{
		RunID: side.RunID, Kind: side.Kind, State: side.State,
		InputRevision: side.InputRevision, InputSHA256: side.InputSHA256,
		ProductID: side.ProductID, Commit: side.Commit,
		ChecksPassed: side.ChecksPassed, ChecksFailure: side.ChecksFailure, ChecksEventID: side.ChecksEventID, Checks: checks,
	}
}

func compareRunValue[T comparable](left, right *T) string {
	switch {
	case left == nil || right == nil:
		return "unknown"
	case *left == *right:
		return "unchanged"
	default:
		return "changed"
	}
}

func compareRunMetric[T int64 | float64](left, right ports.RunMeasurement[T]) RunCompareMetric[T] {
	out := RunCompareMetric[T]{Left: left, Right: right, Comparability: "unknown"}
	if left.Value == nil || right.Value == nil || left.Scope == "" || right.Scope == "" || left.Basis == "" || right.Basis == "" {
		return out
	}
	if left.Scope != right.Scope || left.Basis != right.Basis {
		out.Comparability = "mismatched_scope"
		return out
	}
	if left.Partial || right.Partial {
		return out
	}
	out.Delta = new(*right.Value - *left.Value)
	out.Comparability = "comparable"
	return out
}

func compareCriteria(left, right ports.RunCompareSide) []RunCompareCriterionProjection {
	byID := make(map[string]RunCompareCriterionProjection, len(left.Criteria)+len(right.Criteria))
	for _, criterion := range left.Criteria {
		byID[criterion.CriterionID] = RunCompareCriterionProjection{
			CriterionID: criterion.CriterionID, LeftState: new(criterion.State), LeftReceipt: proofRef(criterion.Receipt),
		}
	}
	for _, criterion := range right.Criteria {
		row := byID[criterion.CriterionID]
		row.CriterionID, row.RightState, row.RightReceipt = criterion.CriterionID, new(criterion.State), proofRef(criterion.Receipt)
		byID[criterion.CriterionID] = row
	}
	out := make([]RunCompareCriterionProjection, 0, len(byID))
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		row := byID[id]
		switch {
		case row.LeftState == nil && left.CriteriaKnown:
			row.Change = "added"
		case row.RightState == nil && right.CriteriaKnown:
			row.Change = "removed"
		case row.LeftState == nil:
			row.LeftState = new("unknown")
		case row.RightState == nil:
			row.RightState = new("unknown")
		default:
			row.Change = compareCriterionStates(*row.LeftState, *row.RightState)
		}
		out = append(out, row)
	}
	return out
}

func compareCriterionStates(left, right string) string {
	if left == right {
		return "unchanged"
	}
	l, r := criterionStateRank(left), criterionStateRank(right)
	switch {
	case l == 0 || r == 0:
		return ""
	case l < r:
		return "improved"
	default:
		return "regressed"
	}
}

func criterionStateRank(state string) int {
	switch state {
	case "failed":
		return 1
	case "pending":
		return 2
	case "passed":
		return 3
	default:
		return 0
	}
}
