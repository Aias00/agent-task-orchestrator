package presentation

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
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
