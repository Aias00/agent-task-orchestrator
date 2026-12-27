package gitops

import (
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const (
	landingConflictTextMerge    = "text_merge_conflict"
	landingConflictTargetMoved  = "target_moved"
	landingConflictRetryExhaust = "retry_exhausted"
	landingConflictDirty        = "dirty_worktree"
	landingConflictStale        = "stale_candidate"
	landingConflictInvalid      = "invalid_candidate"
)

func landingConflictFailure(message string, evidence ports.LandingConflict) error {
	paths := evidence.Paths
	if len(paths) > diffFileLimit {
		paths = paths[:diffFileLimit]
	}
	return &ports.APIError{Code: ports.ErrHostGitConflict, Message: message, Conflict: &ports.LandingConflict{
		Category: evidence.Category,
		Paths:    append([]string(nil), paths...), FrozenBase: evidence.FrozenBase,
		Candidate: evidence.Candidate, TargetRef: evidence.TargetRef,
		TargetHead: evidence.TargetHead, Receipt: evidence.Receipt, Recovery: evidence.Recovery,
	}}
}

func annotateLandingError(err error, evidence ports.LandingConflict) error {
	if err == nil {
		return nil
	}
	var api *ports.APIError
	if !asAPIError(err, &api) {
		return err
	}
	if evidence.Category == "" {
		evidence.Category = landingConflictInvalid
	}
	api.Conflict = &evidence
	return err
}

func candidateConflict(c ports.GitCandidate, err error) *ports.LandingConflict {
	var api *ports.APIError
	if !errors.As(err, &api) {
		return nil
	}
	category := landingConflictInvalid
	if api.Code == ports.ErrHostGitConflict || api.Code == ports.ErrBindingChanged {
		category = landingConflictStale
	}
	return &ports.LandingConflict{Category: category, FrozenBase: c.Product.Base, Candidate: c.Commit, Recovery: "recreate_candidate"}
}

func asAPIError(err error, target **ports.APIError) bool {
	if err == nil {
		return false
	}
	return errors.As(err, target)
}
