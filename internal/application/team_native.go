package application

import (
	"context"
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"

	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type NativeTeamTasks struct {
	NativeProjectTasks
	Parents ports.ParentAuthority
	Queries ports.TaskQueries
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
	out.Stopped = record.Get[bool](fields, "stop_requested")
	if status.Run != nil && status.Run.State == ports.RunSettled {
		product := record.Get[record.Object](fields, "product")
		if record.Get[ports.RunID](product, "run_id") == status.Run.Binding.RunID {
			run := status.Run.Binding.RunID
			out.Run, out.Product = &run, record.Get[ports.ProductID](product, "product_id")
			if out.State == "completed" {
				out.State = "passed"
			}
		}
	}
	for _, criterion := range status.Criteria {
		out.Criteria = append(out.Criteria, criterion.Criterion.ID)
	}
	return out, nil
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
	text := fmt.Sprintf("团队退修（产物 %s，运行 %s）\n%s", r.Product, *r.Run, r.Reason)
	input, err := a.Commands.InputAdd(ctx, c, ports.InputAddRequest{Mutation: ports.Mutation{Target: target, Key: &inputKey},
		Text: text, ExpectedProduct: &ports.AcceptanceBinding{ProductID: r.Product, RunID: *r.Run}})
	if err != nil {
		return out, err
	}
	out.InputRevision = input.Revision
	resumed, err := a.Commands.Resume(ctx, c, ports.ResumeRequest{Mutation: ports.Mutation{Target: target, Key: &key},
		Expected: &ports.ResumeBinding{Run: r.Run}, Automatic: true})
	if err != nil {
		return out, err
	}
	if resumed.RunID == nil && resumed.Command == nil || resumed.State != ports.EffectApplied && resumed.State != ports.EffectPrepared {
		return out, contract.Error(ports.ErrRequestUnresolved, nil)
	}
	out.Run, out.Command = resumed.RunID, resumed.Command
	return out, nil
}
