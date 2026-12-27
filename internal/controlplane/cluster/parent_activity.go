package cluster

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ParentActivity samples for the scheduled progress notification under the
// owning identity. The outbox revalidates the current grant before sending.
func (s Service) ParentActivity(ctx context.Context, p ports.ParentSnapshot) []ports.MemberActivity {
	c := ports.Caller{Authority: ports.ClusterAuthority, Origin: ports.OriginCLI, Principal: p.Task.Owner}
	return s.parentActivity(ctx, p, c)
}

func (s Service) parentActivity(ctx context.Context, p ports.ParentSnapshot, c ports.Caller) []ports.MemberActivity {
	if s.NodesRPC == nil || s.Auth == nil || s.RPCTimeout <= 0 {
		return nil
	}
	backend := RemoteBackend{Authority: s.Authority, Inventory: s.Authority, Nodes: s.NodesRPC, Timeout: s.RPCTimeout}
	return parentactivity.Collect(ctx, p, func(ctx context.Context, ch ports.ChildSnapshot, b ports.ActivityBinding) *ports.MemberActivity {
		scope, err := s.authorize(ctx, c, ports.OpStatus, &ports.TaskTarget{TaskID: ch.Task.ID}, nil, nil)
		if err != nil || scope.Task == nil || scope.Task.ID != ch.Task.ID {
			return nil
		}
		ex, err := parent.Execution(p, ch.Task.ChildName, nil)
		if err != nil {
			return nil
		}
		out, err := backend.Evidence(ctx, ex, ports.NodeEvidenceRequest{TaskID: b.Task, Operation: ports.OpStatus, Activity: &b})
		if err != nil {
			return nil
		}
		if out.Activity == nil || out.Activity.StageRun == b.Run {
			return out.Activity
		}
		sample := *out.Activity
		sample.Stage, sample.Step, sample.Attempt = "", "", 0
		return &sample
	})
}
