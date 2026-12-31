package parent

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func PathAdmission(t testing.TB, clustered bool) ports.ParentAdmission {
	t.Helper()
	draft := ports.JSONDocument(`{"base_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","max_parallel":1,
    "parent":{"worker_contract":{"expected_write_paths":["src/"],"expected_read_paths":[]}},
    "nodes":[{"id":"first","spec":{"worker_contract":{"expected_write_paths":[],"expected_read_paths":["src/x"]}}},
             {"id":"second","spec":{}}]}`)
	if clustered {
		var doc map[string]any
		if err := json.Unmarshal(draft, &doc); err != nil {
			t.Fatal(err)
		}
		doc["repo_alias"], doc["integration_node_id"], doc["final_node_id"] = "fixture", "node", "node"
		doc["max_parallel"] = 1
		doc["repo_root"], doc["repo_key"] = "fixture", "fixture"
		doc["bindings"] = map[string]any{"node": map[string]string{"root": "/fixture", "key": "/fixture/.git"}}
		for _, n := range doc["nodes"].([]any) {
			n.(map[string]any)["node_id"] = "node"
		}
		var err error
		draft, err = contract.Encode(doc)
		if err != nil {
			t.Fatal(err)
		}
	}
	return ports.ParentAdmission{Definition: ports.ParentDefinition{Document: Frozen(t, draft)},
		Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "paths", Digest: "fixture-digest"}}
}

func CheckPaths(t testing.TB, d, admitted ports.ParentDefinition) {
	t.Helper()
	want, err := contract.ReadFrozenParent(admitted.Document, admitted.Digest, admitted.Spec.Repo)
	if err != nil {
		t.Fatal(err)
	}
	a, b := d.Children[0].Spec.Contract, d.Children[1].Spec.Contract
	if d.Spec.Contract.ExpectedWritePaths == nil || d.Spec.Contract.ExpectedReadPaths == nil ||
		!reflect.DeepEqual(d.Spec.Contract.ExpectedWritePaths, want.Spec.Contract.ExpectedWritePaths) ||
		!reflect.DeepEqual(d.Spec.Contract.ExpectedReadPaths, want.Spec.Contract.ExpectedReadPaths) {
		t.Fatal("parent scope lost")
	}
	if a.ExpectedWritePaths == nil || !reflect.DeepEqual(*a.ExpectedWritePaths, []string{}) ||
		a.ExpectedReadPaths == nil || !reflect.DeepEqual(*a.ExpectedReadPaths, []string{"src/x"}) ||
		b.ExpectedWritePaths != nil || b.ExpectedReadPaths != nil {
		t.Fatal("child scopes changed")
	}
	if !reflect.DeepEqual(contract.CompareScopes(d.Spec.Contract, a), contract.CompareScopes(want.Spec.Contract, want.Children[0].Spec.Contract)) ||
		contract.CompareScopes(a, b).Status != "scope_unknown" {
		t.Fatal("scope comparison changed")
	}
}
