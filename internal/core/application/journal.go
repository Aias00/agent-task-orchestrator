package application

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func intentFor(c ports.Caller, op ports.Operation, key *ports.RequestKey, args map[string]any, repo *ports.Repository,
	task *ports.TaskBinding) (*ports.RequestIntent, error) {
	if key == nil {
		if !trustedLocal(c) {
			return nil, api(ports.ErrUsage)
		}
		return nil, nil
	}
	if !contract.ValidRequestKey(string(*key)) {
		return nil, api(ports.ErrUsage)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	doc, digest, err := contract.LocalRequestDigest(op, raw, repo)
	if err != nil {
		return nil, err
	}
	i := ports.RequestIntent{Caller: c, Operation: op, Key: *key, Arguments: doc, Digest: digest, Binding: task}
	if task != nil {
		i.TaskID = &task.ID
	}
	return &i, nil
}

type retained[T any] struct {
	Schema int             `json:"schema_version"`
	OK     bool            `json:"ok"`
	Data   T               `json:"data"`
	Error  *ports.APIError `json:"error"`
}

func readRetained[T any](r ports.RequestRecord, legacy func(ports.JSONDocument) (T, error)) (T, error) {
	var zero T
	if r.State != ports.EffectApplied {
		return zero, api(ports.ErrRequestUnresolved)
	}
	var out retained[T]
	if err := json.Unmarshal(r.Result, &out); err != nil || out.Schema != ports.EnvelopeVersion {
		return zero, api(ports.ErrStateCorrupt)
	}
	if !out.OK {
		if out.Error == nil {
			return zero, api(ports.ErrStateCorrupt)
		}
		return zero, out.Error
	}
	if legacy != nil {
		return legacy(r.Result)
	}
	return out.Data, nil
}

func perform[T any](ctx context.Context, a *Local, i *ports.RequestIntent, preflight func(context.Context) error,
	effect func(context.Context) (T, error), recover func(context.Context, ports.RequestRecord) (T, error),
	decode func(ports.JSONDocument) (T, error)) (T, error) {
	var zero T
	replay := func(ctx context.Context, r ports.RequestRecord) (T, error) {
		if err := contract.CheckWritePolicy(ctx); err != nil {
			return zero, err
		}
		if attempt := ports.Ingress(ctx); attempt != nil {
			attempt.Duplicate = true
			if r.Intent.TaskID != nil {
				attempt.TaskID = *r.Intent.TaskID
			}
		}
		if r.State == ports.EffectApplied {
			return readRetained(r, decode)
		}
		if recover != nil {
			return recover(ctx, r)
		}
		return zero, contract.Error(ports.ErrRequestUnresolved, r.Intent.TaskID)
	}
	if i != nil {
		contract.NoteIntent(ctx, *i)
		if a.Journal == nil {
			return zero, api(ports.ErrUnsupportedCapability)
		}
		old, err := a.Journal.FindRequest(ctx, *i)
		if err != nil {
			return zero, err
		}
		if old != nil {
			return replay(ctx, *old)
		}
	}
	if preflight != nil {
		if err := preflight(ctx); err != nil {
			if i != nil {
				old, lookupErr := a.Journal.FindRequest(ctx, *i)
				if lookupErr != nil {
					return zero, lookupErr
				}
				if old != nil {
					return replay(ctx, *old)
				}
			}
			return zero, err
		}
	}
	if err := contract.CheckWritePolicy(ctx); err != nil {
		return zero, err
	}
	if i == nil {
		contract.NoteUnkeyed(ctx)
		return effect(ctx)
	}
	old, created, err := a.Journal.BeginRequest(ctx, *i)
	if err != nil {
		return zero, err
	}
	if !created {
		return replay(ctx, old)
	}
	out, err := effect(ctx)
	if err != nil {
		if i.Operation == ports.OpLand {
			var rejected *ports.APIError
			if errors.As(err, &rejected) && rejected.Code == ports.ErrInputPending {
				if e := finishRequest(ctx, a, *i, retained[T]{Schema: ports.EnvelopeVersion, Error: rejected}); e != nil {
					return out, e
				}
				return out, err
			}
		}
		if i.Operation == ports.OpInputAdd {
			return out, inputRequestError(ctx, a, *i, err)
		}
		// Dashboard mutations only refresh local cache data. Keep their terminal
		// errors so a retry cannot act on a later tracking configuration.
		if terminalGitHubError(i.Operation, err) || (i.Operation == ports.OpAnswer || i.Operation == ports.OpAccept) && task.DecisionRejection(err) {
			if e := finishRequest(ctx, a, *i, retained[T]{Schema: ports.EnvelopeVersion, Error: contract.PublicError(err)}); e != nil {
				return out, e
			}
			return out, err
		}
		return out, contract.Error(ports.ErrRequestUnresolved, i.TaskID)
	}
	return retain(ctx, a, *i, out)
}

func terminalGitHubError(op ports.Operation, err error) bool {
	if op != ports.OpGithubPRRefresh {
		return githubMutation(op)
	}
	switch contract.PublicError(err).Code {
	case ports.ErrNotFound, ports.ErrUsage, ports.ErrForbidden:
		return true
	default:
		return false
	}
}

func retain[T any](ctx context.Context, a *Local, i ports.RequestIntent, out T) (T, error) {
	err := finishRequest(ctx, a, i, retained[T]{Schema: ports.EnvelopeVersion, OK: true, Data: out})
	return out, err
}

// Input admission rejections from the material transaction have no external
// effect. Retain them so a retry reports the same decision even if the run
// advanced between calls.
func inputRequestError(ctx context.Context, a *Local, i ports.RequestIntent, err error) error {
	var rejected *ports.APIError
	if errors.As(err, &rejected) {
		switch rejected.Code {
		case ports.ErrBusy, ports.ErrStaleRequest, ports.ErrInputRebuildRequired, ports.ErrInputTaskCompleted, ports.ErrInputLimit,
			ports.ErrBindingChanged, ports.ErrRequestConflict, ports.ErrStopped, ports.ErrNotResumable, ports.ErrProductChanged:
			if e := finishRequest(ctx, a, i, retained[ports.InputRecord]{Schema: ports.EnvelopeVersion, Error: rejected}); e != nil {
				return e
			}
			return rejected
		}
	}
	return contract.Error(ports.ErrRequestUnresolved, i.TaskID)
}

func finishRequest[T any](ctx context.Context, a *Local, i ports.RequestIntent, result retained[T]) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	call, cancel := rpc(context.WithoutCancel(ctx))
	defer cancel()
	if _, err = a.Journal.FinishRequest(call, i, raw); err != nil {
		return contract.Error(ports.ErrRequestUnresolved, i.TaskID)
	}
	return nil
}

func mutationIntent(c ports.Caller, op ports.Operation, m ports.Mutation, t ports.TaskRecord, args map[string]any) (*ports.RequestIntent, error) {
	b := t.Summary.Task
	args["task_id"] = b.ID
	var repo *ports.Repository
	if op == ports.OpInputAdd {
		repo = &b.Repository
	}
	return intentFor(c, op, m.Key, args, repo, &b)
}

func decodeSubmit(binding ports.TaskBinding) func(ports.JSONDocument) (ports.SubmissionReceipt, error) {
	return func(doc ports.JSONDocument) (ports.SubmissionReceipt, error) {
		var wire struct {
			Data struct {
				Task      ports.TaskBinding
				RunID     *ports.RunID
				LegacyID  ports.TaskID `json:"task_id"`
				LegacyRun *ports.RunID `json:"run_id"`
				ActiveRun *ports.RunID `json:"active_run_id"`
				Detail    ports.JSONDocument
			}
		}
		if err := json.Unmarshal(doc, &wire); err != nil {
			return ports.SubmissionReceipt{}, api(ports.ErrStateCorrupt)
		}
		w := wire.Data
		id := w.Task.ID
		if id == "" {
			id = w.LegacyID
		}
		if id == "" || id != binding.ID {
			return ports.SubmissionReceipt{}, api(ports.ErrBindingChanged)
		}
		run := w.RunID
		if run == nil {
			run = w.LegacyRun
		}
		if run == nil {
			run = w.ActiveRun
		}
		if w.Task.ID != "" {
			binding.Owner = w.Task.Owner
		}
		return ports.SubmissionReceipt{Task: binding, RunID: run, Detail: w.Detail}, nil
	}
}

func decodeControl(binding ports.TaskBinding) func(ports.JSONDocument) (ports.ControlReceipt, error) {
	return func(doc ports.JSONDocument) (ports.ControlReceipt, error) {
		var wire struct{ Data json.RawMessage }
		if err := json.Unmarshal(doc, &wire); err != nil {
			return ports.ControlReceipt{}, api(ports.ErrStateCorrupt)
		}
		var out ports.ControlReceipt
		var legacy struct {
			TaskID ports.TaskID `json:"task_id"`
			Run    *ports.RunID `json:"run_id"`
			Active *ports.RunID `json:"active_run_id"`
		}
		if json.Unmarshal(wire.Data, &out) != nil || json.Unmarshal(wire.Data, &legacy) != nil {
			return out, api(ports.ErrStateCorrupt)
		}
		if out.Task.ID != "" && out.Task.ID != binding.ID || legacy.TaskID != "" && legacy.TaskID != binding.ID {
			return ports.ControlReceipt{}, api(ports.ErrBindingChanged)
		}
		out.Task = binding
		if out.State == "" {
			out.State = ports.EffectApplied
		}
		if out.RunID == nil {
			out.RunID = legacy.Run
		}
		if out.RunID == nil {
			out.RunID = legacy.Active
		}
		if out.Detail == nil {
			out.Detail = wire.Data
		}
		return out, nil
	}
}

// Local REST maintenance shares the request journal used by other remote mutations.
func maintenanceEffect[T any](ctx context.Context, a *Local, c ports.Caller, op ports.Operation, key *ports.RequestKey, t ports.TaskRecord, args map[string]any, effect func(context.Context) (T, error)) (T, error) {
	if trustedLocal(c) {
		return effect(ctx)
	}
	intent, err := mutationIntent(c, op, ports.Mutation{Key: key, Target: ports.TaskTarget{TaskID: t.Summary.Task.ID}}, t, args)
	if err != nil {
		var zero T
		return zero, err
	}
	return perform(ctx, a, intent, nil, effect, nil, nil)
}
