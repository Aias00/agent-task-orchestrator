package integrationtests

import (
	"context"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
)

// Some fixtures replace individual adapters between runs to simulate faults
// or reopen a store. Keep those edits here so they preserve the executor held
// by the fixture, launcher, and application.
type executorFixtureFields struct {
	ACP                 *ports.ACPJournal
	Checks              *ports.HostChecks
	Control             *ports.LocalControlTx
	GuestTestConfigured *bool
	HostCheckHandoffs   *ports.HostCheckHandoffTx
	HostCheckLauncher   *ports.RunLauncher
	HostCheckSites      *func(context.Context, ports.TaskBinding, ports.NodeBinding) ([]ports.HostCheckSite, error)
	Inspector           *ports.ProcessInspector
	Live                *ports.LiveInputTx
	Material            *ports.TaskMaterialTx
	Packages            *ports.ReviewPackages
	Products            *ports.Products
	Proof               *ports.ProofReader
	Publication         *ports.GitFinalizationTx
	Redact              *func(string) string
	Reviewers           *map[ports.ProviderKind]ports.ReviewAdapter
	Rows                *ports.TaskRows
	Runs                *ports.LocalRunTx
	Verify              *ports.VerificationTx
	Workers             map[ports.ProviderKind]ports.WorkerAdapter
	Worktrees           *ports.Worktrees
}

func fixtureExecutorFields(executor *runtime.Executor) executorFixtureFields {
	return executorFixtureFields{
		ACP:                 &executor.ACP,
		Checks:              &executor.Checks,
		Control:             &executor.Control,
		GuestTestConfigured: &executor.GuestTestConfigured,
		HostCheckHandoffs:   &executor.HostCheckHandoffs,
		HostCheckLauncher:   &executor.HostCheckLauncher,
		HostCheckSites:      &executor.HostCheckSites,
		Inspector:           &executor.Inspector,
		Live:                &executor.Live,
		Material:            &executor.Material,
		Packages:            &executor.Packages,
		Products:            &executor.Products,
		Proof:               &executor.Proof,
		Publication:         &executor.Publication,
		Redact:              &executor.Redact,
		Reviewers:           &executor.Reviewers,
		Rows:                &executor.Rows,
		Runs:                &executor.Runs,
		Verify:              &executor.Verify,
		Workers:             executor.Workers,
		Worktrees:           &executor.Worktrees,
	}
}

func TestFixtureExecutorFieldsReplaceOnlySelectedDependencies(t *testing.T) {
	executor := runtime.NewExecutor(runtime.TaskRuntimeDependencies{}, runtime.VerificationDeliveryDependencies{}, runtime.HostExecutionDependencies{
		StateRoot: "fixture-state",
		Redact:    func(text string) string { return text },
		Workers:   make(map[ports.ProviderKind]ports.WorkerAdapter),
	})
	alias := executor
	fields := fixtureExecutorFields(executor)
	*fields.Redact = func(string) string { return "[redacted]" }
	fields.Workers[ports.ProviderCodex] = fixtureWorkerFunc(func(ports.WorkerRequest) ports.WorkerResult {
		return ports.WorkerResult{Status: ports.WorkerBlocked}
	})

	if alias.Redact("fixture") != "[redacted]" || alias.StateRoot != "fixture-state" {
		t.Fatal("fixture override did not preserve the shared executor and other settings")
	}
	result, err := alias.Workers[ports.ProviderCodex].RunWorker(t.Context(), ports.WorkerRequest{})
	if err != nil || result.Status != ports.WorkerBlocked {
		t.Fatalf("fixture worker override returned %+v, %v", result, err)
	}
}
