package runtime

import (
	"context"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

func TestNewExecutorComposesDependencyGroups(t *testing.T) {
	ledger := new(sqlite.Local)
	repository := new(gitops.Repository)
	checks := new(verification.Checks)
	packages := new(verification.Packages)
	workers := map[ports.ProviderKind]ports.WorkerAdapter{}
	reviewers := map[ports.ProviderKind]ports.ReviewAdapter{}
	parentStopped := func(context.Context, ports.TaskID) (bool, error) { return true, nil }
	workerOptions := func(context.Context, ports.TaskRecord, ports.AgentSelection) ([]string, error) {
		return []string{"--profile", "test"}, nil
	}
	hostCheckSites := func(context.Context, ports.TaskBinding, ports.NodeBinding) ([]ports.HostCheckSite, error) {
		return nil, nil
	}
	redact := func(value string) string { return value }

	executor := NewExecutor(
		NewTaskRuntimeDependencies(ledger),
		NewVerificationDeliveryDependencies(ledger, ledger, repository, repository, ledger, checks, packages),
		HostExecutionDependencies{
			Workers:               workers,
			Reviewers:             reviewers,
			RuntimeRoot:           "/runtime",
			Version:               "test-version",
			GuestTestConfigured:   true,
			StateRoot:             "/state",
			Redact:                redact,
			ParentStopped:         parentStopped,
			WorkerOptions:         workerOptions,
			HostCheckProbeCommand: "ato-check",
			HostCheckSites:        hostCheckSites,
		},
	)

	if executor.Rows != ledger || executor.Runs != ledger || executor.Control != ledger ||
		executor.Material != ledger || executor.Live != ledger || executor.ACP != ledger || executor.HostCheckHandoffs != ledger {
		t.Fatal("task runtime dependencies were not composed")
	}
	if executor.Verify != ledger || executor.Proof != ledger || executor.Publication != ledger ||
		executor.Worktrees != repository || executor.Products != repository || executor.Checks != checks || executor.Packages != packages {
		t.Fatal("verification delivery dependencies were not composed")
	}
	if executor.RuntimeRoot != "/runtime" || executor.StateRoot != "/state" || executor.Version != "test-version" {
		t.Fatalf("host settings were not composed: %#v", executor)
	}
	if !executor.GuestTestConfigured || executor.Workers == nil || executor.Reviewers == nil {
		t.Fatal("host execution dependencies were not composed")
	}
	if executor.Redact == nil || executor.ParentStopped == nil || executor.WorkerOptions == nil || executor.HostCheckSites == nil {
		t.Fatal("host callbacks were not composed")
	}
}
