package gitops

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// The host artifact belongs to the publication, independently of its Git refs.
// In particular a pre-upgrade prepared commit cannot acquire a new trailer.
func (r *Repository) recordLandingProtocol(wt ports.Worktree, c ports.GitCandidate) error {
	dir, err := r.artifactDirectory(taskID(wt.Task), true)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, string(c.Commit)+".publication")
	if err := writeAtomic(path, []byte(landingTrailer)); err != nil {
		return err
	}
	return syncCleanupParents(dir, r.ArtifactsDir)
}

func (r *Repository) hasLandingProtocol(wt ports.Worktree, c ports.GitCandidate) (bool, error) {
	path := filepath.Join(r.ArtifactsDir, string(taskID(wt.Task)), string(c.Commit)+".publication")
	data, err := readRegular(path, 128)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if string(data) != landingTrailer {
		return false, failure(ports.ErrInvalidEvidence, "invalid host publication protocol")
	}
	return true, nil
}
