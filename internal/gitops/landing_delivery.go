package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// The artifact records the exact ref and head observed at push time. Scope
// it to this publication run so a host-only retry has its own receipt.
func pushReceiptName(c ports.GitCandidate) string {
	return sha([]byte(string(c.Run.RunID)+"\x00"+string(c.Commit)+"\x00"+string(c.Product.ID))) + ".push"
}

func (r *Repository) savePushReceipt(c ports.GitCandidate, receipt ports.LandingReceipt) error {
	dir, err := r.artifactDirectory(taskID(c.Run.Task), true)
	if err != nil {
		return err
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	if err = writeAtomic(filepath.Join(dir, pushReceiptName(c)), data); err != nil {
		return err
	}
	return syncCleanupParents(dir, r.ArtifactsDir)
}

func (r *Repository) PushReceipt(c ports.GitCandidate) (*ports.LandingReceipt, error) {
	id := taskID(c.Run.Task)
	if !taskPattern.MatchString(string(id)) || !filepath.IsAbs(r.ArtifactsDir) {
		return nil, failure(ports.ErrInvalidEvidence, "invalid publication artifact binding")
	}
	data, err := readRegular(filepath.Join(r.ArtifactsDir, string(id), pushReceiptName(c)), 8192)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var receipt ports.LandingReceipt
	if json.Unmarshal(data, &receipt) != nil || !strings.HasPrefix(receipt.Target, "refs/heads/") ||
		!oidPattern.MatchString(string(receipt.Head)) || (receipt.Push != "pushed" && receipt.Push != "failed") {
		return nil, failure(ports.ErrInvalidEvidence, "invalid publication push receipt")
	}
	return &receipt, nil
}

// Resolve the receipt again after checkout synchronization. Pin the observed
// target tip so a concurrent branch switch cannot change what gets sent.
func (r *Repository) landingReceipt(ctx context.Context, wt ports.Worktree, c ports.GitCandidate, mainOnly, push bool) (ports.LandingReceipt, error) {
	t, err := r.readLanding(ctx, wt, c, mainOnly)
	if err != nil {
		return ports.LandingReceipt{}, err
	}
	containsProduct := t.landed || c.Commit == c.Expected && t.head == c.Commit
	if !containsProduct || t.pending != "" || t.ref == "" {
		return ports.LandingReceipt{}, failure(ports.ErrHostGitConflict, "target no longer contains the verified product")
	}
	receipt := ports.LandingReceipt{Target: t.ref, Head: t.head}
	plan, err := r.candidateLandingRepair(wt, c)
	if err != nil {
		return receipt, err
	}
	var origin ports.SHA256
	if plan != nil {
		origin = plan.Origin
		// A subsequent local commit does not inherit this task's checks.
		receipt.Head = t.witness
	}
	if push {
		race, err := pushLanding(ctx, wt.Task.Repository, receipt, origin)
		if err != nil {
			receipt.Push = "failed"
			receipt.NonFastForward = race
			return receipt, err
		}
		receipt.Push = "pushed"
	}
	return receipt, nil
}

// Push through a temporary bare repository with an exact refspec and a
// literal endpoint. Git's porcelain status distinguishes a client
// non-fast-forward rejection from a remote policy or transport failure.
func pushLanding(ctx context.Context, repo ports.Repository, receipt ports.LandingReceipt, origin ports.SHA256) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	address, protocol, err := remoteDeliveryEndpoint(ctx, repo)
	if err != nil {
		return false, failure(ports.ErrHostPushFailed, "origin is unavailable")
	}
	if origin != "" && origin != landingOrigin(repo, address, protocol) {
		return false, failure(ports.ErrBindingChanged, "origin changed after landing verification")
	}
	root, err := initLandingRemote(ctx, receipt.Head)
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(root)
	env := append(deliveryEnvironment(protocol), "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strconv.Quote(filepath.Join(string(repo.Key), "objects")))
	if _, err = git(ctx, root, env, nil, "update-ref", receipt.Target, string(receipt.Head)); err != nil {
		return false, err
	}
	out, _, err := gitLimit(ctx, root, env, nil, 16<<10, "-c", "remote.origin.url="+address, "-c", "http.followRedirects=false",
		"push", "--porcelain", "origin", receipt.Target+":"+receipt.Target)
	if err != nil {
		return nonFastForwardPush(out, receipt.Target), failure(ports.ErrHostPushFailed, "unable to push the landed branch to origin")
	}
	return false, nil
}

func nonFastForwardPush(raw []byte, ref string) bool {
	for line := range strings.Lines(string(raw)) {
		parts := strings.Split(line, "	")
		if len(parts) == 3 && parts[0] == "!" && parts[1] == ref+":"+ref {
			reason := strings.TrimSpace(parts[2])
			return reason == "[rejected] (non-fast-forward)" || reason == "[rejected] (fetch first)"
		}
	}
	return false
}

func initLandingRemote(ctx context.Context, oid ports.GitOID) (string, error) {
	format := "sha1"
	if len(oid) == 64 {
		format = "sha256"
	}
	return initDeliveryRepository(ctx, format)
}

func initDeliveryRepository(ctx context.Context, format string) (string, error) {
	root, err := os.MkdirTemp("", "ato-landing-remote-")
	if err != nil {
		return "", err
	}
	if _, err = git(ctx, root, nil, nil, "init", "--bare", "--template=", "--object-format="+format, "."); err != nil {
		os.RemoveAll(root)
		return "", err
	}
	return root, nil
}

func landingOrigin(repo ports.Repository, address, protocol string) ports.SHA256 {
	return contract.SHA256([]byte(string(repo.Key) + "\x00" + repo.Root + "\x00" + protocol + "\x00" + address))
}

func fetchLandingHead(ctx context.Context, repo ports.Repository, ref string, format ports.GitOID) (ports.GitOID, ports.SHA256, error) {
	bad := failure(ports.ErrHostPushFailed, "unable to fetch the landing target from origin")
	if _, err := git(ctx, repo.Root, nil, nil, "check-ref-format", ref); err != nil {
		return "", "", bad
	}
	address, protocol, err := remoteDeliveryEndpoint(ctx, repo)
	if err != nil {
		return "", "", bad
	}
	origin := landingOrigin(repo, address, protocol)
	root, err := initLandingRemote(ctx, format)
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(root)
	env := append(deliveryEnvironment(protocol), "GIT_OBJECT_DIRECTORY="+filepath.Join(string(repo.Key), "objects"))
	opts := []string{"-c", "http.followRedirects=false", "-c", "fetch.writeCommitGraph=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false"}
	out, code, err := gitLimit(ctx, root, env, nil, 4096, append(opts, "ls-remote", "--exit-code", "--refs", "--", address, ref)...)
	if code == 2 {
		return "", origin, nil
	}
	if err != nil {
		return "", "", bad
	}
	var head ports.GitOID
	for line := range strings.Lines(string(out)) {
		oid, name, _ := strings.Cut(strings.TrimSpace(line), "	")
		if name == ref && contract.ValidOID(ports.GitOID(oid)) && len(oid) == len(format) && head == "" {
			head = ports.GitOID(oid)
		}
	}
	if head == "" {
		return "", "", bad
	}
	if kind, err := gitText(ctx, root, env, "cat-file", "-t", string(head)); err == nil && kind == "commit" {
		return head, origin, nil
	}
	_, err = git(ctx, root, env, nil, append(opts, "fetch", "--no-tags", "--no-recurse-submodules", "--no-auto-maintenance", "--", address, ref)...)
	if err != nil {
		return "", "", bad
	}
	value, err := gitText(ctx, root, env, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if err != nil || !contract.ValidOID(ports.GitOID(value)) {
		return "", "", bad
	}
	return ports.GitOID(value), origin, nil
}

// LandProduct uses the durable cleanup or publication witness when the
// worktree has been retired. A present worktree must still match its product.
func (r *Repository) LandProduct(ctx context.Context, row ports.TaskRecord, q ports.LandRequest, check func(context.Context) error) (ports.LandingReceipt, error) {
	var empty ports.LandingReceipt
	task := row.Summary.Task
	p := row.Product
	override := q.ForceReview && (row.Summary.State == "stopped" || row.Summary.State == "blocked") && row.WorktreeState == "present"
	if task.Kind != ports.StandaloneTask || (!override && (row.Summary.State != "completed" || row.Stop || row.Summary.Blocker != nil)) || row.Summary.ForegroundClosure != nil || row.LegacyAdvisoryCompletion || p == nil || p.Base != row.Spec.Base || p.Run.Task.ID != task.ID || p.Run.RunID == "" || check == nil {
		return empty, failure(ports.ErrChecksRequired, "a verified standalone product is required")
	}
	if err := r.VerifyRepository(ctx, task.Repository); err != nil {
		return empty, err
	}
	wt := ports.Worktree{Task: task, Base: p.Base, Ref: branchName(taskID(task))}
	c := ports.GitCandidate{Run: p.Run, Product: *p, Expected: p.Base, Ref: branchRef(taskID(task))}
	if row.WorktreeState == "present" {
		if row.Worktree == nil {
			return empty, failure(ports.ErrBindingChanged, "worktree is unavailable")
		}
		wt.Path = row.Worktree.Path
		verified, err := r.Verify(ctx, wt)
		if err != nil {
			return empty, err
		}
		if override && row.Spec.Contract.CommitOnCompletion && verified.Head != nil && *verified.Head == p.Base {
			// Review stopped before automatic publication. Prepare the checked
			// raw tree and pin it without moving the task's checkout.
			c, err = r.PrepareCommit(ctx, verified, c)
			if err != nil {
				return empty, err
			}
			c.Ref = workflowProductRef(taskID(task), p.ID)
			exists, err := workflowRefMatches(ctx, wt.Path, c.Ref, c.Commit)
			if err != nil {
				return empty, err
			}
			if !exists {
				if _, err := git(ctx, wt.Path, nil, nil, "update-ref", "--no-deref", c.Ref, string(c.Commit), strings.Repeat("0", len(c.Commit))); err != nil {
					return empty, err
				}
			}
		} else {
			retained, err := r.RetainWorkflowProduct(ctx, verified, *p, nil, false)
			if err != nil {
				return empty, err
			}
			c.Commit = *retained.Commit
			c.Ref = workflowProductRef(taskID(task), p.ID)
		}
	} else if row.WorktreeState == "removed" && p.RetainedCommit != nil {
		c.Commit = *p.RetainedCommit
	} else {
		return empty, failure(ports.ErrInvalidEvidence, "verified product is unavailable")
	}
	published := row.HostGit != nil && row.HostGit.State == ports.EffectApplied
	if row.Spec.Contract.CommitOnCompletion && (!override || published) &&
		(!published || row.HostGit.RefHead == nil || *row.HostGit.RefHead != c.Commit) {
		return empty, failure(ports.ErrHostGitConflict, "published task commit differs from the product")
	}
	if err := r.VerifyCommit(ctx, task.Repository, c.Commit); err != nil {
		return empty, err
	}
	descends, err := ancestor(ctx, task.Repository.Root, p.Base, c.Commit)
	if err != nil {
		return empty, err
	}
	if !descends {
		return empty, failure(ports.ErrInvalidEvidence, "retained commit does not descend from the frozen base")
	}
	head, err := optionalOID(ctx, task.Repository.Root, c.Ref)
	if err != nil {
		return empty, err
	}
	if head != c.Commit {
		return empty, failure(ports.ErrHostGitConflict, "retained ref differs from the verified commit")
	}
	if err := check(ctx); err != nil {
		return empty, err
	}
	if err := r.landProduct(ctx, wt, c, row.Spec.Guardrails, true, check); err != nil {
		return empty, err
	}
	if err := check(ctx); err != nil {
		return empty, err
	}
	return r.landingReceipt(ctx, wt, c, true, q.Push)
}
