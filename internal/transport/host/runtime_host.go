package host

import (
	"context"
	"os"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
)

// RuntimeHost adapts local application and storage for cluster.ExecutionHost.
type RuntimeHost struct {
	App     *application.Local
	Queries *LocalQueries
}

var _ cluster.ExecutionHost = (*RuntimeHost)(nil)

func (h *RuntimeHost) Inspect(ctx context.Context, b ports.TaskBinding) (ports.StatusView, bool, error) {
	c := ports.Caller{Principal: "@local", Authority: ports.LocalAuthority, Origin: ports.OriginCLI}
	view, err := h.Queries.Status(ctx, c, ports.StatusRequest{Target: ports.TaskTarget{TaskID: b.ID}})
	return view, true, err
}

func (h *RuntimeHost) Stop(ctx context.Context, b ports.TaskBinding, _ *ports.RunID) error {
	c := ports.Caller{Principal: "@local", Authority: ports.LocalAuthority, Origin: ports.OriginCLI}
	_, err := h.App.Stop(ctx, c, ports.Mutation{Target: ports.TaskTarget{TaskID: b.ID}})
	return err
}

func (h *RuntimeHost) Evidence(ctx context.Context, b ports.TaskBinding, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	c := ports.Caller{Principal: "@local", Authority: ports.LocalAuthority, Origin: ports.OriginCLI}
	if req.Target.TaskID == "" {
		req.Target.TaskID = b.ID
	}
	return h.Queries.Evidence(ctx, c, req)
}

func (h *RuntimeHost) ValidatePlacement(context.Context, ports.FrozenSpec, bool) error { return nil }

func (h *RuntimeHost) ApplyControl(context.Context, ports.TaskBinding, ports.CommandKind, ports.CommandID, ports.PrincipalID, ports.JSONDocument) (ports.ControlReceipt, error) {
	return ports.ControlReceipt{}, contract.Error(ports.ErrUnsupportedCapability, nil)
}

func (h *RuntimeHost) ReconcileControl(context.Context, ports.TaskBinding, ports.CommandKind, ports.CommandID) (*ports.ControlReceipt, error) {
	return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
}

func (h *RuntimeHost) ReadEvidence(ctx context.Context, b ports.TaskBinding, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	if req.Status != nil {
		c := ports.Caller{Principal: "@local", Authority: ports.LocalAuthority, Origin: ports.OriginCLI}
		view, err := h.Queries.Status(ctx, c, *req.Status)
		if err != nil {
			return ports.NodeEvidence{}, err
		}
		return ports.NodeEvidence{Status: &view}, nil
	}
	return ports.NodeEvidence{}, contract.Error(ports.ErrUsage, &b.ID)
}

func (h *RuntimeHost) SyncLive(context.Context, ports.TaskBinding, ports.TaskLease, int64, []ports.InputRecord) error {
	return contract.Error(ports.ErrUnsupportedCapability, nil)
}

func (h *RuntimeHost) SyncMemberLive(context.Context, ports.ChildExecution) error {
	return contract.Error(ports.ErrUnsupportedCapability, nil)
}

func (h *RuntimeHost) Finalize(context.Context, ports.TaskRecord, func(context.Context, ports.RunBinding, ports.InputSnapshot, func(context.Context) (ports.GitPublication, error)) (ports.GitPublication, error)) error {
	return contract.Error(ports.ErrUnsupportedCapability, nil)
}

// NewLauncher builds the durable child-process launcher used by local admission.
func NewLauncher(store *sqlite.Local, layout Layout, exe string) *runtime.Launcher {
	env := os.Environ()
	return &runtime.Launcher{
		Rows:        store,
		Runs:        store,
		Inspector:   platform.Inspector{},
		Locks:       platform.Locks{},
		RuntimeRoot: layout.RuntimeRoot,
		Executable:  exe,
		Environment: env,
	}
}

// NewStopper provides STOP settlement for local commands.
func NewStopper(store *sqlite.Local, layout Layout) runtime.Stopper {
	return runtime.Stopper{Rows: store, Runs: store, Inspector: platform.Inspector{}, ACP: store, Live: store}
}

// ExecutorTimeout bounds short status reads from the composition root.
const ExecutorTimeout = 5 * time.Second
