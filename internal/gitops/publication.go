package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

func delta(before, after entries) []ports.DiffFile {
	names := make(map[string]bool, len(before)+len(after))
	for name := range before {
		names[name] = true
	}
	for name := range after {
		names[name] = true
	}
	rows := make([]ports.DiffFile, 0)
	for _, name := range sortedKeys(names) {
		old, had := before[name]
		now, has := after[name]
		if old == now {
			continue
		}
		status := "M"
		if !had {
			status = "A"
		}
		if !has {
			status = "D"
		}
		rows = append(rows, ports.DiffFile{Path: name, Status: status})
	}
	return rows
}

type GuardrailViolation struct{ Rule, Path, Change string }

func GuardrailViolations(rules ports.Guardrails, rows []ports.DiffFile) []GuardrailViolation {
	violations := make([]GuardrailViolation, 0)
	for _, row := range rows {
		for _, rule := range []struct {
			name string
			dirs []string
		}{
			{"forbid_delete_paths", rules.ForbidDeletePaths}, {"protected_paths", rules.ProtectedPaths},
		} {
			if rule.name == "forbid_delete_paths" && row.Status != "D" {
				continue
			}
			for _, prefix := range rule.dirs {
				if row.Path == prefix || strings.HasPrefix(row.Path, prefix+"/") {
					change := map[string]string{"A": "added", "D": "deleted", "M": "modified"}[row.Status]
					violations = append(violations, GuardrailViolation{rule.name, row.Path, change})
					break
				}
			}
			if len(violations) >= 200 {
				return violations
			}
		}
	}
	return violations
}

func commitTree(ctx context.Context, wt string, env []string, tree, parent ports.GitOID, msg string, deterministic bool) (ports.GitOID, error) {
	return commitTreeParents(ctx, wt, env, tree, []ports.GitOID{parent}, msg, deterministic)
}

func commitTreeParents(ctx context.Context, wt string, env []string, tree ports.GitOID, parents []ports.GitOID, msg string, deterministic bool) (ports.GitOID, error) {
	env = append(append([]string(nil), env...), "GIT_AUTHOR_NAME=ATO Host", "GIT_AUTHOR_EMAIL=ato-host@local",
		"GIT_COMMITTER_NAME=ATO Host", "GIT_COMMITTER_EMAIL=ato-host@local")
	if deterministic {
		env = append(env, "GIT_AUTHOR_DATE=2000-01-01T00:00:00+00:00", "GIT_COMMITTER_DATE=2000-01-01T00:00:00+00:00")
	}
	args := []string{"-c", "commit.gpgsign=false", "commit-tree", string(tree)}
	for _, parent := range parents {
		args = append(args, "-p", string(parent))
	}
	commit, err := gitText(ctx, wt, env, append(args, "-m", msg)...)
	return ports.GitOID(commit), err
}

// The receipt persists the candidate OID. Binding the publication protocol to
// that immutable object survives a restore that omits the private landing refs.
const landingTrailer = "ATO-Publication: primary-branch-v1"

func completionMessage(task ports.TaskID, run ports.RunID, product ports.ProductID) string {
	return fmt.Sprintf("Complete ATO task %s\n\nVerified run: %s\nProduct: %s", task, run, product)
}

func (r *Repository) PrepareCommit(ctx context.Context, wt ports.Worktree, c ports.GitCandidate) (ports.GitCandidate, error) {
	spec, err := r.policy(ctx, wt)
	if err != nil {
		return c, err
	}
	if !spec.Contract.CommitOnCompletion || wt.Task.Kind != ports.StandaloneTask {
		return c, failure(ports.ErrHostGitScopeUnsupported, "host finalization was not enabled for this standalone task")
	}
	if c.Run.Task.ID != wt.Task.ID || c.Run.Task.Repository.Key != wt.Task.Repository.Key || c.Run.RunID == "" ||
		c.Product.Base != wt.Base || c.Product.Branch != wt.Ref || c.Product.Run.RunID != c.Run.RunID ||
		(c.Ref != "" && c.Ref != branchRef(taskID(wt.Task))) {
		return c, failure(ports.ErrBindingChanged, "candidate, task and verified product differ")
	}
	observed, err := r.branchHead(ctx, wt)
	if err != nil {
		return c, err
	}
	plan, err := r.readLandingRepair(wt, activeLandingRepair)
	if err != nil {
		return c, err
	}
	expected := wt.Base
	if plan != nil {
		expected = plan.TaskHead
		if err = r.RequireLandingResolution(ctx, wt); err != nil {
			return c, err
		}
	}
	if observed != expected || c.Expected != "" && c.Expected != expected {
		return c, failure(ports.ErrHostGitConflict, "task branch differs from the frozen base")
	}
	evidence, err := r.publicationRaw(ctx, wt, spec.SharedEnvironmentLinks, false, nil)
	if err != nil {
		return c, err
	}
	if evidence.id != c.Product.ID {
		return c, failure(ports.ErrProductChanged, "verified product changed")
	}
	if len(GuardrailViolations(spec.Guardrails, delta(evidence.baseline, evidence.entries))) != 0 {
		return c, failure(ports.ErrGuardrailViolation, "raw product violates frozen guardrails")
	}
	written, err := r.publicationRaw(ctx, wt, spec.SharedEnvironmentLinks, true, evidence.entries)
	if err != nil {
		return c, err
	}
	if written.id != evidence.id || !maps.Equal(written.entries, evidence.entries) {
		return c, failure(ports.ErrProductChanged, "raw product changed while writing Git objects")
	}
	tree, err := writeTree(ctx, wt.Path, written.env, written.entries)
	if err != nil {
		return c, err
	}
	commit := expected
	if plan != nil && plan.Round > 0 || !maps.Equal(written.baseline, written.entries) {
		msg := completionMessage(taskID(wt.Task), c.Run.RunID, c.Product.ID) + "\n" + landingTrailer
		commit, err = commitTree(ctx, wt.Path, written.env, tree, expected, msg, true)
		if err != nil {
			return c, err
		}
	}
	c.Ref, c.Expected, c.Tree, c.Commit = branchRef(taskID(wt.Task)), expected, tree, commit
	if plan != nil {
		if err := r.writeLandingRepair(wt, string(c.Commit)+".repair", *plan); err != nil {
			return c, err
		}
	}
	return c, nil
}

func (r *Repository) candidate(ctx context.Context, c ports.GitCandidate) (ports.Worktree, ports.FrozenSpec, error) {
	task := c.Run.Task
	wt, err := r.ExpectedWorktree(task, c.Product.Base)
	if err != nil {
		return wt, ports.FrozenSpec{}, err
	}
	if c.Ref != branchRef(taskID(task)) || c.Product.Branch != wt.Ref || c.Product.Run.RunID != c.Run.RunID ||
		c.Run.RunID == "" || !oidPattern.MatchString(string(c.Commit)) || !oidPattern.MatchString(string(c.Tree)) {
		return wt, ports.FrozenSpec{}, failure(ports.ErrInvalidEvidence, "invalid publication candidate binding")
	}
	if _, err := r.Verify(ctx, wt); err != nil {
		return wt, ports.FrozenSpec{}, err
	}
	spec, err := r.policy(ctx, wt)
	if err != nil {
		return wt, spec, err
	}
	if !spec.Contract.CommitOnCompletion || wt.Task.Kind != ports.StandaloneTask {
		return wt, spec, failure(ports.ErrHostGitScopeUnsupported, "host finalization was not enabled for this standalone task")
	}
	if spec.Repo.Root != wt.Task.Repository.Root {
		return wt, spec, failure(ports.ErrBindingChanged, "primary checkout differs from the frozen repository")
	}
	active, err := r.readLandingRepair(wt, activeLandingRepair)
	if err != nil {
		return wt, spec, err
	}
	plan, err := r.candidateLandingRepair(wt, c)
	if err != nil {
		return wt, spec, err
	}
	if active != nil && (plan == nil || !active.Applied || active.Target != plan.Target || active.Ref != plan.Ref ||
		active.Local != plan.Local || active.Remote != plan.Remote || active.Origin != plan.Origin || active.Round != plan.Round || active.TaskHead != c.Expected) {
		return wt, spec, failure(ports.ErrInvalidEvidence, "publication candidate differs from the active repair witness")
	}
	if c.Expected != c.Product.Base {
		if plan == nil || plan.TaskHead != c.Expected || plan.Round == 0 {
			return wt, spec, failure(ports.ErrInvalidEvidence, "verified repair does not own the expected task ref")
		}
		if descends, err := ancestor(ctx, wt.Path, c.Product.Base, c.Expected); err != nil || !descends {
			return wt, spec, failure(ports.ErrInvalidEvidence, "repair task ref does not descend from the frozen base")
		}
	}
	fields, err := gitText(ctx, wt.Path, nil, "rev-list", "--parents", "-n", "1", string(c.Commit))
	parts := strings.Fields(fields)
	if err != nil || len(parts) < 1 || parts[0] != string(c.Commit) || c.Commit != c.Expected && (len(parts) != 2 || parts[1] != string(c.Expected)) {
		return wt, spec, failure(ports.ErrInvalidEvidence, "publication candidate has unexpected ancestry")
	}
	tree, err := gitText(ctx, wt.Path, nil, "rev-parse", "--verify", string(c.Commit)+"^{tree}")
	if err != nil || tree != string(c.Tree) {
		return wt, spec, failure(ports.ErrInvalidEvidence, "publication candidate has an unexpected tree")
	}
	return wt, spec, nil
}

// Legacy completed receipts identify the verified task commit. Pending and
// blocked receipts still need the full automatic landing during recovery.
func completedTaskReceipt(c ports.GitCandidate) bool {
	var product struct {
		Receipt struct {
			State   string          `json:"state"`
			Product ports.ProductID `json:"product_id"`
			Commit  ports.GitOID    `json:"commit"`
			Run     ports.RunID     `json:"run_id"`
			Branch  string          `json:"branch"`
		} `json:"host_finalization"`
	}
	if json.Unmarshal(c.Product.Document, &product) != nil {
		return false
	}
	r := product.Receipt
	return r.State == "completed" && r.Commit == c.Commit && r.Product == c.Product.ID &&
		r.Run == c.Run.RunID && "refs/heads/"+r.Branch == c.Ref
}

func (r *Repository) ReconcileRef(ctx context.Context, c ports.GitCandidate) (ports.GitPublication, error) {
	pub := ports.GitPublication{Candidate: c, State: ports.EffectUnknown}
	// Cleanup can retire the checkout after a known publication. Reconciliation
	// still requires the original checkout binding until settlement.
	wt, spec, err := r.candidate(ctx, c)
	if err != nil {
		return pub, err
	}
	head, err := r.branchHead(ctx, wt)
	if err != nil {
		return pub, err
	}
	pub.RefHead = &head
	switch head {
	case c.Commit:
		if c.Commit != c.Expected {
			target, err := r.readLanding(ctx, wt, c, false)
			if err != nil {
				return pub, err
			}
			if !target.landed || !target.witnessed || target.pending != "" {
				pub.State = ports.EffectPrepared
				return pub, nil
			}
		}
		if spec.PushEnabled() {
			pub.Landing, err = r.PushReceipt(c)
			if err != nil {
				return pub, err
			}
			if pub.Landing == nil {
				pub.State = ports.EffectPrepared
				return pub, nil
			}
			if pub.Landing.Push == "failed" {
				code := ports.ErrHostPushFailed
				if pub.Landing.NonFastForward {
					code = ports.ErrLandingRepairRequired
				}
				pub.State, pub.Reason = ports.EffectRejected, &code
				return pub, failure(code, "the publication push failed")
			}
		}
		pub.State = ports.EffectApplied
	case c.Expected:
		pub.State = ports.EffectPrepared
	default:
		code := ports.ErrHostGitConflict
		pub.State, pub.Reason = ports.EffectRejected, &code
		return pub, failure(code, "task branch moved outside the publication intent")
	}
	return pub, nil
}

func (r *Repository) PublishRefCAS(ctx context.Context, c ports.GitCandidate) (ports.GitPublication, error) {
	return r.PublishWithFence(ctx, c, func(context.Context) error { return nil })
}

// PublishWithFence is called inside the durable owner, STOP and input fence.
// check revalidates that fence around the bounded ref effect.
func (r *Repository) PublishWithFence(ctx context.Context, c ports.GitCandidate, check func(context.Context) error) (ports.GitPublication, error) {
	pub := ports.GitPublication{Candidate: c, State: ports.EffectUnknown}
	if check == nil {
		return pub, failure(ports.ErrInvalidEvidence, "publication fence callback is unavailable")
	}
	wt, spec, err := r.candidate(ctx, c)
	if err != nil {
		return pub, err
	}
	head, err := r.branchHead(ctx, wt)
	if err != nil {
		return pub, err
	}
	pub.RefHead = &head
	if head != c.Expected && head != c.Commit {
		code := ports.ErrHostGitConflict
		pub.State, pub.Reason = ports.EffectRejected, &code
		return pub, failure(code, "task branch moved outside the publication intent")
	}
	verify := func() error {
		snapshot, err := r.publicationRaw(ctx, wt, spec.SharedEnvironmentLinks, false, nil)
		if err != nil {
			return err
		}
		if snapshot.id != c.Product.ID {
			return failure(ports.ErrProductChanged, "verified product changed")
		}
		if len(GuardrailViolations(spec.Guardrails, delta(snapshot.baseline, snapshot.entries))) != 0 {
			return failure(ports.ErrGuardrailViolation, "raw product violates frozen guardrails")
		}
		return nil
	}
	if err = check(ctx); err != nil {
		return pub, err
	}
	if err = verify(); err != nil {
		return pub, err
	}
	if err = check(ctx); err != nil {
		return pub, err
	}
	if head != c.Commit {
		_, err = git(ctx, wt.Path, nil, nil, "update-ref", "--no-deref", c.Ref, string(c.Commit), string(c.Expected))
		if err != nil {
			current, readErr := r.branchHead(ctx, wt)
			if readErr != nil || current == c.Expected {
				return pub, errors.Join(failure(ports.ErrHostGitFailed, "unable to witness the ref update"), readErr)
			}
			if current != c.Commit {
				code := ports.ErrHostGitConflict
				pub.RefHead, pub.State, pub.Reason = &current, ports.EffectRejected, &code
				return pub, failure(code, "task branch moved outside the publication intent")
			}
		}
	}
	if err = check(ctx); err != nil {
		return pub, err
	}
	head, err = r.branchHead(ctx, wt)
	if err != nil {
		return pub, err
	}
	pub.RefHead = &head
	if head != c.Commit {
		return pub, failure(ports.ErrHostGitConflict, "candidate is no longer the task branch head")
	}
	if err = verify(); err != nil {
		return pub, err
	}
	if err = check(ctx); err != nil {
		return pub, err
	}
	if c.Commit != c.Expected {
		if !completedTaskReceipt(c) {
			if err := r.recordLandingProtocol(wt, c); err != nil {
				return pub, err
			}
		}
		if err := r.landProduct(ctx, wt, c, spec.Guardrails, false, check); err != nil {
			var api *ports.APIError
			if errors.As(err, &api) && (api.Code == ports.ErrHostGitConflict || api.Code == ports.ErrGuardrailViolation || api.Code == ports.ErrLandingRepairRequired) {
				pub.State, pub.Reason = ports.EffectRejected, &api.Code
			}
			return pub, err
		}
		if err := check(ctx); err != nil {
			return pub, err
		}
	}
	if spec.PushEnabled() {
		receipt, err := r.landingReceipt(ctx, wt, c, false, true)
		pub.Landing = &receipt
		if receipt.Push != "" && ctx.Err() == nil {
			if saveErr := r.savePushReceipt(c, receipt); saveErr != nil {
				return pub, saveErr
			}
		}
		if err != nil {
			if ctx.Err() == nil && receipt.Push == "failed" {
				code := ports.ErrHostPushFailed
				if receipt.NonFastForward {
					code = ports.ErrLandingRepairRequired
				}
				pub.State, pub.Reason = ports.EffectRejected, &code
			}
			return pub, err
		}
	}
	pub.State = ports.EffectApplied
	return pub, nil
}

// RetainProduct creates the original content-bound workflow commit without
// moving HEAD, or publishes the cleanup commit to the current task branch by CAS.
func (r *Repository) RetainProduct(ctx context.Context, wt ports.Worktree, expected ports.ProductID, updateBranch bool) (ports.Product, error) {
	product, err := r.Snapshot(ctx, wt)
	if err != nil {
		return product, err
	}
	if product.ID != expected {
		return product, failure(ports.ErrProductChanged, "product changed before retention")
	}
	spec, err := r.policy(ctx, wt)
	if err != nil {
		return product, err
	}
	if spec.Contract.CommitOnCompletion {
		head, err := r.branchHead(ctx, wt)
		if err != nil {
			return product, err
		}
		raw, err := r.publicationRaw(ctx, wt, spec.SharedEnvironmentLinks, false, nil)
		if err != nil {
			return product, err
		}
		if raw.id != expected {
			return product, failure(ports.ErrProductChanged, "raw product changed before retention")
		}
		data, err := git(ctx, wt.Path, raw.env, nil, "ls-tree", "-rz", "--full-tree", string(head))
		if err != nil {
			return product, err
		}
		committed, err := readEntries(data, false)
		if err != nil {
			return product, err
		}
		if !maps.Equal(raw.entries, committed) {
			return product, failure(ports.ErrHostFinalizationPending, "task branch does not contain the selected raw product")
		}
		id, err := gitText(ctx, wt.Path, raw.env, "rev-parse", "--verify", string(head)+"^{tree}")
		if err != nil {
			return product, err
		}
		tree := ports.GitOID(id)
		product.Tree, product.Commit, product.RetainedCommit = &tree, &head, &head
		return product, nil
	}
	head, env, err := headEnv(ctx, wt)
	if err != nil {
		return product, err
	}
	var observed ports.GitOID
	if updateBranch {
		observed, err = r.branchHead(ctx, wt)
		if err != nil {
			return product, err
		}
		if string(observed) != head {
			return product, failure(ports.ErrBindingChanged, "task branch changed before retention")
		}
	}
	staged, err := git(ctx, wt.Path, env, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return product, err
	}
	files, err := readEntries(staged, true)
	if err != nil {
		return product, err
	}
	raw, err := git(ctx, wt.Path, env, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return product, err
	}
	for _, name := range nul(raw) {
		if _, ok := files[name]; !ok {
			files[name] = entry{}
		}
	}
	fd, err := worktreeFD(wt.Path)
	if err != nil {
		return product, err
	}
	defer unix.Close(fd)
	for _, name := range sortedKeys(files) {
		if excluded(name, spec.SharedEnvironmentLinks, false) {
			delete(files, name)
			continue
		}
		if files[name].mode == "160000" {
			continue
		}
		file, err := readVisible(fd, name, -1)
		if err != nil {
			return product, err
		}
		if file == nil || (file.kind != unix.S_IFREG && file.kind != unix.S_IFLNK) {
			delete(files, name)
			continue
		}
		out, err := gitTextInput(ctx, wt.Path, env, file.data, "hash-object", "-w", "--stdin")
		if err != nil {
			return product, err
		}
		files[name] = entry{file.mode(), out}
	}
	tree, err := writeTree(ctx, wt.Path, env, files)
	if err != nil {
		return product, err
	}
	savedTree, err := gitText(ctx, wt.Path, env, "rev-parse", "--verify", head+"^{tree}")
	if err != nil {
		return product, err
	}
	commit := ports.GitOID(head)
	if string(tree) != savedTree {
		commit, err = commitTree(ctx, wt.Path, env, tree, commit, "Retain ATO product ("+string(taskID(wt.Task))+")", !updateBranch)
		if err != nil {
			return product, err
		}
	}
	after, err := r.Snapshot(ctx, wt)
	if err != nil {
		return product, err
	}
	if after.ID != product.ID {
		return product, failure(ports.ErrProductChanged, "product changed while retaining")
	}
	if updateBranch && commit != observed {
		if _, err = git(ctx, wt.Path, env, nil, "update-ref", "--no-deref", branchRef(taskID(wt.Task)), string(commit), string(observed)); err != nil {
			return product, err
		}
	}
	product.Tree, product.Commit, product.RetainedCommit = &tree, &commit, &commit
	return product, nil
}

func gitTextInput(ctx context.Context, root string, env []string, input []byte, args ...string) (string, error) {
	out, err := git(ctx, root, env, input, args...)
	return strings.TrimSuffix(string(out), "\n"), err
}
