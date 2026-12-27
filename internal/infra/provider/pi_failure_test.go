package provider

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRetryLineagePiTerminalCauses(t *testing.T) {
	const (
		missing  = " API error (404): "
		body     = `{"code":"model_not_found","request_id":"one"}`
		tlsReset = "Connection error.: Client network socket disconnected before secure TLS connection was established (ECONNRESET)"
	)
	for _, tc := range []struct {
		name, provider, model, diagnostic string
		want                              ports.FailureCause
	}{
		{"missing", "gateway", "group/m", "gateway" + missing + body, ports.FailureModelNotFound},
		{"new_request", "gateway", "group/m", "gateway" + missing + strings.Replace(body, "one", "two", 1), ports.FailureModelNotFound},
		{"different_model", "gateway", "group/n", "gateway" + missing + body, ports.FailureModelNotFound},
		{"magpie", "magpie", "group/m", "magpie" + missing + `{"code":null,"message":"magpie knows no model \"group/m\" Name a model in the catalog"}`, ports.FailureModelNotFound},
		{"upstream", "gateway", "group/m", "gateway API error (502): Bad Gateway", ports.FailureUpstream502},
		{"tls", "gateway", "group/m", tlsReset, ports.FailureTLSReset},
		{"no_identity", "", "", tlsReset, ports.FailureTLSReset},
		{"route_404", "gateway", "group/m", "gateway" + missing + `{"message":"Route not found"}`, ""},
		{"nested_error", "gateway", "group/m", "diagnostic quoted: " + tlsReset, ""},
		{"before_end", "gateway", "group/m", "gateway" + missing + body, ""},
		{"truncated", "gateway", "group/m", "gateway" + missing + body, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := map[string]string{"role": "assistant", "stopReason": "error", "provider": tc.provider, "model": tc.model, "errorMessage": tc.diagnostic}
			stream := string(jsonData(map[string]any{"type": "message_end", "message": msg}))
			if tc.name != "before_end" {
				stream += "\n" + `{"type":"agent_end"}`
			}
			for _, exit := range []int{0, 1} {
				a, s := batchAdapter(t, ports.ProviderPi, stream, "", exit)
				s.process.Truncated = tc.name == "truncated"
				got, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderPi, ports.WorkerBatch))
				var binding ports.SHA256
				if tc.want != "" && tc.provider != "" {
					binding, _ = contract.Digest([]string{"pi-batch", tc.provider, tc.model})
				}
				if err != nil || got.Reported || got.Status != ports.WorkerFailed || got.FailureCause != tc.want || got.FailureBinding != binding {
					t.Fatalf("exit=%d: %+v err=%v, want cause=%q binding=%q", exit, got, err, tc.want, binding)
				}
			}
		})
	}
}
