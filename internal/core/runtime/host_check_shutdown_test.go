package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

type shutdownCheckLedger struct {
	ports.HostCheckHandoffTx
	lease            ports.HostCheckLease
	recorded, reaped bool
}

func (l *shutdownCheckLedger) ClaimHostCheckHandoff(context.Context, ports.HostCheckActor, ports.HostCheckHandoffRef, ports.HostCheckClaim) (ports.HostCheckLease, bool, error) {
	return l.lease, true, nil
}

func (l *shutdownCheckLedger) ReadHostCheckHandoff(context.Context, ports.HostCheckHandoffRef) (ports.HostCheckHandoff, error) {
	return ports.HostCheckHandoff{State: ports.HostHandoffClaimed, Leases: []ports.HostCheckLease{l.lease}}, nil
}

func (l *shutdownCheckLedger) RecordHostCheckProcess(_ context.Context, _ ports.HostCheckActor, _ ports.HostCheckHandoffRef, lease ports.EventID, child ports.ProcessIdentity, reaped bool) error {
	if lease != l.lease.Event.ID || child.PID != 42 {
		return invalid(ports.ErrBindingChanged)
	}
	if reaped {
		l.reaped = true
	} else {
		l.recorded = true
	}
	return nil
}

type shutdownCheckRuns struct {
	ports.LocalRunTx
	task        ports.TaskID
	run         ports.RunID
	requested   bool
	disposition ports.ProcessDisposition
}

func (r *shutdownCheckRuns) RequestStop(ctx context.Context, q ports.StopRequest) (ports.ControlReceipt, error) {
	if ctx.Err() != nil || q.TaskID != r.task || q.ExpectedRun == nil || *q.ExpectedRun != r.run || !q.RequireExpectedRun {
		return ports.ControlReceipt{}, invalid(ports.ErrBindingChanged)
	}
	r.requested = true
	return ports.ControlReceipt{}, nil
}

func (r *shutdownCheckRuns) SettleStop(ctx context.Context, q ports.StopRequest, state ports.ProcessDisposition) error {
	if ctx.Err() != nil || !r.requested || q.ExpectedRun == nil || *q.ExpectedRun != r.run {
		return invalid(ports.ErrBindingChanged)
	}
	r.disposition = state
	return nil
}

type shutdownCheckSite struct {
	ports.HostCheckSite
	run func(context.Context, ports.ExecHooks) error
}

func (s shutdownCheckSite) ExecuteHandoff(ctx context.Context, _ ports.HostCheckHandoffRef, _ ports.HostCheckLease, hooks ports.ExecHooks) (ports.HostCheckReport, error) {
	return ports.HostCheckReport{}, s.run(ctx, hooks)
}

func TestLocalClaimedHostCheckShutdownSettlesAfterReap(t *testing.T) {
	id, run := ports.TaskID("task-fixture"), ports.RunID("run-fixture")
	actor := ports.HostCheckActor{Identity: ports.HostCheckIdentity{Node: ports.NodeBinding{Instance: "fixture"}}}
	lease := ports.HostCheckLease{Event: ports.EventRef{ID: 3}, ExpiresAt: time.Now().Add(time.Hour)}
	ledger := &shutdownCheckLedger{lease: lease}
	runs := &shutdownCheckRuns{task: id, run: run}
	shutdown, stop := context.WithCancel(t.Context())
	defer stop()
	r := execution{engine: &Executor{Runs: runs, HostCheckHandoffs: ledger, Rows: interruptedCheckRows{
		run: ports.RunRecord{State: ports.RunSettled},
	}}, stage: "host_check_handoff", shutdown: shutdown,
		binding: ports.RunBinding{Task: ports.TaskBinding{ID: id, Kind: ports.StandaloneTask}, RunID: run}}
	group := ports.ProcessGroup{PGID: 42, Leader: ports.ProcessIdentity{PID: 42, Birth: "fixture"}}
	site := shutdownCheckSite{run: func(ctx context.Context, hooks ports.ExecHooks) error {
		if err := hooks.Started(group); err != nil {
			return err
		}
		stop()
		if stopped, err := hooks.Stop(ctx); err != nil || !stopped {
			return errors.New("shutdown did not reach host-check process")
		}
		hooks.Reaped(ctx, group.Leader, false)
		if runs.requested {
			return errors.New("durable settlement preceded process cleanup")
		}
		return invalid(ports.ErrStopped)
	}}
	handoff := ports.HostCheckHandoff{Open: &ports.EventRef{ID: 2}, Plan: &ports.HostCheckPlan{
		Offer: ports.HostCheckRequirement{Executor: actor.Identity},
	}}
	_, err := r.executeHostHandoff(t.Context(), handoff, site, actor, ports.HostCheckProbe{})
	if codeOf(err, "") != ports.ErrStopped || !ledger.recorded || !ledger.reaped || !runs.requested || runs.disposition != "" {
		t.Fatalf("shutdown request: settlement=%q, recorded=%v, reaped=%v, error=%v", runs.disposition, ledger.recorded, ledger.reaped, err)
	}
	if err := r.finishStop(t.Context()); err != nil || runs.disposition != ports.ProcessExited {
		t.Fatalf("executor STOP settlement = %q, error=%v", runs.disposition, err)
	}
}

type interruptedCheckRows struct {
	ports.TaskRows
	run ports.RunRecord
}

func (r interruptedCheckRows) Run(context.Context, ports.RunID) (ports.RunRecord, error) {
	return r.run, nil
}

func TestLocalInterruptedHostCheckRequiresCleanupWhenIdentityUnverified(t *testing.T) {
	id, run := ports.TaskID("task-fixture"), ports.RunID("run-fixture")
	runs := &shutdownCheckRuns{task: id, run: run}
	r := execution{engine: &Executor{Runs: runs, Rows: interruptedCheckRows{run: ports.RunRecord{
		Child: &ports.ProcessIdentity{PID: 42, Birth: "fixture"},
	}}}, binding: ports.RunBinding{Task: ports.TaskBinding{ID: id, Kind: ports.StandaloneTask}, RunID: run}}
	handoff := ports.HostCheckHandoff{Open: &ports.EventRef{ID: 2, RunID: &run}, Plan: &ports.HostCheckPlan{},
		Leases: []ports.HostCheckLease{{Event: ports.EventRef{ID: 3}}}}
	err := r.recoverLocalHostCheck(t.Context(), handoff)
	if codeOf(err, "") != ports.ErrCleanupBlocked || runs.disposition != ports.ProcessUnknown {
		t.Fatalf("uncertain cleanup settled as %q, error=%v", runs.disposition, err)
	}
}

type deadlineCheckExecutor struct {
	ports.Exec
	run func(context.Context, ports.ExecHooks) error
}

func (e deadlineCheckExecutor) Run(ctx context.Context, _ ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	return ports.ProcessResult{}, e.run(ctx, hooks)
}

func TestLocalClaimedHostCheckExpirySettlesAfterReap(t *testing.T) {
	ctx := t.Context()
	id, run := ports.TaskID("task-fixture"), ports.RunID("run-fixture")
	actor := ports.HostCheckActor{Identity: ports.HostCheckIdentity{Node: ports.NodeBinding{Instance: "fixture"}}}
	lease := ports.HostCheckLease{Event: ports.EventRef{ID: 3}, ExpiresAt: time.Now().Add(250 * time.Millisecond)}
	ledger := &shutdownCheckLedger{lease: lease}
	runs := &shutdownCheckRuns{task: id, run: run}
	r := execution{engine: &Executor{Runs: runs, HostCheckHandoffs: ledger, Rows: interruptedCheckRows{
		run: ports.RunRecord{State: ports.RunSettled},
	}}, stage: "host_check_handoff", shutdown: ctx,
		binding: ports.RunBinding{Task: ports.TaskBinding{ID: id, Kind: ports.StandaloneTask}, RunID: run}}
	head := ports.GitOID(strings.Repeat("a", 40))
	digest := ports.SHA256(strings.Repeat("b", 64))
	handoff := ports.HostCheckHandoff{Open: &ports.EventRef{ID: 2, TaskID: id}, Plan: &ports.HostCheckPlan{
		Offer: ports.HostCheckRequirement{Executor: actor.Identity}, Candidate: ports.HostCheckCandidate{Base: head, SourceSHA: digest},
		Commands: []ports.HostCheckCommand{{Criterion: "fixture", Argv: []string{"unused"}}},
	}}
	group := ports.ProcessGroup{PGID: 42, Leader: ports.ProcessIdentity{PID: 42, Birth: "fixture"}}
	checks := verification.Checks{
		Products: &publicationProductFixture{product: ports.Product{Base: head, ID: ports.ProductID("product-" + string(digest))}},
		Exec: deadlineCheckExecutor{run: func(checkCtx context.Context, hooks ports.ExecHooks) error {
			if err := hooks.Started(group); err != nil {
				return err
			}
			<-checkCtx.Done()
			hooks.Reaped(checkCtx, group.Leader, false)
			if runs.requested {
				t.Fatal("expiry settlement preceded cleanup")
			}
			return checkCtx.Err()
		}},
	}
	site := shutdownCheckSite{run: func(ctx context.Context, hooks ports.ExecHooks) error {
		_, err := checks.ExecuteFrozenHostCheck(ctx, handoff, lease, ports.Worktree{Base: head}, hooks)
		return err
	}}
	_, err := r.executeHostHandoff(ctx, handoff, site, actor, ports.HostCheckProbe{})
	if ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) || !ledger.recorded || !ledger.reaped || !runs.requested {
		t.Fatalf("lease expiry: recorded=%v, reaped=%v, stop=%v, context=%v, error=%v", ledger.recorded, ledger.reaped, runs.requested, ctx.Err(), err)
	}
	if err := r.finishStop(ctx); err != nil || runs.disposition != ports.ProcessExited {
		t.Fatalf("expiry settlement = %q, error=%v", runs.disposition, err)
	}
}
