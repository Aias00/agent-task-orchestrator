package runtime

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestDependencyEvidenceSelectsCurrentAdmission(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(home, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	parent := ports.TaskID("fixture-parent")
	gen := ports.Generation(1)
	b := ports.TaskBinding{ID: "fixture-child", Kind: ports.ChildTask, ParentID: &parent, ChildName: "child",
		Generation: &gen, Repository: ports.Repository{Key: "fixture-repo", Root: filepath.Join(home, "repo")}}
	base := ports.GitOID(strings.Repeat("a", 40))
	tree := ports.GitOID(strings.Repeat("b", 40))
	wt := &ports.Worktree{Path: filepath.Join(home, "worktree"), Base: base}
	task := ports.TaskRecord{Worktree: wt, Spec: ports.FrozenSpec{Base: base, Digest: contract.SHA256([]byte("spec"))}}
	makeAdmission := func(integrated ports.GitOID) dependencyAdmission {
		t.Helper()
		doc, err := document(map[string]any{"base_commit": integrated, "input_tree": tree, "dependencies": []any{}})
		if err != nil {
			t.Fatal(err)
		}
		return dependencyAdmission{Version: 1, Producer: "parent_admission", Task: b.ID, Parent: parent, Child: b.ChildName,
			Generation: &gen, SpecSHA: task.Spec.Digest, Base: base, IntegratedBase: integrated, InputTree: &tree,
			Manifest: doc, Digest: contract.SHA256(doc), Repo: b.Repository.Key, Root: b.Repository.Root, Worktree: wt.Path}
	}
	event := func(id ports.EventID, kind string, detail any) ports.Event {
		t.Helper()
		doc, err := json.Marshal(detail)
		if err != nil {
			t.Fatal(err)
		}
		return ports.Event{Ref: ports.EventRef{TaskID: b.ID, ID: id}, Kind: kind, Detail: doc}
	}
	current := makeAdmission(base)
	readmitted := current
	readmitted.Producer = "parent_readmission"
	old := current
	zero := ports.Generation(0)
	old.Generation = &zero
	summary := event(2, "task_generation", map[string]any{"generation": gen, "input_digest": current.Digest})
	legacy := event(1, "dependency_manifest", map[string]any{"input_digest": current.Digest})
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		events []ports.Event
		reason string
	}{
		{"historical member has a new admission", []ports.Event{event(1, "dependency_manifest", readmitted)}, ""},
		{"newer stale generation is skipped", []ports.Event{event(1, "dependency_manifest", current), summary, event(3, "dependency_manifest", old)}, ""},
		{"generation summary and legacy only", []ports.Event{legacy, summary}, "dependency_manifest_missing_or_legacy"},
		{"generation zero cannot stand in for one", []ports.Event{event(1, "dependency_manifest", old)}, "dependency_manifest_missing_or_legacy"},
		{"duplicate current admission", []ports.Event{event(1, "dependency_manifest", current), event(2, "dependency_manifest", current)}, "dependency_manifest_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reason, err := dependencyEvidence(ctx, &handoffLedger{events: tc.events}, task, b)
			if err != nil || reason != tc.reason {
				t.Fatalf("receipt = %+v, reason = %q, error = %v", got, reason, err)
			}
			if reason == "" && (got == nil || got.Ref.ID != 1 || got.Digest != current.Digest) || reason != "" && got != nil {
				t.Fatalf("unexpected receipt %+v", got)
			}
		})
	}

	for name, mutate := range map[string]func(*dependencyAdmission){
		"task":          func(d *dependencyAdmission) { d.Task = "other-task" },
		"parent":        func(d *dependencyAdmission) { d.Parent = "other-parent" },
		"child":         func(d *dependencyAdmission) { d.Child = "other-child" },
		"spec":          func(d *dependencyAdmission) { d.SpecSHA = contract.SHA256([]byte("other spec")) },
		"base":          func(d *dependencyAdmission) { d.Base = "other-base" },
		"repo":          func(d *dependencyAdmission) { d.Repo = "other-repo" },
		"root":          func(d *dependencyAdmission) { d.Root = "/other-root" },
		"worktree":      func(d *dependencyAdmission) { d.Worktree = "/other-worktree" },
		"input tree":    func(d *dependencyAdmission) { d.InputTree = &base },
		"digest":        func(d *dependencyAdmission) { d.Digest = contract.SHA256([]byte("other manifest")) },
		"nested change": func(d *dependencyAdmission) { d.Manifest = []byte(`{"base_commit":"changed","dependencies":[]}`) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := current
			mutate(&bad)
			ledger := &handoffLedger{events: []ports.Event{event(1, "dependency_manifest", bad)}}
			got, reason, err := dependencyEvidence(ctx, ledger, task, b)
			if err != nil || got != nil || reason != "dependency_manifest_invalid" {
				t.Fatalf("receipt = %+v, reason = %q, error = %v", got, reason, err)
			}
		})
	}

	integrated := ports.GitOID(strings.Repeat("c", 40))
	ledger := &handoffLedger{events: []ports.Event{event(1, "dependency_manifest", makeAdmission(integrated))}}
	if got, reason, err := dependencyEvidence(ctx, ledger, task, b); got != nil || reason != "dependency_manifest_invalid" || err != nil {
		t.Fatalf("child accepted a distinct integrated base: %+v, %q, %v", got, reason, err)
	}
	b.Kind = ports.FinalTask
	if got, reason, err := dependencyEvidence(ctx, ledger, task, b); got == nil || reason != "" || err != nil {
		t.Fatalf("final requires distinct base support: %+v, %q, %v", got, reason, err)
	}
	b.Kind, b.Generation = ports.ChildTask, &zero
	ledger.events = []ports.Event{event(1, "dependency_manifest", old)}
	if got, reason, err := dependencyEvidence(ctx, ledger, task, b); got == nil || reason != "" || err != nil {
		t.Fatalf("first generation admission = %+v, %q, %v", got, reason, err)
	}
}
