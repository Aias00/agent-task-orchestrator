package github

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
)

// PreviewCache is disposable. Each target has a separate latest report per
// mode. A slot locates history only, never an authorization or validity proof.
type PreviewCache struct{ Root string }

func (c PreviewCache) path(id ports.TaskID, mode gitops.PreviewMode) string {
	return filepath.Join(c.Root, "merge-previews", string(contract.SHA256([]byte(string(id)+"/"+string(mode))))+".json")
}

func (c PreviewCache) Save(id ports.TaskID, r gitops.MergePreviewResult) error {
	if c.Root == "" || r.Fingerprint == "" {
		return os.ErrInvalid
	}
	path := c.path(id, r.Mode)
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return platform.WriteAtomicFile(path, data, false)
}

func (c PreviewCache) Load(id ports.TaskID, mode gitops.PreviewMode) (gitops.MergePreviewResult, bool) {
	var r gitops.MergePreviewResult
	if c.Root == "" {
		return r, false
	}
	data, err := os.ReadFile(c.path(id, mode))
	if err != nil {
		return r, false
	}
	r, err = gitops.DecodePreview(data)
	if err != nil || r.Mode != mode || r.Fingerprint != r.MergePreviewInput.Fingerprint() {
		return gitops.MergePreviewResult{}, false
	}
	return r, true
}
