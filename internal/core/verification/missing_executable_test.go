package verification

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestMissingCheckExecutableGetsFailedReceipt(t *testing.T) {
	run, wt, product := verifyFixture(t)
	criteria := []ports.Criterion{{ID: "missing", Kind: ports.CommandCriterion, Checks: [][]string{{filepath.Join(wt.Path, "missing")}}}}
	tx := &checkTx{}
	c := Checks{Tasks: rowFixture{row: ports.TaskRecord{Worktree: &wt, Spec: ports.FrozenSpec{Contract: ports.WorkerContract{Acceptance: criteria}}}}, Products: &productFixture{ids: []ports.ProductID{product}}, Tx: tx, Exec: platform.Executor{}}
	s, err := c.RunChecks(t.Context(), ports.CheckRequest{Binding: run, Worktree: wt, Criteria: criteria, Snapshot: &product, Inputs: ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))}})
	if err != nil || s.Passed || len(tx.saved) != 1 || len(s.Receipts) != 1 || s.Receipts[0].State != "failed" || !strings.Contains(s.Receipts[0].Excerpt, "invocation failed") {
		t.Fatalf("missing command: %+v, error %v", s, err)
	}
}
