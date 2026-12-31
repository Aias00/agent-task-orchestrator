package mcpbridge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type stallReader struct {
	ports.TaskQueries
	ports.IngressStore
	testing   *testing.T
	seen      chan ports.EvidenceRequest
	protected bool
}

func (r *stallReader) StartIngress(context.Context, ports.IngressAttempt) error {
	r.testing.Error("journaled a diagnosis request")
	return &ports.APIError{Code: ports.ErrForbidden}
}

func (r *stallReader) Authorize(ctx context.Context, req ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	return ports.AuthorizedScope{Task: &ports.TaskBinding{ID: req.Task.TaskID, Kind: ports.StandaloneTask}}, nil
}
func (r *stallReader) Evidence(ctx context.Context, c ports.Caller, q ports.EvidenceRequest) (ports.EvidenceView, error) {
	r.seen <- q
	if r.protected {
		cfg, ok := auth.ConfigFromContext(ctx)
		if !ok {
			return ports.EvidenceView{}, &ports.APIError{Code: ports.ErrForbidden}
		}
		return protectedDiagnosis(q, cfg)
	}
	return ports.EvidenceView{Target: ports.TaskBinding{ID: q.Target.TaskID}, Section: *q.Section, Document: []byte(`{"stall_diagnosis":{"category":"unknown"}}`)}, nil
}

func TestStallDiagnosisMCP(t *testing.T) {
	reader := &stallReader{testing: t, seen: make(chan ports.EvidenceRequest, 1)}
	gw := &gateway.Gateway{Backend: gateway.Backend{Queries: reader, Ingress: reader, Authorizer: reader, Projector: presentation.New()}}
	p := auth.Principal{Name: "reader", Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Authority: ports.LocalAuthority}
	tokens := []string{"OpaqueGoalValue9", "OpaqueFileValue6", "OpaqueTitleValue2", "OpaqueMemberValue8"}
	cfg := auth.Config{StdioPrincipal: p.Name, Principals: map[ports.PrincipalID]auth.Principal{p.Name: p}}
	for _, value := range tokens {
		name := ports.PrincipalID("fixture-" + value)
		cfg.Principals[name] = auth.Principal{Name: name, Token: value}
	}
	reader.protected = true
	srv, err := NewStdioServer(auth.WithConfig(t.Context(), cfg), gw, p, false)
	if err != nil {
		t.Fatal(err)
	}
	left, right := mcp.NewInMemoryTransports()
	server, err := srv.Connect(t.Context(), left, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "reader"}, nil).Connect(t.Context(), right, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	const run = "run-0123456789abcdef0123456789abcdef"
	args := map[string]any{"task_id": "task-0123456789abcdef0123456789abcdef", "section": "stall_diagnosis", "run_id": run}
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "ato_evidence", Arguments: args})
	if err != nil || result.IsError {
		t.Fatalf("MCP %v %v", result, err)
	}
	select {
	case q := <-reader.seen:
		direct, e := protectedDiagnosis(q, cfg)
		if e != nil {
			t.Fatal(e)
		}
		raw, e := json.Marshal(result)
		if e != nil {
			t.Fatal(e)
		}
		for _, v := range tokens {
			if strings.Contains(string(raw), v) || strings.Contains(string(direct.Document), v) {
				t.Fatal("protected value in export")
			}
		}
		for _, field := range []string{"goal_redacted", "reviewer_redacted", "redacted_path", "redacted_finding", "takeover_text", "stall_diagnosis"} {
			if !strings.Contains(string(raw), field) || !strings.Contains(string(direct.Document), field) {
				t.Fatalf("missing %s %.270s", field, raw)
			}
		}
		var view struct {
			Diagnosis struct {
				Reviewers []task.StallParticipant `json:"review_participants"`
				Attempts  []struct {
					Complete bool `json:"diff_complete"`
				} `json:"attempt_deltas"`
			} `json:"stall_diagnosis"`
		}
		if err := json.Unmarshal(direct.Document, &view); err != nil || len(view.Diagnosis.Reviewers) != 0 || len(view.Diagnosis.Attempts) != 1 || view.Diagnosis.Attempts[0].Complete {
			t.Fatal("redacted identity or path still considered reliable")
		}
		if q.Run == nil || string(*q.Run) != run || q.Timeline != nil {
			t.Fatalf("selector %+v", q)
		}
	default:
		t.Fatal("no evidence read")
	}
}

func protectedDiagnosis(q ports.EvidenceRequest, cfg auth.Config) (ports.EvidenceView, error) {
	rev := ports.Revision(7)
	obs := task.StallObservation{Goal: "Keep OpaqueGoalValue9 private"}
	f := &obs.Facts
	f.State = "blocked"
	f.Binding = task.StallBinding{Task: q.Target.TaskID, Revision: &rev, Run: *q.Run, Attempt: 1, Dispatch: 7, Product: "product-1"}
	ref := task.StallEvidenceRef{StallBinding: f.Binding, Round: 1, Event: 10, Source: "review_result_recorded"}
	f.Rounds = []task.StallRound{{Ref: ref, Files: []string{"OpaqueFileValue6.go"}, DiffComplete: true}}
	f.Reviews = []task.StallReview{{Ref: ref, Producer: ref, Complete: true, Blockers: []task.StallBlocker{{File: "main.go", Title: "OpaqueTitleValue2"}}}}
	f.Reviewers = []task.StallParticipant{{ID: "OpaqueMemberValue8", Ref: ref}}
	presentation.SanitizeStall(&obs, cfg.ProtectedTokens()...)
	return presentation.StallView(ports.TaskBinding{ID: q.Target.TaskID}, obs, nil)
}

func TestStallDeniedSkipsJournal(t *testing.T) {
	for _, transport := range []string{ingress.MCPStdio, ingress.MCPHTTP} {
		t.Run(transport, func(t *testing.T) {
			reader := &stallReader{testing: t}
			gw := &gateway.Gateway{Backend: gateway.Backend{Queries: reader, Ingress: reader, Authorizer: reader, Projector: presentation.New()}}
			p := auth.Principal{Name: "reader", Authority: ports.LocalAuthority, Scopes: map[ports.Scope]bool{ports.ScopeControl: true}}
			srv, err := newServerForTransport(gw, p, transport, false)
			if err != nil {
				t.Fatal(err)
			}
			left, right := mcp.NewInMemoryTransports()
			server, err := srv.Connect(t.Context(), left, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			client, err := mcp.NewClient(&mcp.Implementation{Name: "reader"}, nil).Connect(t.Context(), right, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			for range 3 {
				args := map[string]any{"task_id": "task-0123456789abcdef0123456789abcdef", "section": "stall_diagnosis"}
				got, e := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "ato_evidence", Arguments: args})
				if e == nil && !got.IsError {
					t.Fatal("read granted")
				}
			}
		})
	}
}
