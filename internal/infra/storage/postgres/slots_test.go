package postgres

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
)

func TestSaveTransitionSwapsMemberSlotAtCapacity(t *testing.T) {
	s, ctx := testAuthorityWithCapacity(t, 1)
	spec := json.RawMessage(`{
		"base_commit":"fixture-base","repo_alias":"fixture","repo_root":"fixture","repo_key":"fixture",
		"max_parallel":1,"order":["first","second"],"integration_node_id":"node","final_node_id":"node",
		"bindings":{"node":{"root":"/fixture","key":"/fixture/.git"}},
		"parent":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}},
		"nodes":[
			{"id":"first","node_id":"node","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}},
			{"id":"second","node_id":"node","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}
		]
	}`)
	parent, err := s.CreateParent(ctx, ports.ParentAdmission{Definition: ports.ParentDefinition{Document: parentfixture.Frozen(t, spec)},
		Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Key: "swap", Digest: "fixture-digest", Operation: ports.OpSubmit}})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.ClaimParent(ctx, "fixture-owner", nil, time.Minute)
	if err != nil || lease == nil {
		t.Fatalf("claim parent: %v %v", lease, err)
	}
	transition := func(first, second, wantSlot string) {
		t.Helper()
		before, err := s.Parent(ctx, parent.Task.ID)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := record.Decode[record.Object](string(before.Document))
		if err != nil {
			t.Fatal(err)
		}
		nodes := record.Get[map[string]record.Object](doc, "nodes")
		if err := nodes["first"].Set("state", first); err != nil {
			t.Fatal(err)
		}
		if err := nodes["second"].Set("state", second); err != nil {
			t.Fatal(err)
		}
		if err := doc.Set("nodes", nodes); err != nil {
			t.Fatal(err)
		}
		after := before
		after.Document, err = json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SaveTransition(ctx, ports.ParentTransition{Before: before, After: after, Lease: lease}); err != nil {
			t.Fatalf("reserve %s: %v", wantSlot, err)
		}
		var names []string
		if err := s.Pool.QueryRow(ctx, `SELECT array_agg(name ORDER BY name) FROM ato_cluster.workflow_slots
			WHERE workflow_id=$1 AND node_id='node'`, parent.Task.ID).Scan(&names); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(names, []string{wantSlot}) {
			t.Fatalf("slots = %v, want only %s", names, wantSlot)
		}
	}
	transition("reserved", "pending", "first")
	transition("passed", "reserved", "second")
}
