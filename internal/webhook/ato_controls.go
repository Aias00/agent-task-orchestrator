package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

type TaskStatus struct {
	TaskID  string          `json:"task_id"`
	Repo    string          `json:"repo"`
	Parent  string          `json:"parent_task_id"`
	State   string          `json:"status"`
	Reason  ports.ErrorCode `json:"reason"`
	Summary string          `json:"final_summary"`
	Product struct {
		ID ports.ProductID `json:"product_id"`
	} `json:"product"`
	Checks []struct {
		State string `json:"state"`
	} `json:"checks"`
	Execution struct {
		StopRequested bool `json:"stop_requested"`
	} `json:"execution"`
}

func (t TaskStatus) AcceptsInput() bool {
	if t.Execution.StopRequested {
		return false
	}
	switch t.Reason {
	case ports.ErrClusterUnavailable, ports.ErrNodeUnavailable, ports.ErrExecutionUnknown, ports.ErrBindingChanged:
		return false
	}
	switch t.State {
	case "queued", "running", "blocked", "waiting_input", "awaiting_acceptance":
		return true
	}
	return false
}

func (s submitter) taskStatus(ctx context.Context, id, repo string) (TaskStatus, bool) {
	return s.taskStatusWithResult(ctx, id, repo, "")
}

func (s submitter) taskStatusWithResult(ctx context.Context, id, repo, key string) (TaskStatus, bool) {
	var t TaskStatus
	var query string
	if key != "" {
		if !contract.ValidFeishuResultKey(key) {
			return TaskStatus{}, false
		}
		query = "?result_key=" + key
	}
	res, ok := s.taskRequest(ctx, http.MethodGet, id, query, "", nil, 512<<10)
	if !ok || !res.OK || !DecodeObject(res.Data, &t) || t.TaskID != id || t.Repo != repo {
		return TaskStatus{}, false
	}
	// Echo only known ATO status labels. The API can carry extensive evidence
	// and worker-supplied strings, none of which belong in the chat response.
	switch t.State {
	case "queued", "pending", "running", "blocked", "waiting_input", "awaiting_acceptance",
		"completed", "passed", "failed", "stopped", "stopping", "stop_requested", "cancelled", "unknown",
		"dispatch_unknown", "reconciling", "reserved", "launching", "retry_pending", "invalidated":
		return t, true
	}
	return TaskStatus{}, false
}

func (s submitter) appendInput(ctx context.Context, c control) controlResult {
	body, _ := json.Marshal(map[string]string{"text": c.material})
	res, ok := s.taskRequest(ctx, http.MethodPost, c.taskID, "/inputs", c.key, body, maxReceiptBytes)
	if ok && res.OK {
		// The REST gateway encodes ports.InputRecord directly.
		var stored struct {
			TaskID   string
			Revision ports.Revision
		}
		if DecodeObject(res.Data, &stored) && stored.TaskID == c.taskID && stored.Revision > 0 {
			text := fmt.Sprintf("任务 %s 已保存补充材料，修订 %d。执行端是否收到尚未确认。", c.taskID, stored.Revision)
			return controlResult{"done", "input_stored", text}
		}
	}
	if ok && res.Error != nil {
		switch res.Error.Code {
		case ports.ErrInputTaskCompleted, ports.ErrStopped:
			return controlResult{rejected, "input_closed", "任务已结束或停止，未保存补充材料。"}
		case ports.ErrNotFound, ports.ErrForbidden, ports.ErrAuthRequired, ports.ErrInvalidRepo, ports.ErrBindingChanged:
			return controlResult{rejected, "task_unavailable", "当前无法向此任务补充材料。"}
		case ports.ErrInputLimit:
			return controlResult{rejected, "input_limit", "任务已达补充材料上限。"}
		case ports.ErrUsage, ports.ErrInvalidEvidence, ports.ErrBodyTooLarge:
			return controlResult{rejected, "input_rejected", "ATO 拒绝了这次补充材料。"}
		}
	}
	return controlResult{uncertain, "input_unconfirmed", inputUncertain}
}

func (s submitter) taskRequest(ctx context.Context, method, id, resource, key string, body []byte, limit int64) (envelope.Result, bool) {
	var result envelope.Result
	if !contract.ValidID(id, "task") {
		return result, false
	}
	req, err := s.request(ctx, method, "/"+id+resource, key, body)
	if err != nil {
		return result, false
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return result, false
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return result, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(raw)) > limit || !DecodeObject(raw, &result) || result.SchemaVersion != ports.EnvelopeVersion {
		return result, false
	}
	status := envelope.HTTPStatus(result)
	if result.OK && method == http.MethodPost && resource == "/cleanup" {
		status = http.StatusAccepted
	}
	return result, (result.OK == (result.Error == nil)) && resp.StatusCode == status
}
