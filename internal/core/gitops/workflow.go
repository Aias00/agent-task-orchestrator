package gitops

import (
	"context"
	"errors"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// MergeConflict carries the durable facts the workflow owner records for
// explicit resolution. MERGE_HEAD and the conflicted index stay intact.
type MergeConflict struct {
	Category     string
	FrozenBase   ports.GitOID
	Child        string
	Commit       ports.GitOID
	PreviousHead ports.GitOID
	Paths        []string
}

func (m *MergeConflict) Error() string {
	return string(ports.ErrDecisionConflict) + ": dependency merge requires explicit resolution"
}
func (m *MergeConflict) Unwrap() error {
	return failure(ports.ErrDecisionConflict, "dependency merge requires explicit resolution")
}

func ancestor(ctx context.Context, root string, before, after ports.GitOID) (bool, error) {
	return ancestorIn(ctx, root, nil, before, after)
}

func ancestorIn(ctx context.Context, root string, env []string, before, after ports.GitOID) (bool, error) {
	if !oidPattern.MatchString(string(before)) || !oidPattern.MatchString(string(after)) {
		return false, failure(ports.ErrInvalidEvidence, "invalid commit ID")
	}
	_, code, err := gitLimit(ctx, root, env, nil, 4096, "merge-base", "--is-ancestor", string(before), string(after))
	if code == 1 {
		return false, nil
	}
	return code == 0, err
}

func workflowProductRef(checkout ports.TaskID, product ports.ProductID) string {
	return "refs/ato/workflow-products/" + string(checkout) + "/" + string(product)
}

// RetainWorkflowProduct uses the caller's freshly verified worktree product.
// The DAG supplies the pin from its current run and generation checkpoint.
func (r *Repository) RetainWorkflowProduct(ctx context.Context, wt ports.Worktree, product ports.Product, pinned *ports.DependencyProduct, legacy bool) (ports.Product, error) {
	if err := r.binding(wt); err != nil {
		return product, err
	}
	if product.Run.Task.ID != wt.Task.ID || product.Run.RunID == "" || product.Base != wt.Base ||
		!strings.HasPrefix(string(product.ID), "product-") || !digestPattern.MatchString(strings.TrimPrefix(string(product.ID), "product-")) {
		return product, failure(ports.ErrInvalidEvidence, "workflow product does not bind the current run")
	}
	checkout := taskID(wt.Task)
	if pinned != nil && legacy {
		// Python used the logical ID even for generation-scoped checkouts.
		checkout = pinned.TaskID
	}
	ref := workflowProductRef(checkout, product.ID)
	if pinned != nil {
		if pinned.TaskID != wt.Task.ID || pinned.RunID != product.Run.RunID || pinned.ProductID != product.ID ||
			!taskPattern.MatchString(string(checkout)) || !oidPattern.MatchString(string(pinned.Commit)) || !oidPattern.MatchString(string(pinned.Tree)) {
			return product, failure(ports.ErrInvalidEvidence, "invalid workflow product pin")
		}
		exists, err := workflowRefMatches(ctx, wt.Path, ref, pinned.Commit)
		if err != nil {
			return product, err
		}
		if exists {
			commit, err := gitText(ctx, wt.Path, nil, "rev-parse", "--verify", string(pinned.Commit)+"^{commit}")
			if err != nil || commit != string(pinned.Commit) {
				return product, failure(ports.ErrInvalidEvidence, "workflow product pin does not name a commit")
			}
			tree, err := gitText(ctx, wt.Path, nil, "rev-parse", "--verify", commit+"^{tree}")
			if err != nil || tree != string(pinned.Tree) {
				return product, failure(ports.ErrInvalidEvidence, "retained workflow product tree differs from the pin")
			}
			yes, err := ancestor(ctx, wt.Path, wt.Base, pinned.Commit)
			if err != nil {
				return product, err
			}
			if !yes {
				return product, failure(ports.ErrInvalidEvidence, "retained product does not descend from the frozen base")
			}
			product.Tree, product.Commit, product.RetainedCommit = &pinned.Tree, &pinned.Commit, &pinned.Commit
			return product, nil
		}
		if legacy {
			return product, failure(ports.ErrInvalidEvidence, "historical workflow product reference is missing")
		}
	}
	retained, err := r.RetainProduct(ctx, wt, product.ID, false)
	if err != nil {
		return product, err
	}
	if retained.Commit == nil || retained.Tree == nil {
		return product, failure(ports.ErrInvalidEvidence, "workflow product requires a retained Git tree")
	}
	if pinned != nil && (*retained.Commit != pinned.Commit || *retained.Tree != pinned.Tree) {
		return product, failure(ports.ErrProductChanged, "recreated workflow product differs from the pin")
	}
	yes, err := ancestor(ctx, wt.Path, wt.Base, *retained.Commit)
	if err != nil {
		return product, err
	}
	if !yes {
		return product, failure(ports.ErrInvalidEvidence, "retained product does not descend from the frozen base")
	}
	exists, err := workflowRefMatches(ctx, wt.Path, ref, *retained.Commit)
	if err != nil {
		return product, err
	}
	if !exists {
		zero := strings.Repeat("0", len(*retained.Commit))
		if _, err = git(ctx, wt.Path, nil, nil, "update-ref", "--no-deref", ref, string(*retained.Commit), zero); err != nil {
			matches, checkErr := workflowRefMatches(ctx, wt.Path, ref, *retained.Commit)
			if !matches {
				return product, errors.Join(checkErr, err)
			}
		}
	}
	product.Tree, product.Commit, product.RetainedCommit = retained.Tree, retained.Commit, retained.RetainedCommit
	return product, nil
}

func workflowRefMatches(ctx context.Context, root, ref string, commit ports.GitOID) (bool, error) {
	current, err := gitText(ctx, root, nil, "for-each-ref", "--count=1", "--format=%(refname) %(objectname) %(symref)", ref)
	if err != nil {
		return false, err
	}
	fields := strings.Fields(current)
	if len(fields) == 0 || fields[0] != ref {
		// The listing omits dangling symbolic refs.
		return false, directRef(ctx, root, ref)
	}
	if len(fields) > 2 {
		return false, failure(ports.ErrHostGitConflict, "workflow product reference is symbolic")
	}
	if len(fields) != 2 || fields[1] != string(commit) {
		return false, failure(ports.ErrInvalidEvidence, "workflow product reference differs from the expected commit")
	}
	return true, nil
}

// MergeDependencies applies authorized, materialized dependency commits to an
// isolated integration branch. The DAG owner supplies the ordered dependency
// set and initial and resolution heads from its frozen manifest.
func (r *Repository) MergeDependencies(ctx context.Context, wt ports.Worktree, integrated ports.GitOID, resolution *ports.GitOID, deps []ports.DependencyProduct) (ports.Worktree, error) {
	if len(deps) == 0 {
		if resolution != nil {
			return wt, failure(ports.ErrInvalidEvidence, "resolution requires dependency products")
		}
		head := wt.Base
		wt.Head = &head
		return wt, nil
	}
	if _, err := r.branchHead(ctx, wt); err != nil {
		return wt, err
	}
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return wt, err
	}
	for _, dep := range deps {
		yes, err := ancestor(ctx, wt.Path, wt.Base, dep.Commit)
		if err != nil {
			return wt, err
		}
		tree, err := gitText(ctx, wt.Path, env, "rev-parse", "--verify", string(dep.Commit)+"^{tree}")
		if err != nil || !yes || tree != string(dep.Tree) {
			return wt, failure(ports.ErrInvalidEvidence, "dependency commit or tree does not match the frozen manifest")
		}
	}
	conflict := func() error {
		merge, code, err := gitLimit(ctx, wt.Path, env, nil, 4096, "rev-parse", "--verify", "--quiet", "MERGE_HEAD")
		if code == 1 {
			return nil
		}
		if err != nil {
			return err
		}
		wanted := ports.GitOID(strings.TrimSpace(string(merge)))
		for _, dep := range deps {
			if dep.Commit != wanted {
				continue
			}
			head, err := r.branchHead(ctx, wt)
			if err != nil {
				return err
			}
			paths, err := git(ctx, wt.Path, env, nil, "diff", "--no-ext-diff", "--no-textconv", "--name-only", "--diff-filter=U", "-z")
			if err != nil {
				return err
			}
			names := nul(paths)
			return &MergeConflict{Category: "text_merge_conflict", FrozenBase: wt.Base, Child: dep.ChildName, Commit: wanted, PreviousHead: head, Paths: names[:min(len(names), diffFileLimit)]}
		}
		return failure(ports.ErrInvalidEvidence, "MERGE_HEAD does not match an authorized dependency")
	}
	if err = conflict(); err != nil {
		return wt, err
	}
	head, err := r.branchHead(ctx, wt)
	if err != nil {
		return wt, err
	}
	yes, err := ancestor(ctx, wt.Path, wt.Base, head)
	if err != nil {
		return wt, err
	}
	if !yes {
		return wt, failure(ports.ErrInvalidEvidence, "integration head does not descend from the initial base")
	}
	if resolution != nil && head != *resolution {
		yes, err = ancestor(ctx, wt.Path, *resolution, head)
		if err != nil {
			return wt, err
		}
		if !yes || head != integrated {
			return wt, failure(ports.ErrInvalidEvidence, "integration head does not contain the recorded resolution")
		}
	}
	status, err := git(ctx, wt.Path, env, nil, "status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=all")
	if err != nil {
		return wt, err
	}
	for _, row := range nul(status) {
		if len(row) < 4 || !excluded(row[3:], nil, false) {
			return wt, failure(ports.ErrProductChanged, "integration worktree has pending changes")
		}
	}
	env = append(env, "GIT_AUTHOR_NAME=ATO Host", "GIT_AUTHOR_EMAIL=ato-host@local", "GIT_COMMITTER_NAME=ATO Host", "GIT_COMMITTER_EMAIL=ato-host@local",
		"GIT_AUTHOR_DATE=2000-01-01T00:00:00+00:00", "GIT_COMMITTER_DATE=2000-01-01T00:00:00+00:00")
	commits := make([]ports.GitOID, len(deps))
	for i, dep := range deps {
		commits[i] = dep.Commit
	}
	for i, dep := range deps {
		covered, err := dependencyCovered(ctx, wt.Path, env, head, commits, i)
		if err != nil {
			return wt, err
		}
		if covered {
			continue
		}
		_, code, err := gitLimit(ctx, wt.Path, env, nil, 4<<20, "-c", "commit.gpgsign=false", "-c", "rerere.enabled=false", "-c", "merge.autoStash=false",
			"merge", "--no-ff", "--no-edit", "--no-verify", "-s", "ort", string(dep.Commit))
		if err != nil {
			if code == 1 {
				if evidence := conflict(); evidence != nil {
					return wt, evidence
				}
			}
			return wt, errors.Join(failure(ports.ErrLaunchFailed, "Git dependency merge failed"), err)
		}
		head, err = r.branchHead(ctx, wt)
		if err != nil {
			return wt, err
		}
	}
	wt.Head = &head
	return wt, nil
}

// Keep the first occurrence of a duplicate. A descendant anywhere in the
// manifest covers its ancestors, even when it occurs later in the order.
func dependencyCovered(ctx context.Context, root string, env []string, head ports.GitOID, commits []ports.GitOID, i int) (bool, error) {
	commit := commits[i]
	if covered, err := ancestorIn(ctx, root, env, commit, head); covered || err != nil {
		return covered, err
	}
	for j, other := range commits {
		if j == i || other == commit && j > i {
			continue
		}
		if covered, err := ancestorIn(ctx, root, env, commit, other); covered || err != nil {
			return covered, err
		}
	}
	return false, nil
}
