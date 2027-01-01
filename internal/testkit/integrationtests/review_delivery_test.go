package integrationtests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

func TestReviewDeliveryLargeRecheck(t *testing.T) {
	requireGitIntegration(t)
	f := newLocal(t)
	git := initGitFixture(t, f)
	git(f.repo.Root, "commit", "--allow-empty", "-m", "base")
	base := ports.GitOID(git(f.repo.Root, "rev-parse", "HEAD"))
	cfg := &ports.ReviewerConfig{Digest: contract.SHA256([]byte("fixture-review")), Agent: ports.AgentSelection{Kind: ports.ProviderCodex}, SessionMode: "fresh_only"}
	task := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
	spec := ports.FrozenSpec{Repo: f.repo, Base: base, Reviewer: cfg, Contract: ports.WorkerContract{Objective: `inspect "/opt/fixture/tool" safely`}}
	g := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"), FrozenSpec: func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }}
	wt, err := g.Create(f.ctx, task, spec)
	must(t, err)
	product, err := g.Snapshot(f.ctx, wt)
	must(t, err)
	digest := contract.SHA256([]byte("[]"))
	p := verification.Packages{Git: g}
	pkg := ports.ReviewPackage{Binding: ports.ReviewerRequestBinding{Run: ports.RunBinding{Task: task, RunID: runOne}, Round: 2, Product: product.ID, InputSHA: digest, ConfigSHA: cfg.Digest}, Worktree: wt, Contract: spec, Inputs: ports.InputSnapshot{Digest: digest}}
	for i := range 18 {
		id := fmt.Sprintf("R%02d", i+1)
		fix := strings.Repeat("item verify the transition\n", 10) + "original missing-" + id + "\nvariant empty-" + id
		pkg.Previous = append(pkg.Previous, ports.Finding{ID: id, Severity: "blocker", RequiredFix: fix, Evidence: "evidence-" + id})
	}
	pkg.RepairItems = contract.RepairItems(pkg.Previous)
	for _, item := range pkg.RepairItems {
		pkg.WorkerChecks = append(pkg.WorkerChecks, ports.WorkerRepairCheck{ItemID: item.ID, Verified: true, Path: strings.Repeat("directory/", 28) + "source.go", Lines: "L11", Observation: "seen-" + item.ID + " " + strings.Repeat("证", 110)})
	}
	for _, structured := range []bool{false, true} {
		pkg.Structured = structured
		req, _, err := p.PrepareReview(f.ctx, pkg)
		must(t, err)
		if len(req.Prompt) >= 128<<10 || !strings.Contains(req.Prompt, `"file_index"`) || !strings.Contains(req.Prompt, "empty-R18") || strings.Contains(req.Prompt, "/opt/fixture") || structured && !json.Valid([]byte(req.Prompt)) {
			t.Fatalf("bad package v2=%t bytes=%d", structured, len(req.Prompt))
		}
		for _, c := range pkg.WorkerChecks {
			if strings.Count(req.Prompt, c.Observation) != 1 {
				t.Fatalf("lost or duplicated %s", c.ItemID)
			}
		}
		large := pkg
		large.Contract.Contract.Scope = strings.Repeat("x", 128<<10)
		_, _, err = p.PrepareReview(f.ctx, large)
		var api *ports.APIError
		if !errors.As(err, &api) || api.Code != "REVIEW_PROMPT_TOO_LARGE" {
			t.Fatalf("required evidence displaced: %v", err)
		}
	}
}
