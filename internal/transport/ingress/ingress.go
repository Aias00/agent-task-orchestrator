// Package ingress records attempts independently of business idempotency.
package ingress

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

const Header = "X-ATO-Ingress-ID"

const (
	CLI      = "cli"
	REST     = "rest"
	MCPHTTP  = "mcp_http"
	MCPStdio = "mcp_stdio"
)

type transportContext struct{}
type startedContext struct{}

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
		// Leave room for the authenticated attempt to get through SQLite's
		// 500 ms busy wait and commit its audit record.
		limit = time.Second
	}
	return context.WithTimeout(context.WithoutCancel(ctx), limit)
}

func Start(ctx context.Context, store ports.IngressStore, caller ports.Caller, transport string, op ports.Operation) (context.Context, *ports.IngressAttempt) {
	if store == nil || ctx.Value(startedContext{}) != nil {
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
