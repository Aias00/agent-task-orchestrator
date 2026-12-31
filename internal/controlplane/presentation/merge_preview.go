package presentation

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func ScopeEvidence(ctx context.Context, auth ports.Authorizer, c ports.Caller, b ports.TaskBinding, p ports.ParentSnapshot) (ports.EvidenceView, error) {
	members := map[string]ports.TaskID{}
	for _, member := range p.Children {
		if !parent.MemberEvidenceAllowed(ctx, auth, c, member) {
			return ports.EvidenceView{}, contract.Error(ports.ErrForbidden, nil)
		}
		members[member.Task.ChildName] = member.Task.ID
	}
	doc, err := json.Marshal(map[string]any{"members": members, "scope_comparisons": contract.CompareChildren(p.Definition.Children)})
	return ports.EvidenceView{Target: b, Section: ports.EvidenceMergePreview, Document: doc}, err
}

func MergeEvidence(b ports.TaskBinding, report *gitops.MergePreviewResult, cached, stale bool) (ports.EvidenceView, error) {
	// RepoKey is the absolute common Git directory. Only its digest is public.
	type public struct {
		*gitops.MergePreviewResult
		Repository ports.SHA256         `json:"repository,omitempty"`
		Status     gitops.PreviewStatus `json:"status"`
		Cached     bool                 `json:"cached"`
		Stale      bool                 `json:"stale"`
	}
	result := public{Cached: cached, Stale: stale, Status: gitops.PreviewUnavailable}
	if report != nil && !stale && report.ValidEvidence() && !report.Stale(&report.MergePreviewInput) {
		result.MergePreviewResult = report
		result.Repository = contract.SHA256([]byte(report.Repository))
		result.Status = report.Status
	}
	doc, err := json.Marshal(map[string]any{"merge_preview": result})
	return ports.EvidenceView{Target: b, Section: ports.EvidenceMergePreview, Document: doc}, err
}

// RelayMergeEvidence treats an RPC reply as untrusted wire data. Reconstruct
// the public DTO so extra fields and unverifiable paths cannot escape.
func RelayMergeEvidence(target ports.TaskBinding, data ports.JSONDocument, expected gitops.MergePreviewInput, cached bool) (ports.EvidenceView, error) {
	hide := func(stale bool) (ports.EvidenceView, error) { return MergeEvidence(target, nil, cached, stale) }
	var body struct {
		Report json.RawMessage `json:"merge_preview"`
	}
	var flags struct {
		Cached *bool `json:"cached"`
		Stale  *bool `json:"stale"`
	}
	if json.Unmarshal(data, &body) != nil || json.Unmarshal(body.Report, &flags) != nil ||
		flags.Cached == nil || *flags.Cached != cached || flags.Stale == nil {
		return hide(cached)
	}
	if *flags.Stale {
		return hide(true)
	}
	r, err := gitops.DecodePreview(body.Report)
	if err != nil || string(r.Repository) != string(contract.SHA256([]byte(expected.Repository))) {
		return hide(cached)
	}
	// Only the executing node can derive its current Git policy. Everything
	// else is independently pinned by the controller's authorized request.
	expected.Policy = r.Policy
	r.Repository = expected.Repository
	if r.Stale(&expected) {
		return hide(true)
	}
	return MergeEvidence(target, &r, cached, false)
}
