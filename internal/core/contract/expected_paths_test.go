package contract

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestExpectedPathsFreeze(t *testing.T) {
	codec, repo := fixtureCodec(t)
	raw, err := parseObject(fixture(t, "core", "spec-input.json"), ports.ErrInvalidJSON)
	if err != nil {
		t.Fatal(err)
	}
	worker := raw["worker_contract"].(object)
	normalize := func() ports.FrozenSpec {
		t.Helper()
		doc, err := Encode(raw)
		if err != nil {
			t.Fatal(err)
		}
		spec, err := codec.NormalizeTask(t.Context(), ports.SpecNormalization{Repository: repo, Source: ports.SpecSource{RepoAlias: repo.Alias, RawSpec: doc}})
		if err != nil {
			t.Fatal(err)
		}
		return spec
	}
	old := normalize()
	if old.Contract.ExpectedWritePaths != nil || bytes.Contains(old.Document, []byte("expected_write_paths")) ||
		CompareScopes(old.Contract, old.Contract).Status != "scope_unknown" {
		t.Fatal("legacy contract acquired a scope")
	}
	worker["expected_write_paths"] = []string{}
	empty := normalize()
	if empty.Digest == old.Digest || empty.Contract.ExpectedWritePaths == nil || *empty.Contract.ExpectedWritePaths == nil {
		t.Fatal("explicit empty write set lost")
	}
	worker["expected_read_paths"] = []string{"src/a/", "./src//a/", "src/a", "src/b"}
	spec := normalize()
	restored, err := ReadFrozenTask(spec.Document, spec.Digest, repo, fixtureTree)
	if err != nil || spec.Digest == empty.Digest || !slices.Equal(*restored.Contract.ExpectedReadPaths, []string{"src/a", "src/a/", "src/b"}) ||
		restored.Contract.ExpectedWritePaths == nil || len(*restored.Contract.ExpectedWritePaths) != 0 {
		t.Fatalf("round trip %s %v", spec.Document, err)
	}
	view, err := WorkerContractView(restored, ports.StandaloneTask)
	if err != nil || !bytes.Contains(view, []byte(`"expected_write_paths":[]`)) {
		t.Fatalf("worker view %s %v", view, err)
	}
	worker["expected_write_paths"] = []any{}
	worker["expected_read_paths"] = []any{"src/a"}
	for _, key := range []string{"expected_read_paths", "expected_write_paths"} {
		valid := worker[key]
		boundary := make([]any, 128)
		for i := range boundary {
			boundary[i] = fmt.Sprintf("src/%d", i)
		}
		worker[key] = boundary
		if _, _, err := normalizeWorker(worker, false); err != nil {
			t.Fatalf("%s valid: %v", key, err)
		}
		for _, invalid := range []any{nil, "", []any{""}, []any{"."}, []any{"/a"}, []any{"src/../x"}, []any{"a/.Git/x"}, []any{"a\\b"}, []any{"a\x00b"}, []any{42}, slices.Repeat([]any{"x"}, 129)} {
			worker[key] = invalid
			if _, _, err := normalizeWorker(worker, false); err == nil {
				t.Errorf("accepted %s=%#v", key, invalid)
			}
		}
		worker[key] = valid
	}
}

func TestParentExpectedPaths(t *testing.T) {
	codec, repo := fixtureCodec(t)
	worker := object{"objective": "test", "scope": "free text src/", "authorization": "inspect", "acceptance": []object{{"id": "proof", "kind": "manual", "description": "check"}}}
	doc, err := Encode(object{"schema_version": 1, "repo": "demo", "base_ref": fixtureBase, "max_parallel": 2,
		"worker_contract": combine(worker, object{"expected_write_paths": []string{"src/"}}),
		"children": []object{{"child_key": "first", "depends_on": []string{}, "worker_contract": combine(worker, object{"expected_read_paths": []string{}, "expected_write_paths": []string{"docs/"}})},
			{"child_key": "second", "depends_on": []string{}, "worker_contract": worker}}})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := codec.NormalizeParent(t.Context(), ports.SpecNormalization{Source: ports.SpecSource{RepoAlias: repo.Alias, RawSpec: doc}, Repository: repo})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := ReadFrozenParent(parent.Document, parent.Digest, repo)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := ParentValidationPreview(stored)
	if err != nil || !bytes.Contains(preview, []byte(`"scope_unknown"`)) {
		t.Fatalf("preview %s %v", preview, err)
	}
	expanded, err := AttachPreflightPreview(preview, ports.PreflightSummary{})
	if err != nil || bytes.Count(expanded, []byte(`"scope_unknown"`)) != 2 || !bytes.Contains(expanded, []byte(`"preflight"`)) {
		t.Fatalf("dispatch preflight %v %s", err, expanded)
	}
	if !slices.Equal(*stored.Spec.Contract.ExpectedWritePaths, []string{"src/"}) ||
		!slices.Equal(*stored.Children[0].Spec.Contract.ExpectedWritePaths, []string{"docs/"}) ||
		stored.Children[0].Spec.Contract.ExpectedReadPaths == nil || stored.Children[1].Spec.Contract.ExpectedWritePaths != nil {
		t.Fatalf("worker declarations crossed task boundaries: %s", stored.Document)
	}
}

func TestCompareScopes(t *testing.T) {
	worker := func(w, r []string) ports.WorkerContract {
		var c ports.WorkerContract
		if w != nil {
			c.ExpectedWritePaths = &w
		}
		if r != nil {
			c.ExpectedReadPaths = &r
		}
		return c
	}
	a := worker([]string{"internal/", "src/a/", "exact"}, []string{"docs/", "lib/"})
	b := worker([]string{"internal/", "src/ab/", "src/a/x", "docs/note"}, []string{"exact", "lib/code", "src/a/x"})
	got := CompareScopes(a, b)
	if got.Status != "potential_write_overlap" || got.ReadScopeUnknown || !slices.Equal(got.Overlaps, []PathOverlap{
		{"internal/", "potential_write_overlap", true}, {"src/a/x", "potential_write_overlap", false},
		{"exact", "read_write_overlap", false}, {"docs/note", "read_write_overlap", false}, {"lib/code", "read_only_overlap", false},
	}) {
		t.Fatalf("%+v", got)
	}
	for _, tc := range []struct {
		other   ports.WorkerContract
		want    string
		unknown bool
	}{
		{worker(nil, []string{"exact"}), "scope_unknown", false},
		{worker([]string{}, []string{"lib/x"}), "read_only_overlap", false},
		{worker([]string{"docs/x"}, nil), "read_write_overlap", true},
		{worker([]string{"src/ab/file", "exact/", "src/a"}, []string{}), "", false},
	} {
		for _, result := range []ScopeComparison{CompareScopes(a, tc.other), CompareScopes(tc.other, a)} {
			if result.Status != tc.want || result.ReadScopeUnknown != tc.unknown {
				t.Errorf("got %+v want %+v", result, tc)
			}
		}
	}
}

func TestCompareScopesDirectoryPriority(t *testing.T) {
	none := []string{}
	files := []string{"src/x", "src/sub/", "src/ab", "src2/x"}
	dir := []string{"src/"}
	inside := files[:2]
	for _, tc := range []struct {
		left, right ports.WorkerContract
		want        []PathOverlap
	}{
		{ports.WorkerContract{ExpectedWritePaths: &files, ExpectedReadPaths: &files}, ports.WorkerContract{ExpectedWritePaths: &files, ExpectedReadPaths: &files},
			[]PathOverlap{{"src/x", "potential_write_overlap", false}, {"src/sub/", "potential_write_overlap", false}, {"src/ab", "potential_write_overlap", false}, {"src2/x", "potential_write_overlap", false}}},
		{ports.WorkerContract{ExpectedWritePaths: &dir, ExpectedReadPaths: &files}, ports.WorkerContract{ExpectedWritePaths: &dir, ExpectedReadPaths: &none},
			[]PathOverlap{{"src/", "potential_write_overlap", true}}},
		{ports.WorkerContract{ExpectedWritePaths: &dir, ExpectedReadPaths: &inside}, ports.WorkerContract{ExpectedWritePaths: &dir, ExpectedReadPaths: &inside},
			[]PathOverlap{{"src/", "potential_write_overlap", true}}},
		{ports.WorkerContract{ExpectedWritePaths: &dir, ExpectedReadPaths: &files}, ports.WorkerContract{ExpectedWritePaths: &none, ExpectedReadPaths: &dir},
			[]PathOverlap{{"src/", "read_write_overlap", false}}},
		{ports.WorkerContract{ExpectedWritePaths: &dir, ExpectedReadPaths: &files}, ports.WorkerContract{ExpectedWritePaths: &none, ExpectedReadPaths: &files},
			[]PathOverlap{{"src/x", "read_write_overlap", false}, {"src/sub/", "read_write_overlap", false}, {"src/ab", "read_write_overlap", false}, {"src2/x", "read_only_overlap", false}}},
	} {
		for _, result := range []ScopeComparison{CompareScopes(tc.left, tc.right), CompareScopes(tc.right, tc.left)} {
			if !slices.Equal(result.Overlaps, tc.want) {
				t.Errorf("got %+v want %+v", result, tc.want)
			}
		}
	}
}

func TestCompareChildrenTransitive(t *testing.T) {
	children := []ports.ChildDefinition{{Name: "a"}, {Name: "b", DependsOn: []string{"a"}}, {Name: "c", DependsOn: []string{"b"}}, {Name: "other"}}
	for i := range children {
		spec := &children[i].Spec
		spec.Contract.Scope = "free text src/"
		spec.Contract.Objective = "src/"
	}
	rows := CompareChildren(children)
	if len(rows) != 3 {
		t.Fatalf("included serial dependencies %v", rows)
	}
	for i, row := range rows {
		if row.Left != children[i].Name || row.Right != "other" || row.Status != "scope_unknown" || len(row.Overlaps) != 0 {
			t.Fatal(row)
		}
	}
}
