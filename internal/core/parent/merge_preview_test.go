package parent

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestDependencyPreviewManifest(t *testing.T) {
	initial, resolution, integrated := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	parentID := ports.TaskID("task-" + strings.Repeat("d", 32))
	target := ports.ChildSnapshot{Task: ports.TaskBinding{ID: ports.TaskID("task-" + strings.Repeat("f", 32)), ChildName: "target"}}
	integration := integrationCheckoutID(parentID, "target", 0)
	repo := ports.Repository{Root: t.TempDir(), Key: "fixture"}
	digest := contract.SHA256([]byte("parent"))
	dep := map[string]any{"node": "later", "task_id": "task-" + strings.Repeat("a", 32), "generation": 2,
		"product_id": "product-" + strings.Repeat("b", 64), "commit": strings.Repeat("4", 40), "tree": strings.Repeat("5", 40)}
	doc, err := contract.Encode(map[string]any{"parent_spec_sha256": digest, "initial_base": initial,
		"integration": map[string]any{"worktree_state": "present", "id": integration, "base_commit": initial, "repo_root": repo.Root, "repo_key": repo.Key, "branch": ports.TaskBranch(integration)}, "base_commit": integrated,
		"resolution": map[string]any{"commit": resolution, "recorded_at": 1}, "dependencies": []any{dep,
			map[string]any{"node": "earlier", "task_id": "task-" + strings.Repeat("c", 32), "generation": 0,
				"product_id": "product-" + strings.Repeat("e", 64), "commit": strings.Repeat("6", 40), "tree": strings.Repeat("7", 40)}}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := ReadManifest(doc)
	if err != nil {
		t.Fatal(err)
	}
	target.Manifest = &m
	snapshot := ports.ParentSnapshot{Task: ports.TaskBinding{ID: parentID}, Definition: ports.ParentDefinition{Digest: digest, Spec: ports.FrozenSpec{Base: ports.GitOID(initial)}}}
	for _, pin := range m.Dependencies {
		snapshot.Children = append(snapshot.Children, ports.ChildSnapshot{Task: ports.TaskBinding{ID: pin.TaskID, ChildName: pin.ChildName},
			State: "passed", RunID: &pin.RunID, Generation: pin.Generation, Artifact: &pin})
	}
	snapshot.Definition.Children = []ports.ChildDefinition{{Name: "later"}, {Name: "earlier"},
		{Name: "target", DependsOn: []string{"later", "earlier"}, Spec: ports.FrozenSpec{Repo: repo}}}
	snapshot.Children = append(snapshot.Children, target)
	ex := ports.ChildExecution{Parent: parentID, Child: target, Authority: &snapshot, Frozen: ports.FrozenSpec{Repo: repo}, Manifest: m}
	got, err := DependencyPreviewInput(ex)
	if err != nil || got.Repository != "fixture" || got.Mode != gitops.PreviewOrdered || got.Algorithm != gitops.PreviewAlgorithm ||
		string(got.Base) != initial || string(got.Resolution) != resolution || len(got.Candidates) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	for i, c := range got.Candidates {
		d := m.Dependencies[i]
		if c.Child != d.ChildName || c.TaskID != d.TaskID || c.ProductID != d.ProductID || c.Generation != d.Generation ||
			c.Tree != d.Tree || c.Commit != d.Commit || c.Source != "product" {
			t.Fatalf("step %d %+v", i, c)
		}
	}
	up := &snapshot.Children[0]
	prior := *up.Artifact
	up.Generation++
	up.Artifact.Generation++
	if _, err := DependencyPreviewInput(ex); err == nil {
		t.Fatal("old manifest after generation change")
	}
	*up.Artifact = prior

	up.Generation--
	pin := *up.Artifact
	up.Artifact.ProductID = got.Candidates[1].ProductID
	if _, err := DependencyPreviewInput(ex); err == nil {
		t.Fatal("superseded product accepted")
	}
	*up.Artifact = pin
	ex.Manifest, err = ReadManifest([]byte(strings.Replace(string(doc), resolution, initial, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DependencyPreviewInput(ex); err == nil {
		t.Fatal("unapproved resolution accepted")
	}
	ex.Manifest = m
	ex.Authority = nil
	if _, err := DependencyPreviewInput(ex); err == nil {
		t.Fatal("missing authority accepted")
	}
	ex.Authority = &snapshot
	for _, invalid := range []string{
		strings.Replace(string(doc), `"generation":2,`, "", 1),
		strings.Replace(string(doc), `"generation":2`, `"generation":null`, 1),
		strings.Replace(string(doc), resolution, "", 1),
	} {
		ex.Manifest, err = ReadManifest([]byte(invalid))
		if err != nil {
			t.Fatal(err)
		}
		snapshot.Children[2].Manifest = &ex.Manifest
		if _, err = DependencyPreviewInput(ex); err == nil {
			t.Fatalf("accepted incomplete binding: %s", invalid)
		}
	}
	ex.Manifest = m
	ex.Manifest.Digest = ""
	if _, err := DependencyPreviewInput(ex); err == nil {
		t.Fatal("accepted unbound manifest")
	}
}
