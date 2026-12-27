package host

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (h *RuntimeHost) PrepareRecheck(ctx context.Context, row ports.TaskRecord, checksOnly bool) (ports.RunPreparation, error) {
	if h.Node == nil || row.Summary.Task.Node == nil || *h.Node != *row.Summary.Task.Node {
		return ports.RunPreparation{}, contract.Error(ports.ErrBindingChanged, &row.Summary.Task.ID)
	}
	if row.WorktreeState != "present" {
		return ports.RunPreparation{}, contract.Error(ports.ErrNotResumable, &row.Summary.Task.ID)
	}
	return h.App.PrepareRecheck(ctx, row, checksOnly)
}

func (h *RuntimeHost) applyMaintenance(ctx context.Context, b ports.TaskBinding, row ports.TaskRecord, kind ports.CommandKind, id ports.CommandID, raw ports.JSONDocument) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	if b.Kind != ports.StandaloneTask || row.Summary.Task.Kind != ports.StandaloneTask {
		return out, contract.Error(ports.ErrParentTaskControl, &b.ID)
	}
	row.Summary.Task = b
	switch kind {
	case ports.CommandLand:
		var args struct {
			Push          bool            `json:"push"`
			ForceReview   bool            `json:"force_review"`
			Run           ports.RunID     `json:"_run_id"`
			Product       ports.ProductID `json:"_product_id"`
			InputRevision *ports.Revision `json:"_input_revision"`
			InputSHA      ports.SHA256    `json:"_input_sha256"`
		}
		if json.Unmarshal(raw, &args) != nil || !contract.ValidID(string(args.Run), "run") {
			return out, contract.Error(ports.ErrUsage, &b.ID)
		}
		req := ports.LandRequest{TaskID: b.ID, Push: args.Push, ForceReview: args.ForceReview}
		if args.Product != "" && (row.Product == nil || row.Product.ID != args.Product) {
			return out, contract.Error(ports.ErrProductChanged, &b.ID)
		}
		if args.InputRevision != nil {
			if *args.InputRevision < 0 || !contract.ValidSHA(args.InputSHA) {
				return out, contract.Error(ports.ErrInvalidEvidence, &b.ID)
			}
			req.ExpectedInputs = &ports.InputSnapshot{Revision: *args.InputRevision, Digest: args.InputSHA}
		}
		if args.InputRevision == nil && (args.InputSHA != "" || row.Product != nil && row.Product.InputRevision != nil && *row.Product.InputRevision > 0) {
			return out, contract.Error(ports.ErrInputPending, &b.ID)
		}
		return h.App.LandStandalone(ctx, row, req, &args.Run)
	case ports.CommandCleanup:
		var args struct {
			Confirm bool `json:"confirm"`
		}
		if json.Unmarshal(raw, &args) != nil || !args.Confirm {
			return out, contract.Error(ports.ErrUsage, &b.ID)
		}
		return h.App.RemoveTaskWorktree(ctx, row)
	case ports.CommandAsk:
		var args struct {
			Kind         string  `json:"kind"`
			Question     string  `json:"question"`
			Reason       string  `json:"reason"`
			Continuation *string `json:"continuation"`
			PurposeRef   *string `json:"purpose_ref"`
		}
		if json.Unmarshal(raw, &args) != nil {
			return out, contract.Error(ports.ErrUsage, &b.ID)
		}
		qid, err := contract.CommandQuestionID(id)
		if err != nil {
			return out, err
		}
		q, err := h.App.OpenTaskQuestion(ctx, b.ID, qid, ports.AskRequest{TaskID: b.ID, Kind: args.Kind,
			Question: args.Question, Reason: args.Reason, Continuation: args.Continuation, PurposeRef: args.PurposeRef})
		if err != nil {
			return out, err
		}
		return questionControlReceipt(b, q)
	case ports.CommandSetReviewer:
		var args struct {
			Kind     ports.ProviderKind `json:"kind"`
			MemberID *string            `json:"member_id"`
			Model    *string            `json:"model"`
			Effort   *string            `json:"effort"`
			Evidence *string            `json:"evidence"`
		}
		if json.Unmarshal(raw, &args) != nil || row.WorktreeState != "present" {
			return out, contract.Error(ports.ErrUsage, &b.ID)
		}
		return h.App.ConfigureTaskReviewer(ctx, row, ports.ReviewerRequest{TaskID: b.ID, MemberID: args.MemberID, Evidence: args.Evidence,
			Agent: ports.AgentSelection{Kind: args.Kind, Model: args.Model, Effort: args.Effort}})
	default:
		return out, contract.Error(ports.ErrUnsupportedCapability, &b.ID)
	}
}

func questionControlReceipt(b ports.TaskBinding, q ports.Question) (ports.ControlReceipt, error) {
	if q.TaskID != b.ID || q.ID == "" {
		return ports.ControlReceipt{}, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	doc, err := contract.Encode(map[string]any{"request_id": q.ID, "run_id": q.RunID})
	return ports.ControlReceipt{Task: b, RunID: q.RunID, State: ports.EffectApplied, Detail: doc}, err
}
