package notice

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ProgressObservation is the checkpoint evidence shared by observer sampling
// and the execution ledger's send fence.
type ProgressObservation struct {
	Stage      string                   `json:"stage,omitempty"`
	Attempt    int                      `json:"attempt,omitempty"`
	Generation *ports.Generation        `json:"generation,omitempty"`
	Owner      ports.ProcessDisposition `json:"owner_disposition,omitempty"`
	Checks     *ports.CheckProgress     `json:"check_progress,omitempty"`
}

// Milestone returns the current summary, its fact digest, and the former
// summary digest used by existing normal-mode notices.
func (d ProgressObservation) Milestone(id ports.TaskID, run ports.RunID, defaultMode bool) (string, ports.SHA256, ports.SHA256) {
	if d.Owner != ports.ProcessLive {
		return "", "", ""
	}
	switch d.Stage {
	case "implement", "verify", "review", "review_rework", "verification_repair", "host_finalization":
	default:
		return "", "", ""
	}
	if d.Stage == "verify" && d.Checks == nil {
		return "", "", ""
	}
	var check *ports.CheckExecution
	if d.Checks != nil {
		check = d.Checks.LastSettled
	}
	if check != nil && (check.Result == nil || check.Run != "" && check.Run != run || check.Task != "" && check.Task != id) {
		check = nil
	}
	if defaultMode && (d.Stage == "verify" || d.Stage == "review") {
		if check == nil || d.Checks.Current != nil || d.Attempt <= 0 || check.Attempt != ports.Attempt(d.Attempt) ||
			check.Task != id || check.Run != run || !ports.Equal(check.Generation, d.Generation) || check.Result.Event <= 0 ||
			d.Stage == "review" && !check.Result.Passed {
			return "", "", ""
		}
	}

	body := fmt.Sprintf("ATO 任务 %s，运行 %s，阶段 %s。", id, run, d.Stage)
	legacy := body
	if d.Attempt > 0 {
		legacy += fmt.Sprintf("当前第 %d 轮。", d.Attempt)
	}
	if !defaultMode {
		body = legacy
	}
	var result string
	var failed []string
	var product *ports.ProductID
	var failure *ports.ErrorCode
	if check != nil {
		result = "failed"
		if check.Result.Passed {
			result = "passed"
		}
		product, failure = check.Product, check.Result.Failure
		failed = slices.Clone(check.Result.Failed)
		slices.Sort(failed)
		failed = slices.Compact(failed)
		receipt := fmt.Sprintf("第 %d 轮宿主检查 %s，事件 %d。", check.Attempt, result, check.Result.Event)
		body += receipt
		legacy += receipt
	}
	if defaultMode && d.Stage == "review" {
		body += "独立审阅结论待定。"
	}
	return body, progressDigest(d.Stage, result, product, failure, failed), progressDigest(legacy)
}

func progressDigest(values ...any) ports.SHA256 {
	raw, _ := json.Marshal(values)
	return contract.SHA256(raw)
}
