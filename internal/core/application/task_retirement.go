package application

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type TaskRetirementStore interface {
	ports.WorktreeRemovalTx
	TaskRetirementState(context.Context, ports.TaskRecord, ports.TaskRetirementConfirmation) (*ports.TaskRetirementConfirmation, bool, *ports.TaskHistoryReceipt, error)
}

type TaskRetirement struct {
	Store    TaskRetirementStore
	Git      *gitops.Repository
	CheckUse func(context.Context, string) error
}

type retirementReview struct {
	snapshot     gitops.CleanupSnapshot
	registration ports.CleanupRegistration
	head         ports.GitOID
	tree         *ports.GitOID
	token        ports.SHA256
}

func (a TaskRetirement) review(ctx context.Context, row ports.TaskRecord, wt ports.Worktree, proof ports.TaskRetirementConfirmation) (retirementReview, error) {
	var out retirementReview
	wt.Ref = strings.TrimPrefix(wt.Ref, "refs/heads/")
	var err error
	out.snapshot, err = a.Git.InspectCleanup(ctx, wt)
	if err != nil {
		return out, err
	}
	var commits []ports.GitOID
	if row.Product != nil {
		for _, oid := range []*ports.GitOID{row.Product.Commit, row.Product.RetainedCommit} {
			if oid != nil {
				commits = append(commits, *oid)
			}
		}
	} else if row.Summary.State == "completed" {
		return out, api(ports.ErrInvalidEvidence)
	}
	main, err := gitops.CheckRetirement(ctx, wt, out.snapshot, commits)
	if err != nil {
		return out, err
	}
	out.head = out.snapshot.Head
	if row.Product != nil {
		product, err := a.Git.Snapshot(ctx, wt)
		if err != nil || product.ID != row.Product.ID || product.Base != row.Product.Base ||
			row.HostGit != nil && (row.HostGit.RefHead == nil || *row.HostGit.RefHead != out.head) {
			return out, api(ports.ErrProductChanged)
		}
		raw, err := cleanupGit(ctx, wt.Path, "rev-parse", "--verify", string(out.head)+"^{tree}")
		if err != nil {
			return out, err
		}
		tree := ports.GitOID(strings.TrimSpace(string(raw)))
		if row.Product.Tree != nil && *row.Product.Tree != tree {
			return out, api(ports.ErrProductChanged)
		}
		out.tree = &tree
	}
	if err := out.snapshot.CheckUse(ctx, wt, a.CheckUse); err != nil {
		return out, err
	}
	out.registration, err = out.snapshot.Registration(wt)
	if err != nil {
		return out, err
	}
	identity, err := out.snapshot.RetirementIdentity(wt)
	if err != nil {
		return out, err
	}
	proof.Token = ""
	raw, err := json.Marshal(struct {
		Version      int
		Review       ports.TaskRetirementConfirmation
		Binding      ports.Worktree
		Revision     ports.Revision
		Spec         ports.SHA256
		Head, Target ports.GitOID
		Contents     ports.SHA256
		Registration ports.CleanupRegistration
		Identity     string
	}{1, proof, wt, row.Revision, row.Spec.Digest, out.head, main, out.snapshot.Digest, out.registration, identity})
	if err != nil {
		return out, err
	}
	out.token = contract.SHA256(raw)
	return out, nil
}

func (a TaskRetirement) Standalone(ctx context.Context, row ports.TaskRecord, proof ports.TaskRetirementConfirmation) (ports.TaskRetirementItem, error) {
	id := row.Summary.Task.ID
	out := ports.TaskRetirementItem{Task: id, Action: "keep"}
	keep := func(err error) (ports.TaskRetirementItem, error) {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if proof.Token != "" {
			return out, err
		}
		out.Action, out.Token = "keep", ""
		out.Reason = ports.RetirementReason(err)
		return out, nil
	}
	saved, prepared, receipt, err := a.Store.TaskRetirementState(ctx, row, proof)
	if err != nil {
		return keep(err)
	}
	if row.WorktreeState == "removed" {
		if proof.Token != "" && receipt == nil {
			return out, api(ports.ErrBindingChanged)
		}
		out.Action, out.Audit = "already_removed", receipt
		return out, nil
	}
	if row.Worktree == nil {
		out.Reason = "checkout_missing_without_receipt"
		if proof.Token != "" {
			return out, api(ports.ErrBindingChanged)
		}
		return out, nil
	}

	check := func(ctx context.Context, wt ports.Worktree) (retirementReview, error) {
		r, err := a.review(ctx, row, wt, proof)
		if err != nil {
			return r, err
		}
		if proof.Token != "" && proof.Token != r.token {
			return r, api(ports.ErrBindingChanged)
		}
		return r, nil
	}
	review, err := check(ctx, *row.Worktree)
	if err != nil {
		// The saved witness permits settling a lost removal receipt for this
		// exact request. Recovery below still checks the retained ref and Git's registry.
		if !prepared || saved == nil || review.snapshot.PrunableHead != "" ||
			review.snapshot.Present || (proof.Token != "" && *saved != proof) ||
			ports.RetirementReason(err) != "checkout_missing_without_receipt" {
			return keep(err)
		}
		out.Action, out.Token = "finish_removal_receipt", saved.Token
	} else {
		out.Action, out.Token = "remove", review.token
	}
	if proof.Token == "" {
		return out, nil
	}

	effect := ports.WorktreeRemoval{
		Retirement: &proof,
		Validate: func(ctx context.Context, wt ports.Worktree) error {
			_, err := check(ctx, wt)
			return err
		},
		Retain: func(ctx context.Context, wt ports.Worktree) (ports.RemovalWitness, error) {
			r, err := check(ctx, wt)
			return ports.RemovalWitness{Head: &r.head, Tree: r.tree}, err
		},
		Remove: func(ctx context.Context, wt ports.Worktree, witness ports.RemovalWitness) error {
			if err := checkRetainedRef(ctx, wt, witness); err != nil {
				return err
			}
			r, err := check(ctx, wt)
			if err != nil {
				if !r.snapshot.Present && r.snapshot.PrunableHead == "" && ports.RetirementReason(err) == "checkout_missing_without_receipt" {
					if _, err := gitops.CheckRetirementCommits(ctx, wt, *witness.Head, nil); err != nil {
						return err
					}
					return removedWorktree(ctx, wt)
				}
				return err
			}
			if witness.Head == nil || *witness.Head != r.head {
				return api(ports.ErrBindingChanged)
			}
			wt.Ref = strings.TrimPrefix(wt.Ref, "refs/heads/")
			return a.Git.RemoveRetiredCheckout(ctx, wt, r.snapshot, r.registration)
		},
	}
	if err := a.Store.RemoveAndRecord(ctx, row, effect); err != nil {
		return keep(err)
	}
	out.Action, out.Token = "removed", ""
	// Reload through the normal read path to obtain the atomic audit receipt.
	return out, nil
}
