package host

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

func TestLandingPolicyPreservesRetainedRequestAndDoesNotReserveOnAsk(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "requests.db")
	if err := sqlite.InitializeRequests(ctx, path); err != nil {
		t.Fatal(err)
	}
	requests, err := sqlite.OpenRequests(ctx, path, contract.Codec{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer requests.Close()
	layout := Layout{StateRoot: t.TempDir()}
	raw := []byte(`{"action_policy":{"version":1,"actions":{"git_publication":"ASK"}}}`)
	if err := os.WriteFile(filepath.Join(layout.StateRoot, "settings.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	policy, err := ReadActionPolicy(layout)
	if err != nil {
		t.Fatal(err)
	}
	journal := landingJournal{Requests: requests, policy: policy}
	id := ports.TaskID("task-00000000000000000000000000000001")
	intent := ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, TaskID: &id,
		Key: "fixture-key", Operation: ports.OpLand, Digest: contract.SHA256([]byte("fixture"))}
	if _, created, err := journal.BeginRequest(ctx, intent); created || err == nil || contract.PublicError(err).Code != ports.ErrForbidden {
		t.Fatalf("policy hold reserved the request: created %t, %v", created, err)
	}
	if _, created, err := requests.BeginRequest(ctx, intent); !created || err != nil {
		t.Fatalf("request did not become available after approval: created %t, %v", created, err)
	}
	if _, err := requests.FinishRequest(ctx, intent, []byte(`{"schema_version":1,"ok":true,"data":{}}`)); err != nil {
		t.Fatal(err)
	}
	if old, created, err := journal.BeginRequest(ctx, intent); err != nil || created || old.State != ports.EffectApplied {
		t.Fatalf("policy replaced the retained receipt: %+v, created %t, %v", old, created, err)
	}
}
