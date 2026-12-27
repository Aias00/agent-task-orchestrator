package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestExecutionNodeMuxMountsOnlyV2(t *testing.T) {
	calls := 0
	mux := executionNodeMux(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tt := range []struct {
		path string
		want int
	}{
		{"/node/v1/rpc", http.StatusNotFound},
		{"/node/v3/rpc", http.StatusNotFound},
		{cluster.NodeRPCPath, http.StatusNoContent},
	} {
		r := httptest.NewRecorder()
		mux.ServeHTTP(r, httptest.NewRequest(http.MethodPost, tt.path, nil))
		if r.Code != tt.want {
			t.Errorf("%s: HTTP %d, want %d", tt.path, r.Code, tt.want)
		}
	}
	if calls != 1 {
		t.Fatalf("typed handler called %d times, want 1", calls)
	}
}

func TestNodeServeRejectsLegacyFlagBeforeBootstrap(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), Options{Out: &stdout, Err: &stderr}, []string{"node", "serve", "--config", "unused.json", "--node-v1"})
	var result envelope.Result
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || result.Error == nil ||
		result.Error.Code != ports.ErrUsage || code != envelope.ExitCode(ports.ErrUsage) {
		t.Fatalf("legacy option reached startup: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
}
