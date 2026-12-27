package presentation_test

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func TestProgressDependencyWait(t *testing.T) {
	t.Parallel()
	p := presentation.New()
	ex := task.Explain(task.StatusFacts{
		Task: ports.TaskSummary{
			Task:  ports.TaskBinding{ID: "task-01"},
			State: ports.TaskState("pending"),
		},
		BlockedBy: []string{"task-upstream"},
		Source:    "fixture",
	})
	doc := p.Progress(ex, presentation.ProgressMeta{BlockedBy: []string{"task-upstream"}, SnapshotRef: "task-01/g1/e0"})
	if doc["phase"] != "dependency_wait" || doc["reason_code"] != "DEPENDENCIES_PENDING" {
		t.Fatalf("progress = %#v", doc)
	}
}

func TestVerificationShadowRows(t *testing.T) {
	t.Parallel()
	p := presentation.New()
	reason := "snapshot_mismatch"
	rows := []ports.CriterionEvidence{{
		Criterion: ports.Criterion{ID: "docs.links", Kind: ports.CommandCriterion},
		State:     "pending",
		Reason:    &reason,
	}}
	plan := p.VerificationPlan(rows)
	items, _ := plan["items"].([]map[string]any)
	if len(items) != 1 || items[0]["mode"] != "shadow" {
		t.Fatalf("plan = %#v", plan)
	}
}

func TestCapabilityWitnessTiers(t *testing.T) {
	t.Parallel()
	p := presentation.New()
	now := time.Unix(123, 0)
	report := ports.DoctorReport{
		Declarations: []ports.CapabilityDeclaration{{
			Name: "worker", Provider: ports.ProviderCodex, Role: ports.ProcessWorker, Supported: true,
		}},
		Diagnostics: []ports.CapabilityDiagnostic{{
			Declaration: ports.CapabilityDeclaration{Name: "worker", Provider: ports.ProviderCodex},
			Installed:   boolPtr(true),
			At:          &now,
		}},
		Witnesses: []ports.CapabilityWitness{{
			Declaration: ports.CapabilityDeclaration{Name: "worker", Provider: ports.ProviderCodex},
			State:       ports.ObservationWitnessed,
			At:          now,
		}},
	}
	bundle := p.CapabilityBundle(ports.NodeBinding{Cluster: "cluster-a", Node: "node-a"}, report)
	if len(bundle["declared"].([]map[string]any)) != 1 {
		t.Fatalf("bundle = %#v", bundle)
	}
}

func boolPtr(v bool) *bool { return &v }
