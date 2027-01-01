package runtime_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

func TestIsolatedPrecheckDoesNotPromoteCandidate(t *testing.T) {
	f := newFingerprintFixture(t, 1, "", nil, func(_ map[string]any, w map[string]any) {
		w["acceptance"] = []map[string]any{{"id": "copy", "kind": "command", "description": "repeatable fixture", "precheck": true, "checks": [][]string{{"/bin/sh", "-ec", "test -f new.txt && echo isolated > example.txt"}}}, {"id": "formal", "kind": "command", "description": "no preview", "checks": [][]string{{"/bin/false"}}}}
	})
	wt := *f.prep.Worktree
	git := f.executor.Products.(*gitops.Repository)
	path := filepath.Join(wt.Path, "new.txt")
	fingerprintMust(t, os.WriteFile(path, []byte("new"), 0600))
	product, err := git.Snapshot(t.Context(), wt)
	fingerprintMust(t, err)
	dir, cleanup, err := git.PrecheckCopy(t.Context(), wt, product.ID, t.TempDir())
	fingerprintMust(t, err)
	defer cleanup()
	var launches int
	hooks := ports.ExecHooks{Stop: func(context.Context) (bool, error) { return false, nil }, Started: func(ports.ProcessGroup) error { launches++; return nil }}
	failed, err := f.executor.Checks.(verification.Checks).Precheck(t.Context(), ports.RunBinding{Task: f.prep.Task}, dir, f.prep.Frozen.Digest, hooks)
	fingerprintMust(t, err)
	if failed != "" || launches != 1 {
		t.Fatalf("failed=%s launches=%d", failed, launches)
	}
	data, err := os.ReadFile(filepath.Join(dir, "example.txt"))
	fingerprintMust(t, err)
	if string(data) != "isolated\n" {
		t.Fatal("check did not run on copy")
	}
	after, err := git.Snapshot(t.Context(), wt)
	fingerprintMust(t, err)
	if after.ID != product.ID {
		t.Fatal("preview mutated working tree")
	}
	checks, err := f.store.CurrentChecks(t.Context(), f.prep.Task.ID, nil)
	fingerprintMust(t, err)
	if len(checks) != 0 {
		t.Fatal("preview produced official receipts")
	}
	fingerprintMust(t, os.WriteFile(path, []byte("different"), 0600))
	if _, cleanup, err := git.PrecheckCopy(t.Context(), wt, product.ID, t.TempDir()); err == nil {
		cleanup()
		t.Fatal("accepted stale product")
	}
}

func TestWorkerPostgresGapRunsFrozenHostCheck(t *testing.T) {
	f := newFingerprintFixture(t, 1, "", nil, func(_ map[string]any, w map[string]any) {
		w["acceptance"] = []map[string]any{{"id": "a7", "kind": "command", "description": "fixture", "checks": [][]string{{"/bin/sh", "-ec", "export ATO_INTEGRATION_POSTGRES=1; test -f new.txt"}}}}
	})
	f.executor.Workers[ports.ProviderCodex] = fingerprintWorker(func(req ports.WorkerRequest) ports.WorkerResult {
		if !strings.Contains(req.Prompt, "PostgreSQL IPC") {
			t.Fatal("host plan omitted")
		}
		fingerprintMust(t, os.WriteFile(filepath.Join(req.Worktree, "new.txt"), []byte("candidate"), 0600))
		return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked, ProtocolVersion: 2, BlockerDetails: &ports.WorkerBlockerDetails{Version: 2, Gaps: []ports.WorkerGap{{ID: "pg", Subject: ports.WorkerSubject{Kind: "criterion", Ref: "a7"}, SuggestedAction: "verify", Category: "missing_evidence", Reason: "verification_missing", Evidence: []ports.WorkerBlockerEvidence{}}}}}
	})
	f.run(t, "completed", "")
	checks, err := f.store.CurrentChecks(t.Context(), f.prep.Task.ID, &f.prep.RunID)
	fingerprintMust(t, err)
	if len(checks) != 1 || checks[0].State != "passed" {
		t.Fatal("no independent receipt")
	}
}
