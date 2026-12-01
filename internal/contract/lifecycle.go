package contract

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// NoteIntent uses the business journal's canonical namespace. The key and
// canonical arguments never enter the diagnostic ledger.
func NoteIntent(ctx context.Context, intent ports.RequestIntent) {
	a := ports.Ingress(ctx)
	if a == nil || intent.Key == "" || a.Principal != intent.Caller.Principal || a.Authority != intent.Caller.Authority {
		return
	}
	digest, err := Digest([]string{"ato-operation-v1", string(a.Authority), string(a.Principal), string(intent.Operation), string(intent.Key), string(intent.Digest)})
	if err == nil {
		a.LogicalID = "op-" + string(digest[:32])
	}
	if intent.Binding != nil {
		ports.BindIngress(ctx, *intent.Binding, nil, nil)
	}
}
