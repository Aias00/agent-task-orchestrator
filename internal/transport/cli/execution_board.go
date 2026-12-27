package cli

import (
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/web/workbench"
)

// loadExecutionBoardRelease keeps dist rooted for the life of the listener.
func loadExecutionBoardRelease(dist string) (*http.ExecutionBoardAssets, func(), error) {
	if dist == "" {
		files, err := workbench.Release()
		if err != nil {
			return nil, nil, err
		}
		assets, err := http.LoadExecutionBoardAssets(files)
		return assets, func() {}, err
	}
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	root, err := os.OpenRoot(dist)
	if err != nil {
		return nil, nil, bad
	}
	assets, err := http.LoadExecutionBoardAssets(root.FS())
	if err != nil {
		_ = root.Close()
		return nil, nil, bad
	}
	return assets, func() { _ = root.Close() }, nil
}
