package cluster

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type NodeDependencies struct {
	WorkspaceDir string
	AutoFetch    AutoFetchPolicy
	ManagedRoot  string
	Authority    NodeAuthority
	Parents      ParentNodeAuthority
	Mirror       ParentMirror
	Journal      ports.NodeJournal
	Tasks        interface {
		parent.ChildStore
		NodeTaskStore
	}
	Launcher     ports.RunLauncher
	Host         ExecutionHost
	Git          *gitops.Repository
	GitAuthority ports.ClusterGitFence
	Bundles      ports.BundleStorage
	Codec        ports.ContractCodec
	Repositories map[ports.RepoAlias]ports.Repository
	Observe      func(context.Context, ports.NodeBinding) (ports.NodeObservation, error)
}

// BindNode assembles the execution host over already opened authorities. The
// caller owns explicit initialization, migration, credentials and listeners.
func BindNode(ctx context.Context, cluster ports.ClusterID, id ports.NodeID, d NodeDependencies) (*Node, error) {
	if d.Authority == nil || d.Parents == nil || d.Mirror == nil || d.Journal == nil || d.Tasks == nil ||
		d.Launcher == nil || d.Host == nil || d.Git == nil || d.GitAuthority == nil || d.Bundles == nil ||
		d.Codec == nil || d.Observe == nil || d.WorkspaceDir == "" && len(d.Repositories) == 0 && d.ManagedRoot == "" {
		return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	if err := d.AutoFetch.Validate(d.Repositories); err != nil {
		return nil, err
	}
	if d.ManagedRoot != "" {
		if err := gitops.ManagedRepositoryRoot(d.ManagedRoot); err != nil {
			return nil, err
		}
		for _, repo := range d.Repositories {
			if d.ManagedRoot == repo.Root || strings.HasPrefix(d.ManagedRoot, repo.Root+string(filepath.Separator)) ||
				strings.HasPrefix(repo.Root, d.ManagedRoot+string(filepath.Separator)) {
				return nil, contract.Error(ports.ErrInvalidServerConfig, nil)
			}
		}
	}
	binding, err := d.Journal.BindNode(ctx, cluster, id)
	if err != nil {
		return nil, err
	}
	if binding.Cluster != cluster || binding.Node != id || binding.Instance == "" {
		return nil, contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	runtime := LocalNodeRuntime{WorkspaceDir: d.WorkspaceDir, Store: d.Tasks, Journal: d.Journal, Git: d.Git, Host: d.Host, Launcher: d.Launcher, GitAuthority: d.GitAuthority}
	local := parent.LocalBackend{Store: d.Tasks, Git: d.Git, Launcher: d.Launcher, Runtime: d.Host, Live: d.Host.SyncMemberLive}
	return &Node{WorkspaceDir: d.WorkspaceDir, Binding: binding, Authority: d.Authority, Journal: d.Journal, Runtime: runtime, Codec: d.Codec, Repositories: d.Repositories, AutoFetch: d.AutoFetch, ManagedRoot: d.ManagedRoot,
		Observation: func(c context.Context) (ports.NodeObservation, error) {
			v, err := d.Observe(c, binding)
			if err != nil {
				return v, err
			}
			if store, ok := d.Tasks.(CapabilityStore); ok {
				v.Capabilities.Witnesses, err = store.CapabilityWitnesses(c, binding)
			}
			v.Capabilities = record.PublicCapabilities(v.Capabilities, binding)
			return v, err
		},
		ValidatePlacement: d.Host.ValidatePlacement, Parent: &ParentNode{Authority: d.Parents, Mirror: d.Mirror,
			Backend: local, Integration: parent.GitIntegration{Git: d.Git}, Bundles: d.Bundles, Runtime: runtime}}, nil
}

func NewController(a ServiceAuthority, parents ParentSchedulerAuthority, index ParentIndex, nodes ports.NodeRPC,
	grants map[ports.PrincipalID]PrincipalGrant, owner ports.OwnerID, lease, timeout time.Duration) (Service, Scheduler, error) {
	if a == nil || index == nil || nodes == nil || owner == "" || timeout <= 0 || lease <= timeout {
		return Service{}, Scheduler{}, contract.Error(ports.ErrUsage, nil)
	}
	// Keep the authority and the grants on the same enrollment generation.
	if sessions, ok := a.(interface {
		ControllerSession() ports.ControllerAuthority
	}); ok {
		session := sessions.ControllerSession()
		if schedulerAuthority, ok := session.(ParentSchedulerAuthority); ok && any(parents) == a {
			parents = schedulerAuthority
		}
		if parentsIndex, ok := session.(ParentIndex); ok && any(index) == a {
			index = parentsIndex
		}
		a = session
	}
	service := Service{StandaloneOnly: parents == nil, Authority: a, Auth: Grants{Authority: a, Principals: grants}, NodesRPC: nodes, RPCTimeout: timeout, Index: index}
	scheduler := Scheduler{Authority: a, Nodes: nodes, Owner: owner, LeaseDuration: lease, RPCTimeout: timeout}
	grant := func(owner ports.PrincipalID, node ports.NodeID, repo ports.RepoAlias) bool {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		granted, err := (Grants{Authority: a, Principals: grants}).principalGrant(ctx, owner)
		return err == nil && granted.Repositories[node][repo]
	}
	scheduler.HostCheckGrant = grant
	if parents != nil {
		scheduler.Parents = NewParentScheduler(parents, a, nodes, owner, lease, timeout)
		scheduler.Parents.Backend.HostCheckGrant = grant
		scheduler.Parents.Engine.Backend = scheduler.Parents.Backend
	}
	return service, scheduler, nil
}
