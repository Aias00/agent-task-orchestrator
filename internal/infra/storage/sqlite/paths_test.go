package sqlite

import (
	"reflect"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
)

func TestExpectedPathsStorage(t *testing.T) {
	s, ctx, legacy := fixtureLocal(t)
	old, err := s.Task(ctx, fixtureTask)
	must(t, err)
	if old.Spec.Digest != legacy.Spec.Digest || old.Spec.Digest != contract.SHA256(old.Spec.Document) || old.Spec.Contract.ExpectedWritePaths != nil || old.Spec.Contract.ExpectedReadPaths != nil ||
		contract.CompareScopes(old.Spec.Contract, old.Spec.Contract).Status != "scope_unknown" {
		t.Fatal("legacy scope changed")
	}
	must(t, InitializeParents(ctx, s.path))
	parents, err := OpenParents(ctx, s.path, fixtureCodec{}, false)
	must(t, err)
	defer parents.Close()
	admission := parentfixture.PathAdmission(t, false)
	p, err := parents.CreateParent(ctx, admission)
	must(t, err)
	parentfixture.CheckPaths(t, p.Definition, p.Definition)
	saved, err := parents.Parent(ctx, p.Task.ID)
	must(t, err)
	parentfixture.CheckPaths(t, saved.Definition, p.Definition)
	children, err := record.RepairGraph(saved.Definition.Children, "first", "repair")
	must(t, err)
	if !reflect.DeepEqual(children[0].Spec.Contract, saved.Definition.Children[0].Spec.Contract) {
		t.Fatal("repair lost target declarations")
	}
	if !reflect.DeepEqual(task.FinalDefinition(saved.Definition).Spec.Contract, saved.Definition.Spec.Contract) {
		t.Fatal("final lost parent declarations")
	}

	spec := saved.Definition.Children[0].Spec
	direct, err := contract.ReadFrozenTask(spec.Document, spec.Digest, spec.Repo, spec.BaseTree)
	must(t, err)
	for _, kind := range []string{"codex", "child_task"} {
		binding := saved.Children[0].Task
		session := fixtureSession
		origin := ports.SubmissionOrigin{Kind: kind}
		if kind == "codex" {
			binding = legacy.Summary.Task
			binding.ID = "task-00000000000000000000000000000002"
			origin.SessionID = &session
		}
		_, err = s.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}, Spec: spec, Origin: origin}})
		must(t, err)
		got, err := s.Task(ctx, binding.ID)
		must(t, err)
		w := got.Spec.Contract
		if w.ExpectedWritePaths == nil || !reflect.DeepEqual(*w.ExpectedWritePaths, []string{}) {
			t.Fatal(kind, "lost explicit empty writes")
		}
		if w.ExpectedReadPaths == nil || !reflect.DeepEqual(*w.ExpectedReadPaths, []string{"src/x"}) {
			t.Fatal(kind, "lost reads")
		}
		if !reflect.DeepEqual(w.ExpectedWritePaths, direct.Contract.ExpectedWritePaths) || !reflect.DeepEqual(w.ExpectedReadPaths, direct.Contract.ExpectedReadPaths) || got.Spec.Digest != direct.Digest {
			t.Fatal("storage diverged from frozen task")
		}
	}

	cluster, _, err := record.NewParentForStore(fixtureCodec{}, parentfixture.PathAdmission(t, true), "cluster", "fixture")
	must(t, err)
	node := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "fixture-node"}
	must(t, parents.SaveClusterMirror(ctx, cluster.ParentSnapshot, node, cluster.Definition.NodeRepositories[node.Node], cluster.SpecDigest))
	mirror, err := parents.Parent(ctx, cluster.Task.ID)
	must(t, err)
	parentfixture.CheckPaths(t, mirror.Definition, cluster.Definition)
}
