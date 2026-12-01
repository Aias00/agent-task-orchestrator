package application

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

func (a *Local) Stop(ctx context.Context, c ports.Caller, m ports.Mutation) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	call, cancel := rpc(ctx)
	defer cancel()
	t, other, err := a.selectTask(call, c, ports.OpStop, m.Target)
	if err != nil {
		return out, err
	}
	if other != nil {
		return other.Stop(ctx, c, m)
	}
	intent, err := mutationIntent(c, ports.OpStop, m, t, map[string]any{})
	if err != nil {
		return out, err
	}
	var run *ports.RunID
	preflight := func(ctx context.Context) error {
		var err error
		run, err = a.Rows.ActiveRunID(ctx, t.Summary.Task.ID)
		return err
	}
	return perform(call, a, intent, preflight, func(ctx context.Context) (ports.ControlReceipt, error) {
		return a.Stopper.Stop(ctx, ports.StopRequest{TaskID: t.Summary.Task.ID, ExpectedRun: run, RequireExpectedRun: true})
	}, nil, decodeControl(t.Summary.Task))
}

func (a *Local) Recover(ctx context.Context, c ports.Caller, req ports.RecoverRequest) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	call, cancel := rpc(ctx)
	defer cancel()
	t, other, err := a.selectTask(call, c, ports.OpRecover, req.Target)
	if err != nil {
		return out, err
	}
	if other != nil {
		return other.Recover(ctx, c, req)
	}
	if !contract.ValidID(string(req.RunID), "run") || !contract.ValidSHA(req.RecoveryToken) || !contract.ValidSHA(req.EvidenceSHA256) {
		return out, api(ports.ErrUsage)
	}
	intent, err := mutationIntent(c, ports.OpRecover, req.Mutation, t, map[string]any{"run_id": req.RunID, "recovery_token": req.RecoveryToken,
		"evidence_sha256": req.EvidenceSHA256})
	if err != nil {
		return out, err
	}
	effect := func(ctx context.Context) (ports.ControlReceipt, error) {
		r, err := a.Rows.Run(ctx, req.RunID)
		if err != nil {
			return out, err
		}
		if !sameTask(t.Summary.Task, r.Binding.Task) {
			return out, api(ports.ErrNotFound)
		}
		return a.Runs.RecordRecovery(ctx, ports.RecoveryResolution{Run: r.Binding, Token: req.RecoveryToken,
			Evidence: req.EvidenceSHA256, Actor: c.Principal})
	}
	return perform(call, a, intent, nil, effect, func(ctx context.Context, _ ports.RequestRecord) (ports.ControlReceipt, error) {
		// Recovery's natural key is the retained token on the exact run.
		// The transaction compares the existing evidence digest on retry.
		retained, err := effect(ctx)
		if err != nil {
			return retained, err
		}
		return retain(ctx, a, *intent, retained)
	}, decodeControl(t.Summary.Task))
}

func (a *Local) Ask(ctx context.Context, c ports.Caller, req ports.AskRequest) (ports.Question, error) {
	var out ports.Question
	call, cancel := rpc(ctx)
	defer cancel()
	t, other, err := a.selectTask(call, c, ports.OpAsk, targetOf(req.TaskID))
	if err != nil {
		return out, err
	}
	if other != nil {
		return other.Ask(ctx, c, req)
	}
	return a.OpenTaskQuestion(call, t.Summary.Task.ID, "", req)
}

func (a *Local) OpenTaskQuestion(ctx context.Context, id ports.TaskID, questionID ports.RequestID, req ports.AskRequest) (ports.Question, error) {
	if err := task.ValidateQuestion(req); err != nil {
		return ports.Question{}, err
	}
	run, err := a.Rows.ActiveRunID(ctx, id)
	if err != nil {
		return ports.Question{}, err
	}
	return a.Control.OpenQuestion(ctx, ports.Question{
		ID: questionID, TaskID: id, RunID: run, Kind: req.Kind, Text: req.Question, Reason: req.Reason,
		Continuation: req.Continuation, PurposeRef: req.PurposeRef,
	}, nil)
}

func (a *Local) Answer(ctx context.Context, c ports.Caller, req ports.AnswerRequest) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	call, cancel := rpc(ctx)
	defer cancel()
	if !contract.ValidID(string(req.QuestionID), "request") || strings.TrimSpace(req.Answer) == "" ||
		len(req.Answer) > 8192 || strings.ContainsRune(req.Answer, 0) {
		return out, api(ports.ErrUsage)
	}
	if req.Target.TaskID == "" && trustedLocal(c) {
		q, err := a.Rows.Question(call, req.QuestionID)
		if err != nil {
			return out, err
		}
		req.Target.TaskID = q.TaskID
	}
	t, other, err := a.selectTask(call, c, ports.OpAnswer, req.Target)
	if err != nil {
		return out, err
	}
	if other != nil {
		return other.Answer(ctx, c, req)
	}
<<<<<<< a76e21ecede43c219500009af236690055484bd0
	req.Actor = c
	intent, err := mutationIntent(c, ports.OpAnswer, req.Mutation, t, decisionArguments(req.OccurrenceID, map[string]any{
		"question_id": req.QuestionID, "answer": req.Answer}))
	if err != nil {
		return out, err
	}
	return a.recordAnswer(call, t.Summary.Task, req, intent, func(ctx context.Context) (ports.Question, error) {
		return a.Control.RecordAnswer(ctx, t.Summary.Task.ID, req)
	})
=======
	return a.recordAnswer(call, c, req, t.Summary.Task, nil, nil)
}

type answerFence func(context.Context, func(context.Context) error) error

func (a *Local) recordAnswer(call context.Context, c ports.Caller, req ports.AnswerRequest, binding ports.TaskBinding,
	run *ports.RunID, fence answerFence) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	intent, err := mutationIntent(c, ports.OpAnswer, req.Mutation, ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}},
		map[string]any{"question_id": req.QuestionID, "answer": req.Answer})
	if err != nil {
		return out, err
	}
	id := binding.ID
	preflight := func(ctx context.Context) error {
		q, err := a.Rows.Question(ctx, req.QuestionID)
		if err != nil {
			return err
		}
		if q.TaskID != id {
			return api(ports.ErrNotFound)
		}
		if q.State == "answered" {
			if q.Answer == nil || *q.Answer != req.Answer {
				return api(ports.ErrDecisionConflict)
			}
		} else if q.State != "open" || fence != nil && !record.Equal(q.RunID, run) {
			return api(ports.ErrStaleRequest)
		}
		return nil
	}
	effect := func(ctx context.Context) (ports.ControlReceipt, error) {
		var q ports.Question
		write := func(ctx context.Context) error {
			var err error
			q, err = a.Control.RecordAnswer(ctx, id, req)
			return err
		}
		var err error
		if fence == nil {
			err = write(ctx)
		} else {
			err = fence(ctx, write)
		}
		if err != nil {
			return out, err
		}
		return answered(binding, q)
	}
	return perform(call, a, intent, preflight, effect, func(ctx context.Context, _ ports.RequestRecord) (ports.ControlReceipt, error) {
		q, err := a.Rows.Question(ctx, req.QuestionID)
		if err != nil {
			return out, err
		}
		if q.TaskID != id || q.State != "answered" || q.Answer == nil || *q.Answer != req.Answer {
			return out, api(ports.ErrRequestUnresolved)
		}
		retained, err := answered(binding, q)
		if err != nil {
			return retained, err
		}
		return retain(ctx, a, *intent, retained)
	}, decodeControl(binding))
>>>>>>> 054459d4de615f0830684f77f5bb2b5ed40a081c
}

func answered(t ports.TaskBinding, q ports.Question) (ports.ControlReceipt, error) {
	detail := map[string]any{"task_id": t.ID, "request_id": q.ID, "state": q.State}
	if q.Decision != nil {
		detail["decision"] = q.Decision
	}
	doc, err := json.Marshal(detail)
	return receiptFor(t, q.RunID, ports.EffectApplied, doc), err
}

func (a *Local) InputAdd(ctx context.Context, c ports.Caller, req ports.InputAddRequest) (ports.InputRecord, error) {
	var out ports.InputRecord
	call, cancel := rpc(ctx)
	defer cancel()
	t, other, err := a.selectTask(call, c, ports.OpInputAdd, req.Target)
	if err != nil {
		return out, err
	}
	if other != nil {
		return other.InputAdd(ctx, c, req)
	}
	if req.Key == nil || strings.TrimSpace(req.Text) == "" || len(req.Text) > 8192 || strings.ContainsRune(req.Text, 0) || len(req.Materials) > 8 {
		return out, api(ports.ErrUsage)
	}
	items := make([]map[string]any, 0, len(req.Materials))
	for _, m := range req.Materials {
		item := make(map[string]any)
		if m.Path != nil {
			if !validMaterialPath(*m.Path) {
				return out, api(ports.ErrUsage)
			}
			item["path"] = *m.Path
		}
		if m.Commit != nil {
			if !contract.ValidOID(*m.Commit) {
				return out, api(ports.ErrUsage)
			}
			item["commit"] = *m.Commit
		}
		if len(item) == 0 {
			return out, api(ports.ErrUsage)
		}
		items = append(items, item)
	}
	args := map[string]any{"text": req.Text, "materials": items}
	if s := req.SourceRef; s != nil {
		doc, err := contract.Encode(map[string]any{"version": s.Version, "system": s.System, "project": s.Project, "scope": s.Scope,
			"locator": s.Locator, "checksum": s.Checksum, "applicability": s.Applicability, "witness": s.Witness, "excerpt_sha256": s.ExcerptSHA256})
		if err != nil {
			return out, err
		}
		if req.SourceRef, err = contract.ValidateSourceReference(doc); err != nil {
			return out, err
		}
		args["source_ref"] = doc
	}
	b := t.Summary.Task
	intent, err := mutationIntent(c, ports.OpInputAdd, req.Mutation, t, args)
	if err != nil {
		return out, err
	}
	effect := func(ctx context.Context) (ports.InputRecord, error) {
		return a.Material.AppendInput(ctx, b, c.Principal, c.Origin, req)
	}
	// The storage append checks actor/key, canonical content and task binding
	// before advancing the revision. Retrying this transaction cannot append
	// another record for the same request.
	preflight := func(context.Context) error {
		if a.RejectMaterial == nil {
			return api(ports.ErrUnsupportedCapability)
		}
		raw, err := contract.Encode(args)
		if err != nil {
			return err
		}
		if a.RejectMaterial(raw) {
			return api(ports.ErrInvalidEvidence)
		}
		return nil
	}
	return perform(call, a, intent, preflight, effect, func(ctx context.Context, _ ports.RequestRecord) (ports.InputRecord, error) {
		if err := preflight(ctx); err != nil {
			return out, err
		}
		retained, err := effect(ctx)
		if err != nil {
			return retained, err
		}
		return retain(ctx, a, *intent, retained)
	}, decodeInput(b.ID))
}

func decodeInput(id ports.TaskID) func(ports.JSONDocument) (ports.InputRecord, error) {
	return func(doc ports.JSONDocument) (ports.InputRecord, error) {
		var w struct{ Data json.RawMessage }
		var out ports.InputRecord
		if json.Unmarshal(doc, &w) != nil || json.Unmarshal(w.Data, &out) != nil || out.TaskID != id || out.ID == "" {
			input, err := record.DecodeInput(string(w.Data))
			if err != nil || input.TaskID != id || input.ID == "" {
				return out, api(ports.ErrStateCorrupt)
			}
			return input, nil
		}
		return out, nil
	}
}

func (a *Local) Accept(ctx context.Context, c ports.Caller, req ports.AcceptRequest) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	call, cancel := rpc(ctx)
	defer cancel()
	t, other, err := a.selectTask(call, c, ports.OpAccept, req.Target)
	if err != nil {
		return out, err
	}
	if other != nil {
		return other.Accept(ctx, c, req)
	}
	if req.Binding != nil || len(req.Note) > 64*1024 {
		return out, api(ports.ErrUsage)
	}
	req.Actor, req.ExpectedProduct = c, nil
	args := decisionArguments(req.OccurrenceID, map[string]any{})
	if len(req.Note) > 0 {
		args["attachment_sha256"] = contract.SHA256(req.Note)
	}
	intent, err := mutationIntent(c, ports.OpAccept, req.Mutation, t, args)
	if err != nil {
		return out, err
	}
	return perform(call, a, intent, func(ctx context.Context) error {
		saved, err := a.replayAcceptance(ctx, t.Summary.Task, req)
		if err != nil || saved != nil {
			return err
		}
		return a.checkAcceptance(ctx, t, req)
	}, func(ctx context.Context) (ports.ControlReceipt, error) {
		return a.AcceptStandalone(ctx, t, req)
	}, func(ctx context.Context, _ ports.RequestRecord) (ports.ControlReceipt, error) {
		saved, err := a.replayAcceptance(ctx, t.Summary.Task, req)
		if err != nil {
			return out, err
		}
		if saved == nil {
			return out, api(ports.ErrRequestUnresolved)
		}
		return retain(ctx, a, *intent, *saved)
	}, decodeControl(t.Summary.Task))
}

func (a *Local) SetDrain(ctx context.Context, c ports.Caller, req ports.DrainRequest) (ports.RuntimeReport, error) {
	var out ports.RuntimeReport
	call, cancel := rpc(ctx)
	defer cancel()
	if _, err := a.authorize(call, c, ports.OpRuntimeDrain, nil, nil, nil); err != nil {
		return out, err
	}
	if c.Authority == ports.ClusterAuthority && a.Cluster != nil {
		return a.Cluster.SetDrain(ctx, c, req)
	}
	if c.Authority != ports.LocalAuthority || a.NodeStore {
		return out, api(ports.ErrClusterTaskConfigRequired)
	}
	if req.Mode != ports.Drain && req.Mode != ports.Open {
		return out, api(ports.ErrUsage)
	}
	intent, err := intentFor(c, ports.OpRuntimeDrain, req.Key, map[string]any{"mode": req.Mode}, nil, nil)
	if err != nil {
		return out, err
	}
	return perform(call, a, intent, nil, func(ctx context.Context) (ports.RuntimeReport, error) {
		return a.Control.CommitDrain(ctx, c.Principal, req.Mode)
	}, nil, nil)
}

func (a *Local) SetReviewer(ctx context.Context, c ports.Caller, req ports.ReviewerRequest) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	call, cancel := rpc(ctx)
	defer cancel()
	t, other, err := a.selectTask(call, c, ports.OpSetReviewer, targetOf(req.TaskID))
	if err != nil {
		return out, err
	}
	if other != nil {
		return other.SetReviewer(ctx, c, req)
	}
	if t.Worktree == nil || !trustedLocal(c) {
		return out, api(ports.ErrTaskControlUnsupported)
	}
	return a.ConfigureTaskReviewer(call, t, req)
}

func (a *Local) ConfigureTaskReviewer(ctx context.Context, t ports.TaskRecord, req ports.ReviewerRequest) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	cfg, err := replaceReviewer(t.Reviewer, req)
	if err != nil {
		return out, err
	}
	if err = a.Control.SetReviewer(ctx, t, *cfg); err != nil {
		return out, err
	}
	doc, err := contract.Encode(map[string]any{"reviewer_sha256": cfg.Digest})
	return receiptFor(t.Summary.Task, nil, ports.EffectApplied, doc), err
}

func replaceReviewer(cfg *ports.ReviewerConfig, req ports.ReviewerRequest) (*ports.ReviewerConfig, error) {
	if cfg == nil {
		if req.MemberID != nil {
			return nil, api(ports.ErrUsage)
		}
		base := json.RawMessage(`{"session_mode":"fresh_only","max_review_rounds":10,"checklist":[],"design_docs":[],"allowed_kinds":[]}`)
		cfg = &ports.ReviewerConfig{Document: base}
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(cfg.Document, &raw) != nil {
		return nil, api(ports.ErrStateCorrupt)
	}
	host := raw
	allowed := cfg.AllowedKinds
	var members []map[string]json.RawMessage
	if len(cfg.Members) > 0 {
		if req.MemberID == nil || json.Unmarshal(raw["members"], &members) != nil || len(members) != len(cfg.Members) {
			return nil, api(ports.ErrUsage)
		}
		pos := slices.IndexFunc(cfg.Members, func(m ports.ReviewMemberConfig) bool { return m.ID == *req.MemberID })
		if pos < 0 {
			return nil, api(ports.ErrNotFound)
		}
		host, allowed = members[pos], cfg.Members[pos].AllowedKinds
	} else if req.MemberID != nil {
		return nil, api(ports.ErrUsage)
	}
	kinds := slices.Clone(allowed)
	if !slices.Contains(kinds, req.Agent.Kind) {
		kinds = append(kinds, req.Agent.Kind)
	}
	slices.Sort(kinds)
	allowedDoc, err := contract.Encode(kinds)
	if err != nil {
		return nil, err
	}
	host["allowed_kinds"] = allowedDoc
	agent := map[string]any{"kind": req.Agent.Kind}
	if req.Agent.Model != nil {
		agent["model"] = *req.Agent.Model
	}
	if req.Agent.Effort != nil {
		agent["effort"] = *req.Agent.Effort
	}
	rawAgent, err := contract.Encode(agent)
	if err != nil {
		return nil, err
	}
	host["agent"] = rawAgent
	if members != nil {
		rawMembers, err := contract.Encode(members)
		if err != nil {
			return nil, err
		}
		raw["members"] = rawMembers
	}
	doc, err := contract.Encode(raw)
	if err != nil {
		return nil, err
	}
	return contract.NormalizeReviewerOverride(doc)
}

func (a *Local) Cleanup(ctx context.Context, c ports.Caller, req ports.CleanupRequest) (ports.ControlReceipt, error) {
	call, cancel := rpc(ctx)
	defer cancel()
	t, other, err := a.selectTask(call, c, ports.OpCleanup, targetOf(req.TaskID))
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	if other != nil {
		return other.Cleanup(ctx, c, req)
	}
	if !req.Confirm {
		return ports.ControlReceipt{}, api(ports.ErrUsage)
	}
	return a.removeTaskWorktree(call, t, false)
}

// RemoveTaskWorktree keeps the caller's distributed command unresolved when
// the external removal was attempted and the local transaction did not settle.
func (a *Local) RemoveTaskWorktree(ctx context.Context, t ports.TaskRecord) (ports.ControlReceipt, error) {
	return a.removeTaskWorktree(ctx, t, true)
}

func (a *Local) removeTaskWorktree(ctx context.Context, t ports.TaskRecord, fenced bool) (ports.ControlReceipt, error) {
	tx, ok := a.Control.(ports.WorktreeRemovalTx)
	if !ok || a.Worktrees == nil || a.Products == nil {
		return ports.ControlReceipt{}, api(ports.ErrUnsupportedCapability)
	}
	effect := a.cleanupEffect(t)
	attempted := false
	if fenced {
		remove := effect.Remove
		effect.Remove = func(ctx context.Context, wt ports.Worktree, witness ports.RemovalWitness) error {
			attempted = true
			return remove(ctx, wt, witness)
		}
	}
	if err := tx.RemoveAndRecord(ctx, t, effect); err != nil {
		if attempted {
			return ports.ControlReceipt{}, api(ports.ErrRequestUnresolved)
		}
		return ports.ControlReceipt{}, err
	}
	return receiptFor(t.Summary.Task, nil, ports.EffectApplied, nil), nil
}

func (a *Local) Resolve(ctx context.Context, c ports.Caller, req ports.ResolveRequest) (ports.ControlReceipt, error) {
	call, cancel := rpc(ctx)
	defer cancel()
	_, other, err := a.selectTask(call, c, ports.OpResolve, req.Target)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	if other == nil {
		return ports.ControlReceipt{}, api(ports.ErrTaskControlUnsupported)
	}
	return other.Resolve(ctx, c, req)
}

func (a *Local) ReceiptAck(ctx context.Context, c ports.Caller, req ports.ReceiptAckRequest) (ports.ConsumerPosition, error) {
	call, cancel := rpc(ctx)
	defer cancel()
	_, other, err := a.selectTask(call, c, ports.OpReceiptAck, targetOf(req.ParentID))
	if err != nil {
		return ports.ConsumerPosition{}, err
	}
	if other == nil {
		return ports.ConsumerPosition{}, api(ports.ErrTaskControlUnsupported)
	}
	return other.ReceiptAck(ctx, c, req)
}

var materialPath = regexp.MustCompile(`^[A-Za-z0-9_.-][A-Za-z0-9_./ -]{0,511}$`)

func validMaterialPath(path string) bool {
	if !materialPath.MatchString(path) || strings.HasPrefix(path, "-") {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		part = strings.ToLower(part)
		if strings.HasPrefix(part, ".env.") || slices.Contains([]string{"", ".", "..", ".git", ".codex", ".cursor", ".ato",
			".pi", ".aws", ".ssh", ".claude", ".gemini", ".mcp.json", ".env", ".envrc"}, part) {
			return false
		}
	}
	return true
}
