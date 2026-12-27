package parent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

type childHostChecks interface {
	HostCheckInput(context.Context, ports.ChildExecution) (*ports.HostCheckInputDraft, error)
}

func (e *Engine) advanceChildHostCheck(ctx context.Context, c *checkpoint, ex ports.ChildExecution) error {
	b, ok := e.Backend.(childHostChecks)
	if !ok {
		return contract.Error(ports.ErrUnsupportedCapability, &ex.Child.Task.ID)
	}
	draft, err := b.HostCheckInput(ctx, ex)
	if err != nil || draft == nil {
		return err
	}
	if ex.Child.RunID == nil || draft.Request.Key == nil || draft.Actor == "" {
		return contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
	}
	draft.Request.HostCheckRevision = &draft.Revision
	n := c.nodes[ex.Child.Task.ChildName]
	input, created, err := record.AppendInput(contract.Codec{}, ex.Inputs, ex.Child.Task.ID, draft.Actor, ports.Origin("host_check"),
		draft.Request, func() error { return nil })
	if err != nil {
		return err
	}
	if input.Origin != ports.Origin("host_check") || input.Revision != draft.Revision+1 {
		return contract.Error(ports.ErrBindingChanged, &ex.Child.Task.ID)
	}
	if created {
		doc, err := record.EncodeInput(input)
		if err != nil {
			return err
		}
		materials := append(record.Get[[]json.RawMessage](n, "task_inputs"), record.Document(doc))
		if err = n.Set("task_inputs", materials); err != nil {
			return err
		}
	}
	n.Set("resume_from", *ex.Child.RunID)
	n.Set("launch_attempts", 0)
	c.set(ex.Child.Task.ChildName, "retry_pending", "")
	return c.save(ctx, e.Authority, false)
}

func (b LocalBackend) HostCheckInput(ctx context.Context, ex ports.ChildExecution) (*ports.HostCheckInputDraft, error) {
	ledger, ok := b.Store.(ports.HostCheckHandoffTx)
	if !ok || ex.Child.RunID == nil {
		return nil, contract.Error(ports.ErrUnsupportedCapability, &ex.Child.Task.ID)
	}
	h, err := ledger.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: ex.Child.Task.ID})
	if err != nil || h.Open == nil || h.Plan == nil {
		return nil, err
	}
	if !ports.Equal(h.Open.RunID, ex.Child.RunID) || !ports.Equal(h.Plan.Generation, &ex.Child.Generation) ||
		!ports.Equal(h.Plan.ControlEpoch, ex.Child.Task.ControlEpoch) || h.Plan.Spec != ex.Frozen.Digest {
		return nil, contract.Error(ports.ErrBindingChanged, &ex.Child.Task.ID)
	}
	if h.State == ports.HostHandoffPending && b.AdvanceHostCheck != nil {
		if err := b.AdvanceHostCheck(ctx, ex.Child.Task, *ex.Child.RunID); err != nil {
			return nil, err
		}
		h, err = ledger.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: ex.Child.Task.ID, Open: h.Open.ID})
		if err != nil {
			return nil, err
		}
	}
	if h.Receipt == nil {
		return nil, nil
	}
	if err := verification.VerifyHostCheckReceipt(ctx, h, nil); err != nil {
		return nil, err
	}
	return &ports.HostCheckInputDraft{Revision: h.Plan.InputRevision, Actor: h.Plan.Import.Executor.Principal,
		Request: task.HostCheckInputRequest(ex.Child.Task.ID, h)}, nil
}

// At launch the ordinary DAG path has synchronized the checkpoint's input
// prefix and checked the generation/owner fence. Only the matching receipt
// may turn this particular resume into a host check continuation.
func (b LocalBackend) prepareHostCheckResume(ctx context.Context, ex ports.ChildExecution, row ports.TaskRecord, p ports.RunPreparation) error {
	id := ex.Child.Task.ID
	ledger, ok := b.Store.(ports.HostCheckHandoffTx)
	if !ok || ex.Child.RunID == nil {
		return contract.Error(ports.ErrUnsupportedCapability, &id)
	}
	ref := ports.HostCheckHandoffRef{Task: id}
	h, err := ledger.ReadHostCheckHandoff(ctx, ref)
	if err != nil {
		return err
	}
	if h.Open == nil || h.Receipt == nil || !ports.Equal(h.Open.RunID, ex.Child.RunID) || h.Plan.Spec != row.Spec.Digest ||
		!ports.Equal(h.Plan.Generation, &ex.Child.Generation) || !ports.Equal(h.Plan.ControlEpoch, ex.Child.Task.ControlEpoch) ||
		len(ex.Inputs) != int(h.Plan.InputRevision)+1 {
		return contract.Error(ports.ErrHostCheckHandoffPending, &id)
	}
	if err := verification.VerifyHostCheckReceipt(ctx, h, nil); err != nil {
		return err
	}
	draft := task.HostCheckInputRequest(id, h)
	latest := ex.Inputs[len(ex.Inputs)-1]
	if latest.Origin != ports.Origin("host_check") || latest.Actor != h.Plan.Import.Executor.Principal ||
		latest.Key != *draft.Key || latest.SourceRef == nil || *latest.SourceRef != *draft.SourceRef || latest.Text != draft.Text {
		return contract.Error(ports.ErrInvalidEvidence, &id)
	}
	current, err := verification.ObserveHostCheckCandidate(ctx, b.Git, *p.Worktree)
	if err != nil {
		return err
	}
	ref.Open = h.Open.ID
	key := func(action string) ports.RequestKey {
		return ports.RequestKey(fmt.Sprintf("host-check:%d:%s", ref.Open, action))
	}
	in, err := ledger.ImportHostCheckReceipt(ctx, ports.HostCheckActor{Identity: h.Plan.Import.Executor,
		Capabilities: []ports.CapabilityName{ports.CapabilityImportHostCheck}}, ref,
		ports.HostCheckImport{Key: key("import"), Receipt: h.Receipt.Event.ID, Digest: h.Receipt.Digest, ObjectsVerified: true})
	if err != nil {
		return err
	}
	_, err = ledger.PrepareHostCheckContinuation(ctx, ports.HostCheckActor{Identity: h.Plan.Resume.Executor,
		Capabilities: []ports.CapabilityName{ports.CapabilityResumeHostCheck}}, ref,
		ports.HostCheckResume{Key: key("resume"), Input: in.Event.ID, Candidate: current, Reconcile: h.Plan.Environment != nil}, p)
	return err
}
