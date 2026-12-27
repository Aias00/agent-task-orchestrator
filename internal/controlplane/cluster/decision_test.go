package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type decisionSchedulerAuthority struct {
	schedulerTestAuthority
	settled bool
}

func (a *decisionSchedulerAuthority) PendingCommand(ctx context.Context, id ports.TaskID) (*ports.CommandRecord, error) {
	if a.settled {
		return nil, nil
	}
	return a.schedulerTestAuthority.PendingCommand(ctx, id)
}

type disconnectedDecisionNode struct {
	ports.NodeRPC
	afterApply func()
}

func (n disconnectedDecisionNode) Apply(context.Context, ports.NodeBinding, ports.LeaseCommand) (ports.CommandRecord, error) {
	n.afterApply()
	return ports.CommandRecord{}, contract.Error(ports.ErrNodeUnavailable, nil)
}

func TestDecisionDispatchAfterLostResponse(t *testing.T) {
	for _, kind := range []ports.CommandKind{ports.CommandAnswer, ports.CommandAccept} {
		t.Run(string(kind), func(t *testing.T) {
			for _, scenario := range []string{"settled", "unresolved"} {
				t.Run(scenario, func(t *testing.T) {
					ctx := t.Context()
					a := &decisionSchedulerAuthority{}
					cmd := ports.CommandRecord{ID: "fixture", Kind: kind, State: ports.CommandPending}
					a.command = cmd
					n := disconnectedDecisionNode{afterApply: func() {
						if a.settlement.Command == nil || a.settlement.Command.State != ports.CommandUnknown {
							t.Fatal("dispatch preceded the durable command intent")
						}
						if scenario == "settled" {
							a.settled = true
							a.settlement = &ports.ClusterSettlement{Snapshot: &ports.StatusView{}}
						}
					}}
					s := Scheduler{Authority: a, Nodes: n, RPCTimeout: time.Second}
					if err := s.dispatch(ctx, a.lease, a.task, cmd); err != nil {
						t.Fatal(err)
					}
					if scenario == "settled" {
						if a.settlement.Snapshot == nil || a.settlement.Fault != nil {
							t.Fatalf("lost reply overwrote the settlement: %+v", a.settlement)
						}
					} else if a.settlement.Fault == nil || *a.settlement.Fault != ports.ErrNodeUnavailable {
						t.Fatalf("unknown dispatch lost its transport fault: %+v", a.settlement)
					}
				})
			}
		})
	}
}
