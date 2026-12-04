package parent

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

const cleanupReceipts = "worktree_cleanup"

type cleanupStore interface {
	ReadDescendantHistory(context.Context, ports.TaskID, ports.RunID) (ports.DescendantHistory, error)
	RuntimeIdle(context.Context, ports.TaskID, *ports.RunID) (bool, error)
	WithParentWorktreeRemoval(context.Context, ports.TaskRecord, string, *ports.CleanupProduct, func() error) error
}

type cleanupWorktree struct {
	ports.ParentCleanupWorktree
	worktree ports.Worktree
	current  *ports.TaskRecord
	unbound  bool
	invalid  bool
}

type cleanupGeneration struct {
	runCleanup    map[ports.RunID]ports.DescendantCleanup
	descendants   []ports.ParentDescendantEvidence
	repairs       []record.ConflictRepair
	runIDs        map[ports.RunID]bool
	legacyPartial bool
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
	if retirement != nil {
		if err := e.validateRetirementParent(ctx, c); err != nil {
			return out, err
		}
	}
	saved := record.Get[map[ports.TaskID]ports.ParentCleanupWorktree](c.state, cleanupReceipts)
	inspector := e.repair.inspect
	if retirement != nil {
		inspector = retirementInspector(ctx, inspector)
	}
	var reviewed []cleanupReview
	seen := make(map[ports.TaskID]bool)
	for _, name := range c.order {
		ch := c.child(name)
		if ch.Task.Node != nil || c.definitions[name].Execution != nil {
			return out, contract.Error(ports.ErrUnsupportedCapability, &id)
		}
		worktrees, generations, row, err := b.cleanupMember(ctx, c, ch, retirement != nil)
		if err != nil {
			return out, err
		}
		blocked, err := b.cleanupActivity(ctx, c, ch, row, generations, store, inspector, retirement != nil)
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
				if block == "" && (!g.legacyPartial || w.Kind == "repair") {
					block = "no_eligible_legacy_partial_checkout"
				}
				reviewed = append(reviewed, cleanupReview{worktree: w, saved: saved[w.ID], block: block})
				continue
			}
			result, show := e.cleanupOne(ctx, c, store, b.Git, w, saved[w.ID], blocked[w.Generation], confirm, nil)
			if show {
				result.Descendants = generations[w.Generation].descendants
				out.Worktrees = append(out.Worktrees, result)
			}
			if err := ctx.Err(); err != nil {
				return out, err
			}
		}
	}
	if retirement != nil {
		return e.retireReviewed(ctx, c, store, b.Git, out, reviewed, retirement)
	}
	return out, nil
}

func (b LocalBackend) cleanupMember(ctx context.Context, c *checkpoint, ch ports.ChildSnapshot, requireIntegrationBinding bool) ([]cleanupWorktree, map[ports.Generation]*cleanupGeneration, *ports.TaskRecord, error) {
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
			wt := ports.Worktree{Task: binding, Path: filepath.Join(b.Git.WorktreesDir, string(id)), Ref: "ato/" + string(id), Base: base}
			w = &cleanupWorktree{worktree: wt, ParentCleanupWorktree: ports.ParentCleanupWorktree{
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
			generations[gen] = g
		}
		run := record.Get[ports.RunID](entry, "run_id")
		if run != "" {
			g.runIDs[run] = true
		}
		if result := record.Get[*ports.DescendantCleanup](entry, "descendant_cleanup"); result != nil && run != "" && result.Run == run {
			g.runCleanup[run] = *result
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
		if artifact := record.Get[record.Object](entry, "artifact"); artifact != nil {
			p := cleanupProduct(artifact, gen)
			execution.invalid = execution.invalid || !validCleanupProduct(p) || p.Task != ch.Task.ID || p.Generation != gen
			execution.Products = appendCleanupProduct(execution.Products, p)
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
			for _, dep := range record.Get[[]record.Object](manifest, "dependencies") {
				p := cleanupProduct(dep, 0)
				upstream := c.child(record.Get[string](dep, "node"))
				integration.invalid = integration.invalid || !validCleanupProduct(p) || upstream.Task.ID != p.Task || p.Generation > upstream.Generation
				integration.Products = appendCleanupProduct(integration.Products, p)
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
	generations map[ports.Generation]*cleanupGeneration, store cleanupStore, inspector ports.ProcessInspector, retire bool) (map[ports.Generation]string, error) {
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
	if retire && (!idle || currentGen != ch.Generation || active == nil || ch.RunID == nil || *active != *ch.RunID ||
		row.Summary.State != "completed" || row.Stop) {
		for gen := range generations {
			blocked[gen] = "member_execution_unsettled"
		}
	} else if !idle {
		blocked[currentGen] = "member_execution_unsettled"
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
				for candidate := range generations {
					blocked[candidate] = "run_generation_unverified"
				}
				continue
			}
			gen, known = prepared, true
		}
		if active != nil && id == *active {
			if known && gen != currentGen {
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
			}
		}
	}
	return blocked, nil
}

func (e *Engine) cleanupOne(ctx context.Context, c *checkpoint, store cleanupStore, git *gitops.Repository,
	w cleanupWorktree, saved ports.ParentCleanupWorktree, block string, confirm bool, retirement *cleanupRetirement) (ports.ParentCleanupWorktree, bool) {
	entry := w.ParentCleanupWorktree
	entry.Action = "keep"
	if saved.Receipt != nil {
		if !sameCleanupWorktree(saved, entry) || saved.Receipt.Version != 1 ||
			saved.Receipt.State != "removed" && saved.Receipt.State != "prepared" {
			entry.Reason = "receipt_binding_changed"
			return entry, true
		}
		entry.Receipt = saved.Receipt
		entry.PriorRetirements = saved.PriorRetirements
		if saved.Receipt.State == "prepared" && (saved.RetirementToken != "") != (retirement != nil) {
			entry.Reason = "use_original_cleanup_command"
			return entry, true
		}
	}
	snapshot, err := git.InspectCleanup(ctx, w.worktree)
	entry.Head, entry.Changes, entry.Committed = snapshot.Head, snapshot.Changes, snapshot.Committed
	if err != nil || w.invalid {
		entry.Reason = "checkout_unverified"
		if err != nil {
			entry.Reason = err.Error()
		}
		return entry, true
	}
	if !snapshot.Present {
		if snapshot.PrunableHead != "" &&
			(retirement == nil || saved.Receipt == nil || saved.Receipt.State != "prepared" || saved.Receipt.Registration == nil) {
			entry.Reason = "checkout_has_unverified_prunable_registration"
			return entry, true
		}
		if saved.Receipt == nil {
			if w.current != nil {
				entry.Reason = "checkout_absent_without_archive"
				return entry, true
			}
			return entry, false
		}
		entry = saved
		if saved.Receipt.State == "removed" {
			return entry, true
		}
		entry.Action = "finish_removal_receipt"
		if block != "" {
			entry.Action, entry.Reason = "keep", block
			entry.RetirementToken = ""
			return entry, true
		}
		if retirement != nil && w.unbound {
			entry.Action, entry.Reason, entry.RetirementToken = "keep", "checkout_has_no_frozen_execution_binding", ""
			return entry, true
		}
		if retirement != nil || confirm {
			err = git.VerifyCleanupArchive(ctx, w.worktree, c.snapshot.Task.ID, saved.Receipt.Archive, saved.Head, saved.Receipt.Contents, cleanupCommits(saved))
		}
		var checkUse func(context.Context, string) error
		if retirement != nil {
			checkUse = retirement.checkUse
			if err == nil && !confirm {
				_, err = git.RecoverCleanupRemoval(ctx, w.worktree, saved.Head, saved.Receipt.Registration, saved.RetirementToken, checkUse, false)
			}
		}
		if err != nil && !confirm {
			entry.Action, entry.Reason, entry.RetirementToken = "keep", err.Error(), ""
			return entry, true
		}
		if confirm {
			var parked string
			if err == nil {
				err = markCleanupRemoval(ctx, store, w, entry, func() error {
					var err error
					parked, err = git.RecoverCleanupRemoval(ctx, w.worktree, saved.Head, saved.Receipt.Registration, saved.RetirementToken, checkUse, true)
					return err
				})
			}
			if err == nil {
				receipt := *entry.Receipt
				receipt.QuarantinedRegistration = parked
				entry.Receipt = &receipt
				entry, err = e.finishCleanup(ctx, c, entry)
			}
			if err != nil {
				entry.Action, entry.Reason = "retry", err.Error()
			}
		}
		return entry, true
	}
	if saved.Receipt != nil && saved.Receipt.State == "removed" || w.current != nil && w.current.WorktreeState == "removed" {
		entry.Reason = "checkout_reappeared_after_removal"
		return entry, true
	}
	rearchive := saved.Receipt != nil && (snapshot.Head != saved.Head || snapshot.Digest != saved.Receipt.Contents)
	if rearchive && retirement == nil {
		entry.Reason = "checkout_changed_after_archive"
		return entry, true
	}
	if w.unbound {
		entry.Reason = "checkout_has_no_frozen_execution_binding"
		return entry, true
	}
	if block != "" {
		entry.Reason = block
		return entry, true
	}
	var retirementToken ports.SHA256
	var registration *ports.CleanupRegistration
	if retirement != nil {
		if err := snapshot.CheckUse(ctx, w.worktree, retirement.checkUse); err != nil {
			entry.Reason = err.Error()
			return entry, true
		}
		registered, err := snapshot.Registration(w.worktree)
		if err != nil {
			entry.Reason = err.Error()
			return entry, true
		}
		registration = &registered
		if saved.Receipt != nil && saved.Receipt.Registration != nil && *saved.Receipt.Registration != registered {
			entry.Reason = "prepared_registration_changed"
			return entry, true
		}
		var predecessor ports.SHA256
		if rearchive {
			// An earlier authorization stays superseded even if its contents return.
			predecessor = saved.RetirementToken
		} else if n := len(saved.PriorRetirements); n > 0 {
			predecessor = saved.PriorRetirements[n-1].Token
		}
		retirementToken, err = cleanupRetirementToken(c, w, snapshot, registered, predecessor)
		if err != nil {
			entry.Reason = err.Error()
			return entry, true
		}
		if !rearchive && saved.RetirementToken != "" && saved.RetirementToken != retirementToken ||
			confirm && !retirement.confirmations[retirementToken] {
			entry.Reason = "checkout_changed_since_review"
			return entry, true
		}
	}
	parent := c.snapshot.Task.ID
	row := w.current
	for i, product := range entry.Products {
		if product.Commit == "" && row != nil && row.Product != nil && row.Product.ID == product.Product {
			current, err := git.Snapshot(ctx, w.worktree)
			if err != nil || current.ID != product.Product || current.Base != row.Product.Base {
				entry.Reason = "bound_product_cannot_be_retained"
				return entry, true
			}
			if !confirm {
				continue
			}
			p, err := git.RetainProduct(ctx, w.worktree, product.Product, false)
			if err != nil || p.Commit == nil || p.Tree == nil {
				entry.Reason = "bound_product_cannot_be_retained"
				return entry, true
			}
			product.Commit, product.Tree = *p.Commit, *p.Tree
			entry.Products[i] = product
		}
		if err = git.KeepCleanupCommit(ctx, w.worktree.Task.Repository, parent, product.Commit, product.Tree, false); err != nil {
			entry.Reason = err.Error()
			return entry, true
		}
	}
	entry.Action = "archive_and_remove"
	entry.RetirementToken = retirementToken
	if rearchive {
		entry.Receipt = nil
	}
	if !confirm {
		return entry, true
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
			if retirement != nil {
				if err := snapshot.CheckUse(ctx, w.worktree, retirement.checkUse); err != nil {
					return err
				}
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
	return entry, true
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
