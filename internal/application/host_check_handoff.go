package application

import (
	"context"
	"fmt"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	atoruntime "github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

// ContinueHostCheck is called by the original execution authority. Actors and
// the object reader come from authenticated adapters and current grants.
func (a *Local) ContinueHostCheck(ctx context.Context, ref ports.HostCheckHandoffRef, importer, resumer ports.HostCheckActor,
	readObject func(context.Context, ports.HostCheckObjectRef) ([]byte, error)) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	if ref.Open <= 0 {
		return out, api(ports.ErrUsage)
	}
	ledger, ok := a.Rows.(ports.HostCheckHandoffTx)
	if !ok || a.Launcher == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	h, err := ledger.ReadHostCheckHandoff(ctx, ref)
	if err != nil {
		return out, err
	}
	if h.Open == nil || h.Plan == nil {
		return out, api(ports.ErrNotFound)
	}
	if err = task.CheckHandoffActor(importer, h.Plan.Import); err != nil {
		return out, err
	}
	if err = task.CheckHandoffActor(resumer, h.Plan.Resume); err != nil {
		return out, err
	}
	row, err := a.Rows.Task(ctx, ref.Task)
	if err != nil {
		return out, err
	}
	if row.Summary.Task.Kind != ports.StandaloneTask {
		return out, api(ports.ErrParentTaskControl)
	}
	if h.Continuation == nil {
		if row.Stop || h.State == ports.HostHandoffInactive {
			return out, api(ports.ErrNotResumable)
		}
		if h.Receipt == nil {
			return out, hostCheckResumeError(ref.Task, task.HostCheckResumeGuidance(h))
		}
		guidance := task.HostCheckResumeGuidance(h)
		if h.StoredInput != nil && ((h.Input == nil && *h.StoredInput != h.Plan.InputRevision) ||
			(h.Input != nil && *h.StoredInput != h.Input.Revision)) {
			return out, contract.ErrorDetail(ports.ErrInputPending, &ref.Task, guidance.Next)
		}
		if h.Input == nil {
			if err = verifyHostCheckObjects(ctx, h, readObject); err != nil {
				return out, err
			}
			_, err = ledger.ImportHostCheckReceipt(ctx, importer, ref, ports.HostCheckImport{
				Key: hostCheckKey(ref.Open, "import"), Receipt: h.Receipt.Event.ID, Digest: h.Receipt.Digest, ObjectsVerified: true})
			if err != nil {
				return out, err
			}
			h, err = ledger.ReadHostCheckHandoff(ctx, ref)
			if err != nil {
				return out, err
			}
		}
	}
	if h.Continuation == nil {
		row, err = a.Rows.Task(ctx, ref.Task)
		if err != nil {
			return out, err
		}
		if err = a.preflight(ctx, row.Spec); err != nil {
			return out, err
		}
		observer, ok := a.Products.(ports.HostCheckCandidateObserver)
		if !ok || row.Worktree == nil {
			return out, api(ports.ErrUnsupportedCapability)
		}
		wt := atoruntime.Worktree(*row.Worktree)
		current, err := observer.ObserveHostCheckCandidate(ctx, wt)
		if err != nil {
			return out, err
		}
		id, err := contract.NewID("run")
		if err != nil {
			return out, err
		}
		b := row.Summary.Task
		// The ledger still verifies the frozen placement, generation and epoch.
		if b.Node == nil && h.Plan.Resume.Executor.Node.Cluster != "" {
			node := h.Plan.Resume.Executor.Node
			b.Node = &node
		}
		prep := ports.RunPreparation{Task: b, RunID: ports.RunID(id), Kind: ports.RunResume, Worktree: &wt,
			Frozen: row.Spec, ExpectedRowRevision: row.Revision, FollowupVersion: a.FollowupVersion}
		_, err = ledger.PrepareHostCheckContinuation(ctx, resumer, ref, ports.HostCheckResume{
			Key: hostCheckKey(ref.Open, "resume"), Input: h.Input.Event.ID, Candidate: current, Reconcile: true}, prep)
		// A concurrent caller can prepare first with its own proposed run ID.
		// Always reconcile via the single committed continuation.
		if err != nil && !isCode(err, ports.ErrRequestConflict) {
			return out, err
		}
		h, err = ledger.ReadHostCheckHandoff(ctx, ref)
		if err != nil {
			return out, err
		}
		if h.Continuation == nil {
			return out, api(ports.ErrRequestUnresolved)
		}
	}
	return a.launchHostCheckContinuation(ctx, row, h)
}

func (a *Local) launchHostCheckContinuation(ctx context.Context, row ports.TaskRecord, h ports.HostCheckHandoff) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	run, err := a.Rows.Run(ctx, h.Continuation.Run)
	if err != nil {
		return out, err
	}
	prep := ports.RunPreparation{Task: run.Binding.Task, RunID: run.Binding.RunID, Kind: run.Kind,
		Frozen: row.Spec, FollowupVersion: a.FollowupVersion}
	if row.Worktree != nil {
		wt := atoruntime.Worktree(*row.Worktree)
		prep.Worktree = &wt
	}
	if prep.Task.Node == nil && h.Plan.Resume.Executor.Node.Cluster != "" {
		node := h.Plan.Resume.Executor.Node
		prep.Task.Node = &node
	}
	if !row.Stop && run.State == ports.RunLaunching && run.Launch == nil && run.Executor == nil {
		active, err := a.Rows.ActiveRunID(ctx, prep.Task.ID)
		if err != nil {
			return out, err
		}
		if active == nil || *active != prep.RunID {
			return out, api(ports.ErrStaleRequest)
		}
		l := a.launch(ctx, prep) // The existing launch reservation fences concurrent callers.
		if l.State == ports.EffectApplied || l.State == ports.EffectNotIssued || l.State == ports.EffectRejected {
			return receiptFor(prep.Task, &prep.RunID, l.State, launchDetail(l)), nil
		}
	}
	l, err := a.reconcileLaunch(ctx, run)
	if err != nil {
		return receiptFor(prep.Task, &prep.RunID, l.State, launchDetail(l)), err
	}
	return receiptFor(prep.Task, &prep.RunID, l.State, launchDetail(l)), nil
}

func hostCheckKey(open ports.EventID, action string) ports.RequestKey {
	return ports.RequestKey(fmt.Sprintf("host-check:%d:%s", open, action))
}

func verifyHostCheckObjects(ctx context.Context, h ports.HostCheckHandoff, read func(context.Context, ports.HostCheckObjectRef) ([]byte, error)) error {
	if h.Plan.Environment == nil || h.Receipt == nil || len(h.Leases) == 0 {
		return api(ports.ErrInvalidEvidence)
	}
	r := h.Receipt
	lease := h.Leases[len(h.Leases)-1]
	if r.Executor != h.Plan.Execute.Executor || r.Executor != lease.Executor || r.Report.Lease != lease.Event.ID {
		return api(ports.ErrBindingChanged)
	}
	doc, err := record.JSON(r.Report)
	if err != nil || record.Digest([]byte(doc)) != r.Digest {
		return api(ports.ErrInvalidEvidence)
	}
	if err = task.ValidateHostCheckReport(r.Report, h, lease); err != nil {
		return err
	}
	var refs []ports.HostCheckObjectRef
	for _, command := range r.Report.Commands {
		refs = append(refs, command.Artifacts...)
		refs = append(refs, command.Logs...)
	}
	if r.Report.Equivalence != nil {
		for _, artifacts := range r.Report.Equivalence.Artifacts {
			refs = append(refs, artifacts...)
		}
	}
	seen := make(map[ports.HostCheckObjectRef]bool, len(refs))
	for _, ref := range refs {
		if seen[ref] {
			continue
		}
		if read == nil {
			return api(ports.ErrUnsupportedCapability)
		}
		data, err := read(ctx, ref)
		if err != nil {
			return err
		}
		if contract.SHA256(data) != ref.SHA256 {
			return api(ports.ErrInvalidEvidence)
		}
		seen[ref] = true
	}
	return nil
}

func hostCheckResumeError(id ports.TaskID, g ports.HostCheckGuidance) error {
	return contract.ErrorDetail(ports.ErrHostCheckHandoffPending, &id,
		fmt.Sprintf("Host check %s. Responsible: %s. Missing: %s. %s",
			g.State, g.Owner, strings.Join(g.Missing, ", "), g.Next))
}

func (a *Local) diagnoseHostCheckResume(ctx context.Context, row ports.TaskRecord) error {
	ledger, ok := a.Rows.(ports.HostCheckHandoffTx)
	if !ok {
		return api(ports.ErrHostCheckHandoffPending)
	}
	id := row.Summary.Task.ID
	h, err := ledger.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: id})
	if err != nil {
		return err
	}
	g := task.HostCheckResumeGuidance(h)
	if h.Plan != nil && row.Worktree != nil {
		if observer, ok := a.Products.(ports.HostCheckCandidateObserver); ok {
			current, err := observer.ObserveHostCheckCandidate(ctx, atoruntime.Worktree(*row.Worktree))
			switch {
			case err != nil:
				g.Missing = append(g.Missing, "current candidate witness")
			case current != h.Plan.Candidate && (h.Receipt == nil || current != h.Receipt.Report.Candidate):
				g.Missing = append(g.Missing, "checks for the changed candidate")
				g.Owner = ports.ProcessWorker
				g.Next = "Have the original worker reconcile the candidate and refresh the required checks. A local operator can reopen the worker with --force."
			}
		}
		if err := a.preflight(ctx, row.Spec); err != nil {
			g.Missing = append(g.Missing, "worker capability")
		}
	}
	return hostCheckResumeError(id, g)
}
