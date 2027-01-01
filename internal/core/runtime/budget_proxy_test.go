package runtime

import (
	"context"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor"
)

type budgetJournalFixture struct {
	ports.LocalRunTx
	ports.BudgetExecutionJournal
	event ports.BudgetEvent
}

func (j budgetJournalFixture) PendingBudgetEvents(context.Context, ports.BudgetRun) ([]ports.BudgetDelivery, error) {
	return []ports.BudgetDelivery{{Event: j.event}}, nil
}

func TestSuccessorBudgetProcessCapability(t *testing.T) {
	site := ports.ExecutionSite{Authority: ports.ClusterAuthority, Instance: "test-db", Node: ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "fixture-instance"}}
	head := successor.Source("task", site)
	r := ports.BudgetRun{Run: "active", Owner: "owner", OwnerEpoch: 1, Kind: ports.RunInitial, Head: head}
	event := ports.BudgetEvent{Run: r, Step: ports.BudgetClose, Receipt: 2, Evidence: successor.Digest("closed")}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if os.Getenv("ATO_TEST_BUDGET_EXECUTOR") == "1" {
		conn, err := budgetConn(4)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		c := executorBudgetClient(conn)
		if _, err = c.SeedBudget(ctx, ports.BudgetHistory{}); !ports.Is(err, ports.ErrForbidden) {
			t.Fatalf("seed exposed: %v", err)
		}
		foreign := r
		foreign.OwnerEpoch++
		if _, err = c.IssuedBudgetPermit(ctx, foreign, successor.Digest("permit")); !ports.Is(err, ports.ErrForbidden) {
			t.Fatalf("wrong epoch admitted: %v", err)
		}
		loc := head.Location
		loc.Key.Task = "other"
		if _, err = c.ReadBudget(ctx, loc); !ports.Is(err, ports.ErrForbidden) {
			t.Fatalf("wrong task admitted: %v", err)
		}
		altered := event
		altered.Receipt++
		if _, err = c.ApplyBudgetEvent(ctx, altered); !ports.Is(err, ports.ErrForbidden) {
			t.Fatalf("unrecorded event accepted: %v", err)
		}
		d, err := c.ApplyBudgetEvent(ctx, event)
		if err != nil || d.Run != r {
			t.Fatalf("event relay: %v", err)
		}
		proof, err := c.CheckExecutionGrant(ctx, r, ports.BudgetWorker, "", head.Contract)
		if err != nil || proof.Grant.Config != head.Contract {
			t.Fatalf("grant recheck: %v", err)
		}
		return
	}
	broker, peer, err := budgetSocket()
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close()
	defer peer.Close()
	done := make(chan struct{})
	calls := 0
	l := Launcher{Runs: budgetJournalFixture{event: event}, EffectAuthority: BudgetClient(func(_ context.Context, q BudgetRequest) (BudgetResponse, error) {
		calls++
		return BudgetResponse{Decision: ports.BudgetDecision{Run: q.Run}, Delivery: task.ClusterDelivery{Grant: ports.RoleGrant{ParticipantSlot: ports.ParticipantSlot{Config: q.Config}}}}, nil
	})}
	go func() { defer close(done); l.serveBudget(broker, r) }()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	gate, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSuccessorBudgetProcessCapability$")
	cmd.Env = []string{"ATO_TEST_BUDGET_EXECUTOR=1"}
	cmd.ExtraFiles = []*os.File{gate, peer}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	peer.Close()
	select {
	case <-done:
		if calls != 2 {
			t.Fatalf("controller saw %d calls", calls)
		}
	case <-ctx.Done():
		t.Fatal("broker survived executor exit")
	}
}

func TestSuccessorBudgetTransportLossFailsClosed(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	b.Close()
	_, err := executorBudgetClient(a).ReadBudget(t.Context(), ports.ExecutionLocation{})
	if !ports.Is(err, ports.ErrClusterUnavailable) {
		t.Fatal(err)
	}
}

func TestSuccessorPrivateBudgetTakesPrecedence(t *testing.T) {
	run := &struct{ ports.BudgetAuthority }{}
	e := &Executor{EffectAuthority: run, HostBudget: func() ports.BudgetAuthority {
		t.Fatal("private execution must not resolve the host ledger")
		return nil
	}}
	if e.ExecutionBudgetAuthority() != run {
		t.Fatal("private authority was replaced")
	}
}
