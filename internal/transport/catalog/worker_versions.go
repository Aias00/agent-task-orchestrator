package catalog

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

var WorkerVersionOperations = map[ports.Operation]OperationMeta{
	ports.OpWorkerVersions:       {ports.OpWorkerVersions, ports.ScopeRead, "Read cached Worker versions or refresh one node.", false, "ato_worker_versions"},
	ports.OpWorkerVersionPreview: {ports.OpWorkerVersionPreview, ports.ScopeRead, "Preview an exact Worker release from the node's trusted catalog.", false, "ato_worker_version_preview"},
	ports.OpWorkerVersionUpgrade: {ports.OpWorkerVersionUpgrade, ports.ScopeMaintain, "Install and verify an exact Worker version on the selected node.", true, "ato_worker_version_upgrade"},
	ports.OpWorkerVersionStatus:  {ports.OpWorkerVersionStatus, ports.ScopeMaintain, "Read a Worker upgrade receipt for the caller's request.", false, "ato_worker_version_status"},
}

func init() {
	for op, meta := range WorkerVersionOperations {
		LocalOperations[op] = meta
	}
	Mutations[ports.OpWorkerVersionUpgrade] = true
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
