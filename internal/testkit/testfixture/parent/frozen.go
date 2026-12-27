// Package parent builds synthetic frozen parent definitions for storage tests.
package parent

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Frozen fills in the frozen contract around the graph and placement used by a fixture.
func Frozen(t testing.TB, draft ports.JSONDocument) ports.JSONDocument {
	t.Helper()
	type object = map[string]any
	var doc object
	decoder := json.NewDecoder(bytes.NewReader(draft))
	decoder.UseNumber()
	if err := decoder.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	base, _ := doc["base_commit"].(string)
	if !contract.ValidOID(ports.GitOID(base)) {
		base = strings.Repeat("a", 40)
	}
	root, _ := doc["repo_root"].(string)
	key, _ := doc["repo_key"].(string)
	if root == "" {
		root, key = "/fixture/repo", "/fixture/repo/.git"
	}
	doc["schema_version"], doc["failure_policy"] = 1, "continue_independent"
	doc["base_commit"], doc["repo_root"], doc["repo_key"] = base, root, key
	bindings, clustered := doc["bindings"].(object)
	if clustered {
		capabilities := object{}
		for node := range bindings {
			capabilities[node] = object{}
		}
		doc["capabilities"] = capabilities
	} else {
		delete(doc, "repo_alias")
	}
	freeze := func(spec object, node any) {
		embeddedRoot, embeddedKey := any(root), any(key)
		if clustered {
			binding := bindings[node.(string)].(object)
			embeddedRoot, embeddedKey = binding["root"], binding["key"]
		}
		spec["schema_version"], spec["repo"], spec["repo_key"], spec["base_ref"] = 1, embeddedRoot, embeddedKey, base
		spec["reviewer"], spec["worktree"] = nil, object{"shared_env_links": []string{}}
		worker, ok := spec["worker_contract"].(object)
		if !ok {
			worker = object{}
			spec["worker_contract"] = worker
		}
		if worker["objective"] == nil {
			worker["objective"] = "Synthetic fixture"
		}
		worker["scope"], worker["authorization"] = "Fixture", "Fixture"
		worker["agent"], worker["sandbox"], worker["max_attempts"] = object{"kind": "codex"}, "workspace-write", 1
		worker["acceptance"] = []object{{"id": "fixture", "kind": "manual", "description": "Inspect fixture"}}
		encoded, err := contract.Encode(spec)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := contract.ReadFrozenTask(encoded, contract.SHA256(encoded), ports.Repository{}, ""); err != nil {
			t.Fatalf("invalid embedded fixture: %v: %s", err, encoded)
		}
	}
	freeze(doc["parent"].(object), doc["final_node_id"])
	pending := map[string]object{}
	for _, raw := range doc["nodes"].([]any) {
		node := raw.(object)
		if node["depends_on"] == nil {
			node["depends_on"] = []any{}
		}
		freeze(node["spec"].(object), node["node_id"])
		pending[node["id"].(string)] = node
	}
	order := make([]string, 0, len(pending))
	nodes := make([]object, 0, len(pending))
	for len(pending) != 0 {
		var ready []string
		for name, node := range pending {
			deps := node["depends_on"].([]any)
			slices.SortFunc(deps, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
			if !slices.ContainsFunc(deps, func(dep any) bool { return pending[dep.(string)] != nil }) {
				ready = append(ready, name)
			}
		}
		if len(ready) == 0 {
			t.Fatal("cyclic fixture")
		}
		slices.Sort(ready)
		for _, name := range ready {
			order = append(order, name)
			nodes = append(nodes, pending[name])
			delete(pending, name)
		}
	}
	doc["order"], doc["nodes"] = order, nodes
	encoded, err := contract.Encode(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := contract.ReadFrozenParent(encoded, contract.SHA256(encoded), ports.Repository{}); err != nil {
		t.Fatalf("invalid frozen parent fixture: %v", err)
	}
	return encoded
}
