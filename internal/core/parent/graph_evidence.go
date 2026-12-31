package parent

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// WithRepairEvidence configures the collaboration entry point without
// changing the engine concurrently used by the scheduler.
func (e Engine) WithRepairEvidence(queries ports.TaskQueries, auth ports.Authorizer) *Engine {
	e.repairQueries, e.repairAuth = queries, auth
	return &e
}

// verifyRepairSource reuses the host-verified overview. Call it both for a
// proposal and inside the parent lease, after looking up a prior receipt.
func (e *Engine) verifyRepairSource(ctx context.Context, caller ports.Caller, p ports.ParentSnapshot, src ports.FinalRepairSource, affected []string) (ports.SHA256, error) {
	bad := contract.Error(ports.ErrInvalidEvidence, &p.Task.ID)
	stale := contract.Error(ports.ErrStaleRequest, &p.Task.ID)
	final := p.Final
	if src.FinalRun == nil || src.FinalGeneration == nil {
		return "", bad
	}
	if !ports.Equal(final.RunID, src.FinalRun) || final.Generation != *src.FinalGeneration || p.Status != "blocked" || final.State != "blocked" || final.Input.Pending {
		return "", stale
	}
	if e.repairQueries == nil || e.repairAuth == nil {
		return "", contract.Error(ports.ErrUnsupportedCapability, &p.Task.ID)
	}
	if !MemberStatusAllowed(ctx, e.repairAuth, caller, final) || !MemberEvidenceAllowed(ctx, e.repairAuth, caller, final) ||
		!memberReadAllowed(ctx, e.repairAuth, caller, final, ports.OpInputList) {
		return "", contract.Error(ports.ErrForbidden, &p.Task.ID)
	}
	for _, member := range p.Children {
		if !MemberStatusAllowed(ctx, e.repairAuth, caller, member) || !MemberEvidenceAllowed(ctx, e.repairAuth, caller, member) ||
			slices.Contains(affected, member.Task.ChildName) && !memberReadAllowed(ctx, e.repairAuth, caller, member, ports.OpInputList) {
			return "", contract.Error(ports.ErrForbidden, &p.Task.ID)
		}
	}
	view, err := e.repairQueries.Status(ctx, caller, ports.StatusRequest{Target: ports.TaskTarget{TaskID: p.Task.ID}, Overview: true})
	if err != nil {
		return "", err
	}
	live := view.Parent
	if live == nil || live.Task.ID != p.Task.ID || live.Stop || live.Epoch != p.Epoch || live.Definition.Digest != p.Definition.Digest ||
		live.Final.Task.ID != final.Task.ID || !bytes.Equal(live.Document, p.Document) {
		return "", stale
	}
	if src.ReceiptID != "" {
		if src.ParentCriterion == "" || src.ReviewID != "" || src.GroupID != "" || src.FindingID != "" {
			return "", bad
		}
		for _, criterion := range view.RequirementCoverage {
			if criterion.ID != src.ParentCriterion || criterion.Kind != ports.CommandCriterion {
				continue
			}
			check := criterion.FinalEvidence
			if check == nil || check.TaskID != final.Task.ID || check.CriterionID != criterion.ID ||
				check.Status != "failed" || check.Source != ports.ProofHostCheck || check.ReceiptID != src.ReceiptID ||
				!ports.Equal(check.RunID, final.RunID) || !ports.Equal(check.Generation, &final.Generation) {
				return "", bad
			}
			witness, ok := live.RequirementChecks[check.ReceiptID]
			if !ok || witness.TaskID != final.Task.ID || witness.CriterionID != criterion.ID || !contract.ValidProduct(witness.ProductID) {
				return "", bad
			}
			return repairEvidenceDigest(witness)
		}
		return "", bad
	}
	rejection := view.FinalReviewRejection
	if rejection == nil || !contract.ValidProduct(rejection.ProductID) || src.ParentCriterion != "" ||
		(src.ReviewID == "") == (src.GroupID == "") || src.FindingID != "" && !contract.ValidToken(src.FindingID) {
		return "", bad
	}
	section := ports.ReviewFindings
	query := ports.ReviewsRequest{Target: ports.TaskTarget{TaskID: p.Task.ID, ChildTaskID: &final.Task.ID}, Section: &section}
	switch {
	case rejection.ReviewID > 0 && src.ReviewID == strconv.FormatInt(rejection.ReviewID, 10):
		query.ReviewID = &rejection.ReviewID
	case rejection.GroupID > 0 && src.GroupID == strconv.FormatInt(rejection.GroupID, 10):
		query.GroupID = &rejection.GroupID
	default:
		return "", bad
	}
	if !memberReadAllowed(ctx, e.repairAuth, caller, final, ports.OpReviews) {
		return "", contract.Error(ports.ErrForbidden, &p.Task.ID)
	}
	if src.FindingID == "" {
		return repairEvidenceDigest(rejection)
	}
	// Bind an individual finding only to this current review, never to a
	// same-named finding on an old product or a panel member's earlier draft.
	var matched json.RawMessage
	for {
		page, err := e.repairQueries.Reviews(ctx, caller, query)
		if err != nil {
			return "", err
		}
		if page.Section != section {
			return "", bad
		}
		if query.ReviewID != nil {
			var meta struct {
				Run     ports.RunID     `json:"run_id"`
				Product ports.ProductID `json:"product_id"`
			}
			if json.Unmarshal(page.Metadata, &meta) != nil || meta.Run != *final.RunID || meta.Product != rejection.ProductID {
				return "", bad
			}
		}
		for _, raw := range page.Items {
			var item struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(raw, &item) != nil || item.ID == "" {
				return "", bad
			}
			if item.ID == src.FindingID {
				if matched != nil {
					return "", bad
				}
				matched = raw
			}
		}
		if !page.HasMore {
			break
		}
		if len(page.Items) == 0 || page.NextCursor == nil || *page.NextCursor <= 0 ||
			query.Page.Cursor != nil && *page.NextCursor <= *query.Page.Cursor {
			return "", bad
		}
		query.Page.Cursor = page.NextCursor
	}
	if matched == nil {
		return "", bad
	}
	return repairEvidenceDigest([]any{rejection, matched})
}

func repairEvidenceDigest(v any) (ports.SHA256, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return contract.SHA256(raw), nil
}
