package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

// Keep the landing independent of the candidate ref, which can change from
// the retained product ref to the task ref when the checkout is removed.
type manualLanding struct {
	Product ports.ProductID
	Commit  ports.GitOID
	Target  string
	Head    ports.GitOID
}

func (r *Repository) readManualLanding(wt ports.Worktree, c ports.GitCandidate) (*manualLanding, error) {
	path := filepath.Join(r.ArtifactsDir, string(taskID(wt.Task)), sha([]byte(c.Product.ID))+".manual-landing")
	raw, err := readRegular(path, 8192)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var prior manualLanding
	if json.Unmarshal(raw, &prior) != nil || prior.Product != c.Product.ID || !oidPattern.MatchString(string(prior.Commit)) ||
		prior.Target != "refs/heads/main" || !oidPattern.MatchString(string(prior.Head)) {
		return nil, failure(ports.ErrInvalidEvidence, "invalid original manual landing")
	}
	return &prior, nil
}

// Cleanup may retain the same product tree in a later commit. Use the
// original pinned commit to identify the landing and any existing send.
func recoverManualCandidate(ctx context.Context, wt ports.Worktree, c ports.GitCandidate, original ports.GitOID) (ports.GitCandidate, error) {
	root := wt.Task.Repository.Root
	ref := workflowProductRef(taskID(wt.Task), c.Product.ID)
	exists, err := workflowRefMatches(ctx, root, ref, original)
	if err != nil {
		return c, err
	}
	if !exists {
		return c, failure(ports.ErrInvalidEvidence, "original manual product reference is missing")
	}
	descends, err := landingAncestor(ctx, root, c.Product.Base, original)
	if err != nil {
		return c, err
	}
	if !descends {
		return c, failure(ports.ErrInvalidEvidence, "original manual product does not contain the frozen base")
	}
	before, err := gitText(ctx, root, nil, "rev-parse", "--verify", string(original)+"^{tree}")
	if err != nil {
		return c, err
	}
	after, err := gitText(ctx, root, nil, "rev-parse", "--verify", string(c.Commit)+"^{tree}")
	if err != nil {
		return c, err
	}
	if before != after {
		return c, failure(ports.ErrInvalidEvidence, "original manual landing differs from the retained tree")
	}
	c.Commit, c.Ref = original, ref
	return c, nil
}

func (r *Repository) saveManualLanding(wt ports.Worktree, c ports.GitCandidate, receipt ports.LandingReceipt) error {
	dir, err := r.artifactDirectory(taskID(wt.Task), true)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(manualLanding{Product: c.Product.ID, Commit: c.Commit, Target: receipt.Target, Head: receipt.Head})
	if err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(dir, sha([]byte(c.Product.ID))+".manual-landing"), raw); err != nil {
		return err
	}
	return syncCleanupParents(dir, r.ArtifactsDir)
}

type manualPushRecord struct {
	Product ports.ProductID
	Commit  ports.GitOID
	Push    ports.LandingPush
	Receipt *ports.LandingReceipt
}

func (r *Repository) deliverManualLanding(ctx context.Context, wt ports.Worktree, c ports.GitCandidate, push ports.LandingPush, manifest *ports.FrozenCheckFiles, check func(context.Context) error) (ports.LandingReceipt, error) {
	var receipt ports.LandingReceipt
	dir, err := r.artifactDirectory(taskID(wt.Task), true)
	if err != nil {
		return receipt, err
	}
	lock, err := openArchiveDir(dir)
	if err != nil {
		return receipt, err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return receipt, failure(ports.ErrRequestUnresolved, "publication send is still active")
	}
	path := filepath.Join(dir, sha([]byte(c.Product.ID))+".manual-push")
	existing, err := readRegular(path, 8192)
	record := manualPushRecord{Product: c.Product.ID, Commit: c.Commit, Push: push}
	if err == nil {
		if json.Unmarshal(existing, &record) != nil || record.Product != c.Product.ID || record.Commit != c.Commit ||
			record.Push != push || record.Receipt != nil && (record.Receipt.Head != push.Head || record.Receipt.Target != push.Target) {
			return receipt, failure(ports.ErrBindingChanged, "manual push differs from the original send")
		}
		if record.Receipt == nil {
			return observeLandingPush(ctx, wt.Task.Repository, push)
		}
		if record.Receipt.Push != "failed" && record.Receipt.Push != "not_sent" {
			// Repeated explicit pushes check the remote afresh. A prior success
			// cannot prove a branch still contains the delivered commit.
			return observeLandingPush(ctx, wt.Task.Repository, push)
		}
		// A new explicit request may retry a definitively settled failure
		// against the same original target and endpoint.
		record.Receipt = nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return receipt, err
	}
	save := func() error {
		raw, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if err := writeAtomic(path, raw); err != nil {
			return err
		}
		return syncCleanupParents(dir, r.ArtifactsDir)
	}
	if err := check(ctx); err != nil {
		return receipt, err
	}
	current, err := r.landingReceipt(ctx, wt, c, manifest, true)
	if err != nil {
		return receipt, err
	}
	if current.Head != push.Head || current.Target != push.Target || current.Push != "" {
		return receipt, failure(ports.ErrHostGitConflict, "manual push no longer matches the witnessed landing")
	}
	if err := save(); err != nil {
		return receipt, err
	}
	receipt, err = sendLanding(ctx, wt.Task.Repository, push, lock)
	if receipt.Push != "" {
		record.Receipt = &receipt
		if saveErr := save(); saveErr != nil {
			return receipt, saveErr
		}
	}
	return receipt, err
}
