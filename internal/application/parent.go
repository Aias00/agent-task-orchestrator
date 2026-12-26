package application

import (
	"context"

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
	if err := requireSubmissionRepository(repo, req.ExpectedRepository); err != nil {
		return empty, err
	}
	args := map[string]any{"repo": repo.Alias, "spec": req.RawSpec}
	if req.RepoAlias == "" {
		args["repo"] = repo.Root
		if req.SpecDirectory != "" {
			args["spec_directory"] = req.SpecDirectory
		}
	}
	intent, err := intentFor(c, ports.OpSubmit, req.Key, args, &repo, nil)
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
	if req.Key != nil && req.RepoAlias == "" {
		// Requests written before path-based parent submission kept the
		// repository binding in the digest but used an empty alias.
		legacy, err := intentFor(c, ports.OpSubmit, req.Key, map[string]any{"repo": repo.Alias, "spec": req.RawSpec}, &repo, nil)
		if err != nil {
			return empty, err
		}
		prior, err := a.Service.Authority.FindParentRequest(ctx, *legacy)
		if err != nil && !isCode(err, ports.ErrRequestConflict) {
			return empty, err
		}
		if prior != nil {
			intent = legacy
		} else if err == nil && a.Journal != nil {
			old, err := a.Journal.FindRequest(ctx, *legacy)
			if err != nil && !isCode(err, ports.ErrRequestConflict) {
				return empty, err
			}
			if old != nil {
				intent = legacy
			}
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
	if req.Key != nil {
		prior, err := replay(ctx)
		if err != nil {
			return empty, err
		}
		if prior.Task.ID != "" {
			// Older submissions may have only the DAG receipt. When a shared
			// journal entry exists, replay or finish it using the DAG witness.
			if a.Journal == nil {
				return prior, nil
			}
			old, err := a.Journal.FindRequest(ctx, *intent)
			if err != nil {
				return empty, err
			}
			if old == nil {
				return prior, nil
			}
			if old.State == ports.EffectApplied {
				return readRetained[ports.SubmissionReceipt](*old, nil)
			}
			return retain(ctx, a.Local, old.Intent, prior)
		}
	}

	var admission ports.ParentAdmission
	preflight := func(ctx context.Context) error {
		definition, err := a.validateSubmission(ctx, req.SpecSource, repo)
		if err != nil {
			return err
		}
		origin, err := parent.SubmissionOrigin(ctx, c, a.Origin)
		if err != nil {
			return err
		}
		admission = ports.ParentAdmission{Definition: definition, Request: *intent, Origin: origin}
		return nil
	}
	effect := func(ctx context.Context) (ports.SubmissionReceipt, error) {
		return a.Service.Submit(ctx, admission)
	}
	if req.Key == nil && a.Journal == nil {
		if err := preflight(ctx); err != nil {
			return empty, err
		}
		contract.NoteIntent(ctx, *intent)
		return effect(ctx)
	}
	// New parent admissions claim the same local submit namespace as standalone
	// tasks. The existing parent journal remains the DAG authority.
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
	if err := validateLocalTaskPolicy(definition.Spec); err != nil {
		return definition, err
	}
	for _, child := range definition.Children {
		if err := validateLocalTaskPolicy(child.Spec); err != nil {
			return definition, err
		}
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
	var recover func(context.Context, ports.RequestRecord) (ports.ControlReceipt, error)
	if intent != nil && op == ports.OpResume && ctl.Automatic {
		ctl.LocalRequest = intent
		recover = func(ctx context.Context, _ ports.RequestRecord) (ports.ControlReceipt, error) {
			latest, err := a.Service.Authority.Parent(ctx, p.Task.ID)
			if err != nil {
				return ports.ControlReceipt{}, err
			}
			run, found, err := parent.FindLocalControl(latest, *intent)
			if err != nil {
				return ports.ControlReceipt{}, err
			}
			if !found {
				return ports.ControlReceipt{}, api(ports.ErrRequestUnresolved)
			}
			return retain(ctx, a.Local, *intent, receiptFor(binding, run, ports.EffectApplied, nil))
		}
	}
	var preflight func(context.Context) error
	cleanup := func() {}
	defer func() { cleanup() }()
	apply := func(ctx context.Context) error { return a.Engine.ControlLocal(ctx, p.Task.ID, ctl) }
	if ctl.Kind != ports.CommandStop {
		preflight = func(ctx context.Context) error {
			prepared, release, err := a.Engine.PrepareControlLocal(ctx, p.Task.ID, ctl)
			if err == nil {
				apply = prepared
				cleanup = release
			}
			return err
		}
	}
	return perform(ctx, a.Local, intent, preflight, func(ctx context.Context) (ports.ControlReceipt, error) {
		err := apply(ctx)
		return receiptFor(binding, run, ports.EffectApplied, nil), err
	}, recover, decodeControl(binding))
}

func (a *ParentCommands) Stop(ctx context.Context, c ports.Caller, req ports.Mutation) (ports.ControlReceipt, error) {
	return a.control(ctx, c, ports.OpStop, req, parent.Control{Kind: ports.CommandStop})
}

func (a *ParentCommands) Resume(ctx context.Context, c ports.Caller, req ports.ResumeRequest) (ports.ControlReceipt, error) {
	if req.Foreground || req.Force {
		return ports.ControlReceipt{}, api(ports.ErrUnsupportedCapability)
	}
	return a.control(ctx, c, ports.OpResume, req.Mutation, parent.Control{Kind: ports.CommandResume, ExpectedResume: req.Expected, Automatic: req.Automatic})
}

func (a *ParentCommands) Resolve(ctx context.Context, c ports.Caller, req ports.ResolveRequest) (ports.ControlReceipt, error) {
	return a.control(ctx, c, ports.OpResolve, req.Mutation, parent.Control{Kind: ports.CommandResolve, Resolution: req.Commit})
}

func (a *ParentCommands) ReceiptAck(ctx context.Context, c ports.Caller, req ports.ReceiptAckRequest) (ports.ConsumerPosition, error) {
	return a.Service.ReceiptAck(ctx, c, req)
}

func (a *ParentCommands) InputAdd(ctx context.Context, c ports.Caller, req ports.InputAddRequest) (ports.InputRecord, error) {
	if req.ExpectedProduct != nil {
		return ports.InputRecord{}, api(ports.ErrUsage)
	}
	p, ch, err := a.Service.Target(ctx, c, ports.OpInputAdd, req.Target, "")
	if err != nil {
		return ports.InputRecord{}, err
	}
	b := p.Task
	if ch != nil {
		b = ch.Task
	}
	payload, err := task.InputPayload(req, nil)
	if err != nil {
		return ports.InputRecord{}, err
	}
	if a.RejectMaterial == nil {
		return ports.InputRecord{}, api(ports.ErrUnsupportedCapability)
	}
	if a.RejectMaterial(payload) {
		return ports.InputRecord{}, api(ports.ErrInvalidEvidence)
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
	args := map[string]any{"task_id": req.Target.TaskID, "child_task_id": req.Target.ChildTaskID,
		"text": req.Text, "materials": req.Materials, "source_ref": req.SourceRef}
	if req.Withdraws != "" {
		args["withdraw_input_id"] = req.Withdraws
	}
	if req.Supersedes != "" {
		args["supersedes_input_id"] = req.Supersedes
	}
	intent, err := intentFor(c, ports.OpInputAdd, key, args, &b.Repository, &b)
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

// Rework previews or atomically applies targeted rework on an ordinary parent
// task without requiring optional project collaboration services.
func (a *ParentCommands) Rework(ctx context.Context, c ports.Caller, req ports.ParentReworkRequest) (ports.GraphReceipt, error) {
	if a.Engine == nil || req.ChildTaskID == "" {
		return ports.GraphReceipt{}, api(ports.ErrUsage)
	}
	childID := req.ChildTaskID
	target := ports.TaskTarget{TaskID: req.Target.TaskID, ChildTaskID: &childID}
	p, ch, err := a.Service.Target(ctx, c, ports.OpStatus, target, "")
	if err != nil {
		return ports.GraphReceipt{}, err
	}
	if ch == nil {
		return ports.GraphReceipt{}, api(ports.ErrNotFound)
	}
	if req.Apply {
		if _, _, err := a.Service.Target(ctx, c, ports.OpResume, target, ""); err != nil {
			return ports.GraphReceipt{}, err
		}
		if _, _, err := a.Service.Target(ctx, c, ports.OpInputAdd, target, ""); err != nil {
			return ports.GraphReceipt{}, err
		}
		if req.Impact == "" {
			return ports.GraphReceipt{}, api(ports.ErrUsage)
		}
	}
	if a.RejectMaterial != nil && a.RejectMaterial([]byte(req.Reason)) {
		return ports.GraphReceipt{}, api(ports.ErrInvalidEvidence)
	}
	facts, err := parent.TeamFacts(p, ports.TeamTaskTarget{TaskID: p.Task.ID, ChildTaskID: &childID})
	if err != nil {
		return ports.GraphReceipt{}, err
	}
	graphReq := ports.GraphRepair{
		Target:     ports.TeamTaskTarget{TaskID: p.Task.ID, ChildTaskID: &childID},
		Expected:   facts.GraphRevision,
		Epoch:      facts.Epoch,
		Generation: facts.Generation,
		Run:        facts.Run,
		Product:    facts.Product,
		Criterion:  req.Criterion,
		Reason:     req.Reason,
		Impact:     req.Impact,
		Final:      req.Final,
	}
	if req.Expected != nil {
		graphReq.Expected = *req.Expected
	}
	if req.ExpectedEpoch != nil {
		graphReq.Epoch = *req.ExpectedEpoch
	}
	if req.Generation != nil {
		graphReq.Generation = *req.Generation
	}
	if req.Run != nil {
		graphReq.Run = req.Run
	}
	if req.Product != "" {
		graphReq.Product = req.Product
	}
	key := ports.RequestKey("rework-preview")
	if req.Key != nil {
		key = *req.Key
	} else if req.Apply {
		id, err := contract.NewID("request")
		if err != nil {
			return ports.GraphReceipt{}, err
		}
		key = ports.RequestKey(id)
	}
	return a.Engine.GraphRepairLocal(ctx, c, key, graphReq, req.Apply)
}
