package application

import (
	"context"
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type NativeTeamTasks struct {
	NativeProjectTasks
	Parents ports.ParentAuthority
	Queries ProjectTaskQueries
	Repair  func(context.Context, ports.Caller, ports.RequestKey, ports.GraphRepair, bool) (ports.GraphReceipt, error)
}

func (a NativeTeamTasks) TeamFacts(ctx context.Context, c ports.Caller, t ports.TeamTaskTarget) (out ports.TeamTaskFacts, err error) {
	binding, err := a.AuthorizeTask(ctx, c, ports.TaskTarget(t), ports.OpStatus)
	if err != nil {
		return out, err
	}
	if binding.Kind != ports.StandaloneTask {
		if a.Parents == nil {
			return out, api(ports.ErrUnsupportedCapability)
		}
		p, err := a.Parents.Parent(ctx, t.TaskID)
		if err != nil {
			return out, err
		}
		return parent.TeamFacts(p, t)
	}
	if a.Queries == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	status, err := a.Queries.Status(ctx, c, ports.StatusRequest{Target: ports.TaskTarget(t), Surface: true})
	if err != nil {
		return out, err
	}
	out.Target, out.State = t, string(status.Task.State)
	fields := record.Get[record.Object](record.Object{"doc": status.Document}, "doc")
	out.Stopped = record.Get[bool](fields, "stop_requested") || status.Run != nil && status.Run.Stop
	if status.Run != nil && status.Run.State == ports.RunSettled {
		product := record.Get[record.Object](fields, "product")
		if record.Get[ports.RunID](product, "run_id") == status.Run.Binding.RunID {
			run := status.Run.Binding.RunID
			out.Run, out.Product = &run, record.Get[ports.ProductID](product, "product_id")
			out.State = task.StandaloneProductGate(status, run, out.Product)
		}
	}
	for _, criterion := range status.Criteria {
		out.Criteria = append(out.Criteria, criterion.Criterion.ID)
	}
	return out, nil
}

func (a NativeTeamTasks) ValidateAttemptReview(ctx context.Context, c ports.Caller, r ports.GraphRepair) error {
	if a.Queries == nil {
		return api(ports.ErrUnsupportedCapability)
	}
	if !contract.ValidAttemptReview(r) || r.Review == nil {
		return api(ports.ErrUsage)
	}
	view, err := a.Queries.Diff(ctx, c, ports.DiffRequest{Target: ports.TaskTarget(r.Target), Attempt: &r.Review.AttemptSelector})
	if err != nil {
		return err
	}
	diff := view.Attempt
	task := r.Target.TaskID
	if r.Target.ChildTaskID != nil {
		task = *r.Target.ChildTaskID
	}
	if diff == nil || diff.Task != task || diff.AttemptSelector != r.Review.AttemptSelector ||
		diff.Gap != "" || diff.Artifact != r.Review.Artifact {
		return api(ports.ErrInvalidEvidence)
	}
	gen := ports.Generation(0)
	if diff.Generation != nil {
		gen = *diff.Generation
	}
	if diff.CurrentProduct != r.Product || diff.CurrentRun != *r.Run || gen != r.Generation {
		return api(ports.ErrProductChanged)
	}
	files := make(map[string]ports.AttemptDiffFile, len(diff.Files))
	for _, file := range diff.Files {
		files[file.Path] = file
	}
	for _, comment := range r.Review.Comments {
		if !contract.AttemptLineExists(files[comment.Path], comment.Side, comment.Line) {
			return api(ports.ErrInvalidEvidence)
		}
	}
	return nil
}

func (a NativeTeamTasks) GraphRepair(ctx context.Context, c ports.Caller, k ports.RequestKey, r ports.GraphRepair, apply bool) (out ports.GraphReceipt, err error) {
	if a.Repair == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	op := ports.OpStatus
	if apply {
		op = ports.OpResume
	}
	binding, err := a.AuthorizeTask(ctx, c, ports.TaskTarget(r.Target), op)
	if err != nil {
		return out, err
	}
	if r.Target.ChildTaskID == nil || binding.ParentID == nil || apply && binding.Owner != c.Principal {
		return out, api(ports.ErrForbidden)
	}
	return a.Repair(ctx, c, k, r, apply)
}

func (a NativeTeamTasks) GraphReceipt(ctx context.Context, c ports.Caller, target ports.TeamTaskTarget, actor ports.PrincipalID, key ports.RequestKey) (*ports.GraphReceipt, error) {
	if a.Parents == nil {
		return nil, api(ports.ErrUnsupportedCapability)
	}
	binding, err := a.AuthorizeTask(ctx, c, ports.TaskTarget(target), ports.OpStatus)
	if err != nil {
		return nil, err
	}
	if binding.ParentID == nil {
		return nil, api(ports.ErrNotFound)
	}
	p, err := a.Parents.Parent(ctx, target.TaskID)
	if err != nil {
		return nil, err
	}
	for _, revision := range p.Graph {
		if revision.Key == key && revision.Actor == actor {
			receipt := revision.Receipt
			return &receipt, nil
		}
	}
	return nil, nil
}

func (a NativeTeamTasks) ResumeTeamRepair(ctx context.Context, c ports.Caller, key ports.RequestKey, r ports.GraphRepair) (out ports.TeamRepairResume, err error) {
	if a.Commands == nil || r.Run == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	ctx, err = a.taskContext(ctx, c)
	if err != nil {
		return out, err
	}
	target := ports.TaskTarget(r.Target)
	// The native commands use distinct stable keys for the two durable effects.
	inputKey := key + "-input"
	text := teamRepairInput(r)
	input, err := a.Commands.InputAdd(ctx, c, ports.InputAddRequest{Mutation: ports.Mutation{Target: target, Key: &inputKey},
		Text: text, ExpectedProduct: &ports.AcceptanceBinding{ProductID: r.Product, RunID: *r.Run}})
	if err != nil {
		return out, err
	}
	out.InputRevision = input.Revision
	resumed, err := a.Commands.Resume(ctx, c, teamRepairResume(key, r))
	if err != nil {
		return out, err
	}
	if resumed.RunID == nil && resumed.Command == nil || resumed.State != ports.EffectApplied && resumed.State != ports.EffectPrepared {
		return out, contract.Error(ports.ErrRequestUnresolved, nil)
	}
	out.Run, out.Command = resumed.RunID, resumed.Command
	return out, nil
}

func teamRepairInput(r ports.GraphRepair) string {
	return fmt.Sprintf("团队退修（产物 %s，运行 %s）\n%s", r.Product, *r.Run, r.Reason) + contract.RepairReviewMaterial(r.Review)
}

func teamRepairResume(key ports.RequestKey, r ports.GraphRepair) ports.ResumeRequest {
	return ports.ResumeRequest{Mutation: ports.Mutation{Target: ports.TaskTarget(r.Target), Key: &key},
		Expected: &ports.ResumeBinding{Run: r.Run}, Automatic: true}
}

// LookupTeamRepair reads effects for the originally approved actor and key.
// Only project workflow reconciliation may call it after checking current ACLs.
func (a NativeTeamTasks) LookupTeamRepair(ctx context.Context, actor ports.Caller, key ports.RequestKey, r ports.GraphRepair) (out ports.TeamRepairResume, admitted bool, err error) {
	native, ok := a.Backend.(interface {
		LookupProjectRepairResume(context.Context, ports.Caller, ports.ResumeRequest) (*ports.ControlReceipt, error)
		ProjectRepairInputs(context.Context, ports.TaskID) ([]ports.InputRecord, error)
	})
	if !ok || r.Run == nil || r.Target.ChildTaskID != nil {
		return out, false, api(ports.ErrUnsupportedCapability)
	}
	receipt, err := native.LookupProjectRepairResume(ctx, actor, teamRepairResume(key, r))
	if err != nil {
		return out, false, err
	}
	inputs, err := native.ProjectRepairInputs(ctx, r.Target.TaskID)
	if err != nil {
		return out, false, err
	}
	for _, i := range inputs {
		if i.Actor == actor.Principal && i.Key == key+"-input" {
			if i.Text != teamRepairInput(r) {
				return out, false, api(ports.ErrRequestConflict)
			}
			out.InputRevision = i.Revision
			break
		}
	}
	if receipt == nil || receipt.State == ports.EffectNotIssued || receipt.State == ports.EffectRejected {
		return out, false, nil
	}
	if out.InputRevision == 0 || receipt.RunID == nil && receipt.Command == nil ||
		receipt.State != ports.EffectApplied && receipt.State != ports.EffectPrepared {
		return out, false, api(ports.ErrRequestUnresolved)
	}
	out.Run, out.Command = receipt.RunID, receipt.Command
	return out, true, nil
}
