package task

import (
	"encoding/json"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func PublicExecutionResult(view ports.StatusView) *ports.ExecutionResult {
	run := view.Run
	if !view.Execution.Current || run == nil || run.State != ports.RunSettled || run.Binding.Task.ID != view.Task.Task.ID || !reflect.DeepEqual(run.Binding.Task.Node, view.Task.Task.Node) {
		return nil
	}
	var stage struct {
		Turn   ports.Attempt          `json:"turn"`
		RunID  ports.RunID            `json:"run_id"`
		Result *ports.ExecutionResult `json:"execution_result"`
	}
	if json.Unmarshal(run.Stage, &stage) != nil || stage.Result == nil || stage.RunID != run.Binding.RunID {
		return nil
	}
	r := *stage.Result
	if r.TaskID != view.Task.Task.ID || r.RunID != run.Binding.RunID || r.Attempt < 1 || r.Attempt != stage.Turn || r.ProductID == "" {
		return nil
	}
	// Legacy rows may lack an attempt, but a known binding overrides the stage.
	if run.Binding.Attempt != 0 && run.Binding.Attempt != r.Attempt {
		return nil
	}
	if (r.Generation == nil) != (view.Task.Task.Generation == nil) || r.Generation != nil && *r.Generation != *view.Task.Task.Generation {
		return nil
	}
	if node := view.Task.Task.Node; node != nil {
		if r.NodeInstance != node.Instance {
			return nil
		}
	} else if r.NodeInstance != "" {
		return nil
	}
	product := resultObject(resultObject(view.Document)["product"])
	if resultString(product["product_id"]) != string(r.ProductID) {
		return nil
	}
	if raw := product["run_id"]; len(raw) > 0 && resultString(raw) != string(r.RunID) {
		return nil
	}
	// Rebuild each optional field. Never forward arbitrary retained JSON.
	r.Summary = ResultText(r.Summary)
	files := r.Files
	r.Files = nil
	for _, file := range files {
		if len(r.Files) < 100 && ResultPath(file) {
			r.Files = append(r.Files, file)
		} else {
			r.Omitted++
		}
	}
	if len(r.Base) > 128 || ResultText(string(r.Base)) == "" {
		r.Base = ""
		r.Files = nil
		r.FilesKnown = false
	}
	r.ChecksOmitted += max(0, len(r.Checks)-100)
	r.RisksOmitted += max(0, len(r.Risks)-20)
	checks := r.Checks
	r.Checks = nil
	for _, state := range checks[:min(len(checks), 100)] {
		switch state {
		case "passed", "failed", "skipped", "error", "invalidated":
			r.Checks = append(r.Checks, state)
		}
	}
	risks := r.Risks
	r.Risks = nil
	for _, risk := range risks[:min(len(risks), 20)] {
		if text := ResultText(risk); text != "" {
			r.Risks = append(r.Risks, text)
		}
	}
	return &r
}

func resultObject(raw json.RawMessage) map[string]json.RawMessage {
	var out map[string]json.RawMessage
	_ = json.Unmarshal(raw, &out)
	return out
}
func resultString(raw json.RawMessage) string {
	var out string
	_ = json.Unmarshal(raw, &out)
	return out
}

// WithExecutionResult bounds optional display data without changing existing stage
// fields. Leave the stage untouched if it cannot accommodate the result.
func WithExecutionResult(raw ports.JSONDocument, result ports.ExecutionResult) ports.JSONDocument {
	var stage map[string]json.RawMessage
	if json.Unmarshal(raw, &stage) != nil || stage == nil {
		return raw
	}
	for {
		encoded, err := json.Marshal(result)
		if err != nil {
			return raw
		}
		if len(encoded) <= 24<<10 {
			stage["execution_result"] = encoded
			updated, err := json.Marshal(stage)
			if err == nil && len(updated) <= 64<<10 {
				return updated
			}
			return raw
		}
		switch {
		case len(result.Risks) > 0:
			result.Risks = result.Risks[:len(result.Risks)-1]
			result.RisksOmitted++
		case len(result.Files) > 0:
			result.Files = result.Files[:len(result.Files)-1]
			result.Omitted++
		case len(result.Checks) > 0:
			result.Checks = result.Checks[:len(result.Checks)-1]
			result.ChecksOmitted++
		default:
			return raw
		}
	}
}
