package ingress

import (
	"context"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

type journalProbe struct {
	ports.IngressStore
	start  func(context.Context)
	finish func(context.Context)
}

func (p journalProbe) StartIngress(ctx context.Context, _ ports.IngressAttempt) error {
	p.start(ctx)
	return nil
}

func (p journalProbe) FinishIngress(ctx context.Context, _ ports.IngressAttempt) error {
	p.finish(ctx)
	return nil
}

func TestJournalDeadlinesDetachFromRequestCancellation(t *testing.T) {
	for _, tt := range []struct {
		name      string
		principal ports.PrincipalID
		limit     time.Duration
	}{
		{name: "authenticated", principal: "fixture", limit: 5 * time.Second},
		{name: "anonymous", limit: 100 * time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent := WithTransport(t.Context(), REST)
			request, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
			defer cancel()
			check := func(ctx context.Context, calledAfter time.Time) {
				t.Helper()
				if err := ctx.Err(); err != nil {
					t.Fatalf("journal inherited request cancellation: %v", err)
				}
				deadline, ok := ctx.Deadline()
				if !ok || deadline.Before(calledAfter.Add(tt.limit)) || deadline.After(time.Now().Add(tt.limit)) {
					t.Fatalf("journal deadline = %v, expected a fresh %v budget", deadline, tt.limit)
				}
				if got := Transport(ctx, ""); got != REST {
					t.Fatalf("journal lost request context value: %q", got)
				}
			}
			var started, finished bool
			before := time.Now()
			store := journalProbe{
				start: func(ctx context.Context) {
					started = true
					check(ctx, before)
				},
				finish: func(ctx context.Context) {
					finished = true
					check(ctx, before)
				},
			}
			ctx, attempt := Start(request, store, ports.Caller{Principal: tt.principal}, REST, "submit")
			if !started || attempt == nil || ctx.Err() != context.DeadlineExceeded {
				t.Fatalf("start did not reserve an attempt with the original request context: %v, %v", attempt, ctx.Err())
			}
			before = time.Now()
			res := Finish(ctx, store, attempt, envelope.Result{OK: true})
			if !finished || res.IngressID != attempt.ID || res.IngressState != "" {
				t.Fatalf("finish did not confirm attempt: %+v", res)
			}
		})
	}
}
