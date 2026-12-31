package sqlite_test

import (
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor/node"
)

func TestSuccessorSplitEffectRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "journal.db")
	if err := sqlite.InitializeParents(ctx, path); err != nil {
		t.Fatal(err)
	}
	site := ports.ExecutionSite{Authority: ports.LocalAuthority, Instance: "journal-node"}
	node.Exercise(t, site, func(t *testing.T) (ports.BudgetAuthority, func()) {
		ledger, err := sqlite.OpenParents(t.Context(), path, contract.Codec{}, false)
		if err != nil {
			t.Fatal(err)
		}
		return ledger.SuccessorBudgets(), func() {
			if err := ledger.Close(); err != nil {
				t.Error(err)
			}
		}
	})
}
