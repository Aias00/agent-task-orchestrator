package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func nodeControlOperation(kind ports.CommandKind) ports.Operation {
	switch kind {
	case ports.CommandAnswer:
		return ports.OpAnswer
	case ports.CommandRecover:
		return ports.OpRecover
	case ports.CommandAccept:
		return ports.OpAccept
	case ports.CommandLand, ports.CommandAsk, ports.CommandCleanup, ports.CommandSetReviewer:
		return ports.Operation(kind)
	default:
		return ""
	}
}

func nodeControlIntent(b ports.TaskBinding, op ports.Operation, id ports.CommandID, actor ports.PrincipalID, payload ports.JSONDocument) (ports.RequestIntent, error) {
	canon, err := contract.CanonicalJSON(payload)
	if err != nil {
		return ports.RequestIntent{}, err
	}
	args, err := contract.Encode(map[string]any{"actor": actor, "task_id": b.ID, "operation": op, "payload": json.RawMessage(canon)})
	if err != nil {
		return ports.RequestIntent{}, err
	}
	return ports.RequestIntent{Caller: ports.Caller{Principal: "@node-control", Authority: ports.LocalAuthority, Origin: ports.OriginCLI},
		Operation: op, Key: ports.RequestKey(id), TaskID: &b.ID, Binding: &b, Arguments: args, Digest: contract.SHA256(args)}, nil
}

func (h *RuntimeHost) ApplyControl(ctx context.Context, b ports.TaskBinding, kind ports.CommandKind, id ports.CommandID, actor ports.PrincipalID, payload ports.JSONDocument) (ports.ControlReceipt, error) {
	var empty ports.ControlReceipt
	op := nodeControlOperation(kind)
	if op == "" || !contract.ValidID(string(id), "command") || actor == "" || h.Node == nil || b.Node == nil || *h.Node != *b.Node {
		return empty, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	row, _, err := h.bound(ctx, b)
	if err != nil {
		return empty, err
	}
	if row.Origin.Kind != "cluster" && row.Origin.Kind != "cluster_host_git" && row.Origin.Kind != "child_task" && row.Origin.Kind != "api" {
		owner, err := h.Queries.Store.MigratedExecutionOwner(ctx, b)
		if err != nil {
			return empty, err
		}
		if owner == "" || owner != b.Owner {
			return empty, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
	}
	intent, err := nodeControlIntent(b, op, id, actor, payload)
	if err != nil {
		return empty, err
	}
	record, fresh, err := h.App.Journal.BeginRequest(ctx, intent)
	if err != nil {
		return empty, err
	}
	if !fresh {
		if record.State != ports.EffectApplied {
			return empty, contract.Error(ports.ErrRequestUnresolved, &b.ID)
		}
		return controlReceipt(record.Result, b.ID)
	}
	var result ports.ControlReceipt
	if kind.StandaloneMaintenance() {
		result, err = h.applyMaintenance(ctx, b, row, kind, id, payload)
	} else {
		result, err = h.applyNodeEffect(ctx, b, row, op, actor, intent.Key, payload)
	}
	if err != nil {
		if b.ParentID == nil || (kind != ports.CommandAnswer && kind != ports.CommandRecover) ||
			!(ports.Is(err, ports.ErrStaleRequest) || ports.Is(err, ports.ErrDecisionConflict)) {
			return empty, err
		}
		// Both errors precede the effect or roll the transaction back.
		_, active, readErr := h.bound(ctx, b)
		if readErr != nil {
			return empty, readErr
		}
		result = ports.ControlReceipt{Task: b, RunID: runID(active), State: ports.EffectRejected}
	}
	return h.finishNodeControl(ctx, intent, result)
}

func (h *RuntimeHost) finishNodeControl(ctx context.Context, intent ports.RequestIntent, result ports.ControlReceipt) (ports.ControlReceipt, error) {
	raw, err := json.Marshal(envelope.OK(result))
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	retained, err := h.App.Journal.FinishRequest(ctx, intent, raw)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	return controlReceipt(retained.Result, result.Task.ID)
}

func controlReceipt(doc ports.JSONDocument, id ports.TaskID) (ports.ControlReceipt, error) {
	var raw envelope.Result
	var result ports.ControlReceipt
	if json.Unmarshal(doc, &raw) != nil || !raw.OK || raw.SchemaVersion != ports.EnvelopeVersion ||
		json.Unmarshal(raw.Data, &result) != nil || result.Task.ID != id || (result.State != ports.EffectApplied && (result.Task.ParentID == nil ||
		result.State != ports.EffectNotIssued && result.State != ports.EffectRejected)) {
		return ports.ControlReceipt{}, contract.Error(ports.ErrInvalidEvidence, &id)
	}
	return result, nil
}

func (h *RuntimeHost) ReconcileControl(ctx context.Context, b ports.TaskBinding, kind ports.CommandKind, id ports.CommandID, actor ports.PrincipalID, payload ports.JSONDocument, priorRun *ports.RunID) (*ports.ControlReceipt, error) {
	op := nodeControlOperation(kind)
	if op == "" || !contract.ValidID(string(id), "command") || actor == "" || h.Node == nil || b.Node == nil || *h.Node != *b.Node {
		return nil, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	row, active, err := h.bound(ctx, b)
	if err != nil {
		return nil, err
	}
	intent, err := nodeControlIntent(b, op, id, actor, payload)
	if err != nil {
		return nil, err
	}
	saved, err := h.App.Journal.FindRequest(ctx, intent)
	if err != nil {
		return nil, err
	}
	if saved == nil || saved.State != ports.EffectApplied {
		// Control admission precedes every decision write. The task lock
		// excludes an in-flight admission while the node journal is reconciled.
		if saved == nil && (kind == ports.CommandAnswer || kind == ports.CommandAccept || b.ParentID != nil && kind == ports.CommandRecover) {
			if priorRun == nil || !sameRunID(runID(active), priorRun) {
				return nil, nil
			}
			if b.ParentID == nil {
				var args nodeEffectArgs
				if b.Kind != ports.StandaloneTask || row.Summary.Task.Kind != b.Kind || json.Unmarshal(payload, &args) != nil {
					return nil, nil
				}
				switch kind {
				case ports.CommandAnswer:
					q, err := h.App.Rows.Question(ctx, args.Question)
					if err != nil {
						return nil, err
					}
					if q.ID != args.Question || q.TaskID != b.ID || !sameRunID(q.RunID, priorRun) || q.State != "open" ||
						q.Answer != nil || q.Decision != nil || args.Occurrence != "" && (q.Occurrence == nil || args.Occurrence != q.Occurrence.ID) {
						return nil, nil
					}
				case ports.CommandAccept:
					if args.Occurrence != "" {
						decision := task.ProductDecision(row, priorRun)
						if decision == nil || args.Occurrence != decision.ID {
							return nil, nil
						}
					} else if args.Run == "" {
						return nil, nil
					}
					if row.Summary.State != "completed" || row.Acceptance != nil || row.Product == nil || args.Product == nil ||
						row.Product.ID != *args.Product || row.Product.Run.Task.ID != b.ID ||
						row.Product.Run.RunID != *priorRun || args.Run != "" && args.Run != *priorRun || row.Product.Base != row.Spec.Base {
						return nil, nil
					}
				}
			}
			return &ports.ControlReceipt{Task: b, RunID: priorRun, State: ports.EffectNotIssued}, nil
		}
		if (kind.StandaloneMaintenance() || kind == ports.CommandRecover) && saved == nil {
			return &ports.ControlReceipt{Task: b, State: ports.EffectNotIssued}, nil
		}
		switch kind {
		case ports.CommandAnswer, ports.CommandAccept, ports.CommandRecover:
			if saved != nil {
				return h.reconcileNodeEffect(ctx, b, intent, actor, payload, row, runID(active), priorRun)
			}
		case ports.CommandCleanup:
			if row.WorktreeState == "removed" {
				return &ports.ControlReceipt{Task: b, State: ports.EffectApplied}, nil
			}
		case ports.CommandAsk:
			qid, err := contract.CommandQuestionID(id)
			if err != nil {
				return nil, err
			}
			q, err := h.App.Rows.Question(ctx, qid)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			r, err := questionControlReceipt(b, q)
			return &r, err
		}
		return nil, nil
	}
	result, err := controlReceipt(saved.Result, b.ID)
	return &result, err
}

type nodeEffectArgs struct {
	Question         ports.RequestID   `json:"question_id"`
	Answer           string            `json:"answer"`
	Run              ports.RunID       `json:"run_id"`
	Token            ports.SHA256      `json:"recovery_token"`
	EvidenceSHA      ports.SHA256      `json:"evidence_sha256"`
	Evidence         string            `json:"evidence"`
	Product          *ports.ProductID  `json:"product_id"`
	Occurrence       string            `json:"occurrence_id"`
	Origin           ports.Origin      `json:"_decision_origin"`
	ParentRun        *ports.RunID      `json:"_run_id"`
	ParentGeneration *ports.Generation `json:"_generation"`
}

func (h *RuntimeHost) reconcileNodeEffect(ctx context.Context, b ports.TaskBinding, intent ports.RequestIntent, actor ports.PrincipalID, payload ports.JSONDocument, row ports.TaskRecord, active, priorRun *ports.RunID) (*ports.ControlReceipt, error) {
	var args nodeEffectArgs
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	var saved *ports.ControlReceipt
	var err error
	switch intent.Operation {
	case ports.OpAnswer:
		saved, err = h.reconcileNodeAnswer(ctx, b, actor, intent.Key, args, active, priorRun)
	case ports.OpAccept:
		if args.Run != "" && args.Product != nil {
			if row.Product == nil || row.Product.ID != *args.Product || row.Product.Run.RunID != args.Run {
				return nil, nil
			}
			args.Product = nil
		}
		if args.Occurrence == "" {
			saved, err = reconcileNodeAcceptance(b, row, active, priorRun, args)
		} else if rows, ok := h.App.Rows.(ports.DecisionRows); ok {
			saved, err = rows.ReplayAcceptance(ctx, b.ID, ports.AcceptRequest{
				OccurrenceID: args.Occurrence, Note: []byte(args.Evidence), ExpectedProduct: args.Product,
			})
		}
	case ports.OpRecover:
		rows, ok := h.App.Runs.(interface {
			ReadRecoveryReceipt(context.Context, ports.RecoveryResolution) (*ports.ControlReceipt, error)
		})
		if ok {
			saved, err = rows.ReadRecoveryReceipt(ctx, ports.RecoveryResolution{
				Run: ports.RunBinding{Task: b, RunID: args.Run}, Token: args.Token, Evidence: args.EvidenceSHA, Actor: actor,
			})
			if err == nil && saved == nil && b.ParentID != nil && priorRun != nil && sameRunID(active, priorRun) &&
				args.Run == *priorRun && contract.ValidSHA(args.Token) && contract.ValidSHA(args.EvidenceSHA) {
				// A missing matching receipt alone can also mean a different
				// operator reconciled the run. Require the original open token.
				doc, e := h.Queries.Store.RecoveryEvidence(ctx, b.ID, args.Run)
				if e != nil {
					return nil, e
				}
				var pending nodeEffectArgs
				if json.Unmarshal(doc, &pending) == nil && pending.Run == args.Run && pending.Token == args.Token {
					saved = &ports.ControlReceipt{Task: b, RunID: priorRun, State: ports.EffectNotIssued}
				}
			}
		}
	}
	if err != nil || saved == nil {
		return nil, err
	}
	saved.Task = b
	result, err := h.finishNodeControl(ctx, intent, *saved)
	return &result, err
}

func reconcileNodeAcceptance(b ports.TaskBinding, row ports.TaskRecord, active, priorRun *ports.RunID, args nodeEffectArgs) (*ports.ControlReceipt, error) {
	r, p := row.Acceptance, row.Product
	if b.Kind != ports.StandaloneTask || args.Product != nil || priorRun == nil || !sameRunID(priorRun, active) ||
		r == nil || r.Task.ID != b.ID || r.State != ports.EffectApplied || !sameRunID(r.RunID, priorRun) ||
		p == nil || p.Run.Task.ID != b.ID || p.Run.RunID != *priorRun || p.Base != row.Spec.Base {
		return nil, nil
	}
	var detail struct {
		Disposition string          `json:"disposition"`
		Run         ports.RunID     `json:"run_id"`
		Product     ports.ProductID `json:"product_id"`
		Base        ports.GitOID    `json:"base_commit"`
		Attachment  *ports.SHA256   `json:"attachment_sha256"`
	}
	if err := json.Unmarshal(r.Detail, &detail); err != nil {
		return nil, err
	}
	if detail.Disposition != "accepted" || detail.Run != *priorRun || detail.Product != p.ID || detail.Base != row.Spec.Base {
		return nil, nil
	}
	if args.Evidence == "" {
		if detail.Attachment != nil {
			return nil, nil
		}
	} else if detail.Attachment == nil || *detail.Attachment != contract.SHA256([]byte(args.Evidence)) {
		return nil, nil
	}
	return r, nil
}

func (h *RuntimeHost) reconcileNodeAnswer(ctx context.Context, b ports.TaskBinding, actor ports.PrincipalID, key ports.RequestKey, args nodeEffectArgs, active, priorRun *ports.RunID) (*ports.ControlReceipt, error) {
	q, err := h.App.Rows.Question(ctx, args.Question)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if b.ParentID != nil && priorRun != nil && sameRunID(active, priorRun) &&
		q.TaskID == b.ID && sameRunID(q.RunID, priorRun) && q.State == "open" && q.Decision == nil && q.Answer == nil {
		return &ports.ControlReceipt{Task: b, RunID: priorRun, State: ports.EffectNotIssued}, nil
	}
	// The question and its decision event were committed together. Require
	// the original writer's request key before settling the interrupted intent.
	if q.TaskID != b.ID || q.State != "answered" || q.ResolvedAt == nil || q.Answer == nil || *q.Answer != args.Answer ||
		q.Occurrence == nil || !task.AnswerRecordedBy(q, actor, &key) || q.Decision.Origin != args.Origin ||
		q.Decision.Occurrence.ID != q.Occurrence.ID || (args.Occurrence != "" && q.Occurrence.ID != args.Occurrence) ||
		q.Occurrence.TaskID != b.ID || q.Occurrence.QuestionID != q.ID || !sameRunID(q.Occurrence.RunID, q.RunID) ||
		(b.ParentID != nil && args.ParentGeneration != nil && (!sameRunID(q.RunID, args.ParentRun) ||
			q.Occurrence.Generation != nil && *q.Occurrence.Generation != *args.ParentGeneration)) {
		return nil, nil
	}
	result, err := answerControlReceipt(b, q, actor, key)
	return &result, err
}

func answerControlReceipt(b ports.TaskBinding, q ports.Question, actor ports.PrincipalID, key ports.RequestKey) (ports.ControlReceipt, error) {
	var at *float64
	if q.ResolvedAt != nil {
		t := float64(q.ResolvedAt.UnixNano()) / 1e9
		at = &t
	}
	receipt := map[string]any{"request_id": q.ID, "task_id": q.TaskID, "state": q.State, "answered_at": at}
	if q.Decision != nil {
		receipt["decision"] = q.Decision
		receipt["answer_recorded_by_request"] = task.AnswerRecordedBy(q, actor, &key)
	}
	detail, err := json.Marshal(receipt)
	return ports.ControlReceipt{Task: b, RunID: q.RunID, State: ports.EffectApplied, Detail: detail}, err
}

func (h *RuntimeHost) applyNodeEffect(ctx context.Context, b ports.TaskBinding, row ports.TaskRecord, op ports.Operation, actor ports.PrincipalID, key ports.RequestKey, raw ports.JSONDocument) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	var args nodeEffectArgs
	if json.Unmarshal(raw, &args) != nil {
		return out, contract.Error(ports.ErrUsage, &b.ID)
	}
	if row.Stop && op != ports.OpRecover && args.Occurrence == "" && !(op == ports.OpAnswer && b.ParentID != nil) {
		return out, contract.Error(ports.ErrStopped, &b.ID)
	}
	caller := ports.Caller{Principal: actor, Origin: args.Origin}
	m := ports.Mutation{Target: ports.TaskTarget{TaskID: b.ID}}
	switch op {
	case ports.OpAnswer:
		if !contract.ValidID(string(args.Question), "request") || strings.TrimSpace(args.Answer) == "" {
			return out, contract.Error(ports.ErrUsage, &b.ID)
		}
		q, err := h.App.Rows.Question(ctx, args.Question)
		if err != nil {
			return out, err
		}
		if q.TaskID != b.ID {
			return out, contract.Error(ports.ErrNotFound, &b.ID)
		}
		if q.State == "open" {
			if b.ParentID == nil && row.Stop {
				return out, contract.Error(ports.ErrStopped, &b.ID)
			}
			if b.ParentID != nil && args.ParentGeneration != nil && (!sameRunID(q.RunID, args.ParentRun) ||
				q.Occurrence != nil && q.Occurrence.Generation != nil && *q.Occurrence.Generation != *args.ParentGeneration) {
				return out, contract.Error(ports.ErrStaleRequest, &b.ID)
			}
		}
		m.Key = &key
		answer := ports.AnswerRequest{Mutation: m, QuestionID: args.Question, Answer: args.Answer, Actor: caller, OccurrenceID: args.Occurrence}
		q, err = h.App.Control.RecordAnswer(ctx, b.ID, answer)
		if err != nil {
			return out, err
		}
		return answerControlReceipt(b, q, actor, key)
	case ports.OpRecover:
		if !contract.ValidID(string(args.Run), "run") || !contract.ValidSHA(args.Token) || !contract.ValidSHA(args.EvidenceSHA) {
			return out, contract.Error(ports.ErrUsage, &b.ID)
		}
		r, err := h.App.Rows.Run(ctx, args.Run)
		if err != nil {
			return out, err
		}
		if r.Binding.Task.ID != b.ID {
			return out, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		r.Binding.Task = b
		return h.App.Runs.RecordRecovery(ctx, ports.RecoveryResolution{Run: r.Binding, Token: args.Token, Evidence: args.EvidenceSHA, Actor: actor})
	case ports.OpAccept:
		if b.Kind != ports.StandaloneTask || args.Product != nil && !contract.ValidProduct(*args.Product) {
			return out, contract.Error(ports.ErrUsage, &b.ID)
		}
		req := ports.AcceptRequest{Mutation: m, Note: []byte(args.Evidence), OccurrenceID: args.Occurrence, Actor: caller}
		if args.Run != "" {
			if args.Product == nil {
				return out, contract.Error(ports.ErrUsage, &b.ID)
			}
			req.Binding = &ports.AcceptanceBinding{ProductID: *args.Product, RunID: args.Run}
		} else if args.Product != nil {
			if args.Occurrence == "" {
				return out, contract.Error(ports.ErrUsage, &b.ID)
			}
			req.ExpectedProduct = args.Product
		}
		out, err := h.App.AcceptStandalone(ctx, row, req)
		out.Task = b
		return out, err
	}
	return out, contract.Error(ports.ErrUnsupportedCapability, &b.ID)
}
