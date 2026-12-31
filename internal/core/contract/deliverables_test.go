package contract_test

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestDeliverablePreflight(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "/usr/bin/git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Dir = root
		cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fixture", "--allow-empty")
	base := git("rev-parse", "HEAD")
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: t.TempDir()}
	repo, err := codec.ResolveRepository(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	repo.Alias = "demo"
	app := application.Local{Codec: codec, ResolveRepository: codec.ResolveRepository,
		Authorization: host.LocalTrust{Repos: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}}
	caller := auth.LocalCaller()

	type fields = map[string]any
	worker := fields{"objective": "fixture", "scope": "fixture", "authorization": "fixture",
		"acceptance": []fields{{"id": "proof", "kind": "manual", "description": "Inspect fixture"}}}
	child := func(key string, deps ...string) fields {
		return fields{"child_key": key, "depends_on": append([]string{}, deps...), "worker_contract": worker}
	}
	parent := func(children ...fields) fields {
		return fields{"schema_version": 1, "repo": repo.Alias, "base_ref": base,
			"worker_contract": worker, "max_parallel": 2, "children": children}
	}
	source := func(t *testing.T, spec fields) ports.SpecSource {
		t.Helper()
		doc, err := contract.Encode(spec)
		if err != nil {
			t.Fatal(err)
		}
		return ports.SpecSource{RepoAlias: repo.Alias, RawSpec: doc}
	}
	validate := func(t *testing.T, spec fields) ports.ValidationReceipt {
		t.Helper()
		receipt, err := app.Validate(t.Context(), caller, source(t, spec))
		if err != nil || receipt.Parent == nil {
			t.Fatalf("parent validate: %v, %s", err, receipt.Preview)
		}
		return receipt
	}
	ref := func(key, id string) fields { return fields{"child_key": key, "deliverable": id} }

	t.Run("local_plan_and_frozen_record", func(t *testing.T) {
		provider, bridge, consumer := child("start"), child("bridge", "start"), child("finish", "bridge", "start")
		legacy := validate(t, parent(consumer, bridge, provider))
		provider["deliverables"], consumer["consumes"] = []string{}, []fields{}
		empty := validate(t, parent(provider, consumer, bridge))
		if !bytes.Equal(legacy.Parent.Document, empty.Parent.Document) || legacy.Parent.Digest != empty.Parent.Digest ||
			bytes.Contains(legacy.Parent.Document, []byte(`"deliverables"`)) || bytes.Contains(legacy.Parent.Document, []byte(`"consumes"`)) {
			t.Fatalf("optional declarations changed the legacy graph: %s, %s", legacy.Parent.Document, empty.Parent.Document)
		}
		provider["deliverables"] = []string{"mapping", "interface"}
		consumer["consumes"] = []fields{ref("start", "missing"), ref("start", "interface")}
		result := validate(t, parent(consumer, provider, bridge))
		provider["deliverables"] = []string{"interface", "mapping"}
		consumer["consumes"] = []fields{ref("start", "interface"), ref("start", "missing")}
		reordered := validate(t, parent(bridge, consumer, provider))
		if result.Parent.Digest == legacy.Parent.Digest || !bytes.Equal(result.Parent.Document, reordered.Parent.Document) ||
			!bytes.Equal(result.Preview, reordered.Preview) {
			t.Fatal("declarations did not freeze canonically")
		}

		type handoff struct {
			Provider      string  `json:"provider_child_key"`
			Consumer      string  `json:"consumer_child_key"`
			Relation      string  `json:"relation"`
			Deliverable   *string `json:"deliverable"`
			AvailableWhen *string `json:"available_when"`
			Status        string  `json:"status"`
			Hint          string  `json:"hint"`
		}
		var preview struct {
			Valid bool `json:"valid"`
			Graph struct {
				Nodes []struct {
					Key          string       `json:"child_key"`
					Spec         ports.SHA256 `json:"spec_sha256"`
					Dependencies []string     `json:"depends_on"`
					Deliverables []string     `json:"deliverables"`
				} `json:"nodes"`
				Handoffs []handoff `json:"handoffs"`
			} `json:"dependency_graph"`
		}
		if err := json.Unmarshal(result.Preview, &preview); err != nil {
			t.Fatal(err)
		}
		nodes, rows := preview.Graph.Nodes, preview.Graph.Handoffs
		if !preview.Valid || len(nodes) != 3 || nodes[0].Key != "start" || nodes[1].Key != "bridge" || nodes[2].Key != "finish" ||
			!slices.Equal(nodes[0].Deliverables, []string{"interface", "mapping"}) ||
			!slices.Equal(nodes[2].Dependencies, []string{"bridge", "start"}) || len(rows) != 4 {
			t.Fatalf("unexpected graph preview: %s", result.Preview)
		}
		for i, node := range nodes {
			if !contract.ValidSHA(node.Spec) || node.Spec != result.Parent.Children[i].Spec.Digest {
				t.Fatalf("preview lost the normalized spec for %s", node.Key)
			}
		}
		ready, missing, iface, note := "provider_passed", "missing", "interface", rows[2].Hint
		if !reflect.DeepEqual(rows[1], handoff{Provider: "start", Consumer: "finish", Relation: "direct", Deliverable: &iface, AvailableWhen: &ready, Status: "declared"}) ||
			!reflect.DeepEqual(rows[2], handoff{Provider: "start", Consumer: "finish", Relation: "direct", Deliverable: &missing, Status: "unassigned", Hint: note}) || note == "" {
			t.Fatalf("unexpected interface handoffs: %s", result.Preview)
		}
		for i, keys := range map[int][2]string{0: {"start", "bridge"}, 3: {"bridge", "finish"}} {
			row := rows[i]
			if row.Status != "coarse" || row.Relation != "direct" || row.Provider != keys[0] || row.Consumer != keys[1] || row.Deliverable != nil || row.Hint == "" {
				t.Fatalf("invalid coarse handoff: %+v", row)
			}
		}

		id := ports.TaskID("task-00000000000000000000000000000001")
		for _, want := range []*ports.ParentDefinition{legacy.Parent, result.Parent} {
			restored, err := contract.ReadFrozenParent(want.Document, want.Digest, repo)
			if err != nil || !bytes.Equal(want.Document, restored.Document) || restored.Digest != want.Digest {
				t.Fatalf("frozen graph reload: %v", err)
			}
			created, err := record.ParentForCreate(codec, ports.ParentAdmission{Definition: *want,
				Request: ports.RequestIntent{Caller: caller, Key: "fixture", Digest: want.Digest}}, id, "local", "")
			if err != nil || !reflect.DeepEqual(created.Definition.Children[0].Deliverables, restored.Children[0].Deliverables) ||
				!reflect.DeepEqual(created.Definition.Children[2].Consumes, restored.Children[2].Consumes) {
				t.Fatalf("durable admission lost declarations: %v, %+v", err, created.Definition.Children)
			}
		}
	})

	t.Run("hard_errors", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			deps    []string
			changes fields
		}{
			{"bad_deliverables", nil, fields{"deliverables": []string{"a", "a"}}},
			{"bad_consumes", []string{"start"}, fields{"consumes": []fields{ref("start", "#bad")}}},
			{"null_consumes", nil, fields{"consumes": nil}},
			{"duplicate_consumes", []string{"start"}, fields{"consumes": []fields{ref("start", "a"), ref("start", "a")}}},
			{"missing_provider", []string{"start"}, fields{"consumes": []fields{ref("missing", "a")}}},
			{"same_child", []string{"start"}, fields{"consumes": []fields{ref("finish", "a")}}},
			{"unordered_provider", nil, fields{"consumes": []fields{ref("start", "a")}}},
			{"missing_dependency", []string{"missing"}, nil},
			{"cycle", []string{"last"}, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				consumer := child("finish", tc.deps...)
				for key, value := range tc.changes {
					consumer[key] = value
				}
				input := source(t, parent(child("start"), consumer, child("last", "finish")))
				if receipt, err := app.Validate(t.Context(), caller, input); err == nil || contract.PublicError(err).Code != ports.ErrInvalidSpec || len(receipt.Preview) != 0 {
					t.Fatalf("invalid graph accepted: %v, %s", err, receipt.Preview)
				}
			})
		}
	})

	t.Run("cluster_plan_and_site_binding", func(t *testing.T) {
		start, bridge, finish := child("start"), child("bridge", "start"), child("finish", "bridge")
		start["execution_node_id"], bridge["execution_node_id"], finish["execution_node_id"] = "build", "build", "verify"
		start["deliverables"], finish["consumes"] = []string{"interface"}, []fields{ref("start", "interface")}
		cluster := parent(finish, start, bridge)
		cluster["integration_node_id"], cluster["final_node_id"] = "build", "verify"
		input := source(t, cluster)
		placement, err := contract.ClusterParentPlacement(input)
		if err != nil {
			t.Fatal(err)
		}
		sites := make(map[ports.NodeID]ports.ParentDefinition)
		caps := make(map[ports.NodeID]ports.JSONDocument)
		for _, node := range []ports.NodeID{"build", "verify"} {
			input.Node = &node
			site, err := codec.NormalizeParent(t.Context(), ports.SpecNormalization{Source: input, Repository: repo})
			if err != nil {
				t.Fatal(err)
			}
			sites[node], err = contract.ReadNodeParent(site.Document, repo, placement)
			if err != nil {
				t.Fatal(err)
			}
			caps[node] = ports.JSONDocument(`{"runtime":{"execution_policy":"observer_only"}}`)
			altered := bytes.Replace(site.Document, []byte(`"deliverables":["interface"]`), []byte(`"deliverables":["different"]`), 1)
			if _, err := contract.ReadNodeParent(altered, repo, placement); err == nil || contract.PublicError(err).Code != ports.ErrBindingChanged {
				t.Fatalf("altered site declarations accepted: %v", err)
			}
		}
		frozen, err := contract.AssembleClusterParent(repo.Alias, placement, sites, caps)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := contract.ReadFrozenParent(frozen.Document, frozen.Digest, ports.Repository{Alias: repo.Alias})
		if err != nil || !slices.Equal(restored.Children[2].Consumes, []ports.DeliverableConsumption{{ChildKey: "start", Deliverable: "interface"}}) {
			t.Fatalf("cluster reload lost transitive handoff: %v", err)
		}
		preview, err := contract.ParentValidationPreview(restored)
		if err != nil || !bytes.Contains(preview, []byte(`"execution_node_id":"verify"`)) ||
			!bytes.Contains(preview, []byte(`"consumer_child_key":"finish","deliverable":"interface","provider_child_key":"start","relation":"ancestor","status":"declared"`)) ||
			bytes.Contains(preview, []byte(repo.Root)) {
			t.Fatalf("cluster preview: %v, %s", err, preview)
		}
	})
}
