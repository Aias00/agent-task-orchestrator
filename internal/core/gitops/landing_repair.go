package gitops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

type landingRepair struct {
	RetryOf   ports.RunID  `json:"retry_of,omitempty"`
	Round     int          `json:"round"`
	Ref       string       `json:"ref"`
	Local     ports.GitOID `json:"local"`
	LocalBase ports.GitOID `json:"local_base"`
	Remote    ports.GitOID `json:"remote,omitempty"`
	Target    ports.GitOID `json:"target"`
	Origin    ports.SHA256 `json:"origin,omitempty"`
	TaskHead  ports.GitOID `json:"task_head"`
	Source    ports.GitOID `json:"source,omitempty"`
	Staged    ports.GitOID `json:"staged,omitempty"`
	Conflicts []string     `json:"conflicts,omitempty"`
	Applied   bool         `json:"applied"`
}

const activeLandingRepair = "landing-repair.json"

func (r *Repository) readLandingRepair(wt ports.Worktree, name string) (*landingRepair, error) {
	if wt.Task.Kind != ports.StandaloneTask || r.ArtifactsDir == "" {
		return nil, nil
	}
	id := taskID(wt.Task)
	if !taskPattern.MatchString(string(id)) || !filepath.IsAbs(r.ArtifactsDir) {
		return nil, failure(ports.ErrBindingChanged, "invalid landing repair binding")
	}
	raw, err := readRegular(filepath.Join(r.ArtifactsDir, string(id), name), 128<<10)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p landingRepair
	if json.Unmarshal(raw, &p) != nil || p.Round < 0 || p.Round > 3 || !strings.HasPrefix(p.Ref, "refs/heads/") ||
		strings.ContainsAny(p.Ref, " \t\r\n\x00") ||
		!contract.ValidOID(p.Local) || !contract.ValidOID(p.LocalBase) || !contract.ValidOID(p.Target) || !contract.ValidOID(p.TaskHead) ||
		p.Origin != "" && !contract.ValidSHA(p.Origin) || p.Remote != "" && !contract.ValidOID(p.Remote) ||
		p.Round > 0 && (!contract.ValidOID(p.Source) || !contract.ValidOID(p.Staged)) ||
		p.Round == 0 && !p.Applied {
		return nil, failure(ports.ErrInvalidEvidence, "invalid landing repair witness")
	}
	return &p, nil
}

func (r *Repository) writeLandingRepair(wt ports.Worktree, name string, p landingRepair) error {
	dir, err := r.artifactDirectory(taskID(wt.Task), true)
	if err != nil {
		return err
	}
	doc, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if len(doc) > 128<<10 {
		return failure(ports.ErrLandingRepairBlocked, "landing repair witness exceeds its size limit")
	}
	if err = writeAtomic(filepath.Join(dir, name), doc); err != nil {
		return err
	}
	return syncCleanupParents(dir, r.ArtifactsDir)
}

func (r *Repository) landingBaseline(wt ports.Worktree) (ports.Worktree, error) {
	plan, err := r.readLandingRepair(wt, activeLandingRepair)
	if err != nil || plan == nil {
		return wt, err
	}
	if !plan.Applied {
		return wt, failure(ports.ErrLandingRepairBlocked, "landing checkout update needs reconciliation")
	}
	wt.Base = plan.Target
	return wt, nil
}

func (r *Repository) publicationRaw(ctx context.Context, wt ports.Worktree, links []string, write bool, expected entries) (rawProduct, error) {
	selected, err := r.landingBaseline(wt)
	if err != nil {
		return rawProduct{}, err
	}
	// The frozen base remains part of product identity and the portable host
	// check witness. Only path-delta observation uses the landing target.
	return collectRawSnapshot(ctx, wt, links, write, expected, "", selected.Base)
}

// RepairLanding stages the exact target plus the task delta in the task's
// existing checkout. The caller holds the task lock and owns a running worker
// run. The private witness is written before any checkout changes.
func (r *Repository) RepairLanding(ctx context.Context, wt ports.Worktree, prior *ports.GitCandidate, refresh bool) (bool, error) {
	spec, err := r.policy(ctx, wt)
	if err != nil || !spec.Contract.CommitOnCompletion || wt.Task.Kind != ports.StandaloneTask {
		return false, err
	}
	if _, err = r.Verify(ctx, wt); err != nil {
		return false, err
	}
	plan, err := r.readLandingRepair(wt, activeLandingRepair)
	if err != nil {
		return false, err
	}
	if plan != nil && !plan.Applied {
		return true, r.applyLandingRepair(ctx, wt, spec, *plan)
	}
	if !refresh && (prior == nil || plan != nil && plan.RetryOf == prior.Run.RunID) {
		return plan != nil && plan.Round > 0, nil
	}
	head, err := r.branchHead(ctx, wt)
	if err != nil {
		return false, err
	}
	expected := wt.Base
	if plan != nil {
		expected = plan.TaskHead
	}
	if prior != nil && prior.Commit != "" && head == prior.Commit {
		expected = head
	}
	if head != expected {
		return false, failure(ports.ErrHostGitConflict, "task branch moved outside the repair intent")
	}

	// Select the live primary. The frozen base can be a different task's
	// candidate with a landing witness for a former fallback branch.
	target, err := r.readLanding(ctx, wt, ports.GitCandidate{}, spec.CheckFiles, false)
	if err != nil {
		return false, err
	}
	root := wt.Task.Repository.Root
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return false, err
	}
	baseline := wt.Base
	if plan != nil {
		baseline = plan.Target
	}
	localBase, origin := target.head, ports.SHA256("")
	if plan != nil && plan.Ref == target.ref && plan.Local == target.head {
		localBase = plan.LocalBase
	}
	base := localBase
	var remoteHead ports.GitOID
	if spec.PushEnabled() {
		remote, fingerprint, err := fetchLandingHead(ctx, wt.Task.Repository, target.ref, head)
		if err != nil {
			if prior != nil || plan != nil && plan.Origin != "" {
				return false, err
			}
			// The normal push path will report connection/authorization
			// failures. An unavailable remote supplies no race evidence.
		} else {
			origin, remoteHead = fingerprint, remote
			if plan != nil && plan.Origin != "" {
				if plan.Origin != origin {
					return false, failure(ports.ErrBindingChanged, "origin changed during landing repair")
				}
				if plan.Ref == target.ref && plan.Remote != "" && remote != plan.Remote {
					if remote == "" {
						return false, failure(ports.ErrLandingRepairBlocked, "remote landing branch was deleted")
					}
					if descends, err := ancestor(ctx, root, plan.Remote, remote); err != nil || !descends {
						return false, failure(ports.ErrLandingRepairBlocked, "remote landing history was rewritten")
					}
				}
			}
			// If the previous publication advanced the primary before push
			// failed, apply its verified delta once, using its pre-landing
			// parent as the local side of the new baseline.
			if prior != nil && prior.Commit != "" && remote != "" {
				old, err := r.readLanding(ctx, wt, *prior, spec.CheckFiles, false)
				if err != nil {
					return false, err
				}
				if old.ref == target.ref && old.witnessed && old.landed && old.witness == target.head {
					parent, err := gitText(ctx, root, env, "rev-parse", "--verify", string(old.witness)+"^")
					if err != nil {
						return false, err
					}
					base = ports.GitOID(parent)
					if plan != nil {
						base = plan.LocalBase
					}
					localBase = base
				}
			}
			if remote != "" {
				base, err = combinedLandingTarget(ctx, root, env, base, remote)
				if err != nil {
					return false, err
				}
			}
		}
	}
	if base == baseline && prior == nil {
		if plan == nil {
			binding := landingRepair{Ref: target.ref, Local: target.head, LocalBase: localBase, Target: base, Remote: remoteHead, Origin: origin, TaskHead: head, Applied: true}
			return false, r.writeLandingRepair(wt, activeLandingRepair, binding)
		}
		if plan.Ref == target.ref && plan.Local == target.head && plan.Origin == origin && plan.Remote == remoteHead {
			return false, nil
		}
	}
	var round int
	if plan != nil {
		round = plan.Round
	}
	if round >= min(3, max(1, spec.Contract.MaxAttempts)) {
		return false, failure(ports.ErrLandingRepairBlocked, "landing repair budget exhausted")
	}
	if prior != nil {
		current, err := r.publicationRaw(ctx, wt, spec.SharedEnvironmentLinks, false, nil)
		if err != nil {
			return false, err
		}
		if current.id != prior.Product.ID {
			return false, failure(ports.ErrProductChanged, "verified product changed before landing repair")
		}
	}
	selection := wt
	selection.Base = baseline
	raw, err := rawSnapshot(ctx, selection, spec.SharedEnvironmentLinks, true, nil)
	if err != nil {
		return false, err
	}
	if len(GuardrailViolations(spec.Guardrails, delta(raw.baseline, raw.entries))) > 0 {
		return false, failure(ports.ErrGuardrailViolation, "task changes violate frozen guardrails")
	}
	tree, err := writeTree(ctx, wt.Path, raw.env, raw.entries)
	if err != nil {
		return false, err
	}
	source, err := commitTree(ctx, wt.Path, env, tree, baseline, "Retain task product before landing repair", true)
	if err != nil {
		return false, err
	}
	tree, conflicts, err := mergeLandingTrees(ctx, wt.Path, env, baseline, base, source)
	if err != nil {
		return false, err
	}
	staged, err := commitTree(ctx, wt.Path, env, tree, base, "Stage landing repair for independent verification", true)
	if err != nil {
		return false, err
	}
	changes, err := landingDelta(ctx, wt.Path, env, base, staged)
	if err != nil {
		return false, err
	}
	if len(GuardrailViolations(spec.Guardrails, changes)) > 0 {
		return false, failure(ports.ErrGuardrailViolation, "landing repair would change protected paths")
	}
	p := landingRepair{Round: round + 1, Ref: target.ref, Local: target.head, LocalBase: localBase, Target: base,
		TaskHead: head, Remote: remoteHead, Origin: origin, Source: source, Staged: staged, Conflicts: conflicts}
	if plan != nil {
		p.RetryOf = plan.RetryOf
	}
	if prior != nil {
		p.RetryOf = prior.Run.RunID
	}
	if err := retainLandingRepair(ctx, wt, p); err != nil {
		return false, err
	}
	if err := r.writeLandingRepair(wt, activeLandingRepair, p); err != nil {
		return false, err
	}
	return true, r.applyLandingRepair(ctx, wt, spec, p)
}

func combinedLandingTarget(ctx context.Context, root string, env []string, local, remote ports.GitOID) (ports.GitOID, error) {
	if local == remote {
		return local, nil
	}
	if yes, err := ancestor(ctx, root, local, remote); err != nil || yes {
		return remote, err
	}
	if yes, err := ancestor(ctx, root, remote, local); err != nil || yes {
		return local, err
	}
	tree, conflicts, err := mergeLandingTrees(ctx, root, env, "", local, remote)
	if err != nil || len(conflicts) != 0 {
		return "", failure(ports.ErrLandingRepairBlocked, "local and remote changes conflict independently of the task")
	}
	return commitLandingTree(ctx, root, env, tree, local, remote, "Combine local and remote landing targets")
}

func mergeLandingTrees(ctx context.Context, root string, env []string, base, left, right ports.GitOID) (ports.GitOID, []string, error) {
	args := []string{"merge-tree", "--write-tree", "--name-only", "--messages", "-z"}
	if base != "" {
		args = append(args, "--merge-base="+string(base))
	}
	raw, code, err := gitLimit(ctx, root, env, nil, 128<<10, append(args, string(left), string(right))...)
	if err != nil && code != 1 {
		return "", nil, failure(ports.ErrLandingRepairBlocked, "Git could not prepare a bounded landing merge")
	}
	parts := nul(raw)
	if len(parts) == 0 || !contract.ValidOID(ports.GitOID(parts[0])) {
		return "", nil, failure(ports.ErrInvalidEvidence, "invalid Git merge tree")
	}
	tree := ports.GitOID(parts[0])
	if code == 0 {
		return tree, nil, nil
	}
	end := slices.Index(parts, "")
	if end < 2 {
		return "", nil, failure(ports.ErrLandingRepairBlocked, "Git did not identify text conflicts")
	}
	var textPaths []string
	for entries := parts[end+1:]; len(entries) != 0; {
		count, err := strconv.Atoi(entries[0])
		if err != nil || count < 0 || count > len(entries)-3 {
			return "", nil, failure(ports.ErrInvalidEvidence, "invalid Git merge conflict record")
		}
		kind := entries[count+1]
		switch {
		case kind == "CONFLICT (contents)" && count == 1:
			textPaths = append(textPaths, entries[1])
		case strings.HasPrefix(kind, "CONFLICT"):
			return "", nil, failure(ports.ErrLandingRepairBlocked, "landing requires semantic resolution of a non-text conflict")
		}
		entries = entries[count+3:]
	}
	conflicts := parts[1:end]
	for _, path := range conflicts {
		if !utf8.ValidString(path) || !slices.Contains(textPaths, path) {
			return "", nil, failure(ports.ErrLandingRepairBlocked, "landing includes a conflict without a text merge result")
		}
	}
	return tree, conflicts, nil
}

func commitLandingTree(ctx context.Context, root string, env []string, tree, first, second ports.GitOID, msg string) (ports.GitOID, error) {
	if first == second {
		return commitTree(ctx, root, env, tree, first, msg, true)
	}
	return commitTreeParents(ctx, root, env, tree, []ports.GitOID{first, second}, msg, true)
}

func retainLandingRepair(ctx context.Context, wt ports.Worktree, p landingRepair) error {
	prefix := fmt.Sprintf("refs/ato/landing-repair/%s/%d/", taskID(wt.Task), p.Round)
	for _, item := range []struct {
		name string
		oid  ports.GitOID
	}{{"source", p.Source}, {"target", p.Target}, {"staged", p.Staged}, {"primary", p.Local}} {
		ref := prefix + item.name + "/" + string(item.oid)
		if err := directRef(ctx, wt.Path, ref); err != nil {
			return err
		}
		if _, err := git(ctx, wt.Path, nil, nil, "update-ref", "--no-deref", ref, string(item.oid)); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repository) applyLandingRepair(ctx context.Context, wt ports.Worktree, spec ports.FrozenSpec, p landingRepair) error {
	head, err := r.branchHead(ctx, wt)
	if err != nil {
		return err
	}
	if head != p.TaskHead {
		return failure(ports.ErrBindingChanged, "task branch changed before repair checkout update")
	}
	selection := wt
	selection.Base = p.Target
	current, err := rawSnapshot(ctx, selection, spec.SharedEnvironmentLinks, false, nil)
	if err != nil {
		return err
	}
	readTree := func(commit ports.GitOID) (entries, error) {
		data, err := git(ctx, wt.Path, current.env, nil, "ls-tree", "-rz", "--full-tree", string(commit))
		if err != nil {
			return nil, err
		}
		return readEntries(data, false)
	}
	source, err := readTree(p.Source)
	if err != nil {
		return err
	}
	staged, err := readTree(p.Staged)
	if err != nil {
		return err
	}
	if maps.Equal(current.entries, source) {
		// Bind the task-owned index to the retained visible product. Git's
		// two-tree update then refuses unexpected tracked or untracked changes.
		if _, err := git(ctx, wt.Path, current.env, nil, "read-tree", "--no-sparse-checkout", string(p.Source)); err != nil {
			return err
		}
		if _, err := git(ctx, wt.Path, current.env, nil, "update-index", "--refresh"); err != nil {
			return failure(ports.ErrLandingRepairBlocked, "repair source is no longer clean")
		}
		changes, err := landingDelta(ctx, wt.Path, current.env, p.Source, p.Staged)
		if err != nil {
			return err
		}
		if err := changedPathsClean(ctx, wt.Path, current.env, p.Source, changes); err != nil {
			return err
		}
		if _, err := git(ctx, wt.Path, current.env, nil, "read-tree", "--no-sparse-checkout", "-m", "-u", string(p.Source), string(p.Staged)); err != nil {
			return failure(ports.ErrLandingRepairBlocked, "repair cannot update the task checkout safely")
		}
		current, err = rawSnapshot(ctx, selection, spec.SharedEnvironmentLinks, false, nil)
		if err != nil {
			return err
		}
	}
	if !maps.Equal(current.entries, staged) {
		return failure(ports.ErrLandingRepairBlocked, "task checkout differs from the retained repair trees")
	}
	p.Applied = true
	return r.writeLandingRepair(wt, activeLandingRepair, p)
}

// RequireLandingResolution rejects Git's generated unresolved text markers
// before the checked product is sealed, including after a resumed worker.
func (r *Repository) RequireLandingResolution(ctx context.Context, wt ports.Worktree) error {
	plan, err := r.readLandingRepair(wt, activeLandingRepair)
	if err != nil || plan == nil {
		return err
	}
	return checkLandingResolution(ctx, wt, plan)
}

func checkLandingResolution(ctx context.Context, wt ports.Worktree, plan *landingRepair) error {
	if len(plan.Conflicts) == 0 {
		return nil
	}
	blocked := failure(ports.ErrLandingRepairBlocked, "worker left unresolved landing conflict markers")
	// Diff attributes can suppress Git's marker diagnostics. Check the raw
	// files for the two immutable labels used by merge-tree as well.
	fd, err := worktreeFD(wt.Path)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	for _, path := range plan.Conflicts {
		if err := ctx.Err(); err != nil {
			return err
		}
		file, err := readVisible(fd, path, -1)
		if err != nil {
			return err
		}
		if file == nil || file.kind != unix.S_IFREG {
			continue
		}
		for line := range bytes.Lines(file.data) {
			marker, label, _ := bytes.Cut(bytes.TrimRight(line, "\r\n"), []byte(" "))
			if len(marker) != 0 && ((string(label) == string(plan.Target) && len(bytes.Trim(marker, "<")) == 0) ||
				(string(label) == string(plan.Source) && len(bytes.Trim(marker, ">")) == 0)) {
				return blocked
			}
		}
	}
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return err
	}
	args := []string{"--literal-pathspecs", "diff", "--check", "--no-ext-diff", "--no-textconv", string(plan.Target), "--"}
	raw, code, err := gitLimit(ctx, wt.Path, env, nil, 1<<20, append(args, plan.Conflicts...)...)
	if err != nil && code != 2 && code != 3 {
		return err
	}
	if strings.Contains(string(raw), "leftover conflict marker") {
		return blocked
	}
	return nil
}

func (r *Repository) candidateLandingRepair(wt ports.Worktree, c ports.GitCandidate) (*landingRepair, error) {
	if !contract.ValidOID(c.Commit) {
		return nil, failure(ports.ErrInvalidEvidence, "invalid landing repair candidate")
	}
	return r.readLandingRepair(wt, string(c.Commit)+".repair")
}

func (r *Repository) repairedLandingCommit(ctx context.Context, wt ports.Worktree, env []string, t landingTarget, c ports.GitCandidate, plan *landingRepair) (ports.GitOID, error) {
	if plan.Ref != t.ref || plan.Local != t.head {
		return "", failure(ports.ErrLandingRepairRequired, "target changed after verification")
	}
	if plan.Target == c.Expected && t.head == c.Expected {
		return c.Commit, nil
	}
	msg, err := gitText(ctx, wt.Path, env, "show", "-s", "--no-show-signature", "--format=%B", string(c.Commit))
	if err != nil {
		return "", err
	}
	msg = strings.TrimSuffix(msg, "\n")
	if contains, err := ancestor(ctx, wt.Path, t.head, plan.Target); err != nil {
		return "", err
	} else if contains {
		return commitTree(ctx, wt.Path, env, c.Tree, plan.Target, msg, true)
	}
	return commitLandingTree(ctx, wt.Path, env, c.Tree, plan.Target, t.head, msg)
}
