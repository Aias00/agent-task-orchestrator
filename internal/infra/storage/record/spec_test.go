package record

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestVerifySpecRejectsMalformedDigest(t *testing.T) {
	doc := ports.JSONDocument(`{"worker_contract":{"acceptance":[]}}`)
	for _, digest := range []ports.SHA256{"", "fixture-digest"} {
		spec := ports.FrozenSpec{Document: doc, Digest: digest}
		if err := VerifySpec(spec); !Is(err, ports.ErrStateCorrupt) {
			t.Fatalf("digest %q returned %v, want STATE_CORRUPT", digest, err)
		}
	}
	if err := VerifySpec(ports.FrozenSpec{Document: doc, Digest: contract.SHA256(doc)}); err != nil {
		t.Fatalf("valid digest rejected: %v", err)
	}
}
