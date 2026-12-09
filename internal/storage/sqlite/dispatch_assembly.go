package sqlite

import (
	"context"
	"database/sql"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

var _ ports.DispatchAssemblyReader = (*Local)(nil)

func (s *Local) DispatchAssembly(ctx context.Context, task ports.TaskID, run ports.RunID, attempt *ports.Attempt) (out []ports.DispatchAssemblyView, err error) {
	if !contract.ValidID(string(run), "run") || attempt != nil && *attempt < 1 {
		return nil, record.Error(ports.ErrUsage)
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		out, err = readRows(ctx, tx, scanDispatchAssembly, `SELECT id,run_id,created_at,detail_json FROM events
			WHERE task_id=? AND run_id=? AND kind='worker_dispatch_open'
			AND json_type(detail_json,'$.attempt')='integer' AND json_extract(detail_json,'$.attempt')>0
			AND (? IS NULL OR json_extract(detail_json,'$.attempt')=?) ORDER BY id`, task, run, attempt, attempt)
		return err
	})
	return out, err
}

func scanDispatchAssembly(row scanner) (ports.DispatchAssemblyView, error) {
	var view ports.DispatchAssemblyView
	var at float64
	var raw string
	if err := row.Scan(&view.EventID, &view.RunID, &at, &raw); err != nil {
		return view, err
	}
	detail, err := record.Decode[struct {
		Attempt       ports.Attempt          `json:"attempt"`
		PromptSHA256  *ports.SHA256          `json:"prompt_sha256"`
		InputRevision *ports.Revision        `json:"revision"`
		InputSHA256   *ports.SHA256          `json:"input_sha256"`
		Assembly      *ports.ContextAssembly `json:"assembly"`
	}](raw)
	if err != nil {
		return view, err
	}
	view.CreatedAt, view.PromptLimitBytes = record.Time(at), ports.WorkerPromptLimitBytes
	view.Attempt, view.PromptSHA256 = detail.Attempt, detail.PromptSHA256
	view.InputRevision, view.InputSHA256 = detail.InputRevision, detail.InputSHA256
	view.Assembly = detail.Assembly
	return view, nil
}
