package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (q *LocalQueries) stallEvidence(ctx context.Context, c ports.Caller, req ports.EvidenceRequest, b ports.TaskBinding, p *ports.ParentSnapshot, ch *ports.ChildSnapshot) (ports.EvidenceView, error) {
	var obs task.StallObservation
	var graph parent.StallGraph
	var members []presentation.StallMember
	if p != nil {
		graph = parent.StallGraphFacts(ctx, q.Auth, c, *p)
		if ch != nil && !graph.CanRead(ch.Task.ID) {
			return ports.EvidenceView{}, contract.Error(ports.ErrForbidden, nil)
		}
	}
	if p != nil && ch == nil {
		if req.Run != nil {
			return ports.EvidenceView{}, contract.Error(ports.ErrParentTaskControl, &b.ID)
		}
		obs.Goal = graph.Goal(*p, ch)
		obs.Facts = graph.Root
		members = presentation.StallMembers(graph.Members)
	} else if f, ok := graph.UndispatchedStall(ch, req.Run); ok {
		obs.Facts = f
		obs.Goal = graph.Goal(*p, ch)
	} else {
		var err error
		if p == nil && (req.Target.ChildTaskID != nil || req.Target.TaskID != b.ID) {
			return ports.EvidenceView{}, contract.Error(ports.ErrUsage, &b.ID)
		}
		obs, err = q.stallObservation(ctx, b, req.Run)
		if err != nil {
			return ports.EvidenceView{}, err
		}
		if ch != nil {
			if !record.Equal(obs.Current, ch.RunID) || !record.Equal(obs.Facts.Binding.Generation, &ch.Generation) {
				return ports.EvidenceView{}, contract.Error(ports.ErrBindingChanged, &b.ID)
			}
			graph.JoinStallMember(&obs.Facts)
		}
	}
	again, latest, _, err := q.readTarget(ctx, c, ports.OpEvidence, req.Target, string(ports.EvidenceStallDiagnosis))
	if err != nil {
		return ports.EvidenceView{}, err
	}
	if !reflect.DeepEqual(again, b) || !reflect.DeepEqual(p, latest) || latest != nil && !reflect.DeepEqual(graph, parent.StallGraphFacts(ctx, q.Auth, c, *latest)) {
		return ports.EvidenceView{}, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	if obs.Facts.Binding.Revision != nil && (p == nil || ch != nil && ch.RunID != nil) {
		version := stallFence(obs)
		if err := q.Store.CheckStallVersion(ctx, b.ID, version); err != nil {
			return ports.EvidenceView{}, err
		}
	}
	if p != nil && (ch == nil || ch.RunID == nil) {
		if cfg, ok := auth.ConfigFromContext(ctx); ok {
			presentation.SanitizeStall(&obs, cfg.ProtectedTokens()...)
		}
	}
	return presentation.StallView(b, obs, members)
}

func (q *LocalQueries) stallObservation(ctx context.Context, b ports.TaskBinding, selector *ports.RunID) (task.StallObservation, error) {
	var obs task.StallObservation
	snapshot, err := q.Store.ReadStallSnapshot(ctx, b, selector)
	if errors.Is(err, sql.ErrNoRows) {
		return obs, contract.Error(ports.ErrNotFound, &b.ID)
	}
	if err != nil {
		return obs, err
	}
	obs = task.StallObservation{Facts: snapshot.Facts, Current: snapshot.Version.Run, Watermark: snapshot.Version.Latest, Goal: snapshot.Objective, Checks: snapshot.Checks}
	f := &obs.Facts
	if !f.Historical {
		q.observeStallExecution(ctx, b.ID, snapshot.Execution, &obs)
	}
	for _, diff := range snapshot.Diffs {
		for i := range f.Rounds {
			r := &f.Rounds[i]
			if r.Ref.Dispatch != diff.Dispatch {
				continue
			}
			if q.Git != nil {
				files, e := q.Git.ReadAttemptDiff(ctx, diff)
				if e == nil {
					r.DiffComplete = true
					for _, file := range files {
						r.Files = append(r.Files, file.Path)
					}
					break
				}
			}
			f.Missing = append(f.Missing, task.StallGap{Scope: "diff", Reason: "artifact_unavailable", Ref: &r.Ref})
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return obs, err
	}

	var protected []string
	if cfg, ok := auth.ConfigFromContext(ctx); ok {
		protected = cfg.ProtectedTokens()
	}
	presentation.SanitizeStall(&obs, protected...)
	return obs, nil
}

// Node RPCs carry the typed observation. The controller owns the public
// projection because the node cannot authorize sibling references.
func (q *LocalQueries) nodeStall(ctx context.Context, b ports.TaskBinding, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	out := ports.EvidenceView{Target: b, Section: ports.EvidenceStallDiagnosis}
	obs, err := q.stallObservation(ctx, b, req.Run)
	if err != nil {
		return out, err
	}
	if err = q.Store.CheckStallVersion(ctx, b.ID, stallFence(obs)); err != nil {
		return out, err
	}
	out.Document, err = json.Marshal(obs)
	return out, err
}

func stallFence(obs task.StallObservation) sqlite.StallVersion {
	return sqlite.StallVersion{Revision: *obs.Facts.Binding.Revision, Latest: obs.Watermark, Run: obs.Current, Generation: obs.Facts.Binding.Generation}
}

func (q *LocalQueries) observeStallExecution(ctx context.Context, id ports.TaskID, run *ports.RunRecord, o *task.StallObservation) {
	f := &o.Facts
	inspector := q.Store.StallInspector()
	if inspector == nil {
		inspector = platform.Inspector{}
	}
	if run != nil && run.State != ports.RunSettled {
		if live, err := q.liveExecutor(ctx, id, *run, inspector); run.State == ports.RunRunning && err == nil && live {
			return
		}
		f.Uncertainty = ports.ErrExecutionUnknown
	} else if run != nil && run.Child != nil {
		f.Uncertainty = ports.ErrExecutionUnknown
		child, err := inspector.Inspect(ctx, *run.Child)
		if err == nil && (child.Disposition == ports.ProcessAbsent || child.Disposition == ports.ProcessOther) {
			f.Uncertainty = ""
		}
	}
	if task.TerminalState(string(f.State)) {
		return
	}
	uncertain, err := q.Store.ExecutionUncertainty(ctx, id, o.Current)
	if err != nil {
		f.Missing = append(f.Missing, task.StallGap{Scope: "execution", Reason: "uncertainty_unavailable", Critical: true})
	} else if uncertain != nil {
		f.Uncertainty = ports.ErrExecutionUnknown
		if uncertain["code"] == ports.ErrInputDeliveryUnknown {
			f.Uncertainty = ports.ErrInputDeliveryUnknown
		}
		if uncertain["dispatch_kind"] == "worker_dispatch_open" || uncertain["dispatch_kind"] == "verification_dispatch_open" {
			f.Uncertainty = "DISPATCH_UNKNOWN"
		}
	}
}
