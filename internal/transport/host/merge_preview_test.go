package host

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func TestMergePreviewReauthorizesCache(t *testing.T) {
	q, row := newCheckWaitFixture(t, checkWaitInspector{})
	ctx := t.Context()
	target := row.Summary.Task
	scope := &stallScope{target: target, revoke: true}
	q.Auth = scope
	kind := ports.EvidenceMergePreview
	req := ports.EvidenceRequest{Section: &kind, Target: ports.TaskTarget{TaskID: target.ID}}

	q.Git = &gitops.Repository{}
	q.Layout.StateRoot = t.TempDir()
	req.Preview = &ports.MergePreviewQuery{Mode: "pair", Cached: true}
	// The denied second authorization must suppress even an unavailable report.
	req.Preview.Left = string(row.Spec.Base)
	req.Preview.Right = "2222222222222222222222222222222222222222"
	q.cachePreview(target.ID, gitops.MergePreviewResult{Status: gitops.PreviewClean, MergePreviewInput: gitops.MergePreviewInput{Mode: gitops.PreviewPair}, Fingerprint: contract.SHA256([]byte("fixture"))})
	out, err := q.Evidence(ctx, auth.LocalCaller(), req)
	if !ports.Is(err, ports.ErrForbidden) || len(out.Document) != 0 {
		t.Fatalf("authorization failure: %s %v", out.Document, err)
	}
}
