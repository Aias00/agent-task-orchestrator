package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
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
		return empty, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	canon, err := contract.CanonicalJSON(payload)
	if err != nil {
		return empty, err
	}
	args, err := contract.Encode(map[string]any{"actor": actor, "task_id": b.ID, "operation": op, "payload": json.RawMessage(canon)})
	if err != nil {
		return empty, err
	}
	intent := ports.RequestIntent{Caller: ports.Caller{Principal: "@node-control", Authority: ports.LocalAuthority, Origin: ports.OriginCLI},
		Operation: op, Key: ports.RequestKey(id), TaskID: &b.ID, Binding: &b, Arguments: args, Digest: contract.SHA256(args)}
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
		return empty, err
	}
	raw, err := json.Marshal(envelope.OK(result))
	if err != nil {
		return empty, err
	}
	retained, err := h.App.Journal.FinishRequest(ctx, intent, raw)
	if err != nil {
		return empty, err
	}
	return controlReceipt(retained.Result, b.ID)
}

func controlReceipt(doc ports.JSONDocument, id ports.TaskID) (ports.ControlReceipt, error) {
	var raw envelope.Result
	var result ports.ControlReceipt
	if json.Unmarshal(doc, &raw) != nil || !raw.OK || raw.SchemaVersion != ports.EnvelopeVersion ||
		json.Unmarshal(raw.Data, &result) != nil || result.Task.ID != id || result.State != ports.EffectApplied {
		return ports.ControlReceipt{}, contract.Error(ports.ErrInvalidEvidence, &id)
	}
	return result, nil
}

func (h *RuntimeHost) ReconcileControl(ctx context.Context, b ports.TaskBinding, kind ports.CommandKind, id ports.CommandID) (*ports.ControlReceipt, error) {
	op := nodeControlOperation(kind)
	if op == "" || !contract.ValidID(string(id), "command") || h.Node == nil || b.Node == nil || *h.Node != *b.Node {
		return nil, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	row, _, err := h.bound(ctx, b)
	if err != nil {
		return nil, err
	}
	journal, ok := h.App.Journal.(interface {
		ObserveNodeControl(context.Context, ports.Operation, ports.CommandID, ports.TaskID) (ports.JSONDocument, bool, error)
	})
	if !ok {
		return nil, contract.Error(ports.ErrUnsupportedCapability, &b.ID)
	}
	doc, exists, err := journal.ObserveNodeControl(ctx, op, id, b.ID)
	if err != nil {
		return nil, err
	}
	if len(doc) == 0 {
		if kind.StandaloneMaintenance() && !exists {
			return &ports.ControlReceipt{Task: b, State: ports.EffectNotIssued}, nil
		}
		switch kind {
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
	result, err := controlReceipt(doc, b.ID)
	return &result, err
}

func (h *RuntimeHost) ReconcileLegacyControl(ctx context.Context, b ports.TaskBinding, j ports.JournalEntry) (*ports.ControlReceipt, error) {
	if h.Node == nil || b.Node == nil || *h.Node != *b.Node || j.Fence.Binding != *h.Node ||
		j.Command.TaskID != j.Fence.TaskID || b.ID != j.LocalTaskID || nodeControlOperation(j.Command.Kind) == "" {
		return nil, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	return h.Queries.Store.LegacyNodeControlReceipt(ctx, b, j)
}

func (h *RuntimeHost) applyNodeEffect(ctx context.Context, b ports.TaskBinding, row ports.TaskRecord, op ports.Operation, actor ports.PrincipalID, key ports.RequestKey, raw ports.JSONDocument) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	var args struct {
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
		if b.Kind != ports.StandaloneTask || args.Product != nil && (args.Occurrence == "" || !contract.ValidProduct(*args.Product)) {
			return out, contract.Error(ports.ErrUsage, &b.ID)
		}
		out, err := h.App.AcceptStandalone(ctx, row, ports.AcceptRequest{Mutation: m, Note: []byte(args.Evidence), OccurrenceID: args.Occurrence, Actor: caller, ExpectedProduct: args.Product})
		out.Task = b
		return out, err
	}
	return out, contract.Error(ports.ErrUnsupportedCapability, &b.ID)
}
