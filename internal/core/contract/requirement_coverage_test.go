package contract

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type countingParentExec struct {
	ports.Exec
	calls int
}

func (c *countingParentExec) Run(ctx context.Context, request ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	c.calls++
	return c.Exec.Run(ctx, request, hooks)
}

func TestTaskUsesSelectedRepositoryWithoutBindingProbes(t *testing.T) {
	codec, repo := fixtureCodec(t)
	exec := &countingParentExec{Exec: codec.Exec}
	codec.Exec = exec
	selected, err := codec.ResolveRepository(t.Context(), repo.Root)
	if err != nil || selected.Key != repo.Key || exec.calls != 0 {
		t.Fatalf("selection = %+v, probes = %d, err = %v", selected, exec.calls, err)
	}
	worker := object{"objective": "fixture", "scope": "fixture", "authorization": "fixture",
		"acceptance": []object{{"id": "inspect", "kind": "manual", "description": "Inspect fixture"}}}
	doc, err := Encode(object{"schema_version": 1, "repo": "../previous-host", "base_ref": fixtureBase,
		"worker_contract": worker})
	if err != nil {
		t.Fatal(err)
	}
	for _, alias := range []ports.RepoAlias{"", "demo"} {
		exec.calls = 0
		spec, err := codec.NormalizeTask(t.Context(), ports.SpecNormalization{Repository: selected,
			Source: ports.SpecSource{RepoAlias: alias, RawSpec: doc}})
		if err != nil || spec.Repo.Root != selected.Root || spec.Repo.Key != selected.Key ||
			spec.Base != fixtureBase || spec.BaseTree != fixtureTree || exec.calls != 1 {
			t.Fatalf("selected %q: repo=%+v reads=%d err=%v", alias, spec.Repo, exec.calls, err)
		}
	}
}

func TestNormalizeParentResolvesGitOnce(t *testing.T) {
	codec, repo := fixtureCodec(t)
	exec := &countingParentExec{Exec: codec.Exec}
	codec.Exec = exec
	worker := object{"objective": "fixture", "scope": "fixture", "authorization": "fixture",
		"acceptance": []object{{"id": "inspect", "kind": "manual", "description": "Inspect fixture"}}}
	children := []object{
		{"child_key": "first", "depends_on": []string{}, "worker_contract": worker},
		{"child_key": "second", "depends_on": []string{"first"}, "worker_contract": worker},
	}
	doc, err := Encode(object{"schema_version": 1, "repo": repo.Alias, "base_ref": fixtureBase,
		"worker_contract": worker, "children": children, "max_parallel": 2})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := codec.NormalizeParent(t.Context(), ports.SpecNormalization{Repository: repo,
		Source: ports.SpecSource{RepoAlias: repo.Alias, RawSpec: doc}})
	if err != nil {
		t.Fatal(err)
	}
	if exec.calls != 1 {
		t.Fatalf("Git reads = %d, want 1", exec.calls)
	}
	for _, child := range parent.Children {
		if child.Spec.Base != parent.Spec.Base || child.Spec.BaseTree != parent.Spec.BaseTree || child.Spec.Repo != parent.Spec.Repo {
			t.Fatalf("child %s binding differs from parent: %+v", child.Name, child.Spec)
		}
	}
}

func TestParentRequirementCoverage(t *testing.T) {
	codec, repo := fixtureCodec(t)
	requirement := object{"id": "behavior", "kind": "manual", "description": "Inspect behavior"}
	safety := object{"id": "boundary", "kind": "command", "description": "Check boundary", "checks": [][]string{{"true"}}}
	contribution := object{"id": "fixture", "kind": "manual", "description": "Inspect fixture"}
	worker := func(criteria ...object) object {
		return object{"objective": "fixture", "scope": "fixture", "authorization": "fixture", "acceptance": criteria}
	}
	encode := func(v any) ports.JSONDocument {
		t.Helper()
		doc, err := Encode(v)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	base := object{"schema_version": 1, "repo": repo.Alias, "base_ref": fixtureBase}
	parentSpec := func(criteria []object, children ...object) object {
		raw := maps.Clone(base)
		raw["worker_contract"], raw["max_parallel"] = worker(criteria...), 2
		raw["children"] = []object{
			{"child_key": "inspect", "depends_on": []string{}, "worker_contract": worker(children...)},
		}
		return raw
	}
	request := ports.SpecNormalization{Repository: repo, Source: ports.SpecSource{RepoAlias: repo.Alias}}
	old := parentSpec([]object{requirement, safety}, contribution)
	request.Source.RawSpec = encode(old)
	historical, err := codec.NormalizeParent(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := ReadFrozenParent(historical.Document, historical.Digest, repo)
	if err != nil || !bytes.Equal(reloaded.Document, historical.Document) || reloaded.Digest != historical.Digest ||
		bytes.Contains(reloaded.Document, []byte(`"covers_parent"`)) {
		t.Fatalf("historical parent changed: %s, %v", reloaded.Document, err)
	}

	mapped := maps.Clone(contribution)
	mapped["covers_parent"] = []string{"boundary", "behavior"}
	another := object{"id": "recheck", "kind": "command", "description": "Check behavior", "checks": [][]string{{"true"}},
		"covers_parent": []string{"behavior"}}
	request.Source.RawSpec = encode(parentSpec([]object{requirement, safety}, mapped, another))
	parent, err := codec.NormalizeParent(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadFrozenParent(parent.Document, parent.Digest, repo)
	if err != nil || parent.Digest == historical.Digest ||
		!slices.Equal(loaded.Children[0].Spec.Contract.Acceptance[0].CoversParent, []string{"boundary", "behavior"}) ||
		!slices.Equal(loaded.Children[0].Spec.Contract.Acceptance[1].CoversParent, []string{"behavior"}) {
		t.Fatalf("mapping did not survive freezing: %+v, %v", loaded.Children, err)
	}
	child := loaded.Children[0].Spec
	runtime, err := ReadFrozenTask(child.Document, child.Digest, repo, "")
	if err != nil || !slices.Equal(runtime.Contract.Acceptance[0].CoversParent, mapped["covers_parent"].([]string)) {
		t.Fatalf("frozen child mapping = %+v, %v", runtime.Contract.Acceptance, err)
	}
	material, err := WorkerContractView(runtime, ports.ChildTask)
	if err != nil || !bytes.Contains(material, []byte(`"covers_parent":["boundary","behavior"]`)) {
		t.Fatalf("child worker material has no frozen mapping: %s, %v", material, err)
	}

	for _, tc := range []struct {
		name string
		refs any
	}{
		{"null", nil}, {"empty_array", []string{}}, {"empty_id", []string{""}}, {"blank_id", []string{" "}},
		{"duplicate", []string{"behavior", "behavior"}}, {"dangling", []string{"fixture"}}, {"scalar", "behavior"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			malformed := maps.Clone(contribution)
			malformed["covers_parent"] = tc.refs
			req := request
			req.Source.RawSpec = encode(parentSpec([]object{requirement, safety}, malformed))
			if _, err := codec.NormalizeParent(t.Context(), req); err == nil || PublicError(err).Code != ports.ErrInvalidSpec {
				t.Fatalf("invalid child mapping admitted: %v", err)
			}
		})
	}
	root := maps.Clone(requirement)
	root["covers_parent"] = []string{"behavior"}
	request.Source.RawSpec = encode(parentSpec([]object{root}, contribution))
	if _, err := codec.NormalizeParent(t.Context(), request); err == nil || PublicError(err).Code != ports.ErrInvalidSpec {
		t.Fatalf("parent/final mapping accepted: %v", err)
	}
	standalone := maps.Clone(base)
	standalone["worker_contract"] = worker(root)
	request.Source.RawSpec = encode(standalone)
	if _, err := codec.NormalizeTask(t.Context(), request); err == nil || PublicError(err).Code != ports.ErrInvalidSpec {
		t.Fatalf("standalone mapping accepted: %v", err)
	}
	dangling := bytes.Replace(parent.Document, []byte(`"covers_parent":["boundary","behavior"]`),
		[]byte(`"covers_parent":["missing","behavior"]`), 1)
	if _, err := ReadFrozenParent(dangling, SHA256(dangling), repo); err == nil || PublicError(err).Code != ports.ErrStateCorrupt {
		t.Fatalf("frozen dangling reference accepted: %v", err)
	}

	t.Run("cluster_placement", func(t *testing.T) {
		clusterSpec := func(criteria ...object) ports.JSONDocument {
			raw := parentSpec([]object{requirement, safety}, criteria...)
			raw["integration_node_id"], raw["final_node_id"] = "integration", "integration"
			raw["children"].([]object)[0]["execution_node_id"] = "worker"
			return encode(raw)
		}
		source := ports.SpecSource{RepoAlias: repo.Alias, RawSpec: clusterSpec(mapped)}
		plan, err := ClusterParentPlacement(source)
		if err != nil {
			t.Fatal(err)
		}
		sites := make(map[ports.NodeID]ports.ParentDefinition)
		caps := make(map[ports.NodeID]ports.JSONDocument)
		for _, node := range []ports.NodeID{"integration", "worker"} {
			codec, repo := fixtureCodec(t)
			source.Node = &node
			local, err := codec.NormalizeParent(t.Context(), ports.SpecNormalization{Source: source, Repository: repo})
			if err != nil {
				t.Fatal(err)
			}
			sites[node], err = ReadNodeParent(local.Document, repo, plan)
			if err != nil {
				t.Fatal(err)
			}
			withoutMapping := source
			withoutMapping.RawSpec = clusterSpec(contribution)
			local, err = codec.NormalizeParent(t.Context(), ports.SpecNormalization{Source: withoutMapping, Repository: repo})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ReadNodeParent(local.Document, repo, plan); err == nil || PublicError(err).Code != ports.ErrBindingChanged {
				t.Fatalf("node reply dropped the submitted coverage mapping: %v", err)
			}
			caps[node] = ports.JSONDocument(`{"runtime":{"execution_policy":"observer_only"}}`)
		}
		frozen, err := AssembleClusterParent(repo.Alias, plan, sites, caps)
		if err != nil {
			t.Fatal(err)
		}
		read, err := ReadFrozenParent(frozen.Document, frozen.Digest, ports.Repository{Alias: repo.Alias})
		if err != nil || !slices.Equal(read.Children[0].Spec.Contract.Acceptance[0].CoversParent, mapped["covers_parent"].([]string)) {
			t.Fatalf("cluster frozen coverage = %+v, %v", read.Children, err)
		}
	})
}
