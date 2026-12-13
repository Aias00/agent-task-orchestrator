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
	if push {
		if err := pushLanding(ctx, wt.Task.Repository, receipt); err != nil {
			receipt.Push = "failed"
			return receipt, err
		}
		receipt.Push = "pushed"
	}
	return receipt, nil
}

// Push through a temporary bare repository. Only its origin and pinned branch
// exist there, so local pushurl, mirror settings and URL rewrites cannot change
// the destination or broaden the refspec.
func pushLanding(ctx context.Context, repo ports.Repository, receipt ports.LandingReceipt) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	address, protocol, err := remoteDeliveryEndpoint(ctx, repo)
	if err != nil {
		return failure(ports.ErrHostPushFailed, "origin is unavailable")
	}
	root, err := os.MkdirTemp("", "ato-push-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	format := "sha1"
	if len(receipt.Head) == 64 {
		format = "sha256"
	}
	if _, err = git(ctx, root, nil, nil, "init", "--bare", "--template=", "--object-format="+format, "."); err != nil {
		return err
	}
	env := append(deliveryEnvironment(protocol), "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strconv.Quote(filepath.Join(string(repo.Key), "objects")))
	if _, err = git(ctx, root, env, nil, "update-ref", receipt.Target, string(receipt.Head)); err != nil {
		return err
	}
	_, err = git(ctx, root, env, nil, "-c", "remote.origin.url="+address, "-c", "http.followRedirects=false", "push", "origin", receipt.Target)
	if err != nil {
		return failure(ports.ErrHostPushFailed, "unable to push the landed branch to origin")
	}
	return nil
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
