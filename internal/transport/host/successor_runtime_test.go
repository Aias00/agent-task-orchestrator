package host

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
)

func TestSuccessorExecutorBindsHostLedgerAfterConstruction(t *testing.T) {
	launcher := &runtime.Launcher{}
	app := &application.Local{Launcher: launcher}
	q := &LocalQueries{App: app}
	s := &Services{Queries: q, App: app, Executor: newExecutor(q, provider.Adapter{})}
	if s.Executor.ExecutionBudgetAuthority() != nil || s.Executor.RecheckExecutionGrant == nil || s.Executor.SuccessorMaterial == nil {
		t.Fatal("expected successor callbacks but no ledger before binding")
	}
	ledger := &struct{ ports.BudgetAuthority }{}
	s.bindExecutionBudget(ledger)
	if s.Executor.ExecutionBudgetAuthority() != ledger {
		t.Fatal("executor must use the underlying ledger")
	}
	if bound, ok := launcher.ExecutionBudgetAuthority().(launchBudget); !ok || bound.BudgetAuthority != ledger {
		t.Fatal("launcher must reconcile the same ledger through its journal")
	}
}
