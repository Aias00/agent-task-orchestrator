package contract

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestParallelPlanAnalysis(t *testing.T) {
	child := func(name string, deps ...string) ports.ChildDefinition {
		return ports.ChildDefinition{Name: name, DependsOn: deps}
	}
	for _, tc := range []struct {
		name     string
		children []ports.ChildDefinition
		want     ParallelPlan
	}{
		{
			name: "chain excluding final acceptance",
			children: []ports.ChildDefinition{
				child("a"), child("b", "a"), child("c", "b"), child(FinalChild, "c", "a", "b"),
			},
			want: ParallelPlan{Width: 1, CriticalPath: 3, InitialReady: []string{"a"},
				Priority: []string{"a", "b", "c"}, Recommended: 1},
		},
		{
			name: "fan out and join",
			children: []ports.ChildDefinition{
				child("a"), child("b", "a"), child("c", "a"), child("d", "a"), child("e", "b", "c", "d"),
			},
			want: ParallelPlan{Width: 3, CriticalPath: 3, InitialReady: []string{"a"},
				Priority: []string{"a", "b", "c", "d", "e"}, Recommended: 3},
		},
		{
			// The antichain {z, x, y} crosses two waves of size two.
			name: "width exceeds largest wave",
			children: []ports.ChildDefinition{
				child("z"), child("a"), child("x", "a"), child("y", "a"),
			},
			want: ParallelPlan{Width: 3, CriticalPath: 2, InitialReady: []string{"z", "a"},
				Priority: []string{"a", "z", "x", "y"}, Recommended: 2},
		},
		{
			// A matching restricted to direct edges would give width three.
			name: "transitive chain cover through a bottleneck",
			children: []ports.ChildDefinition{
				child("b"), child("a"), child("join", "b", "a"), child("y", "join"), child("x", "join"),
			},
			want: ParallelPlan{Width: 2, CriticalPath: 3, InitialReady: []string{"b", "a"},
				Priority: []string{"b", "a", "join", "y", "x"}, Recommended: 2},
		},
		{
			name: "matching reassigns shared successor",
			children: []ports.ChildDefinition{
				child("a"), child("b"), child("c", "a", "b"), child("d", "a"),
			},
			want: ParallelPlan{Width: 2, CriticalPath: 2, InitialReady: []string{"a", "b"},
				Priority: []string{"a", "b", "c", "d"}, Recommended: 2},
		},
		{
			// Both roots reach three distinct children. Counting both paths
			// to d would incorrectly promote a ahead of z.
			name: "diamond deduplication and frozen ties",
			children: []ports.ChildDefinition{
				child("z"), child("a"), child("b", "a"), child("c", "a"), child("p", "z"),
				child("d", "c", "b"), child("x", "p"), child("y", "p"),
			},
			want: ParallelPlan{Width: 4, CriticalPath: 3, InitialReady: []string{"z", "a"},
				Priority: []string{"z", "a", "p", "b", "c", "d", "x", "y"}, Recommended: 3},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := slices.Clone(tc.children)
			for i := range before {
				before[i].DependsOn = slices.Clone(before[i].DependsOn)
			}
			got, err := AnalyzeParallelPlan(tc.children)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("plan = %+v, %v, want %+v", got, err, tc.want)
			}
			if !reflect.DeepEqual(before, tc.children) {
				t.Fatal("analysis mutated the input graph")
			}
		})
	}

	t.Run("frozen nine-child plan", func(t *testing.T) {
		codec, repo := fixtureCodec(t)
		worker := object{"objective": "test", "scope": "fixture", "authorization": "inspect",
			"acceptance": []object{{"id": "proof", "kind": "manual", "description": "check"}}}
		item := func(key string, deps ...string) object {
			return object{"child_key": key, "depends_on": append([]string{}, deps...), "worker_contract": worker}
		}
		doc, err := Encode(object{"schema_version": 1, "repo": repo.Alias, "base_ref": fixtureBase,
			"max_parallel": 1, "worker_contract": worker, "children": []object{
				item("M"), item("P", "M"), item("R"), item("C", "R"), item("B"),
				item("F", "B"), item("S", "B"), item("X", "C"), item("H", "P", "C"),
			}})
		if err != nil {
			t.Fatal(err)
		}
		parent, err := codec.NormalizeParent(t.Context(), ports.SpecNormalization{Repository: repo,
			Source: ports.SpecSource{RepoAlias: repo.Alias, RawSpec: doc}})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := AnalyzeParallelPlan(parent.Children)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(plan)
		if err != nil {
			t.Fatal(err)
		}
		var got object
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		want := object{"width": 4.0, "critical_path": 3.0, "recommended": 3.0,
			"initial_ready": []any{"B", "M", "R"}, "priority": []any{"R", "M", "B", "C", "P", "F", "S", "H", "X"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("plan = %s, want %v", data, want)
		}
	})

	t.Run("64 children", func(t *testing.T) {
		var children []ports.ChildDefinition
		var names []string
		for i := range 64 {
			name := fmt.Sprintf("child-%02d", i)
			children = append(children, child(name))
			names = append(names, name)
		}
		plan, err := AnalyzeParallelPlan(children)
		if err != nil || plan.Width != 64 || plan.CriticalPath != 1 || plan.Recommended != 16 ||
			!slices.Equal(plan.Priority, names) || !slices.Equal(plan.InitialReady, names) {
			t.Fatalf("independent children = %+v, %v", plan, err)
		}
		// Make the top bit the sole prerequisite at the start of a long chain.
		for i := range len(children) - 1 {
			children[i].DependsOn = []string{children[i+1].Name}
		}
		slices.Reverse(names)
		plan, err = AnalyzeParallelPlan(children)
		if err != nil || plan.Width != 1 || plan.CriticalPath != 64 || plan.Recommended != 1 ||
			!slices.Equal(plan.Priority, names) || !slices.Equal(plan.InitialReady, names[:1]) {
			t.Fatalf("chain = %+v, %v", plan, err)
		}
	})

	for name, graph := range map[string][]ports.ChildDefinition{
		"cycle":                {child("a", "b"), child("b", "a")},
		"missing dependency":   {child("a", "missing")},
		"duplicate child":      {child("a"), child("a")},
		"duplicate dependency": {child("a"), child("b", "a", "a")},
		"depends on final":     {child("a", FinalChild), child(FinalChild, "a")},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := AnalyzeParallelPlan(graph); err == nil || PublicError(err).Code != ports.ErrInvalidSpec {
				t.Fatalf("expected invalid spec, got %v", err)
			}
		})
	}
}
