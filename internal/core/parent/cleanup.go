package parent

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const cleanupReceipts = "worktree_cleanup"

type cleanupStore interface {
	ReadDescendantHistory(context.Context, ports.TaskID, ports.RunID) (ports.DescendantHistory, error)
	RuntimeIdle(context.Context, ports.TaskID, *ports.RunID) (bool, error)
	WithParentWorktreeRemoval(context.Context, ports.TaskRecord, string, *ports.CleanupProduct, func() error) error
}

type historyCheckoutExecution interface {
	VerifyRetirementExecution(context.Context, ports.TaskID) error
}

type cleanupWorktree struct {
	ports.ParentCleanupWorktree
	worktree ports.Worktree
	current  *ports.TaskRecord
	unbound  bool
	invalid  bool
	archived bool
	terminal *terminalCleanupReview
	related  *ports.TaskRecord
}

type cleanupGeneration struct {
	runCleanup    map[ports.RunID]ports.DescendantCleanup
	descendants   []ports.ParentDescendantEvidence
	repairs       []record.ConflictRepair
	runIDs        map[ports.RunID]bool
	legacyPartial bool
	spec          ports.SHA256
	outcomes      map[ports.RunID]string
}

func (e *Engine) CleanupLocal(ctx context.Context, id ports.TaskID, confirm bool) (ports.ParentCleanupReport, error) {
	return e.cleanupLocal(ctx, id, confirm, nil)
}

func (e *Engine) cleanupLocal(ctx context.Context, id ports.TaskID, confirm bool, retirement *cleanupRetirement) (ports.ParentCleanupReport, error) {
	out := ports.ParentCleanupReport{Parent: id, Confirmed: confirm, Worktrees: []ports.ParentCleanupWorktree{}}
	b, ok := e.Backend.(LocalBackend)
	if !ok || b.Git == nil || e.LocalLeases == nil || e.repair == nil {
		return out, contract.Error(ports.ErrUnsupportedCapability, &id)
	}
	store, ok := b.Store.(cleanupStore)
	if !ok {
		return out, contract.Error(ports.ErrUnsupportedCapability, &id)
	}
	if confirm {
		lease, err := e.LocalLeases.AcquireParentLease(ctx, id, true)
		if err != nil {
			return out, err
		}
		defer lease.Release()
	}
	p, err := e.Authority.Parent(ctx, id)
	if err != nil {
		return out, err
	}
	c, err := load(p, nil)
	if err != nil {
		return out, err
	}
	if record.Get[bool](c.state, "cluster_mirror") || record.Get[string](c.state, "backend") != "local" {
		return out, contract.Error(ports.ErrUnsupportedCapability, &id)
	}
	historyRetirement := retirement != nil && retirement.history != nil
	if retirement != nil {
		if err := e.validateTerminalCleanupParent(ctx, c); err != nil {
			return out, err
		}
	}
	saved := record.Get[map[ports.TaskID]ports.ParentCleanupWorktree](c.state, cleanupReceipts)
	inspector := e.repair.inspect
	if retirement != nil {
		inspector = retirementInspector(ctx, inspector)
	}
	var reviewed []cleanupReview
	var terminal *terminalCleanupReview
	var completed []cleanupReview
	if retirement == nil && c.snapshot.Status == "completed" && !c.snapshot.Stop {
		if verifier, ok := store.(terminalCleanupStore); ok && e.validateTerminalCleanupParent(ctx, c) == nil {
			terminal = &terminalCleanupReview{store: verifier, processes: make(map[ports.ProcessIdentity]struct{}),
				products: make(map[ports.CleanupProduct]bool), commits: make(map[ports.GitOID]struct{}), inspector: inspector}
		}
	}
	seen := make(map[ports.TaskID]bool)
	for _, name := range c.order {
		ch := c.child(name)
		if historyRetirement && retirement.member != "" && retirement.member != ch.Task.ID {
			continue
		}
		if ch.Task.Node != nil || c.definitions[name].Execution != nil {
			return out, contract.Error(ports.ErrUnsupportedCapability, &id)
		}
		worktrees, generations, row, err := b.cleanupMember(ctx, c, ch, retirement != nil && !historyRetirement, terminal)
		if err != nil {
			return out, err
		}
		archived := terminal != nil && terminal.verifyMember(ctx, c, ch, row, worktrees, generations, b.Git)
		blocked, err := b.cleanupActivity(ctx, c, ch, row, generations, store, inspector, retirement != nil, terminal, archived)
		if err != nil {
			return out, err
		}
		for _, w := range worktrees {
			g := generations[w.Generation]
			if retirement != nil {
				if seen[w.ID] {
					return out, contract.Error(ports.ErrBindingChanged, &w.Task)
				}
				seen[w.ID] = true
				w.Descendants = g.descendants
				block := blocked[w.Generation]
				if historyRetirement {
					if block == "" && slices.ContainsFunc(g.descendants, func(e ports.ParentDescendantEvidence) bool {
						return e.ExecutorUnverified || e.Unverified > 0 || len(e.Gaps) != 0
					}) {
						block = "descendant_coverage_incomplete"
					}
					if block == "" && (w.current == nil || w.Kind == "repair" || w.Generation != ch.Generation || w.current.Stop ||
						w.current.Summary.State != "completed" || w.current.WorktreeState != "present") && saved[w.ID].Receipt == nil {
						block = "checkout_has_no_current_terminal_binding"
					}
					if block == "" && (ch.State != "passed" || ch.RunID == nil) {
						block = "member_execution_unsettled"
					}
					if block == "" && (saved[w.ID].Receipt == nil || saved[w.ID].Receipt.State != "removed") {
						check, ok := store.(historyCheckoutExecution)
						if !ok {
							block = "execution_ledger_unavailable"
						} else if err := check.VerifyRetirementExecution(ctx, w.Task); err != nil {
							block = ports.RetirementReason(err)
						}
					}
				} else if block == "" && (!g.legacyPartial || w.Kind == "repair") {
					block = "no_eligible_legacy_partial_checkout"
				}
				reviewed = append(reviewed, cleanupReview{worktree: w, saved: saved[w.ID], block: block})
				continue
			}
			w.Descendants = g.descendants
			review := cleanupReview{worktree: w, saved: saved[w.ID], block: blocked[w.Generation]}
			review.worktree.archived = archived && w.current != nil
			if archived && w.Kind == "repair" && review.block == "" {
				review.block = "member_execution_unsettled"
			}
			if terminal != nil && w.Kind != "repair" && (archived || review.saved.Recheck != "" || recheckableGaps(w.Descendants)) {
				review.worktree.terminal, review.worktree.related = terminal, row
			}
			completed = append(completed, review)
		}
	}
	if retirement != nil {
		return e.retireReviewed(ctx, c, store, b.Git, out, reviewed, retirement)
	}
	hasRechecks := slices.ContainsFunc(completed, func(review cleanupReview) bool { return review.worktree.terminal != nil })
	if hasRechecks && terminal.reason == "" {
		terminal.verifyProducts(ctx, b.Git, c.snapshot.Task.Repository)
		if terminal.reason == "" {
			terminal.block(terminal.checkProcesses(ctx, retirementInspector(ctx, inspector)))
		}
	}
	// Each related removal checks the admitted task revision. Settle current
	// checkout removal only after all related effects for that row.
	if hasRechecks && confirm && terminal.reason == "" {
		slices.SortStableFunc(completed, func(a, b cleanupReview) int {
			switch {
			case (a.worktree.current == nil) == (b.worktree.current == nil):
				return 0
			case a.worktree.current == nil:
				return -1
			default:
				return 1
			}
		})
	}
	for _, review := range completed {
		w, block := review.worktree, review.block
		if w.terminal != nil {
			if terminal.reason != "" {
				w.terminal = nil
				if block == "" || block == "descendant_coverage_incomplete" {
					block = terminal.reason
				}
			} else if block == "descendant_coverage_incomplete" {
				block = ""
			}
		}
		result, show := e.cleanupOne(ctx, c, store, b.Git, w, review.saved, block, confirm)
		if show {
			out.Worktrees = append(out.Worktrees, result)
		}
		if err := ctx.Err(); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (b LocalBackend) cleanupMember(ctx context.Context, c *checkpoint, ch ports.ChildSnapshot, requireIntegrationBinding bool, terminal *terminalCleanupReview) ([]cleanupWorktree, map[ports.Generation]*cleanupGeneration, *ports.TaskRecord, error) {
	ex := ports.ChildExecution{Parent: c.snapshot.Task.ID, Child: ch, Frozen: c.definitions[ch.Task.ChildName].Spec}
	repo := ex.Frozen.Repo
	node := c.nodes[ch.Task.ChildName]
	byID := make(map[ports.TaskID]*cleanupWorktree)
	generations := make(map[ports.Generation]*cleanupGeneration)
	add := func(kind string, id ports.TaskID, gen ports.Generation, base ports.GitOID) *cleanupWorktree {
		w := byID[id]
		if w == nil {
			binding := ports.TaskBinding{ID: id, Repository: repo}
			if kind == "execution" {
				binding = ch.Task
				binding.Generation, binding.LocalTaskID = &gen, &id
				binding.Repository = repo
			}
			wt, err := b.Git.ExpectedWorktree(binding, base)
			w = &cleanupWorktree{worktree: wt, invalid: err != nil, ParentCleanupWorktree: ports.ParentCleanupWorktree{
				ID: id, Task: ch.Task.ID, Member: ch.Task.ChildName, Generation: gen, Kind: kind, Repository: repo.Key, Path: wt.Path, Branch: wt.Ref, Base: base,
			}}
			byID[id] = w
		} else if w.worktree.Base != base || w.Kind != kind || w.Generation != gen {
			w.invalid = true
		}
		return w
	}
	entries := append(record.Get[[]record.Object](node, "history"), node)
	for _, entry := range entries {
		gen := record.Get[ports.Generation](entry, "generation")
		if gen < 0 || gen > ch.Generation {
			return nil, nil, nil, contract.Error(ports.ErrInvalidEvidence, &ch.Task.ID)
		}
		g := generations[gen]
		if g == nil {
			g = &cleanupGeneration{runIDs: make(map[ports.RunID]bool), runCleanup: make(map[ports.RunID]ports.DescendantCleanup)}
			if terminal != nil {
				g.outcomes = make(map[ports.RunID]string)
			}
			generations[gen] = g
		}
		run := record.Get[ports.RunID](entry, "run_id")
		if run != "" {
			g.runIDs[run] = true
		}
		result := record.Get[*ports.DescendantCleanup](entry, "descendant_cleanup")
		if result != nil && run != "" && result.Run == run {
			g.runCleanup[run] = *result
		}
		if terminal != nil && len(entry["descendant_cleanup"]) != 0 && string(entry["descendant_cleanup"]) != "null" &&
			(result == nil || run == "" || result.Run != run || result.Generation != gen ||
				result.Unverified != 0 || !slices.Contains([]string{"sampled", "unobserved", "partial"}, result.Coverage)) {
			terminal.block("descendant_ownership_unverified")
		}
		manifest := record.Get[record.Object](entry, "manifest")
		initial := record.Get[ports.GitOID](manifest, "initial_base")
		manifestBase := record.Get[ports.GitOID](manifest, "base_commit")
		base := manifestBase
		if ch.Task.Kind == ports.FinalTask || base == "" {
			base = ex.Frozen.Base
		}
		execution := add("execution", generationCheckout(ex, gen), gen, base)
		execution.unbound = !contract.ValidOID(manifestBase)
		if terminal != nil {
			terminal.verifyAdmission(ctx, ch, ex.Frozen, entry, execution, g, run)
		}
		if artifact := record.Get[record.Object](entry, "artifact"); artifact != nil {
			p := cleanupProduct(artifact, gen)
			execution.invalid = execution.invalid || !validCleanupProduct(p) || p.Task != ch.Task.ID || p.Generation != gen
			execution.Products = appendCleanupProduct(execution.Products, p)
			if terminal != nil {
				terminal.products[p] = true
			}
		}
		binding := record.Get[record.Object](manifest, "integration")
		if binding != nil || len(record.Get[[]record.Object](manifest, "dependencies")) > 0 {
			id := integrationCheckoutID(ex.Parent, ch.Task.ChildName, gen)
			integration := add("integration", id, gen, initial)
			integration.invalid = integration.invalid || requireIntegrationBinding && binding == nil ||
				binding != nil && (record.Get[ports.TaskID](binding, "id") != id ||
					record.Get[ports.RepoKey](binding, "repo_key") != repo.Key || record.Get[string](binding, "repo_root") != repo.Root ||
					record.Get[ports.GitOID](binding, "base_commit") != initial ||
					record.Get[string](binding, "worktree_path") != integration.Path || record.Get[string](binding, "branch") != integration.Branch ||
					record.Get[string](binding, "worktree_state") != "present")
			if terminal != nil && binding == nil {
				terminal.block("terminal_checkout_binding_unverified")
			}
			for _, dep := range record.Get[[]record.Object](manifest, "dependencies") {
				p := cleanupProduct(dep, 0)
				upstream := c.child(record.Get[string](dep, "node"))
				integration.invalid = integration.invalid || !validCleanupProduct(p) || upstream.Task.ID != p.Task || p.Generation > upstream.Generation
				integration.Products = appendCleanupProduct(integration.Products, p)
				if terminal != nil {
					if _, exists := terminal.products[p]; !exists {
						terminal.products[p] = false
					}
				}
			}
			if head := record.Get[ports.GitOID](manifest, "base_commit"); head != "" {
				tree := record.Get[ports.GitOID](manifest, "input_tree")
				p := ports.CleanupProduct{Task: ch.Task.ID, Generation: gen, Commit: head, Tree: tree}
				integration.Products = appendCleanupProduct(integration.Products, p)
			}
		}
		repairs := record.Get[map[string]record.ConflictRepair](entry, "conflict_repairs")
		keys := make([]string, 0, len(repairs))
		for key := range repairs {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			repair := repairs[key]
			parts := strings.Split(key, ":")
			prefix := fmt.Sprintf("parent-conflict:%s:%s:%d:", ex.Parent, ch.Task.ID, gen)
			if !strings.HasPrefix(key, prefix) || len(parts) != 6 || !contract.ValidOID(ports.GitOID(parts[4])) || !contract.ValidOID(ports.GitOID(parts[5])) {
				return nil, nil, nil, contract.Error(ports.ErrInvalidEvidence, &ch.Task.ID)
			}
			id := record.StableTaskID(ex.Parent, "repair/"+key)
			proof := add("repair", id, gen, ports.GitOID(parts[4]))
			proof.invalid = proof.invalid || repair.Key != key || repair.Owner != c.snapshot.Task.Owner ||
				!contract.ValidSHA(repair.Manifest) || !contract.ValidSHA(repair.Spec)
			g.repairs = append(g.repairs, repair)
			if repair.Commit != "" {
				if integration := byID[integrationCheckoutID(ex.Parent, ch.Task.ChildName, gen)]; integration != nil {
					p := ports.CleanupProduct{Task: ch.Task.ID, Generation: gen, Commit: repair.Commit}
					integration.Products = appendCleanupProduct(integration.Products, p)
					proof.Products = appendCleanupProduct(proof.Products, p)
				}
			}
		}
	}
	row, err := b.Store.Task(ctx, ch.Task.ID)
	var local *ports.TaskRecord
	if err == nil {
		if row.Origin.Kind != "child_task" || row.Worktree == nil || row.Summary.Task.Repository.Key != repo.Key || row.Summary.Task.Repository.Root != repo.Root {
			return nil, nil, nil, contract.Error(ports.ErrBindingChanged, &ch.Task.ID)
		}
		w := byID[ports.TaskID(filepath.Base(row.Worktree.Path))]
		if w == nil || w.Kind != "execution" || w.Path != row.Worktree.Path ||
			w.Branch != strings.TrimPrefix(row.Worktree.Ref, "refs/heads/") || w.Base != row.Worktree.Base {
			return nil, nil, nil, contract.Error(ports.ErrBindingChanged, &ch.Task.ID)
		}
		w.current, local, w.unbound = &row, &row, false
		if p := row.Product; p != nil {
			binding := ports.CleanupProduct{Task: ch.Task.ID, Generation: w.Generation, Run: p.Run.RunID, Product: p.ID}
			if p.Tree != nil {
				binding.Tree = *p.Tree
			}
			if p.RetainedCommit != nil {
				binding.Commit = *p.RetainedCommit
			} else if p.Commit != nil {
				binding.Commit = *p.Commit
			}
			for _, existing := range w.Products {
				if binding.Product == existing.Product && (binding.Run == existing.Run || binding.Run == "") {
					if binding.Commit == "" {
						binding.Commit, binding.Tree = existing.Commit, existing.Tree
					}
					if binding.Run == "" {
						binding.Run = existing.Run
					}
				}
			}
			w.Products = appendCleanupProduct(w.Products, binding)
		}
	} else if !isAbsent(err) {
		return nil, nil, nil, err
	}
	out := make([]cleanupWorktree, 0, len(byID))
	for _, id := range sortedCleanupIDs(byID) {
		out = append(out, *byID[id])
	}
	return out, generations, local, nil
}

func sortedCleanupIDs(m map[ports.TaskID]*cleanupWorktree) []ports.TaskID {
	ids := make([]ports.TaskID, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func cleanupProduct(d record.Object, gen ports.Generation) ports.CleanupProduct {
	if pinned := record.Get[*ports.Generation](d, "generation"); pinned != nil {
		gen = *pinned
	}
	return ports.CleanupProduct{Task: record.Get[ports.TaskID](d, "task_id"), Generation: gen,
		Run: record.Get[ports.RunID](d, "run_id"), Product: record.Get[ports.ProductID](d, "product_id"),
		Commit: record.Get[ports.GitOID](d, "commit"), Tree: record.Get[ports.GitOID](d, "tree")}
}

func validCleanupProduct(p ports.CleanupProduct) bool {
	return contract.ValidID(string(p.Task), "task") && p.Generation >= 0 && contract.ValidID(string(p.Run), "run") &&
		contract.ValidProduct(p.Product) && contract.ValidOID(p.Commit) && contract.ValidOID(p.Tree)
}

func appendCleanupProduct(list []ports.CleanupProduct, p ports.CleanupProduct) []ports.CleanupProduct {
	if slices.Contains(list, p) {
		return list
	}
	return append(list, p)
}

func (b LocalBackend) cleanupActivity(ctx context.Context, c *checkpoint, ch ports.ChildSnapshot, row *ports.TaskRecord,
	generations map[ports.Generation]*cleanupGeneration, store cleanupStore, inspector ports.ProcessInspector, retire bool,
	terminal *terminalCleanupReview, archived bool) (map[ports.Generation]string, error) {
	blocked := make(map[ports.Generation]string)
	if c.snapshot.Status != "completed" && !c.snapshot.Stop {
		for gen := range generations {
			blocked[gen] = "parent_can_still_schedule_execution"
		}
		return blocked, nil
	}
	if occupies(ch.State) {
		blocked[ch.Generation] = "member_execution_unsettled"
	}
	for gen, g := range generations {
		for _, repair := range g.repairs {
			if repair.State == "running" || repair.PID != 0 || repair.Reason == record.RepairCleanupUnknown {
				blocked[gen] = "repair_execution_unverified"
				if terminal != nil {
					terminal.block("repair_execution_unverified")
				}
			}
		}
	}
	if row == nil {
		for gen, g := range generations {
			if len(g.runIDs) != 0 {
				blocked[gen] = "execution_ledger_unavailable"
			}
		}
		return blocked, nil
	}
	active, err := b.Store.ActiveRunID(ctx, ch.Task.ID)
	if err != nil {
		return nil, err
	}
	idle, err := store.RuntimeIdle(ctx, ch.Task.ID, active)
	if err != nil {
		return nil, err
	}
	ex := ports.ChildExecution{Parent: c.snapshot.Task.ID, Child: ch}
	var currentGen ports.Generation
	for gen := range generations {
		if filepath.Base(row.Worktree.Path) == string(generationCheckout(ex, gen)) {
			currentGen = gen
			break
		}
	}
	if terminal != nil && ((!idle && !archived) || currentGen != ch.Generation ||
		active == nil || ch.RunID == nil || *active != *ch.RunID) {
		terminal.block("member_execution_unsettled")
	}
	if retire && (!idle || currentGen != ch.Generation || active == nil || ch.RunID == nil || *active != *ch.RunID ||
		row.Summary.State != "completed" || row.Stop) {
		for gen := range generations {
			blocked[gen] = "member_execution_unsettled"
		}
	} else if !idle && !archived {
		blocked[currentGen] = "member_execution_unsettled"
	}
	if !retire && (row.WorktreeState == "archiving" || row.WorktreeState == "restoring" || row.WorktreeState == "archived" && !archived) {
		for gen := range generations {
			blocked[gen] = "member_execution_unsettled"
		}
	}
	runs, err := b.Store.Runs(ctx, ch.Task.ID)
	if err != nil {
		return nil, err
	}
	seenRuns := make(map[ports.RunID]bool, len(runs))
	for _, run := range runs {
		id := run.Binding.RunID
		seenRuns[id] = true
		gen, known := currentGen, false
		for candidate, g := range generations {
			if g.runIDs[id] {
				if known && candidate != gen {
					return nil, contract.Error(ports.ErrInvalidEvidence, &ch.Task.ID)
				}
				gen, known = candidate, true
			}
		}
		if run.Preparation != nil && run.Preparation.Generation != nil {
			prepared := *run.Preparation.Generation
			if generations[prepared] == nil || known && prepared != gen {
				if terminal != nil {
					terminal.block("run_generation_unverified")
				}
				for candidate := range generations {
					blocked[candidate] = "run_generation_unverified"
				}
				continue
			}
			gen, known = prepared, true
		}
		if active != nil && id == *active {
			if known && gen != currentGen {
				if terminal != nil {
					terminal.block("run_generation_unverified")
				}
				for candidate := range generations {
					blocked[candidate] = "run_generation_unverified"
				}
				continue
			}
			gen, known = currentGen, true
		}
		history, err := store.ReadDescendantHistory(ctx, ch.Task.ID, id)
		if err != nil {
			return nil, err
		}
		if !known && len(history.Observations) > 0 {
			sample := history.Observations[0]
			if sample.Task == ch.Task.ID && sample.Parent == c.snapshot.Task.ID && sample.Run == id && generations[sample.Generation] != nil {
				gen, known = sample.Generation, true
			}
		}
		if terminal != nil {
			g := generations[gen]
			if !known || run.Outcome == nil || g.outcomes[id] != "" && *run.Outcome != g.outcomes[id] ||
				active != nil && id == *active && *run.Outcome != "completed" {
				terminal.block("terminal_run_evidence_unverified")
			} else if reason := terminal.verifyRun(ch.Task, gen, g.spec, run, history); reason != "" {
				terminal.block(reason)
			} else if known, err := terminal.store.ParentCleanupRunKnown(ctx, ch.Task.ID, &id); err != nil || !known {
				terminal.block("terminal_run_evidence_unverified")
			}
		}
		result := generations[gen].runCleanup[id]
		evidence, reason := cleanupRunActivity(ctx, inspector, c.snapshot.Task.ID, ch.Task.ID, gen, run, result, history, retire)
		if known {
			generations[gen].descendants = append(generations[gen].descendants, evidence)
			if retire && reason == "" && slices.Contains(evidence.Gaps, "legacy_sample_incomplete") {
				generations[gen].legacyPartial = true
			}
		}
		if reason == "" {
			continue
		}
		if known {
			if blocked[gen] == "" {
				blocked[gen] = reason
			}
		} else {
			for candidate := range generations {
				if blocked[candidate] == "" {
					blocked[candidate] = reason
				}
				generations[candidate].descendants = append(generations[candidate].descendants, evidence)
			}
		}
	}
	for gen, g := range generations {
		for id := range g.runIDs {
			if !seenRuns[id] {
				blocked[gen] = "execution_ledger_unavailable"
				if terminal != nil {
					terminal.block("execution_ledger_unavailable")
				}
			}
		}
	}
	return blocked, nil
}

type cleanupExecution func() ports.ParentCleanupWorktree

func (e *Engine) cleanupOne(ctx context.Context, c *checkpoint, store cleanupStore, git *gitops.Repository,
	w cleanupWorktree, saved ports.ParentCleanupWorktree, block string, confirm bool) (ports.ParentCleanupWorktree, bool) {
	entry, show, execute := e.previewCleanup(ctx, c, store, git, w, saved, block, nil)
	if confirm && execute != nil {
		return execute(), true
	}
	return entry, show
}

func (e *Engine) previewCleanup(ctx context.Context, c *checkpoint, store cleanupStore, git *gitops.Repository,
	w cleanupWorktree, saved ports.ParentCleanupWorktree, block string, retirement *cleanupRetirement) (ports.ParentCleanupWorktree, bool, cleanupExecution) {
	entry := w.ParentCleanupWorktree
	historyRetirement := retirement != nil && retirement.history != nil
	entry.Action = "keep"
	if w.current != nil && w.current.WorktreeState == "archived" && retirement == nil {
		entry.Reason = "member_archive_unverified"
		if w.archived {
			entry.Action, entry.Reason = "already_archived", "member_execution_archived"
		}
		return entry, true, nil
	}
	var checkUse func(context.Context, string) error
	if retirement != nil {
		checkUse = retirement.checkUse
	} else if w.terminal != nil {
		checkUse = platform.CheckCheckoutUse
	}
	if saved.Receipt != nil {
		if !sameCleanupWorktree(saved, entry) || saved.Receipt.Version != 1 ||
			saved.Receipt.State != "removed" && saved.Receipt.State != "prepared" {
			entry.Reason = "receipt_binding_changed"
			return entry, true, nil
		}
		entry.Receipt = saved.Receipt
		if retirement != nil && (saved.HistoryRetirement != nil) != historyRetirement ||
			historyRetirement && saved.HistoryRetirement != nil &&
				(retirement.history.Actor != saved.HistoryRetirement.Actor || retirement.history.Reason != saved.HistoryRetirement.Reason) {
			entry.Reason = "use_original_cleanup_command"
			return entry, true, nil
		}
		entry.PriorRetirements = saved.PriorRetirements
		if saved.Receipt.State == "prepared" && (saved.RetirementToken != "") != (retirement != nil) {
			entry.Reason = "use_original_cleanup_command"
			return entry, true, nil
		}
		if saved.Receipt.State == "prepared" && saved.Recheck != "" && w.terminal == nil {
			entry.Reason = "terminal_recheck_unverified"
			return entry, true, nil
		}
		if saved.Receipt.State == "prepared" && w.terminal != nil && !slices.Equal(saved.Products, entry.Products) {
			entry.Reason = "prepared_product_binding_changed"
			return entry, true, nil
		}
	}
	snapshot, err := git.InspectCleanup(ctx, w.worktree)
	entry.Head, entry.Changes, entry.Committed = snapshot.Head, snapshot.Changes, snapshot.Committed
	if err != nil || w.invalid {
		entry.Reason = "checkout_unverified"
		if err != nil {
			entry.Reason = err.Error()
		}
		return entry, true, nil
	}
	if !snapshot.Present {
		if snapshot.PrunableHead != "" &&
			(checkUse == nil || saved.Receipt == nil || saved.Receipt.State != "prepared" || saved.Receipt.Registration == nil) {
			entry.Reason = "checkout_has_unverified_prunable_registration"
			return entry, true, nil
		}
		if saved.Receipt == nil {
			if w.current != nil {
				entry.Reason = "checkout_absent_without_archive"
				return entry, true, nil
			}
			return entry, false, nil
		}
		entry = saved
		if saved.Receipt.State == "removed" {
			if saved.Recheck == "" && retirement == nil {
				entry.Descendants = w.Descendants
			}
			return entry, true, nil
		}
		entry.Action = "finish_removal_receipt"
		if historyRetirement {
			if _, err := gitops.CheckRetirementCommits(ctx, w.worktree, saved.Head, cleanupCommits(saved)); err != nil {
				entry.Action, entry.Reason, entry.RetirementToken = "keep", ports.RetirementReason(err), ""
				return entry, true, nil
			}
		}
		if retirement == nil {
			entry.Descendants = w.Descendants
			entry.Recheck = ""
		}
		if block != "" {
			entry.Action, entry.Reason = "keep", block
			entry.RetirementToken = ""
			return entry, true, nil
		}
		if retirement != nil && w.unbound {
			entry.Action, entry.Reason, entry.RetirementToken = "keep", "checkout_has_no_frozen_execution_binding", ""
			return entry, true, nil
		}
		if retirement != nil || checkUse != nil {
			err = git.VerifyCleanupArchive(ctx, w.worktree, c.snapshot.Task.ID, saved.Receipt.Archive, saved.Head, saved.Receipt.Contents, cleanupCommits(saved))
		}
		if err == nil && checkUse != nil {
			_, err = git.RecoverCleanupRemoval(ctx, w.worktree, saved.Head, saved.Receipt.Registration, cleanupRecoveryKey(saved), checkUse, false)
		}
		if err != nil {
			entry.Action, entry.Reason, entry.RetirementToken = "keep", err.Error(), ""
			if retirement == nil {
				return entry, true, func() ports.ParentCleanupWorktree {
					entry.Action = "retry"
					return entry
				}
			}
			return entry, true, nil
		}
		if w.terminal != nil {
			markTerminalRecheck(&entry)
		}
		return entry, true, func() ports.ParentCleanupWorktree {
			var parked string
			err := markCleanupRemoval(ctx, store, w, entry, func() error {
				if err := git.VerifyCleanupArchive(ctx, w.worktree, c.snapshot.Task.ID, saved.Receipt.Archive, saved.Head, saved.Receipt.Contents, cleanupCommits(saved)); err != nil {
					return err
				}
				if err := w.recheckProcesses(ctx); err != nil {
					return err
				}
				var err error
				parked, err = git.RecoverCleanupRemoval(ctx, w.worktree, saved.Head, saved.Receipt.Registration, cleanupRecoveryKey(saved), checkUse, true)
				return err
			})
			if err == nil {
				receipt := *entry.Receipt
				receipt.QuarantinedRegistration = parked
				entry.Receipt = &receipt
				entry, err = e.finishCleanup(ctx, c, entry)
			}
			if err != nil {
				entry.Action, entry.Reason = "retry", err.Error()
			}
			return entry
		}
	}
	if saved.Receipt != nil && saved.Receipt.State == "removed" || w.current != nil && w.current.WorktreeState == "removed" {
		entry.Reason = "checkout_reappeared_after_removal"
		return entry, true, nil
	}
	rearchive := saved.Receipt != nil && (snapshot.Head != saved.Head || snapshot.Digest != saved.Receipt.Contents)
	if rearchive && retirement == nil {
		entry.Reason = "checkout_changed_after_archive"
		return entry, true, nil
	}
	if w.unbound {
		entry.Reason = "checkout_has_no_frozen_execution_binding"
		return entry, true, nil
	}
	if block != "" {
		entry.Reason = block
		return entry, true, nil
	}
	var main ports.GitOID
	if historyRetirement {
		// A cleanup archive preserves bytes, but retirement also requires the
		// authoritative task product to still match the reviewed checkout.
		if w.current != nil && w.current.Product != nil {
			product, err := git.Snapshot(ctx, w.worktree)
			if err != nil || product.ID != w.current.Product.ID || product.Base != w.current.Product.Base {
				entry.Reason = "product_binding_unverified"
				return entry, true, nil
			}
		}
		commits := make([]ports.GitOID, 0, len(entry.Products)+1)
		commits = append(commits, entry.Base)
		for _, p := range entry.Products {
			if p.Commit == "" {
				entry.Reason = "product_commit_unverified"
				return entry, true, nil
			}
			commits = append(commits, p.Commit)
		}
		main, err = gitops.CheckRetirement(ctx, w.worktree, snapshot, commits)
		if err != nil {
			entry.Reason = ports.RetirementReason(err)
			return entry, true, nil
		}
	}
	var retirementToken ports.SHA256
	var registration *ports.CleanupRegistration
	if checkUse != nil {
		if err := snapshot.CheckUse(ctx, w.worktree, checkUse); err != nil {
			entry.Reason = err.Error()
			return entry, true, nil
		}
		registered, err := snapshot.Registration(w.worktree)
		if err != nil {
			entry.Reason = err.Error()
			return entry, true, nil
		}
		registration = &registered
		if saved.Receipt != nil && saved.Receipt.Registration != nil && *saved.Receipt.Registration != registered {
			entry.Reason = "prepared_registration_changed"
			return entry, true, nil
		}
	}
	if retirement != nil {
		registered := *registration
		var predecessor ports.SHA256
		if rearchive {
			// An earlier authorization stays superseded even if its contents return.
			predecessor = saved.RetirementToken
		} else if n := len(saved.PriorRetirements); n > 0 {
			predecessor = saved.PriorRetirements[n-1].Token
		}
		retirementToken, err = cleanupRetirementToken(c, w, snapshot, registered, predecessor)
		if err == nil && historyRetirement {
			retirementToken, err = retirement.historyToken(w, snapshot, retirementToken, main)
		}
		if err != nil {
			entry.Reason = err.Error()
			return entry, true, nil
		}
		if !rearchive && saved.RetirementToken != "" && saved.RetirementToken != retirementToken {
			entry.Reason = "checkout_changed_since_review"
			return entry, true, nil
		}
	}
	parent := c.snapshot.Task.ID
	row := w.current
	for _, product := range entry.Products {
		if product.Commit == "" && row != nil && row.Product != nil && row.Product.ID == product.Product {
			current, err := git.Snapshot(ctx, w.worktree)
			if err != nil || current.ID != product.Product || current.Base != row.Product.Base {
				entry.Reason = "bound_product_cannot_be_retained"
				return entry, true, nil
			}
			continue
		}
		if err = git.KeepCleanupCommit(ctx, w.worktree.Task.Repository, parent, product.Commit, product.Tree, false); err != nil {
			entry.Reason = err.Error()
			return entry, true, nil
		}
	}
	entry.Action = "archive_and_remove"
	if w.terminal != nil {
		markTerminalRecheck(&entry)
	}
	entry.RetirementToken = retirementToken
	if historyRetirement {
		audit := *retirement.history
		audit.Token = retirementToken
		entry.HistoryRetirement = &audit
	}
	if rearchive {
		entry.Receipt = nil
	}
	return entry, true, func() ports.ParentCleanupWorktree {
		return e.executeCleanup(ctx, c, store, git, w, saved, entry, snapshot, registration, rearchive, historyRetirement, main, checkUse)
	}
}

func (e *Engine) executeCleanup(ctx context.Context, c *checkpoint, store cleanupStore, git *gitops.Repository,
	w cleanupWorktree, saved, entry ports.ParentCleanupWorktree, snapshot gitops.CleanupSnapshot,
	registration *ports.CleanupRegistration, rearchive, historyRetirement bool, main ports.GitOID,
	checkUse func(context.Context, string) error) ports.ParentCleanupWorktree {
	parent := c.snapshot.Task.ID
	entry.Products = slices.Clone(entry.Products)
	for i, p := range entry.Products {
		if p.Commit != "" {
			continue
		}
		retained, err := git.RetainProduct(ctx, w.worktree, p.Product, false)
		if err != nil || retained.Commit == nil || retained.Tree == nil {
			entry.Action, entry.Reason = "keep", "bound_product_cannot_be_retained"
			return entry
		}
		p.Commit, p.Tree = *retained.Commit, *retained.Tree
		if err := git.KeepCleanupCommit(ctx, w.worktree.Task.Repository, parent, p.Commit, p.Tree, false); err != nil {
			entry.Action, entry.Reason = "keep", err.Error()
			return entry
		}
		entry.Products[i] = p
	}
	commits := cleanupCommits(entry)
	path, err := git.ArchiveCleanup(ctx, w.worktree, parent, snapshot, commits)
	if err == nil {
		for _, commit := range commits {
			if err = git.KeepCleanupCommit(ctx, w.worktree.Task.Repository, parent, commit, "", true); err != nil {
				break
			}
		}
	}
	if err == nil {
		if rearchive {
			entry.PriorRetirements = append(slices.Clone(saved.PriorRetirements), ports.ParentCleanupRetirement{
				Head: saved.Head, Token: saved.RetirementToken, Receipt: *saved.Receipt,
			})
		}
		entry.Receipt = &ports.ParentCleanupReceipt{Version: 1, Archive: path, Contents: snapshot.Digest, State: "prepared", Registration: registration}
		err = e.saveCleanup(ctx, c, entry)
		if err != nil {
			entry.Receipt = saved.Receipt
			if rearchive {
				entry.Receipt = nil
			}
			entry.PriorRetirements = saved.PriorRetirements
		}
	}
	if err == nil {
		err = markCleanupRemoval(ctx, store, w, entry, func() error {
			if err := git.VerifyCleanupArchive(ctx, w.worktree, parent, entry.Receipt.Archive, entry.Head, entry.Receipt.Contents, commits); err != nil {
				return err
			}
			if err := w.recheckProcesses(ctx); err != nil {
				return err
			}
			if checkUse != nil {
				if err := snapshot.CheckUse(ctx, w.worktree, checkUse); err != nil {
					return err
				}
			}
			if historyRetirement {
				if err := store.(historyCheckoutExecution).VerifyRetirementExecution(ctx, w.Task); err != nil {
					return err
				}
				currentMain, err := gitops.CheckRetirementCommits(ctx, w.worktree, entry.Head, commits)
				if err != nil {
					return err
				}
				if currentMain != main {
					return contract.Error(ports.ErrBindingChanged, &entry.Task)
				}
				return git.RemoveRetiredCheckout(ctx, w.worktree, snapshot, *registration)
			}
			return git.RemoveArchivedCheckout(ctx, w.worktree, snapshot, registration)
		})
	}
	if err == nil {
		entry, err = e.finishCleanup(ctx, c, entry)
	}
	if err != nil {
		entry.Action, entry.Reason = "retry", err.Error()
	}
	return entry
}

func sameCleanupWorktree(a, b ports.ParentCleanupWorktree) bool {
	return a.ID == b.ID && a.Task == b.Task && a.Member == b.Member && a.Generation == b.Generation &&
		a.Kind == b.Kind && a.Repository == b.Repository && a.Path == b.Path && a.Branch == b.Branch && a.Base == b.Base
}

func cleanupCommits(entry ports.ParentCleanupWorktree) []ports.GitOID {
	commits := []ports.GitOID{entry.Head, entry.Base}
	for _, p := range entry.Products {
		if !slices.Contains(commits, p.Commit) {
			commits = append(commits, p.Commit)
		}
	}
	return commits
}

func markCleanupRemoval(ctx context.Context, store cleanupStore, w cleanupWorktree, entry ports.ParentCleanupWorktree, remove func() error) error {
	if w.terminal != nil && w.current == nil {
		return w.terminal.store.WithParentRelatedWorktreeRemoval(ctx, *w.related, remove)
	}
	if w.current == nil {
		return remove()
	}
	var product *ports.CleanupProduct
	if w.current.Product != nil {
		for _, p := range entry.Products {
			if p.Product == w.current.Product.ID && p.Commit != "" && (w.current.Product.Run.RunID == "" || p.Run == w.current.Product.Run.RunID) {
				product = &p
				break
			}
		}
	}
	return store.WithParentWorktreeRemoval(ctx, *w.current, w.Path, product, remove)
}

func (e *Engine) saveCleanup(ctx context.Context, c *checkpoint, entry ports.ParentCleanupWorktree) error {
	entries := record.Get[map[ports.TaskID]ports.ParentCleanupWorktree](c.state, cleanupReceipts)
	if entries == nil {
		entries = make(map[ports.TaskID]ports.ParentCleanupWorktree)
	}
	entries[entry.ID] = entry
	before := c.state[cleanupReceipts]
	if err := c.state.Set(cleanupReceipts, entries); err != nil {
		return err
	}
	if err := c.save(ctx, e.Authority, false); err != nil {
		c.state[cleanupReceipts] = before
		if before == nil {
			delete(c.state, cleanupReceipts)
		}
		return err
	}
	return nil
}

func (e *Engine) finishCleanup(ctx context.Context, c *checkpoint, entry ports.ParentCleanupWorktree) (ports.ParentCleanupWorktree, error) {
	finished := entry
	receipt := *entry.Receipt
	receipt.State = "removed"
	finished.Action, finished.Reason, finished.Receipt = "removed", "", &receipt
	if err := e.saveCleanup(ctx, c, finished); err != nil {
		return entry, err
	}
	return finished, nil
}

// Cleanup receipts fence resumption of the checkout generations being removed.
func (c *checkpoint) hasCurrentCleanup() bool {
	entries := record.Get[map[ports.TaskID]ports.ParentCleanupWorktree](c.state, cleanupReceipts)
	for _, entry := range entries {
		ch := c.child(entry.Member)
		if ch.Task.ID == entry.Task && ch.Generation == entry.Generation && entry.Receipt != nil {
			return true
		}
	}
	return false
}
