// Package ingress records attempts independently of business idempotency.
package ingress

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

const (
	CLI      = "cli"
	REST     = "rest"
	MCPHTTP  = "mcp_http"
	MCPStdio = "mcp_stdio"
)

type transportContext struct{}
type startedContext struct{}
type observationalContext struct{}

// WithEvidenceSection keeps cached PR reads and diagnosis requests out of the ingress journal,
// including when an issue read forwards the query to another gateway call.
func WithEvidenceSection(ctx context.Context, op ports.Operation, section any) context.Context {
	if op == ports.OpGithubPREvidence {
		return context.WithValue(ctx, observationalContext{}, true)
	}
	name, ok := section.(string)
	if ok && (name == string(ports.EvidenceStallDiagnosis) || name == string(ports.EvidenceMergePreview)) && (op == ports.OpEvidence || op == catalog.IssueTaskRead) {
		return context.WithValue(ctx, observationalContext{}, true)
	}
	return ctx
}

func WithTransport(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, transportContext{}, name)
}

func Transport(ctx context.Context, fallback string) string {
	name, _ := ctx.Value(transportContext{}).(string)
	if name != "" {
		return name
	}
	return fallback
}

func journalContext(ctx context.Context, principal ports.PrincipalID) (context.Context, context.CancelFunc) {
	limit := 100 * time.Millisecond
	if principal != "" {
		// Allow for SQLite writer contention and remote PostgreSQL round trips.
		limit = 5 * time.Second
	}
	return context.WithTimeout(context.WithoutCancel(ctx), limit)
}

func Start(ctx context.Context, store ports.IngressStore, caller ports.Caller, transport string, op ports.Operation) (context.Context, *ports.IngressAttempt) {
	if store == nil || ctx.Value(startedContext{}) != nil || ctx.Value(observationalContext{}) != nil {
		return ctx, nil
	}
	ctx = context.WithValue(ctx, startedContext{}, true)
	id, err := contract.NewID("ingress")
	if err != nil {
		return ctx, nil
	}
	a := &ports.IngressAttempt{ID: id, Transport: transport, Operation: op, Principal: caller.Principal, Authority: caller.Authority}
	call, cancel := journalContext(ctx, a.Principal)
	defer cancel()
	if err := store.StartIngress(call, *a); err != nil {
		return ctx, nil
	}
	return ports.WithIngress(ctx, a), a
}

// Unavailable means recording was attempted but no durable reservation exists.
func Unavailable(ctx context.Context) bool {
	return ctx.Value(startedContext{}) != nil && ports.Ingress(ctx) == nil
}

func Finish(ctx context.Context, store ports.IngressStore, a *ports.IngressAttempt, res envelope.Result) envelope.Result {
	if a == nil {
		return res
	}
	a.Outcome = "accepted"
	if !res.OK && res.Error == nil {
		a.Outcome = "unknown"
	}
	if res.Error != nil {
		a.Reason = envelope.SafeCode(res.Error.Code)
		switch a.Reason {
		case ports.ErrAuthRequired, ports.ErrForbidden, ports.ErrNotFound:
			a.Outcome = "rejected"
			// Failed authority checks must not create a reverse lookup oracle.
			a.TaskID, a.RunID, a.CommandID, a.LogicalID = "", "", "", ""
		case ports.ErrUsage, ports.ErrInvalidID, ports.ErrInvalidJSON, ports.ErrInvalidSpec, ports.ErrInvalidRepo, ports.ErrBodyTooLarge, ports.ErrRequestConflict:
			a.Outcome = "invalid"
			a.LogicalID = ""
		case ports.ErrRequestUnresolved:
			a.Outcome = "unknown"
		default:
			a.Outcome = "failed"
		}
	}
	call, cancel := journalContext(ctx, a.Principal)
	defer cancel()
	if err := store.FinishIngress(call, *a); err != nil {
		// The operation can already be committed. Keep its actual result and
		// tell the caller which durable reservation is still unsettled.
		res.IngressState = "unconfirmed"
	}
	res.IngressID = a.ID
	return res
}
