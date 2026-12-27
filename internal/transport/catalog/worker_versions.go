package catalog

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func IsWorkerVersionOperation(op ports.Operation) bool {
	switch op {
	case ports.OpWorkerVersions, ports.OpWorkerVersionPreview, ports.OpWorkerVersionUpgrade, ports.OpWorkerVersionStatus:
		return true
	}
	return false
}

func init() {
	ClusterRoutes = append(ClusterRoutes,
		Route{"GET", "/api/v1/worker-versions", ports.OpWorkerVersions},
		Route{"GET", "/api/v1/nodes/{node}/worker-versions/preview", ports.OpWorkerVersionPreview},
		Route{"POST", "/api/v1/nodes/{node}/worker-versions/upgrade", ports.OpWorkerVersionUpgrade},
		Route{"GET", "/api/v1/nodes/{node}/worker-versions/receipt", ports.OpWorkerVersionStatus},
	)
}

func WorkerVersionTimeout(op ports.Operation, refresh bool) time.Duration {
	switch {
	case op == ports.OpWorkerVersionUpgrade:
		return ports.WorkerVersionOperationTimeout
	case op == ports.OpWorkerVersionPreview:
		return ports.WorkerVersionPreviewTimeout
	case op == ports.OpWorkerVersions && refresh:
		return ports.WorkerVersionProbeTimeout
	default:
		return 0
	}
}
