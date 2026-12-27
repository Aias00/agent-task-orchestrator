package parent

import (
	"context"
	"maps"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type terminalCleanupStore interface {
	VerifyCleanupAdmission(context.Context, ports.TaskRecord, ports.IntegrationManifest) error
	ParentCleanupArchive(context.Context, ports.TaskRecord, ports.ChildExecution) (ports.ArchiveLocation, error)
	WithParentRelatedWorktreeRemoval(context.Context, ports.TaskRecord, func() error) error
	ParentCleanupRunKnown(context.Context, ports.TaskID, *ports.RunID) (bool, error)
}

type terminalCleanupReview struct {
	store     terminalCleanupStore
	inspector ports.ProcessInspector
	processes map[ports.ProcessIdentity]struct{}
	products  map[ports.CleanupProduct]bool
	commits   map[ports.GitOID]struct{}
	reason    string
}

func (r *terminalCleanupReview) block(reason string) {
	if r.reason == "" {
		r.reason = reason
	}
}

func (r *terminalCleanupReview) checkProcesses(ctx context.Context, inspector ports.ProcessInspector) string {
	for id := range r.processes {
		if !contract.ValidSHA(ports.SHA256(id.Birth)) {
			return "terminal_process_identity_unverified"
		}
		obs := cleanupObservation(ctx, inspector, id)
		switch obs.Disposition {
		case ports.ProcessUnknown:
			return "terminal_process_identity_unverified"
		case ports.ProcessLive:
			return "terminal_process_still_live"
		}
		if obs.Disposition == ports.ProcessExited && obs.GroupID != nil && *obs.GroupID != id.PID {
			members, err := inspector.Members(ctx, *obs.GroupID)
			if err != nil {
				return "terminal_process_group_unverified"
			}
			if len(members) != 0 {
				return "terminal_process_group_still_live"
			}
		}
		if needsCleanupGroupCheck(obs) {
			after, activity := cleanupGroupActivity(ctx, inspector, obs)
			switch {
			case activity == ports.ProcessLive:
				return "terminal_process_group_still_live"
			case activity == ports.ProcessUnknown || after.Disposition == ports.ProcessUnknown:
				return "terminal_process_group_unverified"
			}
		}
	}
	return ""
}

func (w cleanupWorktree) recheckProcesses(ctx context.Context) error {
	if w.terminal != nil {
		inspector := retirementInspector(ctx, w.terminal.inspector)
		if reason := w.terminal.checkProcesses(ctx, inspector); reason != "" {
			return &ports.APIError{Code: ports.ErrCleanupBlocked, Message: reason}
		}
	}
	return nil
}

func explainableCleanupGap(gap string) bool {
	switch gap {
	case "leader_exited_during_sample", "live_sample_missing", "command_metadata_unavailable",
		"leader_command_metadata_unavailable", "process_topology_changed":
		return true
	default:
		return false
	}
}

func (r *terminalCleanupReview) verifyRun(ch ports.TaskBinding, gen ports.Generation, spec ports.SHA256, run ports.RunRecord, h ports.DescendantHistory) string {
	id := run.Binding.RunID
	binding := ch
	binding.Generation = &gen
	scope := contract.RunEnvironmentScope(binding, id)
	if ch.ParentID == nil || h.Invalid || h.TerminalInvalid || !contract.ValidID(string(id), "run") ||
		run.State != ports.RunSettled || run.Child != nil || run.Stop || run.Outcome == nil ||
		!slices.Contains([]string{"completed", "blocked", "failed", "stopped", "awaiting_acceptance", "waiting_input"}, *run.Outcome) ||
		run.StartedAt == nil || run.FinishedAt == nil || run.FinishedAt.Before(*run.StartedAt) ||
		h.Outcome != *run.Outcome || run.Reason != nil && (*run.Reason == ports.ErrExecutionUnknown || *run.Reason == "DISPATCH_UNKNOWN" || *run.Reason == "UNKNOWN") ||
		run.Preparation == nil || run.Preparation.Generation == nil || *run.Preparation.Generation != gen ||
		len(h.Starts) == 0 || len(h.Closeouts) != len(h.Starts) {
		return "terminal_run_evidence_unverified"
	}
	launch := run.Launch
	if launch == nil || !launch.Claimed || run.Executor == nil || !ports.Equal(run.Executor, h.Owner) ||
		!contract.ValidSHA(launch.Intent.Token) || launch.Intent.Spec != spec || launch.Intent.Run.RunID != id ||
		launch.Intent.Launcher.PID <= 0 || !contract.ValidSHA(ports.SHA256(launch.Intent.Launcher.Birth)) ||
		launch.Receipt.State != "" && launch.Receipt.State != ports.EffectApplied ||
		launch.Receipt.State == ports.EffectApplied && !ports.Equal(launch.Receipt.Process, run.Executor) ||
		launch.Receipt.Process != nil && !ports.Equal(launch.Receipt.Process, run.Executor) ||
		h.Prepared == 0 || h.Reserved == 0 || h.Claimed == 0 || h.Settled == 0 ||
		h.Prepared >= h.Reserved || h.Reserved >= h.Claimed || h.Claimed >= h.Settled {
		return "terminal_launch_evidence_unverified"
	}
	// The reservation records the dispatch caller. Claim and closeout evidence
	// bind the execution to the executor, including any applied launch receipt.
	r.processes[*run.Executor] = struct{}{}
	type observedSample struct {
		event  ports.EventID
		sample ports.DescendantObservation
	}
	if len(h.ObservationIDs) != len(h.Observations) {
		return "terminal_sample_binding_unverified"
	}
	// Event IDs are the causal witness for the whole run. Keep one namespace
	// for all child evidence so a forged record cannot reuse an ID across
	// starts, samples, and closeouts.
	seenEvidenceIDs := make(map[ports.EventID]struct{}, len(h.Starts)+len(h.ObservationIDs)+len(h.Closeouts))
	claim := func(id ports.EventID) bool {
		if id == 0 {
			return false
		}
		if _, exists := seenEvidenceIDs[id]; exists {
			return false
		}
		seenEvidenceIDs[id] = struct{}{}
		return true
	}
	type observedCloseout struct {
		event   ports.EventID
		process ports.RunProcessEvent
	}
	closeouts := make(map[ports.EventID]observedCloseout, len(h.Closeouts))
	previousCloseout := h.Claimed
	for _, closeout := range h.Closeouts {
		if closeout.ID <= previousCloseout || closeout.ID >= h.Settled || !claim(closeout.ID) {
			return "terminal_child_closeout_unverified"
		}
		previousCloseout = closeout.ID
		if _, exists := closeouts[closeout.Process.Start]; exists {
			return "terminal_child_closeout_unverified"
		}
		closeouts[closeout.Process.Start] = observedCloseout{event: closeout.ID, process: closeout.Process}
	}
	samples := make(map[ports.EventID][]observedSample, len(h.Starts))
	previousObservation := h.Claimed
	for index, sample := range h.Observations {
		event := h.ObservationIDs[index]
		if event <= previousObservation || event >= h.Settled || !claim(event) {
			return "terminal_sample_binding_unverified"
		}
		previousObservation = event
		samples[sample.Start] = append(samples[sample.Start], observedSample{event: event, sample: sample})
	}
	var priorGap bool
	previousStart := h.Claimed
	for _, start := range h.Starts {
		if start.ID <= previousStart || start.ID >= h.Settled || !claim(start.ID) {
			return "terminal_child_closeout_unverified"
		}
		previousStart = start.ID
		closeout, found := closeouts[start.ID]
		switch closeout.process.Disposition {
		case ports.ProcessAbsent, ports.ProcessExited, ports.ProcessOther:
		default:
			return "terminal_child_closeout_unverified"
		}
		if !found || closeout.process.Start != start.ID || closeout.event <= start.ID || closeout.event >= h.Settled ||
			start.Scope != scope || closeout.process.Version != 1 || closeout.process.Scope != scope ||
			closeout.process.Source != "executor_cleanup" {
			return "terminal_child_closeout_unverified"
		}
		delete(closeouts, start.ID)
		var reaped, hasGap bool
		for _, observed := range samples[start.ID] {
			sample := observed.sample
			if sample.Version != 2 || sample.Parent != *ch.ParentID || sample.Task != ch.ID ||
				sample.Run != id || sample.Generation != gen || sample.Leader == nil ||
				!ports.Equal(sample.Executor, run.Executor) ||
				start.Fingerprint != contract.RunProcessFingerprint(id, *sample.Leader) {
				return "terminal_sample_binding_unverified"
			}
			if observed.event < start.ID || observed.event >= closeout.event ||
				sample.At.Before(*run.StartedAt) || sample.At.After(*run.FinishedAt) {
				return "terminal_sample_binding_unverified"
			}
			r.processes[*sample.Leader] = struct{}{}
			for _, id := range sample.Processes {
				r.processes[id] = struct{}{}
			}
			for _, gap := range sample.Gaps {
				if !sample.NoForks && !explainableCleanupGap(gap) {
					return "descendant_coverage_incomplete"
				}
			}
			hasGap = hasGap || len(sample.Gaps) > 0
			if sample.Partial && !priorGap && !hasGap {
				return "descendant_coverage_incomplete"
			}
			reaped = reaped || sample.Reaped
		}
		if !reaped {
			return "terminal_child_closeout_unverified"
		}
		delete(samples, start.ID)
		priorGap = priorGap || hasGap
	}
	if len(samples) != 0 {
		return "terminal_sample_binding_unverified"
	}
	return ""
}

func (r *terminalCleanupReview) verifyMember(ctx context.Context, c *checkpoint, ch ports.ChildSnapshot, row *ports.TaskRecord,
	worktrees []cleanupWorktree, generations map[ports.Generation]*cleanupGeneration, git *gitops.Repository) bool {
	if ch.Task.ParentID == nil || *ch.Task.ParentID != c.snapshot.Task.ID ||
		ch.Task.ID != record.StableTaskID(c.snapshot.Task.ID, ch.Task.ChildName) || ch.RunID == nil ||
		ch.Manifest == nil || ch.Artifact == nil || !artifactMatches(ch, *ch.Artifact) ||
		row == nil || row.Stop || row.Summary.State != "completed" ||
		row.WorktreeState != "present" && row.WorktreeState != "removed" && row.WorktreeState != "archived" {
		r.block("terminal_member_binding_unverified")
		return false
	}
	ex, err := c.execution(ch.Task.ChildName)
	if err != nil || ex.Frozen.Digest != row.Spec.Digest || ex.Frozen.Base != row.Spec.Base ||
		(len(manualCriteria(ex.Frozen)) != 0 || ch.Approval != nil) && !accepts(ch, *ch.Artifact, *ch.Manifest) {
		r.block("terminal_member_binding_unverified")
		return false
	}
	p := row.Product
	if p == nil || p.ID != ch.Artifact.ProductID || p.Run.RunID != *ch.RunID || p.Base != ex.Frozen.Base ||
		p.Tree != nil && *p.Tree != ch.Artifact.Tree {
		r.block("terminal_product_binding_unverified")
	}
	if known, err := r.store.ParentCleanupRunKnown(ctx, ch.Task.ID, nil); err != nil || !known {
		r.block("terminal_run_evidence_unverified")
	}
	archived := false
	if row.WorktreeState == "archived" {
		loc, err := r.store.ParentCleanupArchive(ctx, *row, ex)
		wt := *row.Worktree
		checkout := generationCheckout(ex, ch.Generation)
		wt.Task, wt.Ref = ch.Task, "ato/"+string(checkout)
		wt.Task.LocalTaskID = &checkout
		if err != nil || (gitops.WorktreeArchive{Repository: git}).VerifyArchived(ctx, wt, loc) != nil {
			r.block("member_archive_unverified")
			return false
		}
		archived = true
	}
	for gen := ports.Generation(0); gen <= ch.Generation; gen++ {
		g := generations[gen]
		if g == nil || g.spec == "" || len(g.runIDs) == 0 {
			r.block("terminal_generation_unverified")
			return archived
		}
	}
	for _, w := range worktrees {
		if w.Kind == "repair" {
			continue
		}
		if w.invalid || w.unbound {
			r.block("terminal_checkout_binding_unverified")
			continue
		}
		if w.current != nil && w.Generation != ch.Generation {
			r.block("terminal_member_binding_unverified")
		}
		r.commits[w.Base] = struct{}{}
		for _, product := range w.Products {
			if product.Commit == "" && w.current != nil && w.current.Product != nil && product.Product == w.current.Product.ID {
				// The admitted product is already represented by its parent artifact.
				r.block("bound_product_cannot_be_retained")
				continue
			}
			if err := git.KeepCleanupCommit(ctx, w.worktree.Task.Repository, c.snapshot.Task.ID, product.Commit, product.Tree, false); err != nil {
				r.block("bound_product_cannot_be_retained")
			}
			r.commits[product.Commit] = struct{}{}
		}
	}
	return archived
}

func (r *terminalCleanupReview) verifyAdmission(ctx context.Context, ch ports.ChildSnapshot, spec ports.FrozenSpec,
	entry record.Object, w *cleanupWorktree, g *cleanupGeneration, run ports.RunID) {
	m, err := ReadManifest(entry["manifest"])
	gen := record.Get[*ports.Generation](entry, "generation")
	if err != nil || gen == nil || !contract.ValidOID(m.Base) || m.InputTree == nil || !contract.ValidOID(*m.InputTree) || w.invalid {
		r.block("terminal_generation_unverified")
		return
	}
	if ch.Task.Kind != ports.FinalTask {
		spec, err = contract.RebaseTask(spec, m.Base, *m.InputTree)
		if err != nil {
			r.block("terminal_generation_unverified")
			return
		}
	}
	task := ch.Task
	task.Generation = gen
	task.Repository = spec.Repo
	expected := ports.TaskRecord{Spec: spec, Worktree: &w.worktree}
	expected.Summary.Task, expected.Origin.Kind = task, "child_task"
	if err := r.store.VerifyCleanupAdmission(ctx, expected, m); err != nil || g.spec != "" && g.spec != spec.Digest {
		r.block("terminal_generation_unverified")
	}
	if run != "" {
		g.outcomes[run] = record.Get[string](entry, "run_outcome")
		if g.outcomes[run] == "" {
			r.block("terminal_run_evidence_unverified")
		}
		p := record.Get[record.Object](entry, "artifact")
		if p == nil && record.Get[string](entry, "state") == "passed" || p != nil && cleanupProduct(p, *gen).Run != run {
			r.block("terminal_product_binding_unverified")
		}
	}
	g.spec = spec.Digest
	r.commits[m.Base] = struct{}{}
}

func (r *terminalCleanupReview) verifyProducts(ctx context.Context, git *gitops.Repository, repo ports.Repository) {
	for _, admitted := range r.products {
		if !admitted {
			r.block("terminal_product_binding_unverified")
			return
		}
	}
	if err := git.VerifyCleanupObjects(ctx, repo, slices.Sorted(maps.Keys(r.commits))); err != nil {
		r.block("bound_product_cannot_be_retained")
	}
}

func recheckableGaps(evidence []ports.ParentDescendantEvidence) bool {
	found := false
	for _, run := range evidence {
		for _, gap := range run.Gaps {
			if !explainableCleanupGap(gap) {
				return false
			}
			found = true
		}
	}
	return found
}

func markTerminalRecheck(entry *ports.ParentCleanupWorktree) {
	entry.Recheck = "terminal_evidence_and_checkout_verified"
	entry.Descendants = slices.Clone(entry.Descendants)
	for i := range entry.Descendants {
		if len(entry.Descendants[i].Gaps) != 0 {
			entry.Descendants[i].Recheck = "terminal_processes_verified"
		}
	}
}

func cleanupRecoveryKey(entry ports.ParentCleanupWorktree) ports.SHA256 {
	if entry.RetirementToken != "" {
		return entry.RetirementToken
	}
	return contract.SHA256([]byte(string(entry.ID) + ":" + string(entry.Receipt.Contents)))
}
