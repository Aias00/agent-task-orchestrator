package application

import (
	"context"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

// ParentCommands applies the shared application admission and request rules to
// the local parent authority. Member effects are always fenced by the engine.
type ParentCommands struct {
	*Local
	Service parent.Service
	Engine  *parent.Engine
}

var _ ports.TaskCommands = (*ParentCommands)(nil)

func (a *ParentCommands) Submit(ctx context.Context, c ports.Caller, req ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	var empty ports.SubmissionReceipt
	if req.Foreground {
		return empty, api(ports.ErrUnsupportedCapability)
	}
	repo, err := a.repository(ctx, c, ports.OpSubmit, req.SpecSource)
	if err != nil {
		return empty, err
	}
<<<<<<< 2e2f96535e8e5ff64d89cb67b45626a3fa203cab
	args := map[string]any{"repo": repo.Alias, "spec": req.RawSpec}
	intent, err := intentFor(c, ports.OpSubmit, req.Key, args, &repo, nil)
=======
	if err := requireSubmissionRepository(repo, req.ExpectedRepository); err != nil {
		return empty, err
	}
	definition, err := a.validateSubmission(ctx, req.SpecSource, repo)
	if err != nil {
		return empty, err
	}
	intent, err := intentFor(c, ports.OpSubmit, req.Key, map[string]any{"repo": repo.Alias, "spec": req.RawSpec}, &repo, nil)
>>>>>>> 0363ceb489871a48bc2d8baad69310e283350553
	if err != nil {
		return empty, err
	}
	if intent == nil {
		key, err := contract.NewID("request")
		if err != nil {
			return empty, err
		}
		requestKey := ports.RequestKey(key)
		intent, err = intentFor(c, ports.OpSubmit, &requestKey, args, &repo, nil)
		if err != nil {
			return empty, err
		}
	}
	replay := func(ctx context.Context) (ports.SubmissionReceipt, error) {
		prior, err := a.Service.Authority.FindParentRequest(ctx, *intent)
		if err != nil || prior == nil {
			return empty, err
		}
		if prior.Task.Repository.Key != repo.Key || prior.Task.Repository.Root != repo.Root {
			return empty, api(ports.ErrBindingChanged)
		}
		contract.NoteIntent(ctx, *intent)
		if attempt := ports.Ingress(ctx); attempt != nil {
			attempt.Duplicate = true
		}
		ports.BindIngress(ctx, prior.Task, nil, nil)
		return parent.SubmissionReceipt(*prior), nil
	}
	if prior, err := replay(ctx); err != nil || prior.Task.ID != "" {
		return prior, err
	}

	var admission ports.ParentAdmission
	preflight := func(ctx context.Context) error {
		definition, err := a.Codec.NormalizeParent(ctx, ports.SpecNormalization{Source: req.SpecSource, Repository: repo})
		if err != nil {
			return err
		}
		for _, child := range definition.Children {
			if err := a.preflight(ctx, child.Spec); err != nil {
				return err
			}
		}
		origin := ports.SubmissionOrigin{Kind: string(c.Origin)}
		if a.Origin != nil {
			origin, err = a.Origin(ctx, c)
			if err != nil {
				return err
			}
		}
		admission = ports.ParentAdmission{Definition: definition, Request: *intent, Origin: origin}
		return nil
	}
	effect := func(ctx context.Context) (ports.SubmissionReceipt, error) {
		return a.Service.Submit(ctx, admission)
	}
	if req.Key == nil {
		if err := preflight(ctx); err != nil {
			return empty, err
		}
		contract.NoteIntent(ctx, *intent)
		return effect(ctx)
	}
	// New keyed parent admissions claim the same local submit namespace as
	// standalone tasks. The existing parent journal remains the DAG authority.
	reconcile := func(ctx context.Context, old ports.RequestRecord) (ports.SubmissionReceipt, error) {
		prior, err := replay(ctx)
		if err != nil {
			return empty, err
		}
		if prior.Task.ID == "" {
			return empty, api(ports.ErrRequestUnresolved)
		}
		return retain(ctx, a.Local, old.Intent, prior)
	}
	return perform(ctx, a.Local, intent, preflight, effect, reconcile, nil)
}

func (a *ParentCommands) validateSubmission(ctx context.Context, source ports.SpecSource, repo ports.Repository) (ports.ParentDefinition, error) {
	definition, err := a.Codec.NormalizeParent(ctx, ports.SpecNormalization{Source: source, Repository: repo})
	if err != nil {
		return definition, err
	}
	for _, child := range definition.Children {
		if err := a.preflight(ctx, child.Spec); err != nil {
			return definition, err
		}
	}
	return definition, nil
}

func (a *ParentCommands) control(ctx context.Context, c ports.Caller, op ports.Operation, req ports.Mutation, ctl parent.Control) (ports.ControlReceipt, error) {
	p, ch, err := a.Service.Target(ctx, c, op, req.Target, "")
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	ctl.Actor = c.Principal
	ctl.Fence.ParentID = p.Task.ID
	ctl.Fence.ControlEpoch = p.Epoch
	binding := p.Task
	if ch != nil {
		binding = ch.Task
		ctl.Fence.ChildName = ch.Task.ChildName
	}
	run := (*ports.RunID)(nil)
	if ch != nil {
		run = ch.RunID
	}
	args := map[string]any{"task_id": req.Target.TaskID, "child_task_id": req.Target.ChildTaskID, "acceptance": ctl.Acceptance, "resolution": ctl.Resolution, "note": ctl.Note}
	if ctl.ExpectedResume != nil {
		args["expected_binding"] = ctl.ExpectedResume
	}
	if ctl.Automatic {
		args["automatic"] = true
	}
	intent, err := intentFor(c, op, req.Key, args, &binding.Repository, &binding)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	preflight := func(context.Context) error {
		if ctl.Kind == ports.CommandAccept {
			return parent.CheckAcceptanceBinding(p, ch, ctl.Acceptance, ctl.Note)
		}
		if expected := ctl.ExpectedResume; expected != nil && !parent.ResumeMatches(*expected, p.Epoch, ch) {
			return api(ports.ErrStaleRequest)
		}
		return nil
	}
	return perform(ctx, a.Local, intent, preflight, func(ctx context.Context) (ports.ControlReceipt, error) {
		err := a.Engine.ControlLocal(ctx, p.Task.ID, ctl)
		return receiptFor(binding, run, ports.EffectApplied, nil), err
	}, nil, decodeControl(binding))
}

func (a *ParentCommands) Stop(ctx context.Context, c ports.Caller, req ports.Mutation) (ports.ControlReceipt, error) {
	return a.control(ctx, c, ports.OpStop, req, parent.Control{Kind: ports.CommandStop})
}

func (a *ParentCommands) Resume(ctx context.Context, c ports.Caller, req ports.ResumeRequest) (ports.ControlReceipt, error) {
	if req.Foreground {
		return ports.ControlReceipt{}, api(ports.ErrUnsupportedCapability)
	}
	return a.control(ctx, c, ports.OpResume, req.Mutation, parent.Control{Kind: ports.CommandResume, ExpectedResume: req.Expected, Automatic: req.Automatic})
}

// Answer keeps the authority's generation and run fixed through the local
// question write. The request journal records the authenticated caller.
func (a *ParentCommands) Answer(ctx context.Context, c ports.Caller, req ports.AnswerRequest) (ports.ControlReceipt, error) {
	if !contract.ValidID(string(req.QuestionID), "request") || strings.TrimSpace(req.Answer) == "" ||
		len(req.Answer) > 8192 || strings.ContainsRune(req.Answer, 0) {
		return ports.ControlReceipt{}, api(ports.ErrUsage)
	}
	call, cancel := rpc(ctx)
	defer cancel()
	p, ch, err := a.Service.Target(call, c, ports.OpAnswer, req.Target, "")
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	if ch == nil {
		return ports.ControlReceipt{}, api(ports.ErrParentTaskControl)
	}
	authority, ok := a.Service.Authority.(interface {
		WithLocalAnswerFence(context.Context, ports.ParentFence, ports.TaskID, func(context.Context) error) error
	})
	if !ok {
		return ports.ControlReceipt{}, api(ports.ErrUnsupportedCapability)
	}
	fence := ports.ParentFence{ParentID: p.Task.ID, ChildName: ch.Task.ChildName,
		ControlEpoch: p.Epoch, Generation: ch.Generation, RunID: ch.RunID}
	return a.recordAnswer(call, c, req, ch.Task, ch.RunID, func(ctx context.Context, write func(context.Context) error) error {
		return authority.WithLocalAnswerFence(ctx, fence, ch.Task.ID, write)
	})
}

func (a *ParentCommands) Accept(ctx context.Context, c ports.Caller, req ports.AcceptRequest) (ports.ControlReceipt, error) {
	return a.control(ctx, c, ports.OpAccept, req.Mutation, parent.Control{Kind: ports.CommandAccept, Acceptance: req.Binding, Note: req.Note})
}

func (a *ParentCommands) Resolve(ctx context.Context, c ports.Caller, req ports.ResolveRequest) (ports.ControlReceipt, error) {
	return a.control(ctx, c, ports.OpResolve, req.Mutation, parent.Control{Kind: ports.CommandResolve, Resolution: req.Commit})
}

func (a *ParentCommands) ReceiptAck(ctx context.Context, c ports.Caller, req ports.ReceiptAckRequest) (ports.ConsumerPosition, error) {
	return a.Service.ReceiptAck(ctx, c, req)
}

func (a *ParentCommands) InputAdd(ctx context.Context, c ports.Caller, req ports.InputAddRequest) (ports.InputRecord, error) {
	p, ch, err := a.Service.Target(ctx, c, ports.OpInputAdd, req.Target, "")
	if err != nil {
		return ports.InputRecord{}, err
	}
	b := p.Task
	if ch != nil {
		b = ch.Task
	}
	key := req.Key
	if key == nil {
		id, err := contract.NewID("request")
		if err != nil {
			return ports.InputRecord{}, err
		}
		k := ports.RequestKey(id)
		key = &k
	}
	intent, err := intentFor(c, ports.OpInputAdd, key, map[string]any{"task_id": req.Target.TaskID, "child_task_id": req.Target.ChildTaskID,
		"text": req.Text, "materials": req.Materials, "source_ref": req.SourceRef}, &b.Repository, &b)
	if err != nil {
		return ports.InputRecord{}, err
	}
	req.Key = key
	return a.Service.AddInput(ctx, *intent, req)
}

func (a *ParentCommands) InputList(ctx context.Context, c ports.Caller, req ports.InputListRequest) (ports.InputListView, error) {
	p, ch, err := a.Service.Target(ctx, c, ports.OpInputList, req.Target, "")
	if err != nil {
		return ports.InputListView{}, err
	}
	id := p.Task.ID
	if ch != nil {
		id = ch.Task.ID
	}
	rows, err := a.Service.Inputs(ctx, c, req)
	if err != nil {
		return ports.InputListView{}, err
	}
	return task.InputPage(id, rows, req.Page)
}

func (a *ParentCommands) Recheck(ctx context.Context, c ports.Caller, req ports.RecheckRequest) (ports.ControlReceipt, error) {
	p, ch, err := a.Service.Target(ctx, c, ports.OpRecheck, targetOf(req.TaskID), "")
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	if (ch != nil && ch.Task.ID == req.TaskID) || !trustedLocal(c) {
		return ports.ControlReceipt{}, api(ports.ErrForbidden)
	}
	err = a.Engine.RecheckFinalLocal(ctx, p.Task.ID, req.ChecksOnly)
	return receiptFor(p.Task, nil, ports.EffectApplied, nil), err
}
