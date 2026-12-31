package parent

import (
	"context"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type repairEvidenceFixture struct {
	ports.TaskQueries
	store    *memParentAuthority
	product  ports.ProductID
	hide     ports.TaskID
	review   *ports.FinalReviewRejection
	repeated bool
}

func (q *repairEvidenceFixture) Authorize(_ context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if r.Task != nil && q.hide != r.Task.TaskID {
		for _, child := range append(append([]ports.ChildSnapshot{}, q.store.snapshot.Children...), q.store.snapshot.Final) {
			if child.Task.ID == r.Task.TaskID {
				return ports.AuthorizedScope{Task: &child.Task}, nil
			}
		}
	}
	return ports.AuthorizedScope{}, contract.Error(ports.ErrForbidden, nil)
}

func (q *repairEvidenceFixture) Status(_ context.Context, _ ports.Caller, r ports.StatusRequest) (ports.StatusView, error) {
	p := q.store.snapshot
	if r.Target.TaskID != p.Task.ID || !r.Overview {
		return ports.StatusView{}, contract.Error(ports.ErrUsage, nil)
	}
	const receipt = "check-empty-csv"
	const criterion = "csv_header"
	final := p.Final
	p.RequirementChecks = map[string]ports.RequirementVerification{receipt: {TaskID: final.Task.ID, ProductID: q.product, CriterionID: criterion}}
	return ports.StatusView{Parent: &p, FinalReviewRejection: q.review, RequirementCoverage: []ports.RequirementCoverage{
		{ID: criterion, Kind: ports.CommandCriterion, FinalEvidence: &ports.RequirementEvidence{TaskID: final.Task.ID, CriterionID: criterion,
			Status: "failed", Source: ports.ProofHostCheck, ReceiptID: receipt, RunID: final.RunID, Generation: &final.Generation}},
	}}, nil
}

func (q *repairEvidenceFixture) Reviews(_ context.Context, _ ports.Caller, r ports.ReviewsRequest) (ports.ReviewPage, error) {
	if r.GroupID == nil || *r.GroupID != 7 || r.Target.ChildTaskID == nil || *r.Target.ChildTaskID != q.store.snapshot.Final.Task.ID {
		return ports.ReviewPage{}, contract.Error(ports.ErrNotFound, nil)
	}
	cursor := int64(1)
	raw := ports.JSONDocument(`{"id":"current"}`)
	page := ports.ReviewPage{Section: ports.ReviewFindings, Items: []ports.JSONDocument{raw}}
	if r.Page.Cursor == nil {
		if !q.repeated {
			page.Items[0] = ports.JSONDocument(`{"id":"other"}`)
		}
		page.NextCursor = &cursor
		page.HasMore = true
	}
	return page, nil
}

func TestGraphRepairImpactBindsUnpublishedInputsAndProposal(t *testing.T) {
	for _, change := range []string{"none", "no-impact", "other-reason", "pending-material", "actual-input", "final-run", "member-generation", "prior-approval", "retained-product", "review-grant", "hidden-user", "failed-product", "worktree", "stale-receipt"} {
		t.Run(change, func(t *testing.T) {
			store, e, id, target, run, product, finalRun := newTargetedReworkFixture(t)
			witness := e.repairQueries.(*repairEvidenceFixture)
			caller := ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginCLI, Principal: "@local"}
			gen := ports.Generation(0)
			req := ports.GraphRepair{Target: ports.TeamTaskTarget{TaskID: id, ChildTaskID: &target}, Epoch: 1, Run: &run, Product: product, Reason: "Update export",
				Final: &ports.FinalRepairSource{FinalRun: &finalRun, FinalGeneration: &gen, ParentCriterion: "csv_header", ReceiptID: "check-empty-csv"}}
			p := &store.snapshot
			p.Final.Manifest = &ports.IntegrationManifest{Digest: contract.SHA256([]byte("final")), Dependencies: []ports.DependencyProduct{*p.Children[1].Artifact}}
			preview, err := e.GraphRepairLocal(t.Context(), caller, "preview", req, false)
			if err != nil || len(preview.Affected) != 3 || preview.Affected[2].Manifest != p.Final.Manifest.Digest || preview.Affected[2].State != "blocked" || store.saveCount != 0 {
				t.Fatalf("preview %+v %v", preview, err)
			}
			req.Impact = preview.Impact
			expect := ports.ErrStaleRequest
			switch change {
			case "none":
				expect = ""
			case "no-impact":
				req.Impact = ""
			case "other-reason":
				req.Reason = "Repair something else"
			case "pending-material":
				p.Children[1].Input.Stored++
			case "actual-input":
				p.Final.Manifest.Dependencies[0].Commit = ports.GitOID(strings.Repeat("d", 40))
			case "final-run":
				p.Final.RunID = &run
			case "member-generation":
				p.Children[1].Generation++
			case "prior-approval":
				p.Children[0].Approval.InputSHA256 = contract.SHA256([]byte("new"))
			case "retained-product":
				p.Children[2].Artifact.Commit = ports.GitOID(strings.Repeat("f", 40))
			case "review-grant":
				witness.hide = p.Final.Task.ID
				expect = ports.ErrForbidden
			case "hidden-user":
				witness.hide = p.Children[2].Task.ID
				expect = ports.ErrForbidden
			case "failed-product":
				witness.product = ports.ProductID("product-" + strings.Repeat("e", 64))
			case "worktree":
				p.Final.Manifest.Base = ports.GitOID(strings.Repeat("b", 40))
			case "stale-receipt":
				req.Final.ReceiptID = "check-other"
			}
			lease := &ports.TaskLease{TaskID: id}
			_, err = e.GraphRepairLeased(t.Context(), caller, "apply", req, true, lease)
			if expect == "" {
				if err != nil || store.saveCount != 1 {
					t.Fatalf("apply %v saves=%d", err, store.saveCount)
				}
			} else if !ports.Is(err, expect) || store.saveCount != 0 {
				t.Fatalf("expected %s, got %v saves=%d", expect, err, store.saveCount)
			}
		})
	}
}

func TestGraphRepairRequiresCurrentReviewOrReceipt(t *testing.T) {
	store, e, id, target, run, product, finalRun := newTargetedReworkFixture(t)
	witness := e.repairQueries.(*repairEvidenceFixture)
	caller := ports.Caller{Principal: "@local"}
	gen := ports.Generation(0)
	req := ports.GraphRepair{Target: ports.TeamTaskTarget{TaskID: id, ChildTaskID: &target}, Epoch: 1, Run: &run, Product: product, Reason: "Update export"}
	witness.review = &ports.FinalReviewRejection{GroupID: 7, ProductID: product}
	for _, src := range []ports.FinalRepairSource{
		{}, {ParentCriterion: "csv_header"}, {ReceiptID: "wrong", ParentCriterion: "csv_header"}, {ReviewID: "7"},
		{GroupID: "8"}, {GroupID: "7", FindingID: "unknown"}, {GroupID: "7", ReviewID: "7"},
		{GroupID: "7", ReceiptID: "check-empty-csv", ParentCriterion: "csv_header"},
		{GroupID: "7", FindingID: "current\nextra"},
	} {
		src.FinalRun, src.FinalGeneration = &finalRun, &gen
		req.Final = &src
		if _, err := e.GraphRepairLocal(t.Context(), caller, "bad", req, false); !ports.Is(err, ports.ErrInvalidEvidence) {
			t.Fatalf("bad source %+v: %v", src, err)
		}
	}
	req.Final = &ports.FinalRepairSource{FinalRun: &finalRun, FinalGeneration: &gen, GroupID: "7", FindingID: "current"}
	before, err := e.GraphRepairLocal(t.Context(), caller, "preview", req, false)
	if err != nil {
		t.Fatal(err)
	}
	req.Impact = before.Impact
	witness.repeated = true
	if _, err := e.GraphRepairLocal(t.Context(), caller, "repeat", req, true); !ports.Is(err, ports.ErrStaleRequest) || store.saveCount != 0 {
		t.Fatalf("ambiguous finding %v", err)
	}
	witness.repeated = false
	witness.review.GroupID = 8
	if _, err := e.GraphRepairLocal(t.Context(), caller, "changed", req, true); !ports.Is(err, ports.ErrStaleRequest) || store.saveCount != 0 {
		t.Fatalf("replacement group %v", err)
	}
}
