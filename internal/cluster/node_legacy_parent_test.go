package cluster

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type replayLegacyParent struct {
	ParentNodeAuthority
	p        ports.ParentSnapshot
	fence    ports.Epoch
	losePost bool
	calls    int
}

func (a *replayLegacyParent) LegacyParentMember(_ context.Context, _ ports.NodeBinding, _ ports.TaskID, name string, f *ports.ParentFence, _, _ string) (ports.ParentSnapshot, error) {
	if f == nil {
		return a.p, nil
	}
	a.calls++
	if f.Fence != a.fence || a.losePost && a.calls == 2 {
		return ports.ParentSnapshot{}, contract.Error(ports.ErrLeaseLost, nil)
	}
	child, err := childSnapshot(a.p, name)
	if err != nil {
		return a.p, err
	}
	f.Generation, f.RunID, f.ManifestSHA = child.Generation, child.RunID, &child.Manifest.Digest
	return a.p, nil
}

func (a *replayLegacyParent) LegacyParentCommand(context.Context, ports.NodeBinding, ports.ParentFence, ports.CommandID, ports.CommandKind) error {
	return contract.Error(ports.ErrForbidden, nil)
}

func (a *replayLegacyParent) FenceParent(context.Context, ports.ParentFence, ports.NodeBinding) (ports.ParentSnapshot, error) {
	return a.p, nil
}

func (a *replayLegacyParent) WithParentFence(ctx context.Context, _ ports.ParentFence, _ ports.NodeBinding, _ bool, fn func(context.Context, ports.ParentSnapshot) error) error {
	return fn(ctx, a.p)
}

type replayLegacyMirror struct{}

func (replayLegacyMirror) SaveClusterMirror(context.Context, ports.ParentSnapshot, ports.NodeBinding, ports.Repository, ports.SHA256) error {
	return nil
}

func TestLegacyWorkflowReplaysRetainedRunAfterLostFence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ATO_HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	ctx := t.Context()
	b := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "pinned"}
	repo := ports.Repository{Alias: "fixture", Root: home, Key: ports.RepoKey(home + "/.git")}
	id := ports.TaskID("task-00000000000000000000000000000001")
	base := ports.GitOID("0123456789012345678901234567890123456789")
	tree := ports.GitOID("1234567890123456789012345678901234567890")
	frozen, err := contract.Encode(map[string]any{"base_ref": base})
	if err != nil {
		t.Fatal(err)
	}
	spec := ports.FrozenSpec{Base: base, Document: frozen, Digest: contract.SHA256(frozen), Repo: repo}
	manifest, err := contract.Encode(map[string]any{"dependencies": []any{}, "base_commit": base, "input_tree": tree})
	if err != nil {
		t.Fatal(err)
	}
	gen := ports.Generation(0)
	child := ports.ChildSnapshot{Task: ports.TaskBinding{ID: record.StableTaskID(id, "child"), ParentID: &id, ChildName: "child", Kind: ports.ChildTask, Generation: &gen},
		State: "launching", Manifest: &ports.IntegrationManifest{Base: base, InputTree: &tree, Document: manifest, Digest: contract.SHA256(manifest)},
		Document: ports.JSONDocument(`{"launch_attempts":1}`)}
	state := ports.JSONDocument(`{"nodes":{"child":{},"__final__":{}}}`)
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: id}, Definition: ports.ParentDefinition{
		Spec: spec, Children: []ports.ChildDefinition{{Name: "child", Spec: spec, Execution: &b.Node}},
		Document: ports.JSONDocument(`{}`), MaxParallel: 1, NodeRepositories: map[ports.NodeID]ports.Repository{b.Node: repo}},
		Children: []ports.ChildSnapshot{child}, Final: ports.ChildSnapshot{Task: ports.TaskBinding{Kind: ports.FinalTask, ChildName: "__final__"}},
		Document: state, Epoch: 1}
	authority := &replayLegacyParent{p: p, fence: 2, losePost: true}
	run := ports.RunID("run-00000000000000000000000000000001")
	journal := &replayInputJournal{entry: &ports.JournalEntry{State: ports.EffectApplied, RunID: &run}}
	n := &Node{Binding: b, Journal: journal, Parent: &ParentNode{Authority: authority, Mirror: replayLegacyMirror{}},
		Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
	f := ports.ParentFence{ParentID: id, ChildName: "child", Owner: "scheduler", Fence: 2, ControlEpoch: p.Epoch}
	if data, err := n.LegacyParent(ctx, b, id, "child", &f, "workflow_submit", nil); data != nil || errorCode(err) != ports.ErrLeaseLost {
		t.Fatalf("lost post-dispatch response: %v %v", data, err)
	}
	authority.fence++
	if _, err := n.LegacyParent(ctx, b, id, "child", &f, "workflow_submit", nil); errorCode(err) != ports.ErrLeaseLost {
		t.Fatalf("old fence after takeover: %v", err)
	}
	f.Fence = authority.fence
	got, err := n.LegacyParent(ctx, b, id, "child", &f, "workflow_submit", nil)
	result, ok := got.(map[string]any)
	if err != nil || !ok || result["run_id"] != run || journal.entry.RunID == nil || *journal.entry.RunID != run {
		t.Fatalf("replacement fence did not replay retained run: %v %v", got, err)
	}
}
