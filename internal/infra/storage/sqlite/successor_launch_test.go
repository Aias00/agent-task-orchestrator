package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestSuccessorLocalLaunchFenceCommitsReceiptBeforeGate(t *testing.T) {
	p, ctx, member, f := fixtureParentLaunch(t)
	other, err := OpenParents(ctx, p.taskDB, fixtureCodec{}, false)
	must(t, err)
	defer other.Close()
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	lost := errors.New("launch gate closed")
	ledger := p.SuccessorBudgets().(budget.BudgetLedger)
	err = p.WithLocalLaunchFence(ctx, f, member.ID, func(call context.Context, _ ports.ParentSnapshot) error {
		if err := ledger.Run(call, true, func(q budget.BudgetQuery) error {
			_, err := q.Exec("CREATE TABLE launch_receipt_fixture (id INTEGER PRIMARY KEY)")
			return err
		}); err != nil {
			return err
		}
		// A different connection must see the receipt even if the callback fails.
		if err := other.SuccessorBudgets().(budget.BudgetLedger).Run(call, false, func(q budget.BudgetQuery) error {
			var count int
			return q.Row("SELECT COUNT(*) FROM launch_receipt_fixture").Scan(&count)
		}); err != nil {
			return err
		}
		return lost
	})
	if !errors.Is(err, lost) {
		t.Fatalf("launch result %v", err)
	}
}

func TestSuccessorLocalLaunchRechecksFenceAfterCommit(t *testing.T) {
	p, ctx, member, f := fixtureParentLaunch(t)
	ledger := p.SuccessorBudgets().(budget.BudgetLedger)
	err := p.WithLocalLaunchFence(ctx, f, member.ID, func(call context.Context, _ ports.ParentSnapshot) error {
		return ledger.Run(call, true, func(q budget.BudgetQuery) error {
			_, err := q.Exec("UPDATE workflows SET status='stopping', state_json=json_set(state_json,'$.status','stopping','$.nodes.child.state','invalidating') WHERE id=?", f.ParentID)
			return err
		})
	})
	if !record.Is(err, ports.ErrBindingChanged) && !record.Is(err, ports.ErrStopped) {
		t.Fatalf("stale member admitted: %v", err)
	}
}
