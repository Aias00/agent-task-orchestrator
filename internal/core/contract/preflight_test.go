package contract

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRecognizableCheckToolsFiltersOpaqueCommands(t *testing.T) {
	criteria := []ports.Criterion{
		{ID: "c1", Checks: [][]string{
			{"go", "test", "./..."},
			{"./scripts/local-check.sh"},
			{"/opt/custom/bin/tool", "--flag"},
			{"unknown-wrapper", "arg"},
		}},
		{ID: "c2", Checks: [][]string{
			{"npm", "test"},
			{"python3", "-m", "pytest"},
			{"go", "vet", "./..."},
		}},
	}
	got := RecognizableCheckTools(criteria)
	want := []string{"go", "npm", "python3"}
	if len(got) != len(want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tools[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestBuildPreflightSummaryScenarios(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	fresh := now.Add(-2 * time.Minute)
	expired := now.Add(-20 * time.Minute)
	model := "gpt-5.3-codex"
	installed, available := true, true

	spec := ports.FrozenSpec{
		Base: "0123456789abcdef0123456789abcdef01234567",
		Contract: ports.WorkerContract{
			Agent:   ports.AgentSelection{Kind: ports.ProviderCursor, Transport: ports.WorkerBatch},
			Sandbox: ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite},
			Acceptance: []ports.Criterion{
				{ID: "c1", Checks: [][]string{{"go", "test", "./..."}, {"./scripts/custom.sh"}}},
			},
		},
		Reviewer: &ports.ReviewerConfig{
			Agent: ports.AgentSelection{Kind: ports.ProviderCodex, Model: &model},
		},
	}

	baseWorkerDiag := ports.WorkerDiagnostic{
		Provider:     ports.ProviderCursor,
		Protocol:     "batch",
		Declared:     true,
		Selection:    "selected",
		Installation: WorkerFact(ports.WorkerPassed, ports.WorkerDiscoverySource, fresh, "none"),
		Preflight:    WorkerFact(ports.WorkerPassed, ports.WorkerPreflightSource, fresh, "none"),
		CLILogin:     WorkerFact(ports.WorkerUnknown, "", time.Time{}, "verify_cli_login"),
		Model:        WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "verify_model"),
		Quota:        WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_quota"),
		Sandbox: []ports.WorkerSandboxDiagnostic{
			{Mode: ports.SandboxWorkspaceWrite, Fact: WorkerFact(ports.WorkerPassed, ports.WorkerSandboxSource, fresh, "none")},
		},
	}
	reviewerDiag := ports.CapabilityDiagnostic{
		Declaration: ports.CapabilityDeclaration{Name: "reviewer", Provider: ports.ProviderCodex, Role: ports.ProcessReviewer, Protocol: "batch", Supported: true},
		Installed:   &installed,
		Available:   &available,
		At:          &fresh,
	}

	t.Run("cursor desktop logged in keeps cli_login unknown while protocol passes", func(t *testing.T) {
		repoAccess := WorkerFact(ports.WorkerPassed, ports.WorkerRepositorySource, fresh, "none")
		baseline := WorkerFact(ports.WorkerPassed, ports.WorkerRepositorySource, fresh, "none")
		storage := WorkerFact(ports.WorkerPassed, ports.WorkerStorageSource, fresh, "none")
		summary := BuildPreflightSummary(PreflightInput{
			Target: ports.PreflightTarget{Topology: "local", NodeID: "local", Repository: "demo", BaseCommit: spec.Base},
			Specs:  []ports.FrozenSpec{spec},
			Capabilities: ports.DoctorReport{
				WorkerDiagnostics: []ports.WorkerDiagnostic{baseWorkerDiag},
				Diagnostics:       []ports.CapabilityDiagnostic{reviewerDiag},
			},
			RepoAccess:      &repoAccess,
			Baseline:        &baseline,
			WorktreeStorage: &storage,
			ToolFacts: map[string]ports.WorkerDiagnosticFact{
				"go": WorkerFact(ports.WorkerPassed, ports.WorkerDiscoverySource, fresh, "none"),
			},
			SnapshotCurrent: true,
			SnapshotReady:   true,
		}, now)

		if len(summary.Workers) != 1 || len(summary.Reviewers) != 1 {
			t.Fatalf("workers=%d reviewers=%d, want 1 and 1", len(summary.Workers), len(summary.Reviewers))
		}
		w := summary.Workers[0]
		if w.Preflight.State != ports.WorkerPassed {
			t.Fatalf("worker preflight = %+v, want passed", w.Preflight)
		}
		if w.CLILogin.State != ports.WorkerUnknown || w.CLILogin.NextStep != "verify_cli_login" {
			t.Fatalf("worker cli_login = %+v, want unknown/verify_cli_login", w.CLILogin)
		}
		if len(w.FailureReceipts) != 0 {
			t.Fatalf("unexpected failure receipts: %+v", w.FailureReceipts)
		}
		r := summary.Reviewers[0]
		if r.Installation.State != ports.WorkerPassed || r.Model.Source != ports.WorkerConfigSource {
			t.Fatalf("reviewer = %+v", r)
		}
		if len(summary.Repository.CheckTools) != 1 || summary.Repository.CheckTools[0].Tool != "go" || summary.Repository.CheckTools[0].Fact.State != ports.WorkerPassed {
			t.Fatalf("check tools = %+v", summary.Repository.CheckTools)
		}
	})

	t.Run("backend auth failure receipt surfaces failed cli_login with event reference", func(t *testing.T) {
		authFail := WorkerFact(ports.WorkerFailedState, ports.WorkerFailureSource, fresh, "verify_cli_login")
		summary := BuildPreflightSummary(PreflightInput{
			Target: ports.PreflightTarget{Topology: "local", NodeID: "local", Repository: "demo", BaseCommit: spec.Base},
			Specs:  []ports.FrozenSpec{spec},
			Capabilities: ports.DoctorReport{
				WorkerDiagnostics: []ports.WorkerDiagnostic{baseWorkerDiag},
				WorkerReceipts: []ports.WorkerDiagnosticReceipt{{
					Provider: ports.ProviderCursor,
					Protocol: "batch",
					Kind:     "cli_login",
					Fact:     authFail,
					EventID:  42,
					Task:     "task-0123456789abcdef0123456789abcdef",
					Run:      "run-0123456789abcdef0123456789abcdef",
				}},
			},
			SnapshotCurrent: true,
			SnapshotReady:   true,
		}, now)

		w := summary.Workers[0]
		if w.CLILogin.State != ports.WorkerFailedState || w.CLILogin.Source != ports.WorkerFailureSource || w.CLILogin.NextStep != "verify_cli_login" {
			t.Fatalf("worker cli_login = %+v, want failed receipt", w.CLILogin)
		}
		if len(w.FailureReceipts) != 1 || w.FailureReceipts[0].EventID != 42 || w.FailureReceipts[0].RunID != "run-0123456789abcdef0123456789abcdef" {
			t.Fatalf("failure_receipts = %+v", w.FailureReceipts)
		}
	})

	t.Run("stale node snapshot and expired facts turn observed evidence to expired", func(t *testing.T) {
		repoAccess := WorkerFact(ports.WorkerPassed, ports.WorkerRepositorySource, fresh, "none")
		storage := WorkerFact(ports.WorkerPassed, ports.WorkerStorageSource, expired, "none")
		summary := BuildPreflightSummary(PreflightInput{
			Target:          ports.PreflightTarget{Topology: "cluster", NodeID: "node-a", Repository: "demo", BaseCommit: spec.Base},
			Specs:           []ports.FrozenSpec{spec},
			Capabilities:    ports.DoctorReport{WorkerDiagnostics: []ports.WorkerDiagnostic{baseWorkerDiag}},
			RepoAccess:      &repoAccess,
			WorktreeStorage: &storage,
			SnapshotCurrent: false,
			SnapshotReady:   false,
		}, now)

		if summary.Workers[0].Installation.State != ports.WorkerExpired || summary.Workers[0].Installation.NextStep != "inspect_evidence" {
			t.Fatalf("stale installation = %+v, want expired", summary.Workers[0].Installation)
		}
		if summary.Repository.Access.State != ports.WorkerExpired || summary.Repository.WorktreeStorage.State != ports.WorkerExpired {
			t.Fatalf("stale repository = %+v, want expired", summary.Repository)
		}
	})

	t.Run("unavailable external worktree storage reports failed check_storage", func(t *testing.T) {
		storage := WorkerFact(ports.WorkerFailedState, ports.WorkerStorageSource, fresh, "check_storage")
		summary := BuildPreflightSummary(PreflightInput{
			Target:          ports.PreflightTarget{Topology: "local", NodeID: "local", Repository: "demo", BaseCommit: spec.Base},
			Specs:           []ports.FrozenSpec{spec},
			Capabilities:    ports.DoctorReport{WorkerDiagnostics: []ports.WorkerDiagnostic{baseWorkerDiag}},
			WorktreeStorage: &storage,
			SnapshotCurrent: true,
			SnapshotReady:   true,
		}, now)
		if summary.Repository.WorktreeStorage.State != ports.WorkerFailedState || summary.Repository.WorktreeStorage.NextStep != "check_storage" {
			t.Fatalf("worktree_storage = %+v, want failed/check_storage", summary.Repository.WorktreeStorage)
		}

		basePreview, err := Encode(object{"valid": true, "worker_kind": "cursor"})
		if err != nil {
			t.Fatal(err)
		}
		attached, err := AttachPreflightPreview(basePreview, summary)
		if err != nil {
			t.Fatal(err)
		}
		var decoded struct {
			Valid     bool                   `json:"valid"`
			Preflight ports.PreflightSummary `json:"preflight"`
		}
		if err := json.Unmarshal(attached, &decoded); err != nil {
			t.Fatal(err)
		}
		if !decoded.Valid || decoded.Preflight.Repository.WorktreeStorage.State != ports.WorkerFailedState {
			t.Fatalf("attached preview = %s", string(attached))
		}
	})
}
