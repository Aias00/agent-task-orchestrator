package postgres

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestClusterParentTransitionCreatesNoRunNoticeAndRevokedOwnerCannotSend(t *testing.T) {
	s, ctx := testAuthority(t)
	spec := json.RawMessage(`{"base_commit":"fixture-base","repo_alias":"fixture","repo_root":"fixture","repo_key":"fixture","max_parallel":1,"order":["child"],"integration_node_id":"node","final_node_id":"node","bindings":{"node":{"root":"/fixture","key":"/fixture/.git"}},"parent":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}},"nodes":[{"id":"child","node_id":"node","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}]}`)
	target := "12345678-1234-4234-9234-123456789abc"
	before, err := s.CreateParent(ctx, ports.ParentAdmission{Definition: ports.ParentDefinition{Document: spec},
		Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Key: "parent-notify", Digest: "fixture-digest", Operation: ports.OpSubmit},
		Origin:  ports.SubmissionOrigin{Kind: "codex", SessionID: &target}})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.ClaimParent(ctx, "fixture-owner", nil, time.Minute)
	if err != nil || lease == nil {
		t.Fatalf("claim %v %v", lease, err)
	}
	doc, err := record.Decode[record.Object](string(before.Document))
	if err != nil {
		t.Fatal(err)
	}
	nodes := record.Get[map[string]record.Object](doc, "nodes")
	if err := nodes["child"].Set("state", "blocked"); err != nil {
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
		t.Fatal(err)
	}
	box := record.ParentOutbox{Store: s}
	pending, err := box.Pending(ctx)
	if err != nil || len(pending) != 1 || pending[0].TaskID != before.Task.ID || pending[0].Repository.Root != "/fixture" {
		t.Fatalf("cluster outbox %+v %v", pending, err)
	}
	claim, err := box.Claim(ctx, pending[0])
	if err != nil || claim == nil {
		t.Fatalf("claim %v %v", claim, err)
	}
	// The fixture policy has no principal grant. A pending intent still
	// persists, but Begin must exclude the external effect.
	if effect, err := box.Begin(ctx, *claim, nil); err != nil || effect != nil {
		t.Fatalf("ungranted owner reached send %+v %v", effect, err)
	}
	rows, err := s.ParentNoticeHistory(ctx, before.Task.ID)
	if err != nil || len(rows) != 1 || rows[0]["state"] != ports.NoticeCancelled {
		t.Fatalf("settled %+v %v", rows, err)
	}
}
