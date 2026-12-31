package presentation

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func handoffSnapshot() ports.ParentSnapshot {
	id := ports.TaskID("task-" + strings.Repeat("1", 32))
	member := func(name, state string) ports.ChildSnapshot {
		return ports.ChildSnapshot{Task: ports.TaskBinding{ID: record.StableTaskID(id, name), ChildName: name,
			Kind: ports.ChildTask, ParentID: &id}, State: state, Generation: 2}
	}
	p := ports.ParentSnapshot{
		Task: ports.TaskBinding{ID: id, Kind: ports.ParentTask}, Status: "running",
		Definition: ports.ParentDefinition{MaxParallel: 2, Children: []ports.ChildDefinition{
			{Name: "fix"}, {Name: "bench", DependsOn: []string{"fix"}}, {Name: "docs"},
		}},
		Children: []ports.ChildSnapshot{member("fix", "running"), member("bench", "pending"), member("docs", "unknown")},
		Final:    member(contract.FinalChild, "pending"),
	}
	p.Final.Task.Kind = ports.FinalTask
	run := ports.RunID("run-" + strings.Repeat("2", 32))
	p.Children[0].RunID = &run
	p.Activity = &ports.ParentActivitySummary{Members: []ports.MemberActivitySummary{{
		TaskID: p.Children[0].Task.ID, Run: run, Generation: 2, Stage: "review", ChildProcess: "unknown", ObservedAt: time.Now(),
	}}}
	return p
}

func inspectHandoffs(p ports.ParentSnapshot, allowed func(ports.ActionHint) bool, evidence ...ports.RequirementEvidence) ParentOverview {
	if allowed == nil {
		allowed = func(ports.ActionHint) bool { return true }
	}
	p = VisibleParent(p, allowed)
	o := Overview(p, allowed)
	o.RequirementCoverage = OverviewRequirementCoverage([]ports.RequirementCoverage{{ID: "pages", Contributions: evidence}}, allowed)
	o.ApplyHandoffs(p, allowed)
	return o
}

func TestHandoffReviewRegistrationAndInputGap(t *testing.T) {
	p := handoffSnapshot()
	fix := &p.Children[0]
	one := ports.Revision(1)
	fix.Input = ports.InputProgress{Stored: 1, Selected: &one, Prepared: &one, Pending: true}
	view := inspectHandoffs(p, nil)
	h := view.Children[0].Handoff
	if h.Wait != "review" || h.Process != "unknown" || h.Input.Covered != nil || !h.Input.Pending ||
		view.Capacity.Occupied != 2 || view.Children[1].Handoff.Wait != "dependencies" {
		t.Fatalf("unsettled input was promoted to formal coverage or a blocker: %+v", h)
	}
	p.Activity.Members[0].Generation--
	if h = inspectHandoffs(p, nil).Children[0].Handoff; h.Stage != "" || h.Wait != "observation_unknown" {
		t.Fatalf("old review observation crossed generations: %+v", h)
	}
	fix.Document = json.RawMessage(`{"run_outcome":"completed"}`)
	view = inspectHandoffs(p, nil)
	if view.Children[0].Handoff.Wait != waitingParentRegistration || !view.Children[0].Handoff.Input.Pending {
		t.Fatal("pending registration without formal coverage was reported as a stale revision")
	}
	fix.Input.Covered, fix.Input.Pending = &one, false
	view = inspectHandoffs(p, nil)
	if view.Children[0].Handoff.Wait != waitingParentRegistration || view.Children[1].DependsOn[0].Gap != waitingParentRegistration {
		t.Fatal("missing registration gap")
	}
	fix.State = "blocked"
	fix.Input.Stored, fix.Input.Pending = 2, true
	if inspectHandoffs(p, nil).Children[0].Handoff.Wait != "input_pending" {
		t.Fatal("older formal coverage did not expose the gap")
	}
	fix.Document = json.RawMessage(`{"run_outcome":"completed","error":"INPUT_PENDING"}`)
	fix.Input.Covered = nil
	view = inspectHandoffs(p, nil)
	if view.Children[0].RegistrationGap != "" || view.Children[0].Handoff.Wait != "input_pending" ||
		view.Children[1].DependsOn[0].Gap != "input_pending" || view.Capacity.Occupied != 1 {
		t.Fatal("completed execution hid a missing input revision")
	}
}

func TestHandoffCapacityAndVisibility(t *testing.T) {
	p := handoffSnapshot()
	p.Children[0].State = "resetting"
	p.Definition.Children[1].DependsOn = nil
	if v := inspectHandoffs(p, nil); v.Capacity.Occupied != 2 || v.Children[1].Handoff.Wait != "graph_capacity" {
		t.Fatal("unknown and resetting work still occupy slots")
	}
	p.Children[1].Document = json.RawMessage(`{"error":"NODE_CAPACITY"}`)
	if v := inspectHandoffs(p, nil); v.Children[1].Handoff.Wait != "node_capacity" {
		t.Fatal("node and workflow capacity were conflated")
	}
	p.Children[1].Document = nil
	p.Definition.Children[1].DependsOn = []string{"fix", "docs"}
	p.Children[1].Manifest = &ports.IntegrationManifest{Dependencies: []ports.DependencyProduct{
		{TaskID: p.Children[0].Task.ID, ChildName: "fix"}, {TaskID: p.Children[2].Task.ID, ChildName: "docs"},
	}}
	p.Activity.Running, p.Activity.Observed, p.Activity.FullRace = 1, 1, 2
	p.Activity.Duplicate = []ports.TaskID{p.Children[0].Task.ID}
	v := inspectHandoffs(p, func(h ports.ActionHint) bool {
		return h.Target.TaskID != p.Children[0].Task.ID && h.Target.TaskID != p.Children[2].Task.ID
	})
	wire, err := json.Marshal(v)
	if err != nil || v.Capacity != nil || v.Activity == nil || v.Activity.Running != 1 ||
		v.Activity.Observed != 0 || v.Activity.FullRace != 0 || p.Activity.Observed != 1 ||
		len(v.Children[0].DependsOn) != 1 ||
		len(v.Children[0].Handoff.Pins) != 0 || v.Children[0].Handoff.PinState != "unknown" ||
		bytes.Contains(wire, []byte(p.Children[0].Task.ID)) || bytes.Contains(wire, []byte(p.Children[2].Task.ID)) {
		t.Fatalf("restricted handoff disclosed hidden members: %s", wire)
	}
}

func TestHandoffPinAndReceiptBindings(t *testing.T) {
	p := handoffSnapshot()
	p.Activity = nil
	fix := &p.Children[0]
	one := ports.Revision(1)
	material := ports.SHA256(strings.Repeat("b", 64))
	base := ports.GitOID(strings.Repeat("a", 40))
	fix.State, fix.Input = "passed", ports.InputProgress{Stored: 1, Covered: &one}
	fix.Manifest = &ports.IntegrationManifest{Base: base, Digest: ports.SHA256(strings.Repeat("c", 64))}
	fix.Artifact = &ports.DependencyProduct{ChildName: "fix", TaskID: fix.Task.ID, Generation: 2, RunID: *fix.RunID,
		ProductID: ports.ProductID("product-" + strings.Repeat("3", 64)), Commit: base, Tree: base}
	p.Children[1].Manifest = &ports.IntegrationManifest{Base: base, Digest: fix.Manifest.Digest, Dependencies: []ports.DependencyProduct{*fix.Artifact}}
	proof := ports.RequirementEvidence{TaskID: fix.Task.ID, ChildKey: "fix", CriterionID: "count", Status: "passed",
		RunID: fix.RunID, Generation: &fix.Generation, Source: ports.ProofHostCheck, ReceiptID: strings.Repeat("d", 64)}
	verification := ports.RequirementVerification{TaskID: fix.Task.ID, CriterionID: proof.CriterionID,
		ProductID: fix.Artifact.ProductID, Base: base, Event: 6, Attempt: 1,
		InputRevision: 1, InputSHA256: material, ProductInputSHA256: &material}
	p.RequirementChecks = map[string]ports.RequirementVerification{proof.ReceiptID: verification}
	receipt := func(current bool) {
		t.Helper()
		event := map[string]any{"parent_id": p.Task.ID, "child_key": "fix", "child_id": fix.Task.ID, "role": "child",
			"type": "passed", "generation": 2, "run_id": fix.RunID, "product_id": fix.Artifact.ProductID,
			"input_revision": 1, "input_material_sha256": material, "input_sha256": fix.Manifest.Digest,
			"receipt_id": "receipt-fixture", "cursor": 1}
		if !current {
			event["generation"] = 1
		}
		doc, err := json.Marshal(map[string]any{
			"nodes":          map[string]any{"fix": map[string]any{"task_id": fix.Task.ID, "generation": 2, "run_id": fix.RunID}},
			"receipt_outbox": map[string]any{"events": []any{event}, "keys": map[string]int{"receipt-fixture": 1}, "consumers": map[string]any{}},
		})
		if err != nil {
			t.Fatal(err)
		}
		p.Document = doc
	}
	receipt(true)
	v := inspectHandoffs(p, nil, proof, proof)
	h := v.Children[0].Handoff
	if h.Registration == nil || h.Registration.ManifestState != "matched" || len(h.Checks) != 1 ||
		h.Checks[0].MaterialState != "matched" || v.Children[1].Handoff.PinState != "matched" {
		t.Fatalf("lost valid evidence: %+v", h)
	}
	other := ports.SHA256(strings.Repeat("f", 64))
	verification.ProductInputSHA256 = &other
	p.RequirementChecks[proof.ReceiptID] = verification
	p.Children[1].Manifest.Dependencies[0].Generation--
	v = inspectHandoffs(p, nil, proof)
	if h = v.Children[0].Handoff; h.Registration.ManifestState != "matched" || h.Checks[0].MaterialState != "changed" ||
		v.Children[1].Handoff.PinState != "changed" || v.Children[1].Handoff.Pins[0].ProductID != "" {
		t.Fatal("Git manifest and material digests or generations were conflated")
	}
	for _, op := range []ports.Operation{ports.OpEvidence, ports.OpReceipts, ports.OpInputList} {
		v := inspectHandoffs(p, func(a ports.ActionHint) bool { return a.Operation != op }, proof)
		wire, _ := json.Marshal(v)
		if op != ports.OpReceipts && bytes.Contains(wire, []byte(material)) || op != ports.OpInputList && bytes.Contains(wire, []byte("receipt-fixture")) ||
			op == ports.OpEvidence && v.Children[0].Handoff != nil {
			t.Fatalf("disclosed evidence despite denied %v: %s", op, wire)
		}
	}
	receipt(false)
	if h = inspectHandoffs(p, nil, proof).Children[0].Handoff; h.Registration != nil || h.Checks[0].MaterialState != "unknown" {
		t.Fatal("registration survived a generation mismatch")
	}
}
