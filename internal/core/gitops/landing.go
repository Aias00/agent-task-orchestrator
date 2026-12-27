package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type landingTarget struct {
	ref, checkout          string
	head, witness, pending ports.GitOID
	syncBase               ports.GitOID
	receiptRef, syncRef    string
	noOpRef                string
	candidate              ports.GitOID
	landed, witnessed      bool
}

func checkoutBranch(ctx context.Context, root string) (string, error) {
	out, code, err := gitLimit(ctx, root, nil, nil, 4096, "symbolic-ref", "--quiet", "HEAD")
	if code == 1 { // detached
		return "", nil
	}
	return strings.TrimSuffix(string(out), "\n"), err
}

func optionalOID(ctx context.Context, root, ref string) (ports.GitOID, error) {
	return optionalOIDWithEnv(ctx, root, nil, ref)
}

func optionalOIDWithEnv(ctx context.Context, root string, env []string, ref string) (ports.GitOID, error) {
	out, code, err := gitLimit(ctx, root, env, nil, 1024, "rev-parse", "--verify", "--quiet", ref)
	if code == 1 {
		return "", nil
	}
	return ports.GitOID(strings.TrimSuffix(string(out), "\n")), err
}

func (r *Repository) readLanding(ctx context.Context, wt ports.Worktree, c ports.GitCandidate, manifest *ports.FrozenCheckFiles, mainOnly bool) (t landingTarget, err error) {
	root := wt.Task.Repository.Root
	if err := verifyRoot(ctx, root, wt.Task.Repository.Key); err != nil {
		return t, err
	}
	t.candidate = c.Commit
	t.checkout, err = checkoutBranch(ctx, root)
	if err != nil {
		return t, err
	}
	// Record the branch chosen for this publication as well as the exact
	// linear commit. The primary checkout can switch branches before recovery.
	prefix := "refs/ato/landed/" + string(c.Commit) + "/"
	var record string
	if c.Commit != "" && mainOnly {
		// A prior automatic landing can target a fallback branch. Preserve
		// its receipt for recheck when the operator later lands on main.
		ref := prefix + "refs/heads/main"
		oid, err := optionalOID(ctx, root, ref)
		if err != nil {
			return t, err
		}
		if oid == "" {
			prefix = "refs/ato/operator-landed/" + string(c.Commit) + "/"
			ref = prefix + "refs/heads/main"
			oid, err = optionalOID(ctx, root, ref)
			if err != nil {
				return t, err
			}
		}
		if oid != "" {
			record = ref + " " + string(oid)
		}
	} else if c.Commit != "" {
		record, err = gitText(ctx, root, nil, "for-each-ref", "--count=2", "--format=%(refname) %(objectname)", prefix)
		if err != nil {
			return t, err
		}
	}
	t.witnessed = record != ""
	if !mainOnly && !t.witnessed && completedTaskReceipt(c) {
		modern, err := r.hasLandingProtocol(wt, c)
		if err != nil {
			return t, err
		}
		if modern {
			return t, failure(ports.ErrHostGitConflict, "completed publication is missing its primary landing receipt")
		}
		// Only the original host's exact completion message identifies a
		// task-ref-only receipt. Host-only retries could use the settling run.
		msg, err := gitText(ctx, root, nil, "show", "-s", "--no-show-signature", "--format=%B", string(c.Commit))
		if err != nil {
			return t, err
		}
		lines := strings.Split(strings.TrimSuffix(msg, "\n"), "\n")
		if len(lines) != 4 || lines[0] != "Complete ATO task "+string(taskID(wt.Task)) || lines[1] != "" ||
			!strings.HasPrefix(lines[2], "Verified run: run-") || lines[3] != "Product: "+string(c.Product.ID) {
			return t, failure(ports.ErrHostGitConflict, "completed publication is missing its primary landing receipt")
		}
		t.landed, t.witnessed = true, true
		return t, nil
	}
	t.witness = c.Commit
	t.ref = "refs/heads/main"
	if record != "" {
		name, oid, ok := strings.Cut(record, " ")
		t.ref = strings.TrimPrefix(name, prefix)
		if !ok || !strings.HasPrefix(t.ref, "refs/heads/") || !oidPattern.MatchString(oid) {
			return t, failure(ports.ErrInvalidEvidence, "invalid primary landing receipt")
		}
		t.witness = ports.GitOID(oid)
		if err := VerifyCheckTree(ctx, wt.Task.Repository, t.witness, manifest); err != nil {
			return t, err
		}
		contains, err := landingAncestor(ctx, root, c.Product.Base, t.witness)
		if err != nil {
			return t, err
		}
		if !contains {
			return t, failure(ports.ErrHostGitConflict, "recorded landing does not contain the frozen base")
		}
	}
	t.head, err = optionalOID(ctx, root, t.ref)
	if err != nil {
		return t, err
	}
	if !mainOnly && t.head == "" && record == "" && strings.HasPrefix(t.checkout, "refs/heads/") {
		t.ref = t.checkout
		t.head, err = optionalOID(ctx, root, t.ref)
		if err != nil {
			return t, err
		}
	}
	if t.head == "" {
		return t, failure(ports.ErrHostGitConflict, "primary branch head is unavailable")
	}
	if !contract.ValidLandingBranchRef(t.ref) {
		return t, failure(ports.ErrHostGitConflict, "primary branch name cannot be preserved in a landing receipt")
	}
	if err := verifyLandingRefName(ctx, root, t.ref); err != nil {
		return t, err
	}
	if err := directRef(ctx, root, t.ref); err != nil {
		return t, err
	}
	if c.Commit == "" {
		return t, nil
	}
	t.receiptRef = prefix + t.ref
	t.syncRef = "refs/worktree/ato-pending-sync/" + string(c.Commit) + "/" + t.ref
	t.noOpRef = "refs/ato/landing-noop/" + strings.TrimPrefix(t.receiptRef, "refs/ato/")
	t.pending, err = optionalOID(ctx, root, t.syncRef)
	if err != nil {
		return t, err
	}
	if t.pending != "" && record == "" {
		return t, failure(ports.ErrInvalidEvidence, "checkout sync does not match the landing receipt")
	}
	if t.witnessed || t.head != c.Expected {
		t.landed, err = landingAncestor(ctx, root, t.witness, t.head)
	}
	return t, err
}

// landingDelta keeps the full change list, including both sides of renames.
func landingDelta(ctx context.Context, root string, env []string, before, after ports.GitOID) ([]ports.DiffFile, error) {
	diff, err := git(ctx, root, env, nil, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--ignore-submodules=none", "--name-status", "-z", string(before), string(after), "--")
	if err != nil {
		return nil, err
	}
	fields := nul(diff)
	if len(fields)%2 != 0 {
		return nil, failure(ports.ErrInvalidEvidence, "invalid primary branch diff")
	}
	rows := make([]ports.DiffFile, 0, len(fields)/2)
	for i := 0; i < len(fields); i += 2 {
		status := fields[i]
		if status == "T" {
			status = "M"
		}
		rows = append(rows, ports.DiffFile{Path: fields[i+1], Status: status})
	}
	return rows, nil
}

func changedPathsClean(ctx context.Context, root string, env []string, baseline ports.GitOID, changes []ports.DiffFile) error {
	if err := stagedPathsClean(ctx, root, env, baseline, changes); err != nil {
		return err
	}
	dirty, err := worktreeChanges(ctx, root, env, baseline)
	if err != nil {
		return err
	}
	return rejectOverlap(changes, dirty)
}

func stagedPathsClean(ctx context.Context, root string, env []string, baseline ports.GitOID, changes []ports.DiffFile) error {
	// During recovery HEAD already names the landing, while the index should
	// still match its parent. Compare staged and unstaged changes separately.
	staged, err := git(ctx, root, env, nil, "diff", "--cached", "--ita-visible-in-index", "--no-renames", "--name-only", "-z", "--ignore-submodules=none", string(baseline), "--")
	if err != nil {
		return err
	}
	return rejectOverlap(changes, nul(staged))
}

func worktreeChanges(ctx context.Context, root string, env []string, baseline ports.GitOID) ([]string, error) {
	// Use a fresh index for the worktree comparison. Flags on the user's
	// index (e.g. assume-unchanged) can hide a deletion that read-tree -u
	// would otherwise recreate. Never refresh or clear those flags in place.
	dir, err := os.MkdirTemp("", "ato-landing-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	expected := append(append([]string(nil), env...), "GIT_INDEX_FILE="+filepath.Join(dir, "index"))
	if _, err := git(ctx, root, expected, nil, "read-tree", string(baseline)); err != nil {
		return nil, err
	}
	status, err := git(ctx, root, expected, nil, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=traditional", "--no-renames", "--ignore-submodules=none")
	if err != nil {
		return nil, err
	}
	var dirty []string
	for _, entry := range nul(status) {
		if len(entry) < 4 {
			return nil, failure(ports.ErrInvalidEvidence, "invalid primary checkout status")
		}
		if entry[1] != ' ' {
			dirty = append(dirty, strings.TrimSuffix(entry[3:], "/"))
		}
	}
	return dirty, nil
}

func rejectOverlap(changes []ports.DiffFile, dirty []string) error {
	paths := make([]string, 0, len(changes))
	for _, change := range changes {
		paths = append(paths, change.Path)
	}
	sort.Strings(paths)
	for _, name := range dirty {
		original := name
		// A dirty file can also obstruct a new directory, or be inside a
		// directory which the landing replaces with a file.
		i := sort.SearchStrings(paths, name+"/")
		if i < len(paths) && strings.HasPrefix(paths[i], name+"/") {
			return landingConflictFailure("primary checkout changes overlap the verified product", ports.LandingConflict{
				Category: landingConflictDirty, Paths: []string{original}, Recovery: "preserve_host_worktree",
			})
		}
		for {
			i := sort.SearchStrings(paths, name)
			if i < len(paths) && paths[i] == name {
				return landingConflictFailure("primary checkout changes overlap the verified product", ports.LandingConflict{
					Category: landingConflictDirty, Paths: []string{original}, Recovery: "preserve_host_worktree",
				})
			}
			last := strings.LastIndexByte(name, '/')
			if last < 0 {
				break
			}
			name = name[:last]
		}
	}
	return nil
}

func (files checkoutIndex) checkLandingCheckout(ctx context.Context, root string, env []string, head, commit ports.GitOID, changes []ports.DiffFile) error {
	if err := changedPathsClean(ctx, root, env, head, changes); err != nil {
		return err
	}
	// read-tree --dry-run needs an index lock of its own.
	dir, err := os.MkdirTemp(filepath.Dir(files.index), "ato-preflight-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	index := filepath.Join(dir, "index")
	if err := os.Link(files.index, index); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Check Git's actual two-tree unpack rules too (e.g. index flags).
	if _, err := git(ctx, root, append(env, "GIT_INDEX_FILE="+index), nil, "read-tree", "--dry-run", "-m", "-u", string(head), string(commit)); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return failure(ports.ErrHostGitConflict, "primary checkout cannot be updated safely")
	}
	return nil
}

// Reject grafted or shallow history before using it to construct a landing.
func landingAncestor(ctx context.Context, root string, before, after ports.GitOID) (bool, error) {
	shallow, err := gitText(ctx, root, nil, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return false, err
	}
	grafts, err := gitText(ctx, root, nil, "rev-parse", "--path-format=absolute", "--git-path", "info/grafts")
	if err != nil {
		return false, err
	}
	st, err := os.Lstat(grafts)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if shallow != "false" || st != nil && (!st.Mode().IsRegular() || st.Size() != 0) {
		return false, failure(ports.ErrHostGitConflict, "primary branch history cannot be verified for landing")
	}
	return ancestor(ctx, root, before, after)
}

func landingCommit(ctx context.Context, root string, env []string, head ports.GitOID, targetRef string, c ports.GitCandidate) (ports.GitOID, error) {
	if head == c.Expected {
		return c.Commit, nil
	}
	tree, conflicts, err := mergeLandingTrees(ctx, root, env, c.Expected, head, c.Commit)
	if err != nil {
		return "", err
	}
	if len(conflicts) != 0 {
		return "", landingConflictFailure("verified product conflicts with the primary branch", ports.LandingConflict{
			Category: landingConflictTextMerge, Paths: conflicts, FrozenBase: c.Product.Base, TargetRef: targetRef,
			Candidate: c.Commit, TargetHead: head, Recovery: "landing_repair",
		})
	}
	current, err := gitText(ctx, root, env, "rev-parse", string(head)+"^{tree}")
	if err != nil || current == string(tree) {
		return head, err
	}
	// Recovery may have a new run binding. Copy the original verified trailers.
	message, err := gitText(ctx, root, env, "show", "-s", "--no-show-signature", "--format=%B", string(c.Commit))
	if err != nil {
		return "", err
	}
	return commitTree(ctx, root, env, tree, head, strings.TrimSuffix(message, "\n"), true)
}

func (r *Repository) landProduct(ctx context.Context, wt ports.Worktree, c ports.GitCandidate, spec ports.FrozenSpec, mainOnly bool, check func(context.Context) error) error {
	root := wt.Task.Repository.Root
	plan, err := r.candidateLandingRepair(wt, c)
	if err != nil {
		return err
	}
	if err := verifyRoot(ctx, root, wt.Task.Repository.Key); err != nil {
		return err
	}
	common := string(wt.Task.Repository.Key)
	if err := check(ctx); err != nil {
		return err
	}
	if err := recoverLandingRegistry(common); err != nil {
		return err
	}
	if err := recoverLandingIndexes(common, (landingTarget{candidate: c.Commit}).indexLockOwner()); err != nil {
		return err
	}
	var retryEvidence ports.LandingConflict
	for attempt := 0; attempt < 3; attempt++ {
		t, err := r.readLanding(ctx, wt, c, spec.CheckFiles, mainOnly)
		if err != nil {
			return err
		}
		if plan != nil && plan.Ref == t.ref {
			t.syncBase = plan.Local
		}
		retryEvidence = ports.LandingConflict{FrozenBase: c.Product.Base, Candidate: c.Commit, TargetRef: t.ref, TargetHead: t.head}
		if t.landed && t.witnessed && t.ref == "" {
			return nil // Legacy task-ref-only completion.
		}
		if err := verifyLandingBase(ctx, root, c.Product.Base, t.head); err != nil {
			var api *ports.APIError
			if errors.As(err, &api) && api.Conflict == nil && api.Code == ports.ErrHostGitConflict {
				api.Conflict = &ports.LandingConflict{Category: landingConflictTargetMoved, FrozenBase: c.Product.Base,
					Candidate: c.Commit, TargetRef: t.ref, TargetHead: t.head, Recovery: "reconcile_landing_receipt"}
			}
			return err
		}
		if t.witnessed && !t.landed {
			return landingConflictFailure("primary branch no longer contains the recorded landing", ports.LandingConflict{
				Category: landingConflictTargetMoved, FrozenBase: c.Product.Base, Candidate: c.Commit,
				TargetRef: t.ref, TargetHead: t.head, Receipt: &ports.LandingReceipt{Target: t.ref, Head: t.witness}, Recovery: "reconcile_landing_receipt",
			})
		}
		if t.landed && t.witnessed && t.pending == "" {
			return nil
		}
		env, err := checkoutEnv(ctx, root)
		if err != nil {
			return err
		}
		if t.pending != "" {
			if !t.landed {
				return landingConflictFailure("primary branch changed before checkout sync", ports.LandingConflict{
					Category: landingConflictTargetMoved, FrozenBase: c.Product.Base, Candidate: c.Commit,
					TargetRef: t.ref, TargetHead: t.head, Receipt: &ports.LandingReceipt{Target: t.ref, Head: t.witness}, Recovery: "reconcile_landing_receipt",
				})
			}
			if err := check(ctx); err != nil {
				return err
			}
			return r.syncLanding(ctx, root, env, t, check)
		}
		commit, witness := t.head, t.witness
		baseline := t.head
		if !t.landed || plan != nil && !t.witnessed {
			if plan == nil {
				commit, err = landingCommit(ctx, root, env, t.head, t.ref, c)
			} else {
				commit, err = r.repairedLandingCommit(ctx, wt, env, t, c, plan)
				baseline = plan.Target
			}
			if err != nil {
				return err
			}
			witness = commit
		}
		if err := VerifyCheckTree(ctx, wt.Task.Repository, commit, spec.CheckFiles); err != nil {
			return err
		}
		changes, err := landingDelta(ctx, root, env, t.head, commit)
		if err != nil {
			return err
		}
		guarded := changes
		if baseline != t.head {
			guarded, err = landingDelta(ctx, root, env, baseline, commit)
			if err != nil {
				return err
			}
		}
		if len(GuardrailViolations(spec.Guardrails, guarded)) != 0 {
			return failure(ports.ErrGuardrailViolation, "primary branch changes violate frozen guardrails")
		}
		if err := check(ctx); err != nil {
			return err
		}
		if err := r.updateLandingRefs(ctx, wt.Task.Repository, env, t, c, commit, witness, changes, check); err != nil {
			if errors.Is(err, errLandingMoved) {
				continue
			}
			taskHead, readErr := optionalOID(ctx, root, c.Ref)
			if readErr == nil && taskHead != c.Commit {
				return landingConflictFailure("candidate is no longer the task branch head", ports.LandingConflict{
					Category: landingConflictStale, FrozenBase: c.Product.Base, Candidate: c.Commit,
					TargetRef: t.ref, TargetHead: t.head, Recovery: "recreate_candidate",
				})
			}
			head, readErr := optionalOID(ctx, root, t.ref)
			branch, branchErr := checkoutBranch(ctx, root)
			if readErr != nil || branchErr != nil || head == t.head && branch == t.checkout {
				var api *ports.APIError
				if errors.As(err, &api) && api.Conflict != nil {
					api.Conflict.FrozenBase, api.Conflict.Candidate = c.Product.Base, c.Commit
					api.Conflict.TargetRef, api.Conflict.TargetHead = t.ref, t.head
					if api.Conflict.Receipt == nil && t.witness != "" {
						api.Conflict.Receipt = &ports.LandingReceipt{Target: t.ref, Head: t.witness}
					}
				}
				return err
			}
			continue
		}
		if commit != t.head && t.checkout == t.ref {
			if err := check(ctx); err != nil {
				return err
			}
			t.witness, t.pending = commit, t.head
			return r.syncLanding(ctx, root, env, t, check)
		}
		return nil
	}
	retryEvidence.Category, retryEvidence.Recovery = landingConflictRetryExhaust, "retry_landing"
	return landingConflictFailure("primary branch moved repeatedly during landing", retryEvidence)
}

func verifyLandingBase(ctx context.Context, root string, base, head ports.GitOID) error {
	contains, err := landingAncestor(ctx, root, base, head)
	if err != nil {
		return err
	}
	if !contains {
		return failure(ports.ErrHostGitConflict, fmt.Sprintf("primary branch %s does not contain frozen base %s", head, base))
	}
	return nil
}

var errLandingMoved = errors.New("landing target moved")

func (r *Repository) updateLandingRefs(ctx context.Context, repo ports.Repository, env []string, t landingTarget, c ports.GitCandidate, commit, witness ports.GitOID, changes []ports.DiffFile, check func(context.Context) error) error {
	root := repo.Root
	return withCheckoutLock(ctx, root, env, t, func(files checkoutIndex) error {
		// The marker was created atomically with the preceding target CAS.
		// Its publisher must finish synchronizing before another can land.
		pending, err := gitText(ctx, root, env, "for-each-ref", "--count=1", "--format=%(refname)", "refs/worktree/ato-pending-sync/*/"+t.ref)
		if err != nil {
			return err
		}
		if pending == t.syncRef {
			return errLandingMoved
		}
		if pending != "" {
			return failure(ports.ErrHostGitConflict, "a previous landing is still synchronizing the target checkout")
		}
		return files.withIndexLock(func() error {
			branch, err := checkoutBranch(ctx, root)
			if err != nil {
				return err
			}
			if branch != t.checkout {
				return errLandingMoved
			}
			updates := fmt.Sprintf("option no-deref\nverify %s %s\noption no-deref\nupdate %s %s %s\noption no-deref\ncreate %s %s\n", c.Ref, c.Commit, t.ref, commit, t.head, t.receiptRef, witness)
			if commit != t.head && branch == t.ref {
				updates += fmt.Sprintf("option no-deref\ncreate %s %s\n", t.syncRef, t.head)
			} else if commit == t.head && !t.landed {
				updates += fmt.Sprintf("option no-deref\ncreate %s %s\n", t.noOpRef, witness)
			}
			if branch != t.ref {
				// Dereference HEAD for this verification. An unborn branch has
				// no OID and Git verifies that its referent remains absent.
				head, err := optionalOID(ctx, root, "HEAD")
				if err != nil {
					return err
				}
				updates += fmt.Sprintf("verify HEAD %s\n", head)
			} else if commit != t.head {
				if err := files.checkLandingCheckout(ctx, root, env, t.head, commit, changes); err != nil {
					return err
				}
			}
			return r.withLandingWorktrees(ctx, root, string(repo.Key), t, func(held []*os.File, verify func() error) error {
				return withPreparedRefs(ctx, root, env, updates, append(held, files.dir), func(_ *os.File, commitRefs func() error) error {
					current, err := checkoutBranch(ctx, root)
					if err != nil {
						return err
					}
					if current != branch {
						return errLandingMoved
					}
					if err := check(ctx); err != nil {
						return err
					}
					if err := verify(); err != nil {
						return err
					}
					if err := r.verifyPreparedLandingRef(ctx, root, string(repo.Key), t.ref); err != nil {
						return err
					}
					if err := verifyRoot(ctx, root, repo.Key); err != nil {
						return err
					}
					return commitRefs()
				})
			})
		})
	})
}

func (r *Repository) landingWorktrees(ctx context.Context, root string, target landingRefIdentity) ([]landingPath, error) {
	list, err := git(ctx, root, nil, nil, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	var linked []landingPath
	for record := range strings.SplitSeq(string(list), "\x00\x00") {
		var checkout, branch string
		for field := range strings.SplitSeq(record, "\x00") {
			if path, ok := strings.CutPrefix(field, "worktree "); ok {
				checkout = path
			}
			if name, ok := strings.CutPrefix(field, "branch "); ok {
				branch = name
			}
		}
		if checkout == "" {
			continue
		}
		if err := target.rejectAlias(branch); err != nil {
			return nil, err
		}
		info, err := os.Stat(checkout)
		if err == nil && os.SameFile(rootInfo, info) {
			continue
		}
		if branch == target.name {
			return nil, failure(ports.ErrHostGitConflict, "target branch is checked out in another worktree")
		}
		path := landingPath{root: checkout}
		if err != nil {
			// An ATO task can keep its worktree on a disconnected volume.
			// Only its stored placement and Git lock prove which registration
			// to fence without following a checkout on the missing volume.
			fact, _ := parseWorktreeFact(record)
			id := ports.TaskID(filepath.Base(checkout))
			wt := ports.Worktree{Task: ports.TaskBinding{ID: id, Repository: ports.Repository{Root: root, Key: ports.RepoKey(target.common)}}, Path: checkout}
			if !errors.Is(err, os.ErrNotExist) || branch != "refs/heads/"+ports.TaskBranch(id) || !fact.Locked || !r.matchesStorageLock(wt, fact.lockReason) {
				return nil, failure(ports.ErrHostGitConflict, "a registered worktree could not be verified for landing")
			}
			path.offline = true
		}
		linked = append(linked, path)
	}
	sort.Slice(linked, func(i, j int) bool { return linked[i].root < linked[j].root })
	return linked, nil
}
