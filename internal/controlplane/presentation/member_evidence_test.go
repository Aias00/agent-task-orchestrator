package presentation

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestMemberEvidenceKeepsPublicBindingAndOmitsBundleInternals(t *testing.T) {
	parentID := ports.TaskID("parent")
	child := ports.ChildSnapshot{
		Task: ports.TaskBinding{ID: "child", ParentID: &parentID, ChildName: "phase", Kind: ports.ChildTask},
		Manifest: &ports.IntegrationManifest{
			Base: "base", Digest: "input-digest", Dependencies: []ports.DependencyProduct{{ChildName: "upstream", Bundle: &ports.BundleManifest{Ref: "/private-ref"}}},
			Document: json.RawMessage(`{"integrated_bundle":{"internal_path":"/private-ref"}}`),
		},
	}
	p := &ports.ParentSnapshot{Task: ports.TaskBinding{ID: parentID}, Definition: ports.ParentDefinition{
		Digest: "spec-digest", Children: []ports.ChildDefinition{{Name: "phase", Spec: ports.FrozenSpec{
			Document: json.RawMessage(`{"repo_root":"/private-ref","worker_contract":{"objective":"fixture","sandbox":{"mode":"workspace-write","writable_roots":["/private-ref"]}}}`),
		}}},
	}}
	for _, section := range []ports.EvidenceSection{ports.EvidenceManifest, ports.EvidenceSpec} {
		project := New()
		view, err := project.MemberEvidence(p, child, section)
		if err != nil {
			t.Fatal(err)
		}
		doc := project.Evidence(view)
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if doc["task_id"] != child.Task.ID || doc["parent_task_id"] != parentID ||
			doc["child_key"] != "phase" || doc[string(section)] == nil || strings.Contains(string(raw), "/private-ref") {
			t.Fatalf("public evidence: %s", raw)
		}
	}
}

func TestMemberEvidenceShowsOnlyCurrentRegisteredProductReceipt(t *testing.T) {
	parentID := ports.TaskID("task-00000000000000000000000000000001")
	childID := ports.TaskID("task-00000000000000000000000000000002")
	runID := ports.RunID("run-00000000000000000000000000000001")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	state := fmt.Appendf(nil, `{
		"nodes":{"build":{"task_id":%q,"generation":2,"run_id":%q}},
		"receipt_outbox":{"keys":{"receipt-current":1,"receipt-prior":2},"consumers":{},
		"events":[
			{"parent_id":%q,"child_id":%q,"child_key":"build","generation":2,"run_id":%q,
			"product_id":%q,"receipt_id":"receipt-current","cursor":1,"type":"passed","created_at":100},
			{"parent_id":%q,"child_id":%q,"child_key":"build","generation":1,"run_id":%q,
			"product_id":%q,"receipt_id":"receipt-prior","cursor":2,"type":"passed","created_at":200}
		]}}`, childID, runID, parentID, childID, runID, product, parentID, childID, runID, product)
	parent := &ports.ParentSnapshot{Task: ports.TaskBinding{ID: parentID}, Document: state}
	child := ports.ChildSnapshot{
		Task:       ports.TaskBinding{ID: childID, Kind: ports.ChildTask, ChildName: "build", ParentID: &parentID},
		Generation: 2, RunID: &runID, State: "passed",
		Artifact: &ports.DependencyProduct{TaskID: childID, RunID: runID, Generation: 2, ProductID: product},
	}
	project := New()
	manifest, err := project.MemberEvidence(parent, child, ports.EvidenceManifest)
	if err != nil {
		t.Fatal(err)
	}
	got := project.Evidence(manifest)["registered_receipt"]
	raw, err := json.Marshal(got)
	if err != nil || !strings.Contains(string(raw), `"receipt_id":"receipt-current"`) ||
		!strings.Contains(string(raw), `"at":100`) || strings.Contains(string(raw), "acknowledged") {
		t.Fatalf("registered receipt = %s, %v", raw, err)
	}
	child.Artifact.Generation = 1
	manifest, err = project.MemberEvidence(parent, child, ports.EvidenceManifest)
	if err != nil || project.Evidence(manifest)["registered_receipt"] != nil {
		t.Fatalf("stale product escaped current evidence: %s, %v", manifest.Document, err)
	}
}
