package host

import (
	"context"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// BootstrapControllerReads opens the enrolled authority for CLI inbox reads.
// The execution ledger supplies identity and evidence only. Opening a task
// session here would enroll the worker and publish a new observation.
func BootstrapControllerReads(ctx context.Context) (*Services, error) {
	s, err := BootstrapSourceReadOnly(ctx)
	if err != nil || !s.Layout.Embedded() {
		return s, err
	}
	if err := s.enrolledReads(ctx); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

func (s *Services) enrolledReads(ctx context.Context) error {
	instance, err := s.Local.ExecutionInstance(ctx)
	if err != nil {
		return err
	}
	if instance == "" || s.Layout.Initializing() {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	store, _, err := s.Layout.localController(ports.NodeBinding{Instance: instance})
	if err != nil {
		return err
	}
	if err = store.Open(ctx); err != nil {
		return err
	}
	s.Controller = store
	binding, repos, err := store.EmbeddedInventory(ctx)
	if err != nil {
		return err
	}
	if binding.Instance != instance {
		return contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	// Reuse the execution host's canonical worktree root for standalone evidence.
	runtime := cluster.LocalNodeRuntime{Store: s.Local, Git: s.Queries.Git, Host: &RuntimeHost{
		App: s.App, Queries: s.Queries, Node: &binding, Embedded: true,
	}}
	node := &cluster.Node{
		Binding: binding, Repositories: repos, WorkspaceDir: s.App.WorkspaceDir,
		Authority: store, Runtime: runtime, Parent: &cluster.ParentNode{Authority: store, Runtime: runtime},
		// ActionItems checks the registered heartbeat first. The local probe
		// reads the bound store without renewing that lease.
		Observation: func(ctx context.Context) (ports.NodeObservation, error) {
			draining, err := s.Local.IsDraining(ctx)
			return ports.NodeObservation{Binding: binding, Current: err == nil, Ready: !draining}, err
		},
	}
	nodes, grants, err := s.EmbeddedPlacement(node)
	if err != nil {
		return err
	}
	service := cluster.Service{Authority: store, Index: store, NodesRPC: nodes, RPCTimeout: 15 * time.Second,
		Auth: cluster.Grants{Authority: store, Principals: grants}, LocalSite: node}
	s.Gateway = NewClusterGateway(service, s.Gateway.Backend.Pricing, nil)
	s.Gateway.Backend.Commands = nil
	s.Gateway.Backend.CheckTaskSession = store.Session().CheckSession
	return nil
}
