package parent

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestHistoricalDependencyPinMatchesFrozenArtifactAtCurrentGeneration(t *testing.T) {
	up := ports.TaskID("task-" + strings.Repeat("a", 32))
	run := ports.RunID("run-" + strings.Repeat("b", 32))
	a := ports.DependencyProduct{ChildName: "up", TaskID: up, RunID: run, Generation: 2,
		ProductID: ports.ProductID("product-" + strings.Repeat("c", 64)),
		Commit:    ports.GitOID(strings.Repeat("d", 40)), Tree: ports.GitOID(strings.Repeat("e", 40))}
	artifact := map[string]any{"task_id": up, "run_id": run, "product_id": a.ProductID,
		"commit": a.Commit, "tree": a.Tree, "input_revision": 7}
	doc, err := contract.Encode(map[string]any{"artifact": artifact})
	if err != nil {
		t.Fatal(err)
	}
	source := ports.ChildSnapshot{Task: ports.TaskBinding{ID: up, ChildName: "up"}, RunID: &run,
		Generation: a.Generation, Artifact: &a, Document: doc}
	artifact["node"] = "up"
	check := func(want bool) {
		t.Helper()
		raw, err := contract.Encode(map[string]any{"dependencies": []any{artifact}})
		if err != nil {
			t.Fatal(err)
		}
		manifest, err := ReadManifest(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := matchesDependencyPin(&manifest, source); got != want {
			t.Fatalf("matchesDependencyPin = %v for %s", got, raw)
		}
		passed := source
		passed.State = "passed"
		matches := CheckpointPinMatcher(&manifest)
		if matches(passed) != want || matches(source) {
			t.Fatalf("checkpoint projection disagrees with current dependency: %s", raw)
		}
	}
	check(true)
	artifact["input_revision"] = 8
	check(false)
	artifact["input_revision"] = 7
	artifact["generation"] = 1
	check(false)
	artifact["generation"] = 2
	check(true)
}

func TestRebuildRetainsActiveDescendantBinding(t *testing.T) {
	up, down := ports.TaskID("task-"+strings.Repeat("a", 32)), ports.TaskID("task-"+strings.Repeat("b", 32))
	run := ports.RunID("run-" + strings.Repeat("a", 32))
	c := checkpoint{
		order: []string{"up", "down", Final},
		definitions: map[string]ports.ChildDefinition{"up": {Name: "up"}, "down": {Name: "down", DependsOn: []string{"up"}},
			Final: {Name: Final, DependsOn: []string{"up", "down"}}},
		nodes: map[string]record.Object{"up": {}, "down": {}, Final: {}}, state: record.Object{},
		snapshot: ports.ParentSnapshot{Children: []ports.ChildSnapshot{
			{Task: ports.TaskBinding{ID: up, ChildName: "up"}, State: "passed", Generation: 1},
			{Task: ports.TaskBinding{ID: down, ChildName: "down"}, State: "running", Generation: 2, RunID: &run}},
			Final: ports.ChildSnapshot{Task: ports.TaskBinding{ChildName: Final}, State: "pending"}},
	}
	_ = c.nodes["down"].Set("task_id", down)
	_ = c.nodes["down"].Set("generation", 2)
	_ = c.nodes["down"].Set("run_id", run)
	_ = c.nodes["down"].Set("state", "running")
	if err := c.rebuild("up"); err != nil {
		t.Fatal(err)
	}
	after := c.nodes["down"]
	history := record.Get[[]record.Object](after, "history")
	if record.Get[ports.TaskID](after, "task_id") != down || record.Get[ports.Generation](after, "generation") != 3 ||
		record.Get[string](after, "state") != "resetting" || !occupies("resetting") ||
		len(history) != 1 || record.Get[ports.RunID](history[0], "run_id") != run ||
		record.Get[ports.Generation](history[0], "generation") != 2 {
		t.Fatalf("rebuild lost previous ownership: %s", after["history"])
	}
}

func TestFinalKeepsOriginalVerificationBase(t *testing.T) {
	initial := ports.GitOID(strings.Repeat("1", 40))
	integrated := ports.GitOID(strings.Repeat("2", 40))
	tree := ports.GitOID(strings.Repeat("3", 40))
	doc, err := contract.Encode(map[string]any{"initial_base": initial, "base_commit": integrated, "input_tree": tree, "dependencies": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := ReadManifest(doc)
	if err != nil {
		t.Fatal(err)
	}
	id := ports.TaskID("task-" + strings.Repeat("f", 32))
	c := checkpoint{snapshot: ports.ParentSnapshot{Final: ports.ChildSnapshot{
		Task: ports.TaskBinding{Kind: ports.FinalTask, ID: id, ChildName: Final}, Manifest: &m}},
		definitions: map[string]ports.ChildDefinition{Final: {Spec: ports.FrozenSpec{Base: initial}}},
		nodes:       map[string]record.Object{Final: {}}}
	ex, err := c.execution(Final)
	if err != nil {
		t.Fatal(err)
	}
	if ex.Frozen.Base != initial || ex.Manifest.Base != integrated || ex.Manifest.InputTree == nil || *ex.Manifest.InputTree != tree {
		t.Fatalf("wrong final base or checkout tree: %+v", ex)
	}
}

func TestVerifyChildRejectsUncoveredOrDifferentPrefix(t *testing.T) {
	id := ports.TaskID("task-" + strings.Repeat("a", 32))
	run := ports.RunID("run-" + strings.Repeat("b", 32))
	key := ports.RequestKey("fixture-input")
	input, created, err := record.AppendInput(contract.Codec{}, nil, id, "operator", ports.OriginCLI, ports.InputAddRequest{
		Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: id}, Key: &key}, Text: "synthetic required context",
	}, func() error { return nil })
	if err != nil || !created {
		t.Fatalf("fixture input: %v", err)
	}
	frozen, err := task.FreezeInputRecords(id, []ports.InputRecord{input})
	if err != nil {
		t.Fatal(err)
	}
	gen := ports.Generation(2)
	b := ports.TaskBinding{ID: id, Generation: &gen}
	binding := ports.RunBinding{Task: b, RunID: run, Attempt: 1}
	base := ports.GitOID(strings.Repeat("1", 40))
	ex := ports.ChildExecution{Child: ports.ChildSnapshot{Task: b, Generation: gen}, Frozen: ports.FrozenSpec{Base: base}, Inputs: []ports.InputRecord{input}}
	r := ports.ChildReport{Run: &ports.RunRecord{Binding: binding}, Product: &ports.Product{ID: ports.ProductID("product-" + strings.Repeat("a", 64)), Base: base, Run: binding}}
	if err := verifyProduct(ex, r); code(err) != ports.ErrInputPending {
		t.Fatalf("uncovered product: %v", err)
	}
	bad := ports.SHA256(strings.Repeat("0", 64))
	r.Product.InputRevision, r.Product.InputSHA256 = &frozen.Revision, &bad
	if err := verifyProduct(ex, r); code(err) != ports.ErrInputPending {
		t.Fatalf("changed prefix: %v", err)
	}
	r.Product.InputSHA256 = &frozen.Digest
	if err := verifyProduct(ex, r); err != nil {
		t.Fatal(err)
	}
}
