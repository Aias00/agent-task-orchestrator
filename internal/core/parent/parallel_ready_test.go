package parent

import (
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestParallelReadyOrder(t *testing.T) {
	child := func(name string, deps ...string) ports.ChildDefinition {
		return ports.ChildDefinition{Name: name, DependsOn: deps}
	}
	access := func(name string, writes, reads []string) ports.ChildDefinition {
		def := child(name)
		def.Spec.Contract = ports.WorkerContract{ExpectedWritePaths: &writes, ExpectedReadPaths: &reads}
		return def
	}
	check := func(t *testing.T, c *checkpoint, verified map[string]bool, want ...string) []parallelReadyChild {
		t.Helper()
		got, err := c.parallelReadyOrder(verified)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.EqualFunc(got, want, func(item parallelReadyChild, name string) bool { return item.Name == name }) {
			t.Fatalf("order = %+v, want %v", got, want)
		}
		return got
	}

	t.Run("critical chain before fanout and frozen ties", func(t *testing.T) {
		c := parallelReadyFixture(t,
			child("solo"), child("short"), child("wide"), child("root"),
			child("tip", "short"), child("one", "wide"), child("two", "wide"),
			child("middle", "root"), child("end", "middle"))
		order := slices.Clone(c.order)
		first := check(t, c, nil, "root", "wide", "short", "solo")
		second := check(t, c, nil, "root", "wide", "short", "solo")
		if !slices.Equal(first, second) || !slices.Equal(c.order, order) ||
			c.snapshot.Definition.Children[0].Name != "solo" {
			t.Fatal("selection changed the checkpoint or the next round")
		}
	})

	t.Run("diamond requires current products on both branches", func(t *testing.T) {
		auth, _, _, _, _, _, _ := newTargetedReworkFixture(t)
		c := parallelReadyFixture(t, child("export"), child("integration", "export"), child("docs", "export"),
			child("join", "docs", "integration"), child("tail", "join"), child("free"))
		for i, upstream := range auth.snapshot.Children {
			upstream.Artifact.Tree = upstream.Artifact.Commit
			c.snapshot.Children[i] = upstream
		}
		verified := map[string]bool{"export": true, "integration": true, "docs": true}
		left, right := &c.snapshot.Children[1], &c.snapshot.Children[2]
		left.State, right.State = "retry_pending", "pending"
		check(t, c, verified, "integration", "docs", "free")
		check(t, c, nil, "free")
		c.snapshot.Children[0].Generation++
		check(t, c, verified, "free")
		c.snapshot.Children[0].Generation--
		left.State = "passed"
		check(t, c, verified, "docs", "free")
		right.State = "passed"
		right.Input.Pending = true
		check(t, c, verified, "free")
		right.Input.Pending = false
		check(t, c, verified, "join", "free")
		manifest, err := c.plan("join")
		if err != nil || len(manifest.Dependencies) != 2 || manifest.Dependencies[0].ChildName != "docs" ||
			manifest.Dependencies[1].ChildName != "integration" {
			t.Fatalf("dependency order changed: %+v, %v", manifest.Dependencies, err)
		}
		c.snapshot.Stop = true
		check(t, c, verified)
	})

	t.Run("active writes and directory boundaries", func(t *testing.T) {
		c := parallelReadyFixture(t,
			access("file", []string{"shared.go"}, []string{}),
			access("nested", []string{"src/lib/x.go"}, []string{}),
			access("mixed", []string{"docs/index"}, []string{}),
			access("adjacent", []string{"src2/lib/x.go"}, []string{"docs/index"}),
			access("active", []string{"shared.go", "src/"}, []string{"docs/index"}))
		c.snapshot.Children[4].State = "unknown"
		got := check(t, c, nil, "adjacent", "file", "nested", "mixed")
		if got[0].WriteOverlap || got[0].ReadWriteOverlap || got[0].ScopeUnknown ||
			!got[1].WriteOverlap || !got[2].WriteOverlap || !got[3].ReadWriteOverlap {
			t.Fatalf("active comparisons = %+v", got)
		}
	})

	t.Run("same round choices and unknown declarations", func(t *testing.T) {
		reader := access("reader", []string{}, []string{"api/data.go"})
		reader.Spec.Contract.ExpectedWritePaths = nil
		c := parallelReadyFixture(t,
			access("first", []string{"api/"}, []string{}),
			access("writer", []string{"api/data.go"}, []string{}),
			reader, child("unknown"), access("free", []string{"apiary/"}, []string{}))
		got := check(t, c, nil, "first", "unknown", "free", "writer", "reader")
		if got[0].ScopeUnknown || !got[1].ScopeUnknown || !got[1].ReadScopeUnknown ||
			!got[2].ScopeUnknown || !got[3].WriteOverlap || !got[4].ReadWriteOverlap || !got[4].ScopeUnknown {
			t.Fatalf("same-round comparisons = %+v", got)
		}
		c.snapshot.Children[0].State = "blocked"
		check(t, c, nil, "writer", "unknown", "free", "reader")
	})

	t.Run("dispatch recovery and final gate", func(t *testing.T) {
		auth, _, _, _, _, _, _ := newTargetedReworkFixture(t)
		auth.snapshot.Final.State = "pending"
		for _, upstream := range auth.snapshot.Children {
			upstream.Artifact.Tree = upstream.Artifact.Commit
		}
		c, err := load(auth.snapshot, nil)
		if err != nil {
			t.Fatal(err)
		}
		verified := map[string]bool{"export": true, "integration": true, "docs": true}
		check(t, c, verified, Final)
		for _, state := range []string{"reserved", "preparing", "integration_conflict", "blocked", "resetting"} {
			c.snapshot.Children[0].State = state
			check(t, c, verified)
		}
	})
}

func parallelReadyFixture(t *testing.T, children ...ports.ChildDefinition) *checkpoint {
	t.Helper()
	snapshot := ports.ParentSnapshot{
		Definition: ports.ParentDefinition{Children: children, MaxParallel: 2},
		Final:      ports.ChildSnapshot{Task: ports.TaskBinding{ChildName: Final}, State: "pending"},
	}
	nodes := map[string]any{Final: map[string]string{"state": "pending"}}
	for _, def := range children {
		snapshot.Children = append(snapshot.Children, ports.ChildSnapshot{
			Task: ports.TaskBinding{ChildName: def.Name}, State: "pending",
		})
		nodes[def.Name] = map[string]string{"state": "pending"}
	}
	doc, err := contract.Encode(map[string]any{"nodes": nodes})
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Document = doc
	c, err := load(snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
