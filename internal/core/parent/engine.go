// Package parent drives the authoritative task DAG. Effects follow a durable
// checkpoint, and observations of uncertain execution never authorize a launch.
package parent

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const maxLaunchAttempts = 3

type Engine struct {
	Authority      ports.ParentAuthority
	LocalLeases    ports.ParentLeaseAuthority
	Backend        ports.ChildBackend
	Integration    ports.ParentIntegration
	Resources      ParallelResourceSource
	Completion     func(context.Context, ports.ParentSnapshot) (string, error)
	RejectMaterial func([]byte) bool
	repair         *conflictRepair
	repairQueries  ports.TaskQueries
	repairAuth     ports.Authorizer
}

func (e *Engine) TickLocal(ctx context.Context, id ports.TaskID) error {
	if e.Authority == nil || e.LocalLeases == nil {
		return contract.Error(ports.ErrUnsupportedCapability, &id)
	}
	l, err := e.LocalLeases.AcquireParentLease(ctx, id, false)
	if err != nil {
		return err
	}
	defer l.Release()
	return e.tick(ctx, id, nil)
}

func (e *Engine) TickLeased(ctx context.Context, lease ports.TaskLease) error {
	return e.tick(ctx, lease.TaskID, &lease)
}

func (e *Engine) tick(ctx context.Context, id ports.TaskID, lease *ports.TaskLease) error {
	c, err := e.checkpoint(ctx, id, lease)
	if err != nil {
		return err
	}
	if c.snapshot.Stop {
		return e.stop(ctx, c)
	}
	switch c.snapshot.Status {
	case "completed", "stopped":
		return nil
	}

	for _, name := range c.order {
		if ready, err := e.recoverConflict(ctx, c, name, false); err != nil || !ready {
			return err
		}
	}
	verified := map[string]bool{}
	for _, name := range c.order {
		if err = ctx.Err(); err != nil {
			return err
		}
		switch c.child(name).State {
		case "invalidating", "resetting":
			err = e.cleanup(ctx, c, name)
		case "launching", "resuming", "running", "unknown", "passed", "awaiting_acceptance", "waiting_input", "blocked":
			verified[name], err = e.observeCurrent(ctx, c, name, c.dependenciesCurrent(name, verified))
		}
		if err != nil {
			return err
		}
	}
	if c.snapshot.Status == "notifying" && c.child(Final).State != "passed" {
		_ = c.state.Set("product", nil)
		_ = c.state.Set("notification", nil)
	}
	if c.snapshot.Status == "notifying" && c.child(Final).State == "passed" {
		for _, name := range c.order {
			if !verified[name] {
				return nil
			}
		}
	}
	if err = e.dispatchRound(ctx, c, verified); err != nil {
		// The authority rejected the checkpoint before dispatch. Discard
		// the tentative attempt and reload it on the next leased tick.
		if lease != nil && code(err) == ports.ErrRuntimeDraining {
			return nil
		}
		return err
	}
	return e.complete(ctx, c, verified)
}

func (e *Engine) checkpoint(ctx context.Context, id ports.TaskID, lease *ports.TaskLease) (*checkpoint, error) {
	p, err := e.Authority.Parent(ctx, id)
	if err != nil {
		return nil, err
	}
	return load(p, lease)
}

func (e *Engine) observe(ctx context.Context, c *checkpoint, name string) (bool, error) {
	return e.observeCurrent(ctx, c, name, true)
}

func (e *Engine) observeCurrent(ctx context.Context, c *checkpoint, name string, dependenciesCurrent bool) (bool, error) {
	if raw := c.nodes[name]["revalidation"]; len(raw) > 0 {
		var failure revalidation
		if json.Unmarshal(raw, &failure) != nil || failure.Failures < 1 {
			return false, contract.Error(ports.ErrStateCorrupt, &c.snapshot.Task.ID)
		}
		if failure.Next == nil || time.Now().Before(*failure.Next) {
			return false, nil
		}
	}
	ex, err := c.execution(name)
	if err != nil {
		return false, err
	}
	ch, n := ex.Child, c.nodes[name]
	if ch.Manifest == nil || ch.Manifest.Base == "" {
		if ch.Artifact != nil {
			return e.unconfirmed(ctx, c, name, "manifest", ports.ErrInvalidEvidence)
		}
		if occupies(ch.State) {
			c.set(name, "unknown", ports.ErrStateCorrupt)
			return false, c.save(ctx, e.Authority, false)
		}
		return false, nil
	}
	r, err := e.Backend.QueryChild(ctx, ex)
	if err != nil {
		if ch.Artifact != nil {
			return e.unconfirmed(ctx, c, name, "query", code(err))
		}
		if occupies(ch.State) {
			c.set(name, "unknown", code(err))
			return false, c.save(ctx, e.Authority, false)
		}
		return false, nil
	}
	if occupies(ch.State) && record.Get[bool](reportFields(r), "dispatch_not_issued") {
		resumeFrom := record.Get[ports.RunID](n, "resume_from")
		fresh := ch.RunID == nil && r.Run == nil && (r.State == "absent" || r.State == "prepared")
		retry := resumeFrom != "" && equalRun(ch.RunID, resumeFrom) && reportBinds(ex, r) &&
			r.Run.Binding.RunID == resumeFrom && r.Run.State == ports.RunSettled
		if fresh || retry {
			switch {
			case record.Get[int](n, "launch_attempts") >= maxLaunchAttempts:
				c.set(name, "blocked", ports.ErrLaunchFailed)
			case retry:
				c.set(name, "retry_pending", "")
			default:
				c.set(name, "reserved", "")
			}
			return false, c.save(ctx, e.Authority, false)
		}
	}
	if r.State == "absent" || r.State == "prepared" {
		if ch.Artifact != nil {
			return e.unconfirmed(ctx, c, name, "presence", ports.ErrInvalidEvidence)
		}
		// A launch checkpoint is itself ambiguous. Only an explicit durable
		// pre-effect witness may clear it. A bare absent/prepared report cannot.
		if occupies(ch.State) {
			c.set(name, "unknown", ports.ErrExecutionUnknown)
			return false, c.save(ctx, e.Authority, false)
		}
		return false, nil
	}
	if r.Run == nil || !reportBinds(ex, r) {
		if ch.Artifact != nil {
			return e.unconfirmed(ctx, c, name, "binding", ports.ErrBindingChanged)
		}
		if occupies(ch.State) {
			c.set(name, "unknown", ports.ErrExecutionUnknown)
			return false, c.save(ctx, e.Authority, false)
		}
		return false, nil
	}
	run := r.Run
	if ch.Artifact != nil {
		if prior := record.Get[*ports.Attempt](n, "pinned_attempt"); prior != nil && *prior != run.Binding.Attempt {
			return e.unconfirmed(ctx, c, name, "attempt", ports.ErrBindingChanged)
		}
	}
	delete(n, "dependency_hold")
	if prior := record.Get[ports.RunID](n, "resume_from"); prior == run.Binding.RunID && occupies(ch.State) {
		c.set(name, "unknown", ports.ErrExecutionUnknown)
		return false, c.save(ctx, e.Authority, false)
	}
	saveActionObservation(n, ch, r)
	saveWorkerActivity(n, ch, r)
	delete(n, "notice_check")
	if check := record.Get[ports.MemberNoticeCheck](reportFields(r), "notice_check"); noticeCheckBinds(check, ch, r) {
		_ = n.Set("notice_check", check)
	}
	_ = n.Set("run_id", run.Binding.RunID)
	delete(n, "notice_transport_recovery")
	if recovery := notice.TransportRecovery(run); recovery != nil {
		_ = n.Set("notice_transport_recovery", ports.MemberNoticeRecovery{
			Run: run.Binding.RunID, Generation: ch.Generation, Receipt: *recovery,
		})
	}
	archiveWorktreeResume(n)
	delete(n, "notice_evidence")
	if r.State == "blocked" {
		if facts := notice.RunFacts(run, run.Reason); facts.Reason != "" {
			_ = n.Set("notice_evidence", notice.Observation{
				Run: run.Binding.RunID, Generation: ch.Generation, Evidence: facts,
			})
		}
	}
	delete(n, "host_check_guidance")
	if g := r.HostCheck; g.BindsRun(&run.Binding.RunID) && g.Phase != "" {
		_ = n.Set("host_check_guidance", g.Summary())
	}
	_ = n.Set("run_outcome", run.Outcome)
	_ = n.Set("run_error", run.Reason)
	if name == Final && r.State == "blocked" {
		candidate := record.Get[ports.DependencyProduct](reportFields(r), "acceptance_candidate")
		if candidate.TaskID == ch.Task.ID && candidate.RunID == run.Binding.RunID && candidate.Generation == ch.Generation &&
			contract.ValidProduct(candidate.ProductID) {
			_ = n.Set("acceptance_candidate", dependencyDocument(candidate))
		}
	}
	if run.State != ports.RunSettled {
		if ch.Artifact != nil {
			return e.unconfirmed(ctx, c, name, "settlement", ports.ErrExecutionUnknown)
		}
		if r.State == "running" && run.State == ports.RunRunning {
			c.set(name, "running", "")
			if err = c.save(ctx, e.Authority, false); err != nil {
				return false, err
			}
			ex, err = c.execution(name)
			if err != nil {
				return false, err
			}
			if len(ex.Inputs) > 0 {
				if syncErr := e.Backend.SyncChildInputs(ctx, ex); syncErr != nil && !uncertain(syncErr) {
					return false, syncErr
				}
			}
			return false, nil
		}
		c.set(name, "unknown", ports.ErrExecutionUnknown)
		return false, c.save(ctx, e.Authority, false)
	}
	delete(n, "resume_from")
	delete(n, "retry_kind")
	delete(n, "checks_only")
	if r.State == "unknown" {
		reason := ports.ErrExecutionUnknown
		if run.Reason != nil && *run.Reason == "MUTATION_VIOLATION" {
			reason = *run.Reason
		}
		c.set(name, "unknown", reason)
		return false, c.save(ctx, e.Authority, false)
	}
	if r.State != "verified" || run.FinishedAt == nil {
		state := r.State
		switch state {
		case "blocked", "waiting_input", "stopped":
		default:
			state = "blocked"
		}
		reason := record.Get[ports.ErrorCode](reportFields(r), "error")
		if reason == "" && run.Reason != nil {
			reason = *run.Reason
		}
		if ch.Artifact != nil {
			diff := record.Get[snapshotDifference](reportFields(r), "snapshot_difference")
			if reason == ports.ErrProductChanged && diff.confirms(ex, r) {
				if err := n.Set("snapshot_difference", diff); err != nil {
					return false, err
				}
				return false, e.invalidate(ctx, c, name)
			}
			return e.unconfirmed(ctx, c, name, "verification", reason)
		}
		c.set(name, state, reason)
		if err := c.save(ctx, e.Authority, false); err != nil {
			return false, err
		}
		if reason == ports.ErrHostCheckHandoffPending {
			ex, err := c.execution(name)
			if err != nil {
				return false, err
			}
			return false, e.advanceChildHostCheck(ctx, c, ex)
		}
		return false, nil
	}
	if err = verifyProduct(ex, r); err != nil {
		if ch.Artifact != nil {
			return e.unconfirmed(ctx, c, name, "product_binding", code(err))
		}
		c.set(name, "blocked", code(err))
		return false, c.save(ctx, e.Authority, false)
	}
	// A settled consumer cannot publish or authorize its own consumers while
	// any ancestor is unverified, even if the worker finished successfully.
	if !dependenciesCurrent {
		_ = n.Set("dependency_hold", true)
		c.set(name, "blocked", "DEPENDENCIES_BLOCKED")
		return false, c.save(ctx, e.Authority, false)
	}
	p := r.Product
	_ = n.Set("input_revision", p.InputRevision)
	_ = n.Set("input_material_sha256", p.InputSHA256)
	_ = n.Set("observed_product_id", p.ID)
	// The source export is fenced to the current run recorded by the DAG.
	if ch.RunID == nil || *ch.RunID != run.Binding.RunID {
		c.set(name, "running", "")
		if err = c.save(ctx, e.Authority, false); err != nil {
			return false, err
		}
		ex, err = c.execution(name)
		if err != nil {
			return false, err
		}
		ch, n = ex.Child, c.nodes[name]
	}
	a, err := e.Backend.ExportChild(ctx, ex)
	if err != nil {
		if ch.Artifact != nil {
			return e.unconfirmed(ctx, c, name, "export", code(err))
		}

		state := "blocked"
		if uncertain(err) {
			state = "unknown"
		}
		c.set(name, state, code(err))
		return false, c.save(ctx, e.Authority, false)
	}
	inputTree := ex.Manifest.InputTree
	if name == Final && inputTree == nil {
		t := record.Get[ports.GitOID](reportFields(r), "legacy_input_tree")
		inputTree = &t
	}
	exportBound := artifactMatches(ch, a) && a.ProductID == p.ID && (p.Tree == nil || a.Tree == *p.Tree)
	if !exportBound || (name == Final && (inputTree == nil || a.Tree != *inputTree)) ||
		(ch.Artifact != nil && !sameArtifact(*ch.Artifact, a)) {
		if ch.Artifact != nil {
			if exportBound && artifactMatches(ch, *ch.Artifact) &&
				(a.ProductID != ch.Artifact.ProductID || (p.Tree != nil && a.Tree != ch.Artifact.Tree)) {
				if err := n.Set("changed_artifact", dependencyDocument(a)); err != nil {
					return false, err
				}
				return false, e.invalidate(ctx, c, name)
			}
			return e.unconfirmed(ctx, c, name, "export_binding", ports.ErrInvalidEvidence)
		}
		c.set(name, "blocked", ports.ErrInvalidEvidence)
		return false, c.save(ctx, e.Authority, false)
	}
	finishRevalidation(n)
	// Re-observation of an existing artifact preserves the original document
	// because older dependency pins contain an exact copy of that document.
	if ch.Artifact == nil {
		_ = n.Set("artifact", dependencyDocument(a))
		_ = n.Set("pinned_attempt", run.Binding.Attempt)
	}
	manual := manualCriteria(ex.Frozen)
	_ = n.Set("manual_criteria", manual)
	if len(manual) > 0 && !accepts(ch, a, ex.Manifest) {
		c.set(name, "awaiting_acceptance", "")
		return false, c.save(ctx, e.Authority, false)
	}
	c.set(name, "passed", "")
	return true, c.save(ctx, e.Authority, false)
}

func reportFields(r ports.ChildReport) record.Object {
	var fields record.Object
	_ = json.Unmarshal(r.Document, &fields)
	return fields
}

func equalRun(run *ports.RunID, expected ports.RunID) bool { return run != nil && *run == expected }

func reportBinds(ex ports.ChildExecution, r ports.ChildReport) bool {
	if r.Run == nil {
		return false
	}
	b := r.Run.Binding
	ch := ex.Child
	if b.RunID == "" || b.Task.ID != ch.Task.ID || b.Task.ParentID == nil || *b.Task.ParentID != ex.Parent ||
		b.Task.ChildName != ch.Task.ChildName || b.Task.Generation == nil || *b.Task.Generation != ch.Generation {
		return false
	}
	if ch.RunID == nil || *ch.RunID == b.RunID {
		return true
	}
	old := record.Get[ports.RunID](record.Get[record.Object](record.Object{"child": ch.Document}, "child"), "resume_from")
	return old == *ch.RunID && occupies(ch.State)
}

func verifyProduct(ex ports.ChildExecution, r ports.ChildReport) error {
	p := r.Product
	if p == nil || p.ID == "" || p.Run.RunID != r.Run.Binding.RunID || p.Run.Attempt != r.Run.Binding.Attempt ||
		p.Run.Task.ID != ex.Child.Task.ID || p.Run.Task.Generation == nil || *p.Run.Task.Generation != ex.Child.Generation ||
		p.Base != ex.Frozen.Base || r.Run.Stop {
		return contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
	}
	if len(ex.Inputs) == 0 && task.CoveredInput(p) == 0 {
		return nil
	}
	frozen, err := task.FreezeInputRecords(ex.Child.Task.ID, ex.Inputs)
	if err != nil {
		return err
	}
	if task.CoveredInput(p) != frozen.Revision || p.InputSHA256 == nil || *p.InputSHA256 != frozen.Digest {
		return contract.Error(ports.ErrInputPending, &ex.Child.Task.ID)
	}
	return nil
}

func sameArtifact(a, b ports.DependencyProduct) bool {
	return a.TaskID == b.TaskID && a.Generation == b.Generation && a.RunID == b.RunID && a.ProductID == b.ProductID &&
		a.Commit == b.Commit && a.Tree == b.Tree && ((a.Bundle == nil && b.Bundle == nil) ||
		(a.Bundle != nil && b.Bundle != nil && a.Bundle.ID == b.Bundle.ID))
}

func manualCriteria(spec ports.FrozenSpec) []string {
	out := []string{}
	for _, c := range spec.Contract.Acceptance {
		if c.Kind == ports.ManualCriterion {
			out = append(out, c.ID)
		}
	}
	return out
}

func accepts(ch ports.ChildSnapshot, a ports.DependencyProduct, m ports.IntegrationManifest) bool {
	return ch.Approval != nil && *ch.Approval == (ports.AcceptanceBinding{ProductID: a.ProductID, RunID: a.RunID, Generation: ch.Generation, InputSHA256: m.Digest})
}

func uncertain(err error) bool {
	switch code(err) {
	case ports.ErrInternal, ports.ErrNodeUnavailable, ports.ErrNodeTimeout, ports.ErrNodeProtocolError, ports.ErrNodeIdentityMismatch,
		ports.ErrClusterUnavailable, ports.ErrLeaseLost, ports.ErrRequestUnresolved, ports.ErrExecutionUnknown, ports.ErrBusy, ports.ErrStaleRequest,
		ports.ErrUnsupportedVersion:
		return true
	}
	return false
}

func (c *checkpoint) updateBlockers(name string, verified map[string]bool) bool {
	def := c.definitions[name]
	facts := make(map[string]task.DependencyFact, len(def.DependsOn))
	for _, dep := range def.DependsOn {
		facts[dep] = task.DependencyFact{Child: c.child(dep), ObservedCurrent: verified[dep], Stopped: c.snapshot.Stop}
	}
	gate, ready := task.DependencyGate(def, facts, c.snapshot.Stop)
	var blockers []string
	for i, fact := range gate {
		if fact.Reason != "" {
			blockers = append(blockers, def.DependsOn[i])
		}
	}
	_ = c.nodes[name].Set("blocked_by", blockers)
	return ready
}

func (e *Engine) dispatch(ctx context.Context, c *checkpoint, name string, verified map[string]bool) error {
	ch := c.child(name)
	state := ch.State
	if state == "integration_conflict" {
		return e.driveConflict(ctx, c, name, verified)
	}
	if state == "pending" || state == "retry_pending" {
		if !c.updateBlockers(name, verified) {
			return nil
		}
		active := 0
		for _, other := range c.order {
			if occupies(c.child(other).State) {
				active++
			}
		}
		if active >= c.snapshot.Definition.MaxParallel {
			return nil
		}
		if state == "pending" {
			manifest, err := c.plan(name)
			if err != nil {
				return err
			}
			if ch.Manifest == nil {
				_ = c.nodes[name].Set("manifest", manifest.Document)
			} else if !samePlan(*ch.Manifest, manifest) {
				_ = c.nodes[name].Set("stale_plan", true)
				c.set(name, "blocked", ports.ErrBindingChanged)
				return c.save(ctx, e.Authority, false)
			}
		}
		c.set(name, "reserved", "")
		if err := c.save(ctx, e.Authority, false); err != nil {
			if code(err) != ports.ErrNodeCapacity && code(err) != ports.ErrNodeUnavailable {
				return err
			}
			current, reload := e.checkpoint(ctx, c.snapshot.Task.ID, c.lease)
			if reload != nil {
				return reload
			}
			// A concurrent STOP or replacement invalidates the observations
			// behind this attempt. Never copy a rejection onto a newer run.
			if c.snapshot.Definition.AutoParallel && (current.snapshot.Stop || current.snapshot.Epoch != c.snapshot.Epoch ||
				!bytes.Equal(current.snapshot.Document, c.snapshot.Document)) {
				return contract.Error(ports.ErrStaleRequest, &c.snapshot.Task.ID)
			}
			*c = *current
			c.set(name, state, code(err))
			return c.save(ctx, e.Authority, false)
		}
		state = "reserved"
	}
	if state != "reserved" && state != "preparing" {
		return nil
	}
	ch = c.child(name)
	for _, dep := range c.definitions[name].DependsOn {
		up := c.child(dep)
		if !verified[dep] || up.State != "passed" {
			return nil
		}
		if !matchesDependencyPin(ch.Manifest, up) {
			_ = c.nodes[name].Set("stale_plan", true)
			c.set(name, "blocked", ports.ErrBindingChanged)
			return c.save(ctx, e.Authority, false)
		}
	}
	ex, err := c.execution(name)
	if err != nil {
		return err
	}
	kind := ports.RunInitial
	if record.Get[ports.RunID](c.nodes[name], "resume_from") != "" {
		kind = ports.RunResume
		if record.Get[ports.RunKind](c.nodes[name], "retry_kind") == ports.RunRecheck {
			kind = ports.RunRecheck
		}
	}
	if ex.Manifest.Base == "" && kind == ports.RunInitial {
		c.set(name, "preparing", "")
		if err = c.save(ctx, e.Authority, false); err != nil {
			return err
		}
		ex, err = c.execution(name)
		if err != nil {
			return err
		}
		m, integrateErr := e.Integration.Integrate(ctx, ex)
		if integrateErr != nil {
			state = "blocked"
			if uncertain(integrateErr) || code(integrateErr) == ports.ErrRuntimeDraining {
				state = "preparing"
			}
			if code(integrateErr) == ports.ErrDecisionConflict && len(m.Document) > 0 {
				state = "integration_conflict"
				_ = c.nodes[name].Set("manifest", m.Document)
			}
			c.set(name, state, code(integrateErr))
			return c.save(ctx, e.Authority, false)
		}
		if !samePlan(ex.Manifest, m) || m.Base == "" || m.InputTree == nil {
			return contract.Error(ports.ErrInvalidEvidence, &ch.Task.ID)
		}
		_ = c.nodes[name].Set("manifest", m.Document)
		if err = c.save(ctx, e.Authority, false); err != nil {
			return err
		}
		ex, err = c.execution(name)
		if err != nil {
			return err
		}
	}
	err = e.Backend.SyncChildInputs(ctx, ex)
	if err != nil && c.nodes[name]["worktree_resume"] != nil && code(err) == ports.ErrProductChanged {
		// No launch occurred. Require a fresh explicit request for the new contents.
		archiveWorktreeResume(c.nodes[name])
		delete(c.nodes[name], "resume_from")
		c.set(name, "invalidated", ports.ErrProductChanged)
		return c.save(ctx, e.Authority, false)
	}
	if err != nil && (uncertain(err) || code(err) == ports.ErrRuntimeDraining) {
		c.set(name, "preparing", code(err))
		return c.save(ctx, e.Authority, false)
	}
	if err != nil {
		c.set(name, "blocked", code(err))
		return c.save(ctx, e.Authority, false)
	}
	c.set(name, "launching", "")
	if kind != ports.RunInitial {
		c.set(name, "resuming", "")
	}
	// STOP advances the control epoch. Keep the command identity of the
	// attempt that may already be reserved on its execution node.
	if ex.Control.Owner != "" {
		_ = c.nodes[name].Set("launch_version", int64(ex.Control.ControlEpoch)+1)
	}
	_ = c.nodes[name].Set("launch_attempts", record.Get[int](c.nodes[name], "launch_attempts")+1)
	if err = c.save(ctx, e.Authority, false); err != nil {
		return err
	}
	ex, err = c.execution(name)
	if err != nil {
		return err
	}
	run, err := e.Backend.LaunchChild(ctx, ex, kind)
	if err != nil || run == "" {
		reason := ports.ErrExecutionUnknown
		if err != nil {
			reason = code(err)
		}
		c.set(name, "unknown", reason)
	} else {
		_ = c.nodes[name].Set("run_id", run)
		archiveWorktreeResume(c.nodes[name])
		c.set(name, "running", "")
	}
	return c.save(ctx, e.Authority, false)
}

func archiveWorktreeResume(node record.Object) {
	if pin := node["worktree_resume"]; pin != nil {
		node["last_worktree_resume"] = pin
		delete(node, "worktree_resume")
	}
}

func samePlan(a, b ports.IntegrationManifest) bool {
	var x, y record.Object
	if json.Unmarshal(a.Document, &x) != nil || json.Unmarshal(b.Document, &y) != nil {
		return false
	}
	for _, key := range []string{"initial_base", "parent_spec_sha256", "dependencies", "graph_revision"} {
		if key == "graph_revision" && len(x[key]) == 0 && len(y[key]) == 0 {
			continue
		}
		left, lerr := contract.CanonicalJSON(x[key])
		right, rerr := contract.CanonicalJSON(y[key])
		if lerr != nil || rerr != nil || string(left) != string(right) {
			return false
		}
	}
	return true
}

func (e *Engine) complete(ctx context.Context, c *checkpoint, verified map[string]bool) error {
	allPassed, allVerified, active, ready, human := true, true, false, false, false
	var pending, cleanup bool
	var unknown, handoffPending bool
	var failure ports.ErrorCode
	for _, name := range c.order {
		node := c.nodes[name]
		state := record.Get[string](node, "state")
		allPassed = allPassed && state == "passed"
		handoffPending = handoffPending || state == "blocked" && record.Get[ports.ErrorCode](node, "error") == ports.ErrHostCheckHandoffPending
		allVerified = allVerified && verified[name]
		// An uncertain dispatch still reserves capacity and must be polled.
		// It cannot establish that the workflow is running.
		unknown = unknown || state == "unknown"
		active = active || state == "running"
		waitingRead := record.Get[revalidation](node, "revalidation").Next != nil
		pending = pending || waitingRead || (state != "running" && state != "unknown" && occupies(state))
		cleanup = cleanup || (state == "invalidating" || state == "resetting") && record.Get[ports.ErrorCode](node, "error") != ""
		human = human || state == "waiting_input" || state == "awaiting_acceptance"
		ready = ready || (state == "retry_pending" || state == "pending") && len(record.Get[[]string](node, "blocked_by")) == 0
		if failure == "" {
			failure = record.Get[ports.ErrorCode](node, "error")
		}
	}
	if allPassed {
		if !allVerified {
			c.status("reconciling", ports.ErrExecutionUnknown)
			return c.save(ctx, e.Authority, false)
		}
		_ = c.state.Set("product", c.nodes[Final]["artifact"])
		if e.Completion != nil && record.Get[string](c.state, "notification") == "" {
			c.status("notifying", nil)
			if err := c.save(ctx, e.Authority, false); err != nil {
				return err
			}
			notice, err := e.Completion(ctx, c.snapshot)
			if err != nil {
				return err
			}
			if notice == "" {
				return contract.Error(ports.ErrInvalidEvidence, &c.snapshot.Task.ID)
			}
			_ = c.state.Set("notification", notice)
		}
		c.status("completed", nil)
	} else if active {
		c.status("running", nil)
	} else if cleanup {
		c.status("reconciling", ports.ErrCleanupBlocked)
	} else if unknown {
		c.status("reconciling", ports.ErrExecutionUnknown)
	} else if ready {
		c.status("queued", nil)
	} else if pending {
		c.status("reconciling", failure)
	} else if handoffPending {
		c.status("reconciling", ports.ErrHostCheckHandoffPending)
	} else if human {
		c.status("waiting_input", "HUMAN_REQUIRED")
	} else {
		if failure == "" {
			failure = "DEPENDENCIES_BLOCKED"
		}
		c.status("blocked", failure)
	}
	return c.save(ctx, e.Authority, false)
}
