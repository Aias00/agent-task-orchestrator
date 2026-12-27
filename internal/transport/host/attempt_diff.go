package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (q *LocalQueries) attemptDiff(ctx context.Context, binding ports.TaskBinding, row ports.TaskRecord, active *ports.RunRecord, selector ports.AttemptSelector, stat bool) (ports.DiffView, error) {
	diff, err := q.Store.AttemptDiff(ctx, row.Summary.Task.ID, selector)
	if err != nil {
		return ports.DiffView{}, err
	}
	view := ports.DiffView{Base: row.Spec.Base, Attempt: &diff}
	defer func() {
		coverage := diff.Coverage(view.Truncated)
		diff.ReviewCoverage = &coverage
	}()
	if diff.Before != nil {
		view.Base = diff.Before.Base
	} else if diff.After != nil {
		view.Base = diff.After.Base
	}
	if diff.Gap != "" {
		return view, nil
	}
	if q.Git == nil {
		diff.Gap = "artifact_unavailable"
		return view, nil
	}
	diff.Files, err = q.Git.ReadAttemptDiff(ctx, diff)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ports.DiffView{}, err
		}
		var api *ports.APIError
		if errors.Is(err, os.ErrNotExist) || errors.As(err, &api) && api.Code == ports.ErrNotFound {
			diff.Gap = "artifact_unavailable"
		} else {
			diff.Gap = "artifact_unverified"
		}
		return view, nil
	}
	if product := row.Product; product != nil && active != nil && active.Binding.RunID == product.Run.RunID &&
		active.State == ports.RunSettled && !row.Stop && diff.After.Product == product.ID && record.Equal(diff.Generation, binding.Generation) {
		producer := product.ProducingRun
		if producer == "" {
			producer = product.Run.RunID
		}
		if producer == selector.Run && product.ProducingAttempt == selector.Attempt &&
			(active.Binding.RunID == selector.Run || active.Kind == ports.RunRecheck) {
			diff.CurrentProduct, diff.CurrentRun = product.ID, product.Run.RunID
		}
	}
	for i := range diff.Files {
		f := &diff.Files[i]
		view.Files = append(view.Files, ports.DiffFile{Path: f.Path, Status: f.Status, Added: f.Added, Deleted: f.Deleted})
		if stat {
			f.Patch = ""
		}
	}
	return view, nil
}

func attemptProductRun(run *ports.RunRecord, child *ports.ChildSnapshot) *ports.RunRecord {
	if child != nil && !record.Equal(runID(run), child.RunID) {
		return nil
	}
	return run
}

func (q *LocalQueries) attemptDiffEvidence(ctx context.Context, binding ports.TaskBinding, row ports.TaskRecord, run *ports.RunRecord, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	view := ports.EvidenceView{Target: binding, Section: ports.EvidenceDiff}
	diff, err := q.attemptDiff(ctx, binding, row, run, *req.Attempt, req.Stat)
	if err != nil {
		return view, err
	}
	view.Document, err = json.Marshal(presentation.New().Diff(diff, binding.ID))
	return view, err
}
