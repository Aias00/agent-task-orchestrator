package parent

import (
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func (b LocalBackend) legacyQueryBinding(ex ports.ChildExecution, t ports.TaskRecord) (priorGeneration bool, err error) {
	id := ex.Child.Task.ID
	bad := contract.Error(ports.ErrStateCorrupt, &id)
	if t.Worktree == nil || b.Git == nil || t.Spec.Repo.Root != ex.Frozen.Repo.Root || t.Spec.Repo.Key != ex.Frozen.Repo.Key {
		return false, bad
	}
	matches := func(checkout ports.TaskID) bool {
		return t.Worktree.Path == filepath.Join(b.Git.WorktreesDir, string(checkout)) &&
			strings.TrimPrefix(t.Worktree.Ref, "refs/heads/") == "ato/"+string(checkout)
	}
	if !matches(generationCheckout(ex, ex.Child.Generation)) {
		fields := record.Get[record.Object](record.Object{"child": ex.Child.Document}, "child")
		if record.Get[bool](fields, "replace") && ex.Child.Generation <= maxGeneration {
			for gen := ports.Generation(0); gen < ex.Child.Generation; gen++ {
				if matches(generationCheckout(ex, gen)) {
					return true, nil
				}
			}
		}
		return false, bad
	}
	if t.Spec.Base != ex.Frozen.Base || t.Spec.Digest != ex.Frozen.Digest ||
		!record.Equal(reviewerDigest(t.Reviewer), reviewerDigest(ex.Frozen.Reviewer)) {
		return false, bad
	}
	if _, err := contract.VerifyDocument(t.Spec.Document, t.Spec.Digest); err != nil {
		return false, err
	}
	return false, nil
}
