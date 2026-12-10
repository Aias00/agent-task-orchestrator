package ports

import "context"

type projectEvidenceKey struct{}

type projectEvidenceContext struct {
	caller Caller
	link   IssueTaskLink
}

// WithProjectEvidence carries a verified, current issue link to the task
// authority. The authority must still check ownership and repository grants.
func WithProjectEvidence(ctx context.Context, caller Caller, link IssueTaskLink) context.Context {
	return context.WithValue(ctx, projectEvidenceKey{}, projectEvidenceContext{caller, link})
}

func ProjectEvidence(ctx context.Context, caller Caller) (IssueTaskLink, bool) {
	g, ok := ctx.Value(projectEvidenceKey{}).(projectEvidenceContext)
	return g.link, ok && caller == g.caller && g.link.Shared && g.link.Primary
}

// PermittedProjectEvidence limits delegated access to read-only task evidence.
func PermittedProjectEvidence(op Operation) bool {
	switch op {
	case OpActivity, OpStatus, OpTaskSurface, OpDiff, OpTrace, OpReviews, OpEvidence, OpArtifact, OpArtifactRead, OpBinding:
		return true
	default:
		return false
	}
}
