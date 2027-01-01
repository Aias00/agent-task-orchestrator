package parent

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (e *Engine) invalidate(ctx context.Context, c *checkpoint, name string) error {
	for _, n := range c.descendants(name) {
		state := "invalidating"
		if !occupies(c.child(n).State) {
			state = "invalidated"
		}
		finishRevalidation(c.nodes[n])
		delete(c.nodes[n], "dependency_hold")
		_ = c.nodes[n].Set("invalidated_by", name)
		c.set(n, state, ports.ErrProductChanged)
		_ = c.nodes[n].Set("acceptance", nil)
	}
	c.status("reconciling", ports.ErrProductChanged)
	_ = c.state.Set("product", nil)
	_ = c.state.Set("notification", nil)
	return c.save(ctx, e.Authority, false)
}

func (c *checkpoint) descendants(name string) []string {
	marked := map[string]bool{name: true}
	var result []string
	for _, n := range c.order {
		for _, dep := range c.definitions[n].DependsOn {
			if marked[dep] {
				marked[n] = true
			}
		}
		if marked[n] {
			result = append(result, n)
		}
	}
	return result
}

func (e *Engine) cleanup(ctx context.Context, c *checkpoint, name string) error {
	ex, err := c.execution(name)
	if err != nil {
		return err
	}
	node := c.nodes[name]
	if ex.Child.State == "invalidating" && record.Get[ports.ErrorCode](node, "error") == ports.ErrCleanupBlocked &&
		e.waitingForStopRecovery(ctx, ex, ports.ErrCleanupBlocked) {
		if record.Get[bool](node, "stop_recovery_pending") {
			return nil
		}
		_ = node.Set("stop_recovery_pending", true)
		return c.save(ctx, e.Authority, false)
	}
	delete(node, "stop_recovery_pending")
	if err = e.Backend.StopChild(ctx, ex); err != nil {
		c.set(name, ex.Child.State, code(err))
		return c.save(ctx, e.Authority, false)
	}
	if ex.Child.State == "resetting" {
		c.set(name, "pending", "")
	} else {
		c.set(name, "invalidated", ports.ErrProductChanged)
	}
	return c.save(ctx, e.Authority, false)
}

func (e *Engine) RequestStop(ctx context.Context, id ports.TaskID) error {
	current, err := e.Authority.Parent(ctx, id)
	if err != nil {
		return err
	}
	if current.Stop {
		return nil
	}
	if current.Status == "completed" || current.Status == "notifying" {
		return contract.Error(ports.ErrNotResumable, &id)
	}
	return e.Authority.RequestParentStop(ctx, id, current.Epoch)
}

func (e *Engine) stop(ctx context.Context, c *checkpoint) error {
	unsettled := false
	for _, name := range c.order {
		cleaned, err := e.recoverConflict(ctx, c, name, true)
		if err != nil {
			return err
		}
		unsettled = unsettled || !cleaned
		ex, err := c.execution(name)
		if err != nil {
			return err
		}
		if !occupies(ex.Child.State) {
			continue
		}
		if ex.Child.State == "resetting" || ex.Child.State == "invalidating" {
			if err = e.cleanup(ctx, c, name); err != nil {
				return err
			}
			unsettled = unsettled || occupies(c.child(name).State)
			continue
		}
		if ex.Child.State == "unknown" && e.waitingForStopRecovery(ctx, ex, record.Get[ports.ErrorCode](c.nodes[name], "error")) {
			unsettled = true
			continue
		}
		if err = e.Backend.StopChild(ctx, ex); err != nil {
			c.set(name, "unknown", code(err))
			unsettled = true
			if err = c.save(ctx, e.Authority, false); err != nil {
				return err
			}
			continue
		}
		r, err := e.Backend.QueryChild(ctx, ex)
		switch {
		case err != nil || (r.State != "absent" && r.State != "prepared" && (!reportBinds(ex, r) || r.Run.State != ports.RunSettled || r.State == "unknown")):
			c.set(name, "unknown", ports.ErrCleanupBlocked)
			unsettled = true
		case r.State == "absent" || r.State == "prepared":
			if ex.Child.RunID != nil {
				c.set(name, "unknown", ports.ErrCleanupBlocked)
				unsettled = true
			} else {
				c.set(name, "pending", "")
			}
		default:
			_ = c.nodes[name].Set("run_id", r.Run.Binding.RunID)
			c.set(name, "stopped", ports.ErrStopped)
		}
		if err = c.save(ctx, e.Authority, false); err != nil {
			return err
		}
	}
	descendantsSettled, err := e.stopDescendants(ctx, c)
	if err != nil {
		return err
	}
	unsettled = unsettled || !descendantsSettled
	if unsettled {
		c.status("stopping", ports.ErrStopped)
	} else {
		for _, ch := range c.snapshot.Children {
			if d := LatestMemberHead(c.snapshot, ch.Task.ChildName); d != nil && d.Head.Location.Key.Generation == ch.Generation && ch.RunID == nil && ch.State == "pending" {
				if err := c.state.Set("successor_suspended", true); err != nil {
					return err
				}
			}
		}
		c.status("stopped", ports.ErrStopped)
	}
	return c.save(ctx, e.Authority, false)
}

const stopRecoveryPendingField = "stop_recovery_pending"

func (e *Engine) waitingForStopRecovery(ctx context.Context, ex ports.ChildExecution, lastError ports.ErrorCode) bool {
	// A rejected or undelivered STOP must be retried before polling the child.
	switch lastError {
	case ports.ErrNodeUnavailable, ports.ErrNodeTimeout, ports.ErrNodeAuthRequired, ports.ErrForbidden:
		return false
	}
	if backend, ok := e.Backend.(interface {
		waitingForStopRecovery(context.Context, ports.ChildExecution) bool
	}); ok {
		return backend.waitingForStopRecovery(ctx, ex)
	}
	r, err := e.Backend.QueryChild(ctx, ex)
	if err != nil || r.State != "unknown" || !reportBinds(ex, r) || !stopRecoveryRun(r.Run) {
		return false
	}
	// The task blocker can outlive the dispatch barrier on the execution node.
	fields := reportFields(r)
	return record.Get[ports.ErrorCode](fields, "error") == ports.ErrExecutionUnknown &&
		record.Get[bool](fields, stopRecoveryPendingField)
}

func stopRecoveryRun(run *ports.RunRecord) bool {
	return run != nil && run.Stop && run.State == ports.RunSettled && run.Child == nil
}

type descendantStopBackend interface {
	StopDescendants(context.Context, ports.ChildExecution) (*ports.DescendantCleanup, error)
}

func (e *Engine) stopDescendants(ctx context.Context, c *checkpoint) (bool, error) {
	backend, ok := e.Backend.(descendantStopBackend)
	if !ok {
		return true, nil
	}
	settled := true
	for _, name := range c.order {
		member := c.child(name)
		if member.RunID == nil {
			continue
		}
		node := c.nodes[name]
		prior := record.Get[*ports.DescendantCleanup](node, "descendant_cleanup")
		if prior != nil && prior.Run == *member.RunID && prior.Generation == member.Generation && prior.IsSettled() {
			continue
		}
		ex, err := c.execution(name)
		if err != nil {
			return false, err
		}
		result, err := backend.StopDescendants(ctx, ex)
		if err != nil {
			result = &ports.DescendantCleanup{Run: *member.RunID, Generation: member.Generation, Coverage: "unavailable"}
		}
		if result != nil {
			if err = node.Set("descendant_cleanup", result); err != nil {
				return false, err
			}
			settled = settled && result.IsSettled()
		}
	}
	return settled, nil
}

type Control struct {
	ReuseWorktree  ports.RunID
	ChecksOnly     bool
	Fence          ports.ParentFence
	Command        ports.CommandID // Durable cluster command; blank for local controls.
	Kind           ports.CommandKind
	Actor          ports.PrincipalID
	Origin         ports.Origin
	OccurrenceID   string
	Acceptance     *ports.AcceptanceBinding
	Note           []byte
	Resolution     ports.GitOID
	ExpectedResume *ports.ResumeBinding
	Automatic      bool
	LocalRequest   *ports.RequestIntent
}

const localControlReceipts = "local_control_receipts"

func controlReceiptKey(i ports.RequestIntent) string {
	return string(contract.SHA256([]byte(string(i.Operation) + "\x00" + string(i.Caller.Principal) + "\x00" + string(i.Key))))
}

type localControlReceipt struct {
	Digest ports.SHA256
	Run    *ports.RunID
}

func FindLocalControl(p ports.ParentSnapshot, i ports.RequestIntent) (*ports.RunID, bool, error) {
	state := record.Get[record.Object](record.Object{"state": p.Document}, "state")
	return findLocalControl(state, i)
}

func findLocalControl(state record.Object, i ports.RequestIntent) (*ports.RunID, bool, error) {
	receipts := record.Get[map[string]localControlReceipt](state, localControlReceipts)
	prior, ok := receipts[controlReceiptKey(i)]
	if ok && prior.Digest != i.Digest {
		return nil, false, contract.Error(ports.ErrRequestConflict, i.TaskID)
	}
	return prior.Run, ok, nil
}

// ResumeMatches retains the engine entry point for callers that validate
// the frozen request before handing it to the parent authority.
func ResumeMatches(expected ports.ResumeBinding, snapshot ports.ParentSnapshot, member *ports.ChildSnapshot) bool {
	return expected.Matches(snapshot, member)
}

func (e *Engine) ControlLocal(ctx context.Context, id ports.TaskID, ctl Control) error {
	if ctl.Kind == ports.CommandStop {
		return e.RequestStop(ctx, id)
	}
	apply, release, err := e.PrepareControlLocal(ctx, id, ctl)
	if err != nil {
		return err
	}
	defer release()
	return apply(ctx)
}

// PrepareControlLocal holds the parent lease through the application journal
// reservation. The apply callback still fences against concurrent STOP.
func (e *Engine) PrepareControlLocal(ctx context.Context, id ports.TaskID, ctl Control) (func(context.Context) error, func(), error) {
	l, err := e.LocalLeases.AcquireParentLease(ctx, id, true)
	if err != nil {
		return nil, nil, err
	}
	c, err := e.checkpoint(ctx, id, nil)
	if err == nil {
		err = e.prepareControl(ctx, c, ctl)
	}
	if err != nil {
		l.Release()
		return nil, nil, err
	}
	return func(ctx context.Context) error {
		return c.save(ctx, e.Authority, ctl.Kind == ports.CommandResume)
	}, func() { _ = l.Release() }, nil
}

func (e *Engine) ControlLeased(ctx context.Context, lease ports.TaskLease, ctl Control) error {
	c, err := e.checkpoint(ctx, lease.TaskID, &lease)
	if err != nil {
		return err
	}
	if ctl.Command != "" && record.Get[ports.CommandID](c.state, "last_dag_control") == ctl.Command {
		return nil
	}
	c.command = ctl.Command
	if err := e.prepareControl(ctx, c, ctl); err != nil {
		return err
	}
	return c.save(ctx, e.Authority, ctl.Kind == ports.CommandResume)
}

func (e *Engine) prepareControl(ctx context.Context, c *checkpoint, ctl Control) error {
	if ctl.Command != "" && ctl.Fence.ControlEpoch != c.snapshot.Epoch {
		return contract.Error(ports.ErrStaleRequest, &c.snapshot.Task.ID)
	}
	name := ctl.Fence.ChildName
	ch := c.child(name)
	if i := ctl.LocalRequest; i != nil {
		if _, found, err := findLocalControl(c.state, *i); found || err != nil {
			return err
		}
	}
	if name != "" {
		if ch.Task.ID == "" {
			return contract.Error(ports.ErrNotFound, nil)
		}
		manifestDigest := contract.SHA256([]byte("null"))
		if ch.Manifest != nil {
			manifestDigest = ch.Manifest.Digest
		}
		if ctl.Command != "" && (ctl.Fence.Generation != ch.Generation ||
			ctl.Kind != ports.CommandAccept && !ports.Equal(ctl.Fence.RunID, ch.RunID) ||
			ctl.Fence.ManifestSHA != nil && manifestDigest != *ctl.Fence.ManifestSHA) {
			return contract.Error(ports.ErrStaleRequest, &c.snapshot.Task.ID)
		}
	}
	switch ctl.Kind {
	case ports.CommandRecheck:
		if name != Final {
			return contract.Error(ports.ErrParentTaskControl, &c.snapshot.Task.ID)
		}
		if err := e.recheckFinal(ctx, c, ctl.ChecksOnly); err != nil {
			return err
		}
	case ports.CommandResume:
		if record.Get[bool](c.state, "successor_suspended") && (name != "" || ctl.ReuseWorktree != "") {
			return contract.Error(ports.ErrStopped, &c.snapshot.Task.ID)
		}
		if ctl.ReuseWorktree != "" {
			if err := e.resumeWorktree(ctx, c, ctl); err != nil {
				return err
			}
			break
		}
		if expected := ctl.ExpectedResume; expected != nil {
			var member *ports.ChildSnapshot
			if name != "" {
				member = &ch
			}
			if !ResumeMatches(*expected, c.snapshot, member) {
				return contract.Error(ports.ErrStaleRequest, &c.snapshot.Task.ID)
			}
		}
		if ctl.Automatic {
			for _, step := range c.order {
				if (name == "" || step == name) && c.nodes[step]["revalidation"] != nil {
					return contract.Error(ports.ErrNotResumable, &c.snapshot.Task.ID)
				}
			}
			if c.snapshot.Stop {
				return contract.Error(ports.ErrStopped, &c.snapshot.Task.ID)
			}
			if c.snapshot.Status != "blocked" {
				return contract.Error(ports.ErrNotResumable, &c.snapshot.Task.ID)
			}
			for _, step := range c.order {
				switch c.child(step).State {
				case "unknown", "waiting_input", "awaiting_acceptance", "stopped":
					return contract.Error(ports.ErrNotResumable, &c.snapshot.Task.ID)
				}
			}
		}
		if err := e.resume(ctx, c, name); err != nil {
			return err
		}
	case ports.CommandAccept:
		if err := e.accept(ctx, c, name, ctl); err != nil {
			return err
		}
	case ports.CommandResolve:
		if c.snapshot.Stop {
			return contract.Error(ports.ErrStopped, &c.snapshot.Task.ID)
		}
		if record.CurrentConflictRepair(c.snapshot.Task.ID, ch, c.nodes[name]).State == "running" {
			return contract.Error(ports.ErrBusy, &ch.Task.ID)
		}
		if err := e.resolveConflict(ctx, c, name, ctl.Resolution); err != nil {
			return err
		}
	default:
		return contract.Error(ports.ErrTaskControlUnsupported, &c.snapshot.Task.ID)
	}
	if ctl.Command != "" {
		_ = c.state.Set("last_dag_control", ctl.Command)
	}
	if i := ctl.LocalRequest; i != nil {
		receipts := record.Get[map[string]localControlReceipt](c.state, localControlReceipts)
		if receipts == nil {
			receipts = make(map[string]localControlReceipt)
		}
		receipts[controlReceiptKey(*i)] = localControlReceipt{Digest: i.Digest, Run: ch.RunID}
		if err := c.state.Set(localControlReceipts, receipts); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) resume(ctx context.Context, c *checkpoint, name string) error {
	suspended := record.Get[bool](c.state, "successor_suspended")
	if suspended && (name != "" || !c.snapshot.Stop) {
		return contract.Error(ports.ErrStopped, &c.snapshot.Task.ID)
	}
	if c.hasCurrentCleanup() {
		return contract.Error(ports.ErrCleanupBlocked, &c.snapshot.Task.ID)
	}
	if name == "" && (c.snapshot.Status == "completed" || c.snapshot.Status == "notifying") {
		return contract.Error(ports.ErrNotResumable, &c.snapshot.Task.ID)
	}
	if _, ok := e.Backend.(descendantStopBackend); ok && c.snapshot.Stop && c.snapshot.Status != "stopped" {
		return contract.Error(ports.ErrCleanupBlocked, &c.snapshot.Task.ID)
	}
	for _, n := range c.order {
		ch := c.child(n)
		if c.lease == nil && (ch.State == "invalidating" || ch.State == "resetting") {
			return contract.Error(ports.ErrNotResumable, &ch.Task.ID)
		}
		if occupies(ch.State) && (ch.State == "unknown" || ch.State == "invalidating" || ch.State == "resetting" || c.snapshot.Stop) {
			return contract.Error(ports.ErrRequestUnresolved, &ch.Task.ID)
		}
	}
	if name != "" {
		switch c.child(name).State {
		case "passed", "awaiting_acceptance", "invalidated":
			return c.rebuild(name)
		}
	}
	if c.snapshot.Status == "notifying" {
		return contract.Error(ports.ErrBusy, &c.snapshot.Task.ID)
	}
	found := suspended
	delete(c.state, "successor_suspended")
	var pending *ports.TaskID
	var pendingGuidance *ports.HostCheckGuidance
	for _, n := range c.order {
		if name != "" && name != n {
			continue
		}
		ch := c.child(n)
		switch ch.State {
		case "blocked", "waiting_input", "stopped":
		default:
			continue
		}
		if record.Get[bool](c.nodes[n], "dependency_hold") {
			continue
		}
		if ch.Artifact != nil && c.nodes[n]["revalidation"] != nil {
			// Explicit resume authorizes another observation of the same pin only.
			finishRevalidation(c.nodes[n])
			found = true
			continue
		}
		if record.Get[ports.ErrorCode](c.nodes[n], "error") == ports.ErrHostCheckHandoffPending && !c.snapshot.Stop {
			pending = &ch.Task.ID
			pendingGuidance = record.Get[*ports.HostCheckGuidance](c.nodes[n], "host_check_guidance")
			if !pendingGuidance.BindsRun(ch.RunID) {
				pendingGuidance = nil
			}
			continue
		}
		if ch.RunID == nil {
			if record.Get[bool](c.nodes[n], "stale_plan") {
				// No launch has occurred. Re-plan just this consumer from current pins.
				if record.Get[int](c.nodes[n], "launch_attempts") != 0 {
					return contract.Error(ports.ErrRequestUnresolved, &ch.Task.ID)
				}
				delete(c.nodes[n], "manifest")
				delete(c.nodes[n], "stale_plan")
			}
			c.set(n, "pending", "")
		} else {
			ex, err := c.execution(n)
			if err != nil {
				return err
			}
			r, err := e.Backend.QueryChild(ctx, ex)
			if err != nil {
				return err
			}
			if !reportBinds(ex, r) || r.Run.State != ports.RunSettled || r.State == "unknown" {
				return contract.Error(ports.ErrRequestUnresolved, &ch.Task.ID)
			}
			if r.State == "waiting_input" && record.Get[bool](reportFields(r), "open_questions") {
				return contract.Error(ports.ErrNotResumable, &ch.Task.ID)
			}
			if r.State == "verified" {
				if err = c.rebuild(n); err != nil {
					return err
				}
			} else {
				if n == Final {
					archiveFinalRun(c.nodes[n])
				}
				_ = c.nodes[n].Set("resume_from", ch.RunID)
				delete(c.nodes[n], "launch_attempts")
				c.set(n, "retry_pending", "")
			}
		}
		found = true
	}
	if !found {
		if pending != nil {
			next := "Inspect the authorized host check and its receipt in task status."
			if pendingGuidance != nil && pendingGuidance.Phase != "" {
				next = pendingGuidance.Description()
			}
			return contract.ErrorDetail(ports.ErrHostCheckHandoffPending, pending, next)
		}
		return contract.Error(ports.ErrNotResumable, &c.snapshot.Task.ID)
	}
	c.status("queued", nil)
	return nil
}

func (e *Engine) resolveConflict(ctx context.Context, c *checkpoint, name string, commit ports.GitOID) error {
	ch := c.child(name)
	if ch.State != "integration_conflict" || ch.Manifest == nil {
		return contract.Error(ports.ErrNotResumable, &c.snapshot.Task.ID)
	}
	ex, err := c.execution(name)
	if err != nil {
		return err
	}
	m, err := e.Integration.ResolveIntegration(ctx, ex, commit)
	if err != nil {
		return err
	}
	if !samePlan(ex.Manifest, m) || m.Resolution == nil || *m.Resolution != commit {
		return contract.Error(ports.ErrInvalidEvidence, &ch.Task.ID)
	}
	_ = c.nodes[name].Set("manifest", m.Document)
	c.set(name, "pending", "")
	c.status("queued", nil)
	return nil
}

func (c *checkpoint) rebuild(name string) error {
	names := c.descendants(name)
	for _, n := range names {
		ch := c.child(n)
		if ch.Generation >= maxGeneration || ch.State == "unknown" || ch.State == "resetting" {
			return contract.Error(ports.ErrNotResumable, &ch.Task.ID)
		}
	}
	for _, n := range names {
		ch := c.child(n)
		node := c.nodes[n]
		previous := record.Object{}
		deletedKeys := map[string]bool{
			"worktree_resume": true, "last_worktree_resume": true, "revalidation": true,
			"dependency_hold": true, "invalidated_by": true, "stop_recovery_pending": true,
			"changed_artifact": true, "snapshot_difference": true, "last_revalidation": true,
			"pinned_attempt": true, "retained_rechecks": true,
		}
		for _, key := range []string{"generation", "run_id", "manifest", "artifact", "acceptance", "state", "error", "input_revision", "input_material_sha256", "observed_product_id", "acceptance_candidate", "run_outcome", "run_error", "conflict_repairs", "descendant_cleanup", "snapshot_difference", "changed_artifact", "worktree_resume", "last_worktree_resume", "invalidated_by", "revalidation", "last_revalidation", "pinned_attempt", "retained_rechecks"} {
			previous[key] = node[key]
			if key != "generation" && !deletedKeys[key] {
				_ = node.Set(key, nil)
			}
		}
		if node["graph_revision"] != nil {
			previous["graph_revision"] = node["graph_revision"]
		}
		_ = node.Set("history", append(record.Get[[]record.Object](node, "history"), previous))
		_ = node.Set("generation", ch.Generation+1)
		_ = node.Set("replace", true)
		delete(node, "resume_from")
		delete(node, "retry_kind")
		delete(node, "checks_only")
		delete(node, "launch_attempts")
		delete(node, "blocked_by")
		delete(node, "stale_plan")
		for key := range deletedKeys {
			delete(node, key)
		}
		c.set(n, "resetting", "")
	}
	_ = c.state.Set("product", nil)
	_ = c.state.Set("notification", nil)
	c.status("queued", "REBUILDING_DEPENDENTS")
	return nil
}

// CheckAcceptanceBinding verifies the observed product and manual input
// before a command is journaled and again inside the DAG transition.
func CheckAcceptanceBinding(p ports.ParentSnapshot, ch *ports.ChildSnapshot, binding *ports.AcceptanceBinding, note []byte, occurrenceID string) error {
	if p.Stop {
		return contract.Error(ports.ErrStopped, &p.Task.ID)
	}
	if ch == nil {
		return contract.Error(ports.ErrInvalidEvidence, &p.Task.ID)
	}
	want := task.MemberAcceptance(*ch)
	if want == nil || (ch.State != "passed" && ch.State != "awaiting_acceptance") {
		if occurrenceID != "" {
			return contract.Error(ports.ErrProductChanged, &ch.Task.ID)
		}
		return contract.Error(ports.ErrInvalidEvidence, &p.Task.ID)
	}
	if binding == nil || !contract.ValidAcceptanceNote(note) {
		return contract.Error(ports.ErrInvalidEvidence, &p.Task.ID)
	}
	if *want != *binding {
		return contract.Error(ports.ErrProductChanged, &ch.Task.ID)
	}
	return nil
}

func (e *Engine) accept(ctx context.Context, c *checkpoint, name string, ctl Control) error {
	ch := c.child(name)
	digest := contract.SHA256(ctl.Note)
	var occurrenceID string
	if ctl.Acceptance != nil {
		occurrenceID = task.MemberDecision(ch.Task.ID, *ctl.Acceptance).ID
	}
	if ctl.OccurrenceID != "" && ctl.OccurrenceID != occurrenceID {
		return contract.Error(ports.ErrProductChanged, &ch.Task.ID)
	}
	bindingErr := CheckAcceptanceBinding(c.snapshot, &ch, ctl.Acceptance, ctl.Note, ctl.OccurrenceID)
	// An occurrence ID can address a historical decision after its product is superseded.
	if ctl.OccurrenceID != "" || bindingErr == nil {
		if found, err := replayMemberAcceptance(ch, occurrenceID, digest); err != nil || found {
			return err
		}
	}
	if bindingErr != nil {
		return bindingErr
	}
	if ctl.Actor == "" {
		return contract.Error(ports.ErrInvalidEvidence, &c.snapshot.Task.ID)
	}
	want := *ctl.Acceptance
	ex, err := c.execution(name)
	if err != nil {
		return err
	}
	if len(manualCriteria(ex.Frozen)) == 0 {
		return contract.Error(ports.ErrTaskControlUnsupported, &ch.Task.ID)
	}
	r, err := e.Backend.QueryChild(ctx, ex)
	if err != nil {
		return err
	}
	if r.State != "verified" || !reportBinds(ex, r) || r.Run.State != ports.RunSettled || verifyProduct(ex, r) != nil || r.Product.ID != want.ProductID {
		return contract.Error(ports.ErrProductChanged, &ch.Task.ID)
	}
	a, err := e.Backend.ExportChild(ctx, ex)
	if err != nil {
		return err
	}
	if !sameArtifact(a, *ch.Artifact) {
		return contract.Error(ports.ErrProductChanged, &ch.Task.ID)
	}
	n := c.nodes[name]
	if ch.Approval != nil {
		prior := record.Get[record.Object](n, "acceptance")
		if *ch.Approval != want || record.Get[ports.SHA256](prior, "evidence_sha256") != digest {
			return contract.Error(ports.ErrDecisionConflict, &ch.Task.ID)
		}
		return nil
	}
	now := record.Now()
	if err := rememberMemberAcceptance(n, ch.Task.ID, want, ports.Caller{Principal: ctl.Actor, Origin: ctl.Origin}, now, digest); err != nil {
		return err
	}
	_ = n.Set("acceptance", map[string]any{"actor": ctl.Actor, "product_id": want.ProductID, "run_id": want.RunID,
		"generation": want.Generation, "input_sha256": want.InputSHA256, "evidence_sha256": digest, "recorded_at": now})
	c.set(name, "passed", "")
	c.status("queued", nil)
	return nil
}

// RecheckFinalLocal queues a new verification-only run on the current
// integrated tree. It keeps the final task ID and generation and requires a
// new human decision for that run when the frozen contract has a manual gate.
func (e *Engine) RecheckFinalLocal(ctx context.Context, id ports.TaskID, checksOnly bool) error {
	l, err := e.LocalLeases.AcquireParentLease(ctx, id, true)
	if err != nil {
		return err
	}
	defer l.Release()
	c, err := e.checkpoint(ctx, id, nil)
	if err != nil {
		return err
	}
	if err := e.recheckFinal(ctx, c, checksOnly); err != nil {
		return err
	}
	return c.save(ctx, e.Authority, false)
}

func (e *Engine) recheckFinal(ctx context.Context, c *checkpoint, checksOnly bool) error {
	ch := c.snapshot.Final
	if c.hasCurrentCleanup() {
		return contract.Error(ports.ErrCleanupBlocked, &ch.Task.ID)
	}
	if c.snapshot.Stop || ch.RunID == nil || ch.Manifest == nil || (occupies(ch.State) && ch.State != "unknown") || c.snapshot.Status == "notifying" {
		return contract.Error(ports.ErrNotResumable, &ch.Task.ID)
	}
	for _, name := range c.definitions[Final].DependsOn {
		if c.child(name).State != "passed" || c.child(name).Artifact == nil {
			return contract.Error(ports.ErrChecksRequired, &ch.Task.ID)
		}
	}
	ex, err := c.execution(Final)
	if err != nil {
		return err
	}
	r, err := e.Backend.QueryChild(ctx, ex)
	if err != nil {
		return err
	}
	if !reportBinds(ex, r) || r.Run.State != ports.RunSettled || r.State == "unknown" || r.State == "waiting_input" {
		return contract.Error(ports.ErrRequestUnresolved, &ch.Task.ID)
	}
	// The scheduler may still show the previous unknown observation after
	// the operator reconciled this exact run in the execution store.
	if ch.State == "unknown" && (r.Run.Binding.RunID != *ch.RunID || r.State != "blocked" ||
		record.Get[string](reportFields(r), "error") != "RECOVERY_RECORDED" ||
		record.Get[ports.RunID](c.nodes[Final], "resume_from") != "") {
		return contract.Error(ports.ErrRequestUnresolved, &ch.Task.ID)
	}
	n := c.nodes[Final]
	archiveFinalRun(n)
	_ = n.Set("resume_from", ch.RunID)
	_ = n.Set("retry_kind", ports.RunRecheck)
	_ = n.Set("checks_only", checksOnly)
	for _, key := range []string{"artifact", "acceptance", "input_revision", "input_material_sha256", "observed_product_id", "acceptance_candidate", "launch_attempts", "pinned_attempt", "revalidation", "last_revalidation", "dependency_hold", "snapshot_difference", "changed_artifact", "invalidated_by"} {
		delete(n, key)
	}
	_ = c.state.Set("product", nil)
	_ = c.state.Set("notification", nil)
	c.set(Final, "retry_pending", "")
	c.status("queued", nil)
	return nil
}

func archiveFinalRun(n record.Object) {
	history := record.Get[[]record.Object](n, "history")
	entry := record.Object{}
	for _, key := range []string{"generation", "run_id", "manifest", "artifact", "acceptance", "state", "error", "input_revision",
		"input_material_sha256", "observed_product_id", "acceptance_candidate", "run_outcome", "run_error", "conflict_repairs", "descendant_cleanup", "snapshot_difference", "changed_artifact", "invalidated_by", "revalidation", "last_revalidation", "pinned_attempt"} {
		entry[key] = n[key]
	}
	_ = n.Set("history", append(history, entry))
}
