package parent

import (
	"bytes"
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// ReadFinalReviewRejection locates a review only while its rejection still
// binds the current final checkpoint and the execution host's checkout.
func ReadFinalReviewRejection(ctx context.Context, p ports.ParentSnapshot, authority ports.ParentAuthority,
	auth ports.Authorizer, caller ports.Caller, observe func(ports.ChildSnapshot) *ports.StatusView,
) *ports.FinalReviewRejection {
	final := p.Final
	reviewer := p.Definition.Spec.Reviewer
	fields := record.Get[record.Object](record.Object{"final": final.Document}, "final")
	if p.Stop || p.Status != "blocked" || final.State != "blocked" || final.RunID == nil ||
		final.Manifest == nil || final.Input.Pending || reviewer == nil ||
		record.Get[string](fields, "error") != "REVIEW_CHANGES_REQUESTED" ||
		!MemberStatusAllowed(ctx, auth, caller, final) ||
		!memberReadAllowed(ctx, auth, caller, final, ports.OpEvidence) {
		return nil
	}
	def := task.FinalDefinition(p.Definition)
	members := make(map[string]ports.ChildSnapshot, len(p.Children))
	for _, member := range p.Children {
		members[member.Task.ChildName] = member
	}
	if !currentRequirementPins(final.Manifest, def.DependsOn, members) {
		return nil
	}
	view := observe(final)
	if !requirementProductMatches(final, def.Spec, view) {
		return nil
	}
	status := record.Get[record.Object](record.Object{"status": view.Document}, "status")
	review := record.Get[record.Object](status, "review")
	if len(reviewer.Members) > 0 {
		review = record.Get[record.Object](status, "review_panel")
	}
	// StatusReviews checks the persisted run, product and effective reviewer digest.
	if !record.Get[bool](review, "current") || record.Get[string](review, "verdict") != "request_changes" ||
		record.Get[ports.RunID](review, "run_id") != *final.RunID ||
		record.Get[ports.ProductID](review, "product_id") != view.RequirementProduct.ID {
		return nil
	}
	result := ports.FinalReviewRejection{ProductID: view.RequirementProduct.ID}
	if len(reviewer.Members) > 0 {
		result.GroupID = record.Get[int64](review, "group_id")
		if result.GroupID < 1 || record.Get[string](review, "state") != "completed" {
			return nil
		}
	} else {
		result.ReviewID = record.Get[int64](review, "review_id")
		if result.ReviewID < 1 {
			return nil
		}
	}
	latest, err := authority.Parent(ctx, p.Task.ID)
	if err != nil || latest.Epoch != p.Epoch || latest.Stop != p.Stop ||
		latest.Definition.Digest != p.Definition.Digest || !bytes.Equal(latest.Document, p.Document) {
		return nil
	}
	return &result
}
