package postgres

import (
	"encoding/json"
	"github.com/jackc/pgx/v5"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
)

const noticeParentSpec = `{"base_commit":"fixture-base","repo_alias":"fixture","repo_root":"fixture","repo_key":"fixture","max_parallel":1,"order":["child"],"integration_node_id":"node","final_node_id":"node","bindings":{"node":{"root":"/fixture","key":"/fixture/.git"}},"parent":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}},"nodes":[{"id":"child","node_id":"node","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}]}`

func TestClusterParentTransitionCreatesNoRunNoticeAndRevokedOwnerCannotSend(t *testing.T) {
	s, ctx := testAuthority(t)
	target := "12345678-1234-4234-9234-123456789abc"
	before, err := s.CreateParent(ctx, ports.ParentAdmission{Definition: ports.ParentDefinition{Document: parentfixture.Frozen(t, json.RawMessage(noticeParentSpec))},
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
	var retained ports.NoticeState
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		p, err := s.parent(ctx, tx, before.Task.ID, false)
		retained = p.Notifications[pending[0].ID].Notice.State
		return err
	})
	if err != nil || retained != ports.NoticeCancelled {
		t.Fatalf("settled %s %v", retained, err)
	}
	rows, err := s.ParentNoticeHistory(ctx, before.Task.ID, ports.Caller{Principal: "fixture", Authority: ports.ClusterAuthority})
	if err != nil || len(rows) != 0 {
		t.Fatalf("ungranted owner read history %+v %v", rows, err)
	}
}

func TestClusterDSHParentInboxUsesRegisteredPolicyAndImmutableOrigin(t *testing.T) {
	s, ctx := testAuthority(t)
	target := "session-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	other := "session-bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	c := ports.Caller{Principal: "fixture", Authority: ports.ClusterAuthority, Origin: ports.OriginMCP, DSHSession: ports.DSHSessionID(target)}
	a := ports.ParentAdmission{Definition: ports.ParentDefinition{Document: parentfixture.Frozen(t, json.RawMessage(noticeParentSpec))},
		Request: ports.RequestIntent{Caller: c, Key: "parent-dsh", Digest: "fixture-digest", Operation: ports.OpSubmit},
		Origin:  ports.SubmissionOrigin{Kind: "dsh", SessionID: &target}}
	if _, err := s.CreateParent(ctx, a); !record.Is(err, ports.ErrForbidden) {
		t.Fatalf("unregistered DSH admission: %v", err)
	}
	prior := s.PolicySHA
	policy, err := record.JSON(map[string]any{"nodes": s.Nodes, "principals": map[string]any{"fixture": map[string]any{
		"dsh_session_id": target, "grants": map[string][]string{"node": {"fixture"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	s.Policy = json.RawMessage(policy)
	canonical, err := s.Codec.CanonicalJSON(s.Policy)
	if err != nil {
		t.Fatal(err)
	}
	s.PolicySHA = record.Digest(canonical)
	if _, err := s.Configure(ctx, prior, true); err != nil {
		t.Fatal(err)
	}
	before, err := s.CreateParent(ctx, a)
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
	if err := nodes["child"].Set("state", "waiting_input"); err != nil {
		t.Fatal(err)
	}
	if err := doc.Set("nodes", nodes); err != nil {
		t.Fatal(err)
	}
	save := func(session string) error {
		t.Helper()
		if err := doc.Set("origin", []string{"dsh", session}); err != nil {
			t.Fatal(err)
		}
		after := before
		after.Document, err = json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return s.SaveTransition(ctx, ports.ParentTransition{Before: before, After: after, Lease: lease})
	}
	if err := save(other); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("checkpoint rewrote the original session: %v", err)
	}
	if err := save(target); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ReadParentNoticeInbox(ctx, before.Task.ID, c)
	if err != nil || len(rows) != 1 || !rows[0].Current || rows[0].State != ports.NoticeAvailable || rows[0].Kind != ports.NoticeParentInput {
		t.Fatalf("registered inbox = %+v, %v", rows, err)
	}
	c.DSHSession = ports.DSHSessionID(other)
	if rows, err := s.ReadParentNoticeInbox(ctx, before.Task.ID, c); err != nil || len(rows) != 0 {
		t.Fatalf("wrong inbox = %+v, %v", rows, err)
	}
	if pending, err := s.PendingParentNotices(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("DSH entered push outbox: %+v %v", pending, err)
	}
}
