package parent

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type cleanupRetirement struct {
	history       *ports.TaskRetirementConfirmation
	member        ports.TaskID
	confirmations map[ports.SHA256]bool
	checkUse      func(context.Context, string) error
}

type cleanupReview struct {
	worktree cleanupWorktree
	saved    ports.ParentCleanupWorktree
	block    string
}

// RetireLocal uses the normal cleanup archive and receipt protocol for
// explicitly reviewed checkouts with incomplete version 1 observations.
func (e *Engine) RetireLocal(ctx context.Context, id ports.TaskID, tokens []ports.SHA256, checkUse func(context.Context, string) error) (ports.ParentCleanupReport, error) {
	r := &cleanupRetirement{confirmations: make(map[ports.SHA256]bool, len(tokens)), checkUse: checkUse}
	for _, token := range tokens {
		if !contract.ValidSHA(token) || r.confirmations[token] {
			return ports.ParentCleanupReport{}, contract.Error(ports.ErrUsage, &id)
		}
		r.confirmations[token] = true
	}
	if checkUse == nil {
		return ports.ParentCleanupReport{}, contract.Error(ports.ErrUnsupportedCapability, &id)
	}
	return e.cleanupLocal(ctx, id, len(tokens) > 0, r)
}

func (e *Engine) validateTerminalCleanupParent(ctx context.Context, c *checkpoint) error {
	p := c.snapshot
	if p.Status != "completed" || p.Stop {
		return contract.Error(ports.ErrCleanupBlocked, &p.Task.ID)
	}
	if p.Definition.Integration != nil || p.Definition.FinalExecution != nil {
		return contract.Error(ports.ErrUnsupportedCapability, &p.Task.ID)
	}
	for _, name := range c.order {
		ch := c.child(name)
		repo := c.definitions[name].Spec.Repo
		if ch.State != "passed" || repo.Key != p.Task.Repository.Key || repo.Root != p.Task.Repository.Root {
			return contract.Error(ports.ErrCleanupBlocked, &ch.Task.ID)
		}
		member, err := e.Authority.ResolveMember(ctx, ch.Task.ID)
		if err != nil {
			return err
		}
		if member == nil || member.ParentID == nil || *member.ParentID != p.Task.ID || member.ChildName != name {
			return contract.Error(ports.ErrBindingChanged, &ch.Task.ID)
		}
	}
	return nil
}

func cleanupRetirementToken(c *checkpoint, w cleanupWorktree, s gitops.CleanupSnapshot, registration ports.CleanupRegistration, predecessor ports.SHA256) (ports.SHA256, error) {
	runs := make([]ports.RunID, 0, len(w.Descendants))
	for _, evidence := range w.Descendants {
		runs = append(runs, evidence.Run)
	}
	binding := w.ParentCleanupWorktree
	binding.Descendants = nil // Process dispositions are rechecked at confirmation.
	binding.Head = s.Head
	doc, err := json.Marshal(struct {
		Version      int                         `json:"legacy_retirement_version"`
		Parent       ports.TaskID                `json:"parent_id"`
		Epoch        ports.Epoch                 `json:"parent_epoch"`
		Definition   ports.SHA256                `json:"definition_sha256"`
		RepoRoot     string                      `json:"repo_root"`
		Contents     ports.SHA256                `json:"contents_sha256"`
		Runs         []ports.RunID               `json:"run_ids"`
		Checkout     ports.ParentCleanupWorktree `json:"checkout"`
		Registration ports.CleanupRegistration   `json:"registration"`
		Predecessor  ports.SHA256                `json:"prior_retirement_token,omitempty"`
	}{1, c.snapshot.Task.ID, c.snapshot.Epoch, c.snapshot.Definition.Digest, w.worktree.Task.Repository.Root, s.Digest, runs, binding, registration, predecessor})
	if err != nil {
		return "", err
	}
	return contract.SHA256(doc), nil
}

func (e *Engine) retireReviewed(ctx context.Context, c *checkpoint, store cleanupStore, git *gitops.Repository,
	out ports.ParentCleanupReport, candidates []cleanupReview, r *cleanupRetirement) (ports.ParentCleanupReport, error) {
	var selected []cleanupReview
	matched := make(map[ports.SHA256]bool, len(r.confirmations))
	for _, candidate := range candidates {
		entry, show := e.cleanupOne(ctx, c, store, git, candidate.worktree, candidate.saved, candidate.block, false, r)
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if out.Confirmed {
			if entry.Action == "keep" || !r.confirmations[entry.RetirementToken] {
				continue
			}
			if matched[entry.RetirementToken] {
				return out, contract.Error(ports.ErrBindingChanged, &out.Parent)
			}
			matched[entry.RetirementToken] = true
			selected = append(selected, candidate)
		} else if !show {
			continue
		}
		out.Worktrees = append(out.Worktrees, entry)
	}
	if !out.Confirmed {
		return out, nil
	}
	// Validate the complete selection before authorizing the first effect.
	if len(selected) != len(r.confirmations) {
		return out, contract.Error(ports.ErrBindingChanged, &out.Parent)
	}
	for i, candidate := range selected {
		switch out.Worktrees[i].Action {
		case "archive_and_remove", "finish_removal_receipt":
			entry, _ := e.cleanupOne(ctx, c, store, git, candidate.worktree, candidate.saved, candidate.block, true, r)
			out.Worktrees[i] = entry
		}
		if err := ctx.Err(); err != nil {
			return out, err
		}
	}
	return out, nil
}

// RetireHistoryCheckout applies the parent cleanup protocol to one reviewed
// clean, merged checkout. An empty member selects the parent's checkouts.
func (e *Engine) RetireHistoryCheckout(ctx context.Context, id, member ports.TaskID, proof ports.TaskRetirementConfirmation, checkUse func(context.Context, string) error) (ports.ParentCleanupReport, error) {
	r := &cleanupRetirement{confirmations: make(map[ports.SHA256]bool, 1), checkUse: checkUse, history: &proof, member: member}
	if proof.Token != "" {
		r.confirmations[proof.Token] = true
	}
	return e.cleanupLocal(ctx, id, proof.Token != "", r)
}

func (r *cleanupRetirement) historyToken(w cleanupWorktree, s gitops.CleanupSnapshot, base ports.SHA256, main ports.GitOID) (ports.SHA256, error) {
	identity, err := s.RetirementIdentity(w.worktree)
	if err != nil {
		return "", err
	}
	proof := *r.history
	proof.Token = ""
	var revision ports.Revision
	if w.current != nil {
		revision = w.current.Revision
	}
	data, err := json.Marshal(struct {
		Version        int
		Proof          ports.TaskRetirementConfirmation
		Base           ports.SHA256
		MemberRevision ports.Revision
		Main           ports.GitOID
		Identity       string
	}{1, proof, base, revision, main, identity})
	if err != nil {
		return "", err
	}
	return contract.SHA256(data), nil
}
