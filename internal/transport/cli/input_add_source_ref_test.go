package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

type inputAddCapture struct {
	ports.TaskCommands
	requests []ports.InputAddRequest
}

func (c *inputAddCapture) InputAdd(_ context.Context, _ ports.Caller, req ports.InputAddRequest) (ports.InputRecord, error) {
	c.requests = append(c.requests, req)
	return ports.InputRecord{SourceRef: req.SourceRef}, nil
}

func TestInputAddSourceRef(t *testing.T) {
	const digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const source = `{"version":1,"system":"fixture","project":"shared","scope":"project","locator":"note.md","checksum":"abc123","applicability":"v1","witness":"fixture-check","excerpt_sha256":"` + digest + `"}`
	want := ports.SourceRef{Version: 1, System: "fixture", Project: "shared", Scope: "project", Locator: "note.md",
		Checksum: "abc123", Applicability: "v1", Witness: "fixture-check", ExcerptSHA256: digest}
	for _, tc := range []struct {
		name string
		json string
		ok   bool
	}{
		{"object", source, true},
		{"malformed", `{"version":`, false},
		{"array", `[]`, false},
		{"null", `null`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			capture := &inputAddCapture{}
			opts := Options{Gateway: &gateway.Gateway{Backend: gateway.Backend{Commands: capture}}, Out: &out, Err: &stderr}
			exit := Run(t.Context(), opts, []string{"input-add", "task-0123456789abcdef0123456789abcdef", "--text", "fixture", "--source-ref", tc.json})
			if tc.ok {
				if exit != 0 || len(capture.requests) != 1 {
					t.Fatalf("exit %d, requests %d, stdout %q, stderr %q", exit, len(capture.requests), out.String(), stderr.String())
				}
				if got := capture.requests[0].SourceRef; got == nil || *got != want {
					t.Fatalf("unexpected source reference: %+v", got)
				}
				return
			}
			var reply envelope.Result
			if err := json.Unmarshal(out.Bytes(), &reply); err != nil || exit != envelope.ExitCode(ports.ErrUsage) ||
				reply.Error == nil || reply.Error.Code != ports.ErrUsage || len(capture.requests) != 0 {
				t.Fatalf("expected a usage error before dispatch, got exit %d, requests %d, stdout %q, stderr %q", exit, len(capture.requests), out.String(), stderr.String())
			}
		})
	}
}
