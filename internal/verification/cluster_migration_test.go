package verification

import (
	"context"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestClusterPeerAndRetryPromptsRedactPrivateEvidence(t *testing.T) {
	run, work, product := verifyFixture(t)
	cfg, err := contract.ReadFrozenReviewer([]byte(`{"policy":"all","max_review_rounds":3,"checklist":[],"design_docs":[],"cross_review":true,"members":[{"id":"cli","agent":{"kind":"codex"},"allowed_kinds":["codex"],"session_mode":"fresh_only","checklist":[]},{"id":"agy","agent":{"kind":"agy"},"allowed_kinds":["agy"],"session_mode":"fresh_only","checklist":[]}]}`), "")
	if err != nil {
		t.Fatal(err)
	}
	const endpoints = "/api/v1/tasks /tasks/{id} /health /dev/null"
	const secret = "local-review-fixture-key"
	spec := ports.FrozenSpec{Digest: contract.SHA256([]byte("fixture review")), Base: work.Base, Reviewer: cfg}
	input := ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))}
	tx := &reviewTx{}
	responses := 0
	v := Reviews{Tasks: rowFixture{row: ports.TaskRecord{Worktree: &work, Spec: spec, Reviewer: cfg, Revision: 47}},
		Packages: &reviewPackageFixture{}, Tx: tx, Proofs: tx, Products: &productFixture{ids: []ports.ProductID{product}},
		Materials: materialFixture{}, Env: []string{"FIXTURE_API_KEY=" + secret},
		Adapter: reviewFunc(func(_ context.Context, q ports.ReviewRequest) (ports.ReviewResult, error) {
			res := approved()
			if q.Binding.Phase == ports.ReviewInitial {
				res.Verdict.Summary = endpoints + " /home/peer/private file:///private/own"
				return res, nil
			}
			responses++
			if !strings.Contains(q.Prompt, endpoints) || strings.Contains(q.Prompt, "/home/peer/private") ||
				strings.Contains(q.Prompt, "file:///private/own") || strings.Contains(q.Prompt, secret) ||
				strings.Count(q.Prompt, "[host-path]") < 4 {
				t.Fatal("peer evidence lost its public routes or retained a private path")
			}
			if responses == 1 {
				return ports.ReviewResult{Code: "INVALID_PROTOCOL", Detail: "file:///runtime/reviewer-error " + secret + " " + endpoints}, nil
			}
			if responses == 2 && (!strings.Contains(q.Prompt, "previous receipt failed schema validation") ||
				strings.Contains(q.Prompt, "/runtime/reviewer-error")) {
				t.Fatal("format retry did not redact its diagnostic")
			}
			return res, nil
		})}
	req := ReviewRun{Package: ports.ReviewPackage{Binding: ports.ReviewerRequestBinding{Run: run, Product: product, Round: 1, ConfigSHA: cfg.Digest, InputSHA: input.Digest},
		Worktree: work, Contract: spec, Inputs: input}, RuntimeDir: t.TempDir()}
	res, err := v.RunReview(t.Context(), req)
	if err != nil || !res.OK || responses != 3 {
		t.Fatalf("review did not complete after one format retry: %+v, %v, %d response attempts", res, err, responses)
	}
}
