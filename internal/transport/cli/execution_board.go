package cli

import (
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

// loadExecutionBoardRelease keeps dist rooted for the life of the listener.
func loadExecutionBoardRelease(dist string) (*http.ExecutionBoardAssets, func(), error) {
	if dist == "" {
		return nil, func() {}, nil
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
