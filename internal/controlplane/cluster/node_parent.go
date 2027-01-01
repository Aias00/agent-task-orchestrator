package cluster

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const IntegrationSource = "__integration__"

type ParentNodeAuthority interface {
	Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error)
	FenceParent(context.Context, ports.ParentFence, ports.NodeBinding) (ports.ParentSnapshot, error)
	WithParentFence(context.Context, ports.ParentFence, ports.NodeBinding, bool, func(context.Context, ports.ParentSnapshot) error) error
	ParentCommand(context.Context, ports.TaskID, ports.CommandID) (ports.ParentCommand, error)
	ParentCommandHistory(context.Context, ports.TaskID, ports.InputPage) (ports.Page[ports.ParentCommand], error)
}

type ParentMirror interface {
	SaveClusterMirror(context.Context, ports.ParentSnapshot, ports.NodeBinding, ports.Repository, ports.SHA256) error
}

type ParentNodeRuntime interface {
	ApplyMemberControl(context.Context, ports.ChildExecution, ports.ParentCommand) (ports.ControlReceipt, error)
	ReconcileMemberControl(context.Context, ports.ChildExecution, ports.ParentCommand) (*ports.ControlReceipt, error)
	ReadMemberEvidence(context.Context, ports.ChildExecution, ports.NodeEvidenceRequest) (ports.NodeEvidence, error)
}

type ParentNode struct {
	Preview     func(context.Context, ports.ChildExecution, ports.MergePreviewQuery) (ports.EvidenceView, error)
	Authority   ParentNodeAuthority
	Mirror      ParentMirror
	Backend     parent.LocalBackend
	Integration parent.GitIntegration
	Bundles     ports.BundleStorage
	Runtime     ParentNodeRuntime
}

func childSnapshot(p ports.ParentSnapshot, name string) (ports.ChildSnapshot, error) {
	if name == parent.Final {
		return p.Final, nil
	}
	for _, ch := range p.Children {
		if ch.Task.ChildName == name {
			return ch, nil
		}
	}
	return ports.ChildSnapshot{}, contract.Error(ports.ErrNotFound, &p.Task.ID)
}

func site(p ports.ParentSnapshot, name string, integration bool) (ports.NodeID, error) {
	if node := p.Definition.Placement(name, integration); node != "" {
		return node, nil
	}
	return "", contract.Error(ports.ErrBindingChanged, &p.Task.ID)
}

func definition(p ports.ParentSnapshot, name string) (ports.ChildDefinition, error) {
	if name == parent.Final {
		deps := make([]string, 0, len(p.Children))
		for _, ch := range p.Children {
			deps = append(deps, ch.Task.ChildName)
		}
		return ports.ChildDefinition{Name: name, DependsOn: deps, Execution: p.Definition.FinalExecution, Spec: p.Definition.Spec}, nil
	}
	for _, ch := range p.Definition.Children {
		if ch.Name == name {
			return ch, nil
		}
	}
	return ports.ChildDefinition{}, contract.Error(ports.ErrNotFound, &p.Task.ID)
}

func (n *Node) childExecution(ctx context.Context, p ports.ParentSnapshot, f ports.ParentFence, integration bool) (ports.ChildExecution, error) {
	var ex ports.ChildExecution
	assigned, err := site(p, f.ChildName, integration)
	if err != nil {
		return ex, err
	}
	repo := p.Definition.NodeRepositories[assigned]
	current, lookupErr := n.lookupRepository(ctx, repo.Alias)
	if assigned != n.Binding.Node || lookupErr != nil || repo != current {
		return ex, contract.Error(ports.ErrBindingChanged, &p.Task.ID)
	}
	fields, err := record.Decode[record.Object](string(p.Definition.Document))
	if err != nil {
		return ex, err
	}
	frozen := record.Get[map[ports.NodeID]record.Object](fields, "capabilities")[assigned]
	if instance := record.Get[ports.InstanceID](frozen, "instance_id"); instance != "" && instance != n.Binding.Instance {
		return ex, contract.Error(ports.ErrNodeIdentityMismatch, &p.Task.ID)
	}
	l := ports.TaskLease{TaskID: f.ParentID, Owner: f.Owner, Epoch: f.Fence}
	ex, err = parent.Execution(p, f.ChildName, &l)
	if err != nil {
		return ex, err
	}
	if f.ControlEpoch != ex.Control.ControlEpoch || f.Generation != ex.Control.Generation || !record.Equal(f.RunID, ex.Control.RunID) ||
		!record.Equal(f.ManifestSHA, ex.Control.ManifestSHA) {
		return ex, contract.Error(ports.ErrStaleRequest, &p.Task.ID)
	}
	ex.Child.Task.Repository, ex.Frozen.Repo = repo, repo
	ex.Child.Task.Node = &n.Binding
	return ex, nil
}

func (n *Node) childLock(ctx context.Context, b ports.NodeBinding, f ports.ParentFence) (ports.FileLease, error) {
	if err := n.verifyBinding(b, false); err != nil {
		return nil, err
	}
	if n.Parent == nil {
		return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	p, err := n.Parent.Authority.FenceParent(ctx, f, b)
	if err != nil {
		return nil, err
	}
	ch, err := childSnapshot(p, f.ChildName)
	if err != nil {
		return nil, err
	}
	return n.Journal.LockTask(ctx, ch.Task.ID)
}

func (n *Node) withChild(ctx context.Context, f ports.ParentFence, integration, allowStop, mirror bool, fn func(context.Context, ports.ParentSnapshot, ports.ChildExecution) error) error {
	return n.Parent.Authority.WithParentFence(ctx, f, n.Binding, allowStop, func(c context.Context, p ports.ParentSnapshot) error {
		ex, err := n.childExecution(ctx, p, f, integration)
		if err != nil {
			return err
		}
		if journal, ok := n.Journal.(interface {
			CheckParentJournalFence(context.Context, ports.TaskID, ports.ParentFence) error
		}); ok {
			if err := journal.CheckParentJournalFence(c, ex.Child.Task.ID, f); err != nil {
				return err
			}
		}
		if mirror {
			if err = n.Parent.Mirror.SaveClusterMirror(c, p, n.Binding, ex.Frozen.Repo, p.Definition.Digest); err != nil {
				return err
			}
		}
		return fn(c, p, ex)
	})
}

func (n *Node) childView(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, integration, allowStop bool) (ports.ParentSnapshot, ports.ChildExecution, error) {
	var ex ports.ChildExecution
	if err := n.verifyBinding(b, false); err != nil {
		return ports.ParentSnapshot{}, ex, err
	}
	if n.Parent == nil {
		return ports.ParentSnapshot{}, ex, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	p, err := n.Parent.Authority.FenceParent(ctx, f, b)
	if err != nil {
		return p, ex, err
	}
	if p.Stop && !allowStop {
		return p, ex, contract.Error(ports.ErrStopped, &p.Task.ID)
	}
	ex, err = n.childExecution(ctx, p, f, integration)
	return p, ex, err
}

func launchCommand(ex ports.ChildExecution, kind ports.RunKind) (ports.CommandRecord, ports.NodeFence, error) {
	ch := ex.Child
	var c ports.CommandRecord
	node := ports.NodeFence{Binding: *ch.Task.Node, TaskID: ch.Task.ID, Epoch: ex.Control.Fence, Version: int64(ex.Control.ControlEpoch) + 1}
	fields, e := record.Decode[record.Object](string(ch.Document))
	if e != nil {
		return c, node, e
	}
	t := map[string]any{"generation": ch.Generation, "manifest_sha256": ex.Manifest.Digest, "attempt": record.Get[int](fields, "launch_attempts")}
	if ex.Authority != nil {
		if d := parent.LatestMemberHead(*ex.Authority, ch.Task.ChildName); d != nil {
			t["successor_intent"], t["successor_group"], t["successor_spec"] = d.Intent, d.Group, ex.Frozen.Digest
			t["successor_version"], t["graph_revision"] = d.Version, record.Get[ports.Revision](fields, "graph_revision")
		}
	}
	if kind != ports.RunInitial {
		prior := record.Get[ports.RunID](fields, "resume_from")
		if prior == "" {
			return c, node, contract.Error(ports.ErrInvalidEvidence, &ch.Task.ID)
		}
		t["prior_run_id"] = prior
	}
	c.TaskID, c.Kind, c.Version = ch.Task.ID, ports.CommandSubmit, node.Version
	switch kind {
	case ports.RunResume:
		c.Kind = ports.CommandResume
	case ports.RunRecheck:
		c.Kind = ports.CommandRecheck
		t["checks_only"] = record.Get[bool](fields, "checks_only")
	}
	var err error
	c.Payload, err = contract.Encode(t)
	if err != nil {
		return c, node, err
	}
	c.Digest, err = contract.ClusterCommandDigest(c.TaskID, string(c.Kind), c.Version, c.Payload)
	if err != nil {
		return c, node, err
	}
	c.ID = ports.CommandID("command-" + string(c.Digest)[:32])
	return c, node, nil
}

func withChildLock[T any](ctx context.Context, n *Node, b ports.NodeBinding, f ports.ParentFence, operation func() (T, error)) (T, error) {
	lease, err := n.childLock(ctx, b, f)
	if err != nil {
		var zero T
		return zero, err
	}
	defer lease.Release()
	return operation()
}

func childLockEffect(ctx context.Context, n *Node, b ports.NodeBinding, f ports.ParentFence, operation func() error) error {
	_, err := withChildLock(ctx, n, b, f, func() (struct{}, error) {
		return struct{}{}, operation()
	})
	return err
}

func (n *Node) launchChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, route ports.RunKind) (ports.RunID, error) {
	return withChildLock(ctx, n, b, f, func() (ports.RunID, error) {
		var ex ports.ChildExecution
		var entry ports.JournalEntry
		var owned bool
		kind := route
		var refreshNeeded, refreshed bool
		reserve := func(c context.Context, snapshot ports.ParentSnapshot, current ports.ChildExecution) error {
			ex = current
			ch := ex.Child
			expected := "launching"
			if route == ports.RunResume {
				expected = "resuming"
			}
			if ch.State != expected || ch.Manifest == nil || ex.Manifest.Base == "" {
				return contract.Error(ports.ErrStaleRequest, &ch.Task.ID)
			}
			fields, err := record.Decode[record.Object](string(ch.Document))
			if err != nil {
				return err
			}
			kind = childLaunchKind(fields)
			if (route == ports.RunInitial) != (kind == ports.RunInitial) || kind == ports.RunRecheck && ch.Task.Kind != ports.FinalTask {
				return contract.Error(ports.ErrStaleRequest, &ch.Task.ID)
			}
			cmd, nf, err := launchCommand(ex, kind)
			if err != nil {
				return err
			}
			j, err := n.Journal.ReadCommand(c, nf, cmd)
			if err != nil {
				return err
			}
			if j != nil {
				entry = *j
				return nil
			}
			if !refreshed && n.workerEvidenceExpired() {
				refreshNeeded = true
				return nil
			}
			if n.ValidatePlacement != nil {
				spec := ex.Frozen
				if kind == ports.RunRecheck && record.Get[bool](fields, "checks_only") {
					spec.Reviewer = nil
				}
				if err := n.ValidatePlacement(c, spec, ch.Task.Kind == ports.FinalTask); err != nil {
					return err
				}
			}
			// A new command ID (for example another launch attempt after a lost
			// response) cannot replace a newer local run that PG has not observed.
			report, err := n.Parent.Backend.QueryChild(c, ex)
			if err != nil {
				return err
			}
			if report.State == "unknown" ||
				(kind == ports.RunInitial && report.Run != nil) ||
				(kind != ports.RunInitial && (report.Run == nil || ch.RunID == nil ||
					report.Run.Binding.RunID != *ch.RunID || report.Run.State != ports.RunSettled)) {
				return contract.Error(ports.ErrExecutionUnknown, &ch.Task.ID)
			}
			pending, err := n.memberDispatchUncertain(c, ch, report.Run == nil)
			if err != nil {
				return err
			}
			if pending {
				return contract.Error(ports.ErrExecutionUnknown, &ch.Task.ID)
			}
			if err := n.validateChildReadmission(c, snapshot, ex); err != nil {
				return err
			}
			if err := n.Parent.Mirror.SaveClusterMirror(c, snapshot, n.Binding, ex.Frozen.Repo, snapshot.Definition.Digest); err != nil {
				return err
			}
			entry, err = n.Journal.ReserveCommand(c, ports.JournalEntry{Command: cmd, Fence: nf, LocalTaskID: ch.Task.ID, PreviousRunID: ch.RunID})
			owned = err == nil
			return err
		}
		err := n.withChild(ctx, f, false, false, false, reserve)
		if err == nil && refreshNeeded {
			// Re-read the fence, command and journal after releasing the transaction
			// for the potentially slow probe. Replays above need no probe.
			if err = n.refreshBeforeDispatch(ctx); err != nil {
				return "", err
			}
			refreshed = true
			err = n.withChild(ctx, f, false, false, false, reserve)
		}
		if err != nil {
			return "", err
		}
		if !owned {
			if entry.State == ports.EffectApplied && entry.RunID != nil {
				var receipt struct {
					Run ports.RunID `json:"run_id"`
				}
				if json.Unmarshal(entry.Receipt, &receipt) != nil || receipt.Run != *entry.RunID {
					return "", contract.Error(ports.ErrLaunchFailed, &ex.Child.Task.ID)
				}
				return *entry.RunID, nil
			}
			return "", contract.Error(ports.ErrRequestUnresolved, &ex.Child.Task.ID)
		}
		// Revalidate after journal reservation, before touching the checkout.
		// Admission below checks the fence again after preparation.
		err = n.withChild(ctx, f, false, false, false, func(c context.Context, _ ports.ParentSnapshot, current ports.ChildExecution) error {
			_, err := n.Parent.Backend.PrepareChild(c, current)
			return err
		})
		if err != nil {
			return "", err
		}
		id, err := record.ID("run")
		if err != nil {
			return "", err
		}
		run := ports.RunID(id)
		var prep ports.RunPreparation
		err = n.withChild(ctx, f, false, false, false, func(c context.Context, snapshot ports.ParentSnapshot, current ports.ChildExecution) error {
			cmd, _, err := launchCommand(current, kind)
			if err != nil {
				return err
			}
			if cmd.Digest != entry.Command.Digest {
				return contract.Error(ports.ErrStaleRequest, &current.Child.Task.ID)
			}
			if e := n.validateChildReadmission(c, snapshot, current); e != nil {
				return e
			}
			if e := n.Parent.Backend.SyncInputs(c, current); e != nil {
				return e
			}
			var e error
			prep, e = n.Parent.Backend.PrepareRun(ports.WithLifecycleCommand(c, entry.Command.ID), current, kind, run)
			if e != nil {
				return e
			}
			if e = n.Journal.RecordPrepared(c, entry, run); e != nil {
				return e
			}
			entry.RunID = &run
			launched, e := n.Parent.Backend.Launcher.Launch(c, prep)
			if launched.State == ports.EffectNotIssued || launched.State == ports.EffectRejected {
				if finishErr := n.finishMemberLaunch(c, entry, false); finishErr != nil {
					return finishErr
				}
				if e == nil {
					e = contract.Error(ports.ErrLaunchFailed, &current.Child.Task.ID)
				}
			}
			if e != nil {
				return e
			}
			if launched.State != ports.EffectApplied {
				return contract.Error(ports.ErrExecutionUnknown, &current.Child.Task.ID)
			}
			return nil
		})
		if err != nil {
			return "", err
		}
		if err = n.finishMemberLaunch(ctx, entry, true); err != nil {
			return "", err
		}
		return run, nil
	})
}

func (n *Node) validateChildReadmission(ctx context.Context, snapshot ports.ParentSnapshot, ex ports.ChildExecution) error {
	legacy, err := n.Parent.Backend.CheckChildReadmission(ctx, ex)
	if err != nil || !legacy {
		return err
	}
	for _, dep := range ex.Manifest.Dependencies {
		if _, _, err := expectedBundle(snapshot, ex, dep.ChildName); err != nil {
			return err
		}
	}
	if ex.Child.Task.Kind == ports.FinalTask {
		bundle, source, err := expectedBundle(snapshot, ex, IntegrationSource)
		if err != nil {
			return err
		}
		if n.Parent.Bundles == nil {
			return invalidBundle()
		}
		state, err := n.Parent.Bundles.CheckBundle(ctx, ex.Frozen.Repo, *bundle, source == n.Binding.Node)
		if err != nil {
			return err
		}
		if !state.Published {
			return invalidBundle()
		}
	}
	return nil
}

func (n *Node) SubmitChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence) (ports.RunID, error) {
	return n.launchChild(ctx, b, f, ports.RunInitial)
}

func (n *Node) ResumeChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence) (ports.RunID, error) {
	return n.launchChild(ctx, b, f, ports.RunResume)
}

func childLaunchKind(fields record.Object) ports.RunKind {
	if record.Get[ports.RunID](fields, "resume_from") == "" {
		return ports.RunInitial
	}
	if record.Get[ports.RunKind](fields, "retry_kind") == ports.RunRecheck {
		return ports.RunRecheck
	}
	return ports.RunResume
}

func (n *Node) QueryChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence) (ports.ChildReport, error) {
	return withChildLock(ctx, n, b, f, func() (ports.ChildReport, error) {
		var empty ports.ChildReport
		_, ex, err := n.childView(ctx, b, f, false, true)
		if err != nil {
			return empty, err
		}
		r, err := n.Parent.Backend.QueryChild(ctx, ex)
		if err != nil || f.ManifestSHA == nil {
			return r, err
		}
		fields, e := record.Decode[record.Object](string(ex.Child.Document))
		if e != nil {
			return empty, e
		}
		prior := record.Get[ports.RunID](fields, "resume_from")
		kind := childLaunchKind(fields)
		j, err := n.memberLaunchEntry(ctx, ex, kind, fields)
		if err != nil {
			return empty, err
		}
		absent := r.State == "absent" || r.State == "prepared"
		old := kind != ports.RunInitial && r.Run != nil && r.Run.Binding.RunID == prior && r.Run.State == ports.RunSettled && r.State != "unknown"
		switch {
		case j != nil && !absent && !old:
			return n.reconcileMemberLaunch(ctx, ex, *j, r)
		case !absent && !old:
			return r, nil
		case j == nil:
			uncertain, e := n.memberDispatchUncertain(ctx, ex.Child, r.Run == nil)
			if e != nil {
				return empty, e
			}
			if uncertain {
				return unknownDispatch(r)
			}
		case j.RunID != nil || !record.Equal(j.PreviousRunID, ex.Child.RunID):
			return unknownDispatch(r)
		case j.State != ports.EffectApplied:
			// The lock excludes a concurrent prepare. The row is still absent
			// or on the exact preceding settled run.
			if err = n.finishMemberLaunch(ctx, *j, false); err != nil {
				return empty, err
			}
		}
		var report record.Object
		if json.Unmarshal(r.Document, &report) != nil || report == nil {
			return empty, contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
		}
		_ = report.Set("dispatch_not_issued", true)
		r.Document, err = contract.Encode(report)
		return r, err
	})
}

func (n *Node) memberDispatchUncertain(ctx context.Context, ch ports.ChildSnapshot, missingRun bool) (bool, error) {
	if journal, ok := n.Journal.(interface {
		UnresolvedMemberReservation(context.Context, ports.TaskID) (bool, error)
	}); ok {
		pending, err := journal.UnresolvedMemberReservation(ctx, ch.Task.ID)
		if err != nil || pending {
			return pending, err
		}
	}
	if missingRun && ch.Generation == 0 {
		prior, err := n.Journal.LastRun(ctx, ch.Task.ID)
		return prior != nil, err
	}
	return false, nil
}

func (n *Node) StopChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence) error {
	return childLockEffect(ctx, n, b, f, func() error {
		var ex ports.ChildExecution
		if err := n.withChild(ctx, f, false, true, true, func(_ context.Context, _ ports.ParentSnapshot, c ports.ChildExecution) error {
			ex = c
			switch c.Child.State {
			case "reserved", "preparing", "launching", "running", "unknown", "resuming", "invalidating", "resetting":
				return nil
			}
			return contract.Error(ports.ErrStaleRequest, &c.Child.Task.ID)
		}); err != nil {
			return err
		}
		// A prepared worktree with no run needs no task-level STOP. A
		// controller STOP still has to retire the original reservation.
		if ex.Manifest.Base != "" && ex.Child.RunID == nil {
			report, err := n.Parent.Backend.QueryChild(ctx, ex)
			if err != nil {
				return err
			}
			if report.State == "absent" || report.State == "prepared" {
				return nil // QueryChild settles the reservation under the same host lock.
			}
		}
		if err := n.Parent.Backend.StopChild(ctx, ex); err != nil {
			return err
		}
		_, _, err := n.childView(ctx, b, f, false, true)
		return err
	})
}

func (n *Node) SyncChildInput(ctx context.Context, b ports.NodeBinding, f ports.ParentFence) error {
	return childLockEffect(ctx, n, b, f, func() error {
		return n.withChild(ctx, f, false, false, true, func(c context.Context, _ ports.ParentSnapshot, ex ports.ChildExecution) error {
			if ex.Child.RunID == nil || (ex.Child.State != "running" && ex.Child.State != "launching") {
				return contract.Error(ports.ErrStaleRequest, &ex.Child.Task.ID)
			}
			if err := n.Parent.Backend.SyncInputs(c, ex); err != nil {
				return err
			}
			return n.Parent.Backend.SyncLive(c, ex)
		})
	})
}

// A placement snapshot is enough for observation and STOP. Changes to Git
// state must also hold the original owner's execution grant for the effect.
func withChildExecution[T any](ctx context.Context, n *Node, b ports.NodeBinding, f ports.ParentFence, integration bool, effect func(context.Context, ports.ParentSnapshot, ports.ChildExecution) (T, error)) (T, error) {
	return withChildLock(ctx, n, b, f, func() (T, error) {
		var result T
		err := n.withChild(ctx, f, integration, false, false, func(c context.Context, p ports.ParentSnapshot, ex ports.ChildExecution) error {
			var err error
			result, err = effect(c, p, ex)
			return err
		})
		return result, err
	})
}

func (n *Node) IntegrateChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence) (ports.IntegrationManifest, error) {
	return withChildExecution(ctx, n, b, f, true, func(ctx context.Context, p ports.ParentSnapshot, ex ports.ChildExecution) (ports.IntegrationManifest, error) {
		var out ports.IntegrationManifest
		if ex.Child.State != "preparing" {
			return out, contract.Error(ports.ErrStaleRequest, &ex.Child.Task.ID)
		}
		for _, dep := range ex.Manifest.Dependencies {
			source, err := site(p, dep.ChildName, false)
			if err != nil {
				return out, err
			}
			if source == b.Node {
				continue
			}
			bundle, _, err := expectedBundle(p, ex, dep.ChildName)
			if err != nil {
				return out, err
			}
			status, err := n.Parent.Bundles.CheckBundle(ctx, ex.Frozen.Repo, *bundle, false)
			if err != nil {
				return out, err
			}
			if !status.Published {
				return out, contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
			}
		}
		out, err := n.Parent.Integration.Integrate(ctx, ex)
		if err != nil || ex.Child.Task.Kind != ports.FinalTask || *p.Definition.Integration == *p.Definition.FinalExecution {
			return out, err
		}
		bundle := ports.BundleManifest{Binding: ports.BundleBinding{ParentID: p.Task.ID, ChildName: parent.Final,
			TaskID: ex.Child.Task.ID, Generation: ex.Child.Generation, InputSHA: out.Digest}, Base: p.Definition.Spec.Base, Commit: out.Base, Tree: *out.InputTree}
		bundle, err = n.Parent.Bundles.ExportBundle(withBundleScope(ctx, p), ex.Frozen.Repo, bundle)
		if err != nil {
			return out, err
		}
		return parent.EncodeManifest(out, &bundle)
	})
}

func (n *Node) ExportChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence) (ports.DependencyProduct, error) {
	return withChildExecution(ctx, n, b, f, false, func(ctx context.Context, p ports.ParentSnapshot, ex ports.ChildExecution) (ports.DependencyProduct, error) {
		out, err := n.Parent.Backend.ExportChild(ctx, ex)
		if err != nil {
			return out, err
		}
		if ex.Child.Artifact != nil {
			fields, err := record.Decode[record.Object](string(ex.Child.Document))
			if err != nil {
				return out, err
			}
			raw := record.Get[record.Object](fields, "artifact")
			known, err := parent.ReadBundle(raw["bundle"])
			if err != nil {
				return out, err
			}
			if known.Commit != out.Commit || known.Tree != out.Tree || known.Base != p.Definition.Spec.Base ||
				!sameBinding(bindingWire(known.Binding), bundleBinding{p.Task.ID, f.ChildName, out.TaskID, out.Generation, &out.RunID, ex.Manifest.Digest, &out.ProductID}) {
				return out, contract.Error(ports.ErrProductChanged, &out.TaskID)
			}
			if err = verifyBundleParent(p, *known); err != nil {
				return out, err
			}
			v, err := n.Parent.Bundles.CheckBundle(ctx, ex.Frozen.Repo, *known, true)
			if err != nil {
				return out, err
			}
			if !v.Published {
				return out, invalidBundle()
			}
			out.Bundle = known
			return out, nil
		}
		bundle := ports.BundleManifest{Binding: ports.BundleBinding{ParentID: p.Task.ID, ChildName: f.ChildName, TaskID: out.TaskID, Generation: out.Generation,
			RunID: &out.RunID, ProductID: &out.ProductID, InputSHA: ex.Manifest.Digest}, Commit: out.Commit, Tree: out.Tree, Base: p.Definition.Spec.Base}
		bundle, err = n.Parent.Bundles.ExportBundle(withBundleScope(ctx, p), ex.Frozen.Repo, bundle)
		if err == nil {
			out.Bundle = &bundle
		}
		return out, err
	})
}

func (n *Node) ChildEvidence(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, r ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	preview := r.Operation == ports.OpEvidence && r.Evidence != nil && r.Evidence.Section != nil && *r.Evidence.Section == ports.EvidenceMergePreview
	var ex ports.ChildExecution
	var p ports.ParentSnapshot
	var err error
	if f.Owner != "" {
		p, ex, err = n.childView(ctx, b, f, false, true)
	} else {
		if err = n.verifyBinding(b, false); err != nil {
			return ports.NodeEvidence{}, err
		}
		if n.Parent == nil {
			return ports.NodeEvidence{}, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
		}
		p, err = n.Parent.Authority.Parent(ctx, f.ParentID)
		if err == nil {
			ex, err = n.childExecution(ctx, p, f, preview)
		}
	}
	if err != nil {
		return ports.NodeEvidence{}, err
	}
	if r.TaskID != ex.Child.Task.ID {
		return ports.NodeEvidence{}, contract.Error(ports.ErrNotFound, nil)
	}
	if preview {
		if n.Parent.Preview == nil || r.Evidence.Preview == nil || f.Owner != "" {
			return ports.NodeEvidence{}, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		view, err := n.Parent.Preview(ctx, ex, *r.Evidence.Preview)
		return ports.NodeEvidence{Evidence: &view}, err
	}
	if r.Activity != nil {
		binding, ok := parentactivity.Binding(p, ex.Child)
		if !ok || *r.Activity != binding || r.Operation != ports.OpStatus {
			return ports.NodeEvidence{}, contract.Error(ports.ErrStaleRequest, &r.TaskID)
		}
		return n.Parent.Runtime.ReadMemberEvidence(ctx, ex, r)
	}
	if err := n.bindRunTimeline(&r, ex.Child.Task); err != nil {
		return ports.NodeEvidence{}, err
	}
	return n.Parent.Runtime.ReadMemberEvidence(ctx, ex, r)
}

func verifyParentCommand(cmd ports.ParentCommand, ex ports.ChildExecution, kind ports.CommandKind) error {
	f := ex.Control
	var nullDigest = contract.SHA256([]byte("null"))
	manifest := f.ManifestSHA
	if manifest == nil {
		manifest = &nullDigest
	}
	if cmd.Kind != kind || cmd.State != ports.CommandExecuting || cmd.ParentID != f.ParentID ||
		cmd.Target.ChildName != f.ChildName || cmd.Target.Generation != f.Generation || cmd.Target.ControlEpoch != f.ControlEpoch ||
		!record.Equal(cmd.Target.RunID, f.RunID) || !record.Equal(cmd.Target.ManifestSHA, manifest) {
		return contract.Error(ports.ErrStaleRequest, &ex.Child.Task.ID)
	}
	return nil
}

func (n *Node) ResolveChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, key ports.CommandID) (ports.IntegrationManifest, error) {
	return withChildLock(ctx, n, b, f, func() (ports.IntegrationManifest, error) {
		var out ports.IntegrationManifest
		cmd, err := n.Parent.Authority.ParentCommand(ctx, f.ParentID, key)
		if err != nil {
			return out, err
		}
		var args struct {
			Commit ports.GitOID `json:"commit"`
		}
		f.Effect = key
		err = n.withChild(ctx, f, true, false, false, func(c context.Context, _ ports.ParentSnapshot, ex ports.ChildExecution) error {
			if err := verifyParentCommand(cmd, ex, ports.CommandResolve); err != nil {
				return err
			}
			if json.Unmarshal(cmd.Arguments, &args) != nil {
				return contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
			}
			var e error
			out, e = n.Parent.Integration.ResolveIntegration(c, ex, args.Commit)
			return e
		})
		return out, err
	})
}

func (n *Node) AnswerChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, id ports.CommandID) (ports.ControlReceipt, error) {
	return n.memberControl(ctx, b, f, id, ports.CommandAnswer, false)
}

func (n *Node) RecoverChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, id ports.CommandID) (ports.ControlReceipt, error) {
	return n.memberControl(ctx, b, f, id, ports.CommandRecover, false)
}

// ReconcileMemberControl is a read/settlement path for an existing command.
// It never reissues the underlying member operation.
func (n *Node) ReconcileMemberControl(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, id ports.CommandID, kind ports.CommandKind) (ports.ControlReceipt, error) {
	return n.memberControl(ctx, b, f, id, kind, true)
}

func (n *Node) memberControl(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, id ports.CommandID, kind ports.CommandKind, reconcile bool) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	if kind != ports.CommandAnswer && kind != ports.CommandRecover {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	return withChildLock(ctx, n, b, f, func() (ports.ControlReceipt, error) {
		_, ex, err := n.childView(ctx, b, f, false, true)
		if err != nil {
			return out, err
		}
		cmd, err := n.Parent.Authority.ParentCommand(ctx, f.ParentID, id)
		if err != nil {
			return out, err
		}
		// A settled effect retains its original identity across STOP. Check
		// every binding except the advanced epoch against today's snapshot.
		target := ex
		if reconcile && cmd.Target.ControlEpoch < f.ControlEpoch {
			target.Control.ControlEpoch = cmd.Target.ControlEpoch
		}
		if err = verifyParentCommand(cmd, target, kind); err != nil {
			return out, err
		}
		nf := ports.NodeFence{Binding: b, TaskID: ex.Child.Task.ID, Epoch: f.Fence, Version: int64(f.ControlEpoch) + 1}
		cr := ports.CommandRecord{ID: cmd.ID, TaskID: nf.TaskID, Kind: kind, Version: int64(cmd.Target.ControlEpoch) + 1, Payload: cmd.Arguments}
		if cr.Version < nf.Version {
			cr.State = ports.CommandUnknown
		}
		cr.Digest, err = contract.ClusterCommandDigest(cr.TaskID, string(kind), cr.Version, cr.Payload)
		if err != nil {
			return out, err
		}
		var j *ports.JournalEntry
		var issue bool
		if !reconcile {
			f.Effect = id
		}
		err = n.withChild(ctx, f, false, reconcile, !reconcile, func(c context.Context, _ ports.ParentSnapshot, _ ports.ChildExecution) error {
			var e error
			j, e = n.Journal.ReadCommand(c, nf, cr)
			if e != nil || j != nil {
				return e
			}
			entry, e := n.Journal.ReserveCommand(c, ports.JournalEntry{Command: cr, Fence: nf, LocalTaskID: cr.TaskID, PreviousRunID: f.RunID})
			if e == nil {
				j = &entry
				issue = !reconcile
			}
			return e
		})
		if err != nil {
			return out, err
		}
		if !record.Equal(j.PreviousRunID, f.RunID) {
			return out, contract.Error(ports.ErrRequestUnresolved, &ex.Child.Task.ID)
		}
		if j.State == ports.EffectApplied {
			if json.Unmarshal(j.Receipt, &out) != nil {
				return out, contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
			}
			if out.Task.ID != ex.Child.Task.ID || !matchesMemberControlRun(out, f, kind, cmd.Arguments) {
				return out, contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
			}
			return out, nil
		}
		// A reconciliation also reserves an absent ID under the current fence.
		// Its negative receipt prevents a delayed first RPC from issuing later.
		if issue {
			err = n.withChild(ctx, f, false, false, false, func(c context.Context, _ ports.ParentSnapshot, current ports.ChildExecution) error {
				var e error
				out, e = n.Parent.Runtime.ApplyMemberControl(c, current, cmd)
				return e
			})
		} else {
			var receipt *ports.ControlReceipt
			receipt, err = n.Parent.Runtime.ReconcileMemberControl(ctx, ex, cmd)
			if err == nil {
				if receipt == nil {
					return out, contract.Error(ports.ErrRequestUnresolved, &ex.Child.Task.ID)
				}
				out = *receipt
			}
		}
		if err != nil {
			return out, err
		}
		if out.Task.ID != ex.Child.Task.ID || !matchesMemberControlRun(out, f, kind, cmd.Arguments) ||
			(out.State != ports.EffectApplied && out.State != ports.EffectRejected && out.State != ports.EffectNotIssued) {
			return out, contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
		}
		j.Receipt, err = canonicalStruct(out)
		if err == nil {
			err = n.Journal.FinishCommand(ctx, *j)
		}
		return out, err
	})
}
