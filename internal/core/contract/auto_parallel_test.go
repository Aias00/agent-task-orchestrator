package contract_test

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"maps"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
)

func TestAutoParallelContract(t *testing.T) {
	codec, repo := contract.FixtureCodecForTest(t)
	worker := map[string]any{"objective": "fixture", "scope": "fixture", "authorization": "Read fixture",
		"acceptance": []map[string]any{{"id": "proof", "kind": "manual", "description": "Inspect fixture"}}}
	source := func(cluster bool, mode any) ports.SpecSource {
		t.Helper()
		child := map[string]any{"child_key": "build", "depends_on": []string{}, "worker_contract": worker}
		spec := map[string]any{"schema_version": 1, "repo": repo.Alias, "base_ref": "0000000000000000000000000000000000000001",
			"worker_contract": worker, "children": []any{child}, "max_parallel": mode}
		if cluster {
			spec["integration_node_id"], spec["final_node_id"] = "integration", "integration"
			child["execution_node_id"] = "worker"
		}
		doc, err := contract.Encode(spec)
		if err != nil {
			t.Fatal(err)
		}
		return ports.SpecSource{RepoAlias: repo.Alias, RawSpec: doc}
	}
	normalize := func(src ports.SpecSource) (ports.ParentDefinition, error) {
		return codec.NormalizeParent(t.Context(), ports.SpecNormalization{Source: src, Repository: repo})
	}
	for _, invalid := range []any{nil, true, false, 0, 17, -1, 1.5, 1.0, "", "AUTO", "auto ", "1", "16", "adaptive", []string{"auto"}, map[string]any{"auto": true}} {
		if _, err := normalize(source(false, invalid)); !ports.Is(err, ports.ErrInvalidSpec) {
			t.Fatalf("local submission accepted %#v", invalid)
		}
		if _, err := contract.ClusterParentPlacement(source(true, invalid)); !ports.Is(err, ports.ErrInvalidSpec) {
			t.Fatalf("cluster placement accepted %#v", invalid)
		}
	}
	for _, cluster := range []bool{false, true} {
		backend := "local"
		if cluster {
			backend = "cluster"
		}
		t.Run(backend, func(t *testing.T) {
			var automatic, fixed ports.ParentDefinition
			for _, tc := range []struct {
				mode  any
				limit int
			}{{1, 1}, {3, 3}, {16, 16}, {"auto", 16}} {
				src := source(cluster, tc.mode)
				var p ports.ParentDefinition
				if cluster {
					p = freezeParallelCluster(t, codec, repo, src, tc.mode == "auto", tc.limit)
				} else {
					var err error
					p, err = normalize(src)
					if err != nil {
						t.Fatal(err)
					}
				}
				checkParallelMode(t, p, tc.mode == "auto", tc.limit)
				var wire struct {
					Max json.RawMessage `json:"max_parallel"`
				}
				want, err := contract.Encode(tc.mode)
				if err != nil || json.Unmarshal(p.Document, &wire) != nil || !bytes.Equal(wire.Max, want) || p.Digest != contract.SHA256(p.Document) {
					t.Fatalf("mode %v frozen as %s, digest %s", tc.mode, wire.Max, p.Digest)
				}
				loaded, err := contract.ReadFrozenParent(p.Document, p.Digest, repo)
				if err != nil {
					t.Fatal(err)
				}
				checkParallelMode(t, loaded, tc.mode == "auto", tc.limit)
				checkParallelSnapshot(t, loaded)
				checkParallelStorage(t, codec, p, backend)
				switch tc.mode {
				case "auto":
					automatic = p
				case 16:
					fixed = p
				}
			}
			legacy := bytes.Replace(automatic.Document, []byte(`"max_parallel":"auto"`), []byte(`"max_parallel":16`), 1)
			if !bytes.Equal(legacy, fixed.Document) || contract.SHA256(legacy) != fixed.Digest || automatic.Digest == fixed.Digest {
				t.Fatal("mode was not bound exclusively to max_parallel")
			}
			if _, err := contract.ReadFrozenParent(fixed.Document, automatic.Digest, repo); err == nil {
				t.Fatal("accepted auto digest for fixed 16")
			}
			for _, invalid := range []string{``, `null`, `false`, `0`, `17`, `2.0`, `"16"`, `"AUTO"`, `" auto"`, `[]`, `{}`} {
				field := `"max_parallel":` + invalid + ","
				if invalid == "" {
					field = ""
				}
				doc := bytes.Replace(automatic.Document, []byte(`"max_parallel":"auto",`), []byte(field), 1)
				if _, err := contract.ReadFrozenParent(doc, contract.SHA256(doc), repo); !ports.Is(err, ports.ErrStateCorrupt) {
					t.Fatalf("frozen %s accepted", field)
				}
			}
		})
	}

	t.Run("historical_integer", func(t *testing.T) {
		a := parentfixture.PathAdmission(t, false)
		doc := a.Definition.Document
		const digest ports.SHA256 = "51f488c8cff9c466e44479300d70d9d02c670d5a1f4201cd813111ccba96b079"
		p, err := contract.ReadFrozenParent(doc, digest, ports.Repository{})
		if err != nil || !bytes.Equal(doc, p.Document) || p.Digest != digest {
			t.Fatalf("legacy digest %s changed on reload: %v", digest, err)
		}
		checkParallelMode(t, p, false, 1)
		checkParallelStorage(t, codec, p, "local")
	})
	t.Run("unfrozen_definition", func(t *testing.T) {
		for _, def := range []ports.ParentDefinition{{}, {MaxParallel: 1}, {MaxParallel: 16}, {MaxParallel: 16, AutoParallel: true}} {
			checkParallelSnapshot(t, def)
		}
	})
}

func freezeParallelCluster(t *testing.T, codec contract.Codec, repo ports.Repository, src ports.SpecSource, auto bool, want int) ports.ParentDefinition {
	t.Helper()
	plan, err := contract.ClusterParentPlacement(src)
	if err != nil {
		t.Fatal(err)
	}
	checkParallelMode(t, plan, auto, want)
	sites := map[ports.NodeID]ports.ParentDefinition{}
	caps := map[ports.NodeID]ports.JSONDocument{}
	for _, node := range []ports.NodeID{"integration", "worker"} {
		src.Node = &node
		site, err := codec.NormalizeParent(t.Context(), ports.SpecNormalization{Source: src, Repository: repo})
		if err != nil {
			t.Fatal(err)
		}
		sites[node], err = contract.ReadNodeParent(site.Document, repo, plan)
		if err != nil || sites[node].Digest != site.Digest {
			t.Fatalf("node %s digest changed: %v", node, err)
		}
		checkParallelMode(t, sites[node], auto, want)
		caps[node] = ports.JSONDocument(`{"runtime":{"execution_policy":"observer_only"},"fixture":true}`)
	}
	if auto {
		fixed := sites["worker"]
		fixed.AutoParallel = false
		if _, err := contract.ReadNodeParent(fixed.Document, repo, fixed); err == nil {
			t.Fatal("node auto document matched fixed 16 placement")
		}
		mismatch := maps.Clone(sites)
		mismatch["worker"] = fixed
		if _, err := contract.AssembleClusterParent(repo.Alias, plan, mismatch, caps); err == nil {
			t.Fatal("assembled fixed 16 site in auto plan")
		}
	}
	p, err := contract.AssembleClusterParent(repo.Alias, plan, sites, caps)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func checkParallelMode(t *testing.T, p ports.ParentDefinition, auto bool, limit int) {
	t.Helper()
	if p.AutoParallel != auto || p.MaxParallel != limit {
		t.Fatalf("got auto=%v limit=%d, want auto=%v limit=%d", p.AutoParallel, p.MaxParallel, auto, limit)
	}
}

func checkParallelSnapshot(t *testing.T, p ports.ParentDefinition) {
	t.Helper()
	wire, err := json.Marshal(ports.ParentSnapshot{Definition: p})
	if err != nil {
		t.Fatal(err)
	}
	var legacy struct {
		Definition struct{ MaxParallel int }
	}
	if err := json.Unmarshal(wire, &legacy); (err != nil) != p.AutoParallel || !p.AutoParallel && legacy.Definition.MaxParallel != p.MaxParallel {
		t.Fatalf("integer-only snapshot reader: auto=%v err=%v", p.AutoParallel, err)
	}
	var current ports.ParentSnapshot
	if err := jsonv2.Unmarshal(wire, &current, json.FormatDurationAsNano(true)); err != nil || current.Definition.Digest != p.Digest {
		t.Fatalf("snapshot roundtrip: %v", err)
	}
	checkParallelMode(t, current.Definition, p.AutoParallel, p.MaxParallel)
	if p.Digest == "" || p.MaxParallel != 16 {
		return
	}
	// Keep the document and its correct digest intact. Only the typed reply
	// changes, including in the snapshot passed into a node fence.
	var definition map[string]json.RawMessage
	definitionBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(definitionBytes, &definition); err != nil {
		t.Fatal(err)
	}
	reject := func(value string) {
		t.Helper()
		bad := maps.Clone(definition)
		if value == "" {
			delete(bad, "MaxParallel")
		} else {
			bad["MaxParallel"] = json.RawMessage(value)
		}
		var reply ports.ParentDefinition
		encoded, err := json.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		if err := jsonv2.Unmarshal(encoded, &reply, json.FormatDurationAsNano(true)); err == nil {
			t.Errorf("node reply accepted MaxParallel=%q for auto=%v", value, p.AutoParallel)
		}
		snapshot := bytes.Replace(wire, definitionBytes, encoded, 1)
		var fenced ports.ParentSnapshot
		if err := jsonv2.Unmarshal(snapshot, &fenced, json.FormatDurationAsNano(true)); err == nil {
			t.Errorf("fence accepted MaxParallel=%q for auto=%v", value, p.AutoParallel)
		}
	}
	if p.AutoParallel {
		reject("16")
	} else {
		reject(`"auto"`)
	}
	for _, value := range []string{"", "null", "0", "-1", "17", "3", "1.0", `"16"`, `"AUTO"`, "true", "[]", "{}"} {
		reject(value)
	}
}

func checkParallelStorage(t *testing.T, c contract.Codec, def ports.ParentDefinition, backend string) {
	t.Helper()
	a := ports.ParentAdmission{Definition: def, Request: ports.RequestIntent{
		Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "parallel", Digest: "fixture",
	}}
	p, err := record.ParentForCreate(c, a, "task-parallel", backend, "")
	if err != nil {
		t.Fatal(err)
	}
	checkParallelMode(t, p.Definition, def.AutoParallel, def.MaxParallel)
	read := func(spec []byte, digest ports.SHA256) (record.Parent, error) {
		out, err := record.DecodeParent(p.Task.ID, p.Task.Owner, string(spec), digest, string(p.Document), false, 0, record.Now())
		if err == nil {
			err = out.Prepare(c)
		}
		return out, err
	}
	reloaded, err := read(def.Document, def.Digest)
	if err != nil || reloaded.Definition.Digest != def.Digest {
		t.Fatalf("storage reload: %v", err)
	}
	checkParallelMode(t, reloaded.Definition, def.AutoParallel, def.MaxParallel)
	checkParallelGraphRevision(t, reloaded)
	if !def.AutoParallel {
		return
	}
	fixed := bytes.Replace(def.Document, []byte(`"max_parallel":"auto"`), []byte(`"max_parallel":16`), 1)
	if _, err := read(fixed, def.Digest); err == nil {
		t.Fatal("storage accepted substituted parallel mode")
	}
	for _, fields := range []string{
		`"max_parallel":"auto","max_parallel":16`,
		`"max_parallel":16,"max_parallel":"auto"`,
		`"max_parallel":16,"max_parall\u0065l":"auto"`,
		`"MAX_PARALLEL":"auto"`,
		`"max_parallel":"auto","MAX_PARALLEL":16`,
		`"Max_Parallel":"auto","max_parallel":16`,
	} {
		bad := bytes.Replace(def.Document, []byte(`"max_parallel":"auto"`), []byte(fields), 1)
		_, err := record.DecodeParent(p.Task.ID, p.Task.Owner, string(bad), contract.SHA256(bad), string(p.Document), false, 0, record.Now())
		if !ports.Is(err, ports.ErrStateCorrupt) {
			t.Errorf("storage accepted ambiguous mode %s with matching raw digest: %v", fields, err)
		}
	}
	for _, invalid := range []string{`"AUTO"`, `"16"`, `null`, `false`, `0`, `17`, `1.0`, `[]`, `{}`} {
		bad := bytes.Replace(def.Document, []byte(`"max_parallel":"auto"`), []byte(`"max_parallel":`+invalid), 1)
		if _, err := read(bad, contract.SHA256(bad)); !ports.Is(err, ports.ErrStateCorrupt) {
			t.Fatalf("storage decoded %s: %v", invalid, err)
		}
	}
}

func checkParallelGraphRevision(t *testing.T, p record.Parent) {
	t.Helper()
	child := p.Definition.Children[0].Name
	children, err := record.RepairGraph(p.Definition.Children, child, "repair")
	if err != nil {
		t.Fatal(err)
	}
	target := record.StableTaskID(p.Task.ID, child)
	repair := record.StableTaskID(p.Task.ID, "repair")
	revision := ports.GraphRevision{
		Request: ports.GraphRepair{Target: ports.TeamTaskTarget{TaskID: p.Task.ID, ChildTaskID: &target}, RepairChild: "repair"},
		Receipt: ports.GraphReceipt{Revision: 1, Child: child, RepairTask: &repair,
			PriorDigest: record.GraphDigest(p.Definition.Children), Digest: record.GraphDigest(children)},
	}
	nodes := maps.Clone(p.Nodes)
	nodes["repair"] = record.Object{"state": record.Document(`"pending"`)}
	if err := nodes["repair"].Set("task_id", repair); err != nil {
		t.Fatal(err)
	}
	state := maps.Clone(p.State)
	if err := state.Set("nodes", nodes); err != nil {
		t.Fatal(err)
	}
	if err := state.Set("graph_revisions", []ports.GraphRevision{revision}); err != nil {
		t.Fatal(err)
	}
	after := p.ParentSnapshot
	after.Document, err = contract.Encode(state)
	if err != nil {
		t.Fatal(err)
	}
	next, added, err := p.DecodeTransition(ports.ParentTransition{Before: p.ParentSnapshot, After: after, GraphChange: true})
	if err != nil || len(added) != 1 || added[0].Task.ID != repair || next.Definition.Digest != p.Definition.Digest ||
		record.GraphDigest(next.Definition.Children) != revision.Receipt.Digest {
		t.Fatalf("repair replay lost the frozen parent or graph: %v", err)
	}
	checkParallelMode(t, next.Definition, p.Definition.AutoParallel, p.Definition.MaxParallel)
}
