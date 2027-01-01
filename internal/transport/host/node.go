package host

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

type NodeConfig struct {
	BudgetProxy *cluster.NodeProxyClient
	AutoFetch   cluster.AutoFetchPolicy
	ManagedRoot string
	ID          ports.NodeID
	Token       string
	Capacity    int
	Authority   *postgres.Store // Direct PostgreSQL mode.
	Backend     cluster.NodeAuthorityBackend
	Boundary    auth.Config
}

type postgresNodeAuthority struct{ *postgres.Store }

func WrapPostgresNodeAuthority(store *postgres.Store) cluster.NodeAuthorityBackend {
	return postgresNodeAuthority{store}
}

func (a postgresNodeAuthority) ClusterID() ports.ClusterID { return a.Cluster }

func (a postgresNodeAuthority) Close() error {
	a.Pool.Close()
	return nil
}

func (c NodeConfig) NodeAuthority() cluster.NodeAuthorityBackend {
	if c.Backend != nil {
		return c.Backend
	}
	if c.Authority != nil {
		return WrapPostgresNodeAuthority(c.Authority)
	}
	return nil
}

func (s *Services) BindNode(ctx context.Context, c NodeConfig) (func() error, error) {
	return s.bindNode(ctx, c, nil, nil)
}

func (s *Services) bindNode(ctx context.Context, c NodeConfig, embedded *sqlite.Controller, enroll *ports.Repository) (func() error, error) {
	authority := c.NodeAuthority()
	if s.App == nil || !s.App.NodeStore || (s.Controller != nil && embedded == nil) || authority == nil || c.Token == "" || c.Capacity < 1 {
		return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	layout := s.Layout
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: layout.Home}
	lease, err := (platform.Locks{}).Acquire(ctx, filepath.Join(filepath.Dir(layout.NodeJournalDB), "service.lock"), false)
	if err != nil {
		return nil, err
	}
	cleanup := lease.Release
	parents, err := sqlite.OpenParents(ctx, layout.TasksDB, codec, false)
	if err != nil {
		return nil, errors.Join(err, cleanup())
	}
	closeNode := func() error { return errors.Join(parents.Close(), cleanup()) }
	journal, err := sqlite.OpenNode(ctx, layout.NodeJournalDB, codec, false)
	if err != nil {
		return nil, errors.Join(err, closeNode())
	}
	closeAll := func() error { return errors.Join(journal.Close(), closeNode()) }
	if err := journal.EnsureLifecycle(ctx); err != nil {
		return nil, errors.Join(err, closeAll())
	}
	root, err := filepath.EvalSymlinks(layout.StateRoot)
	if err != nil {
		return nil, errors.Join(err, closeAll())
	}
	resourceNode := projectNode(root)
	resourceNode.ID = c.ID
	inspector := platform.Inspector{}
	process, err := inspector.Identify(ctx, os.Getpid())
	if err != nil {
		return nil, errors.Join(err, closeAll())
	}
	protected := append(c.Boundary.ProtectedTokens(), c.Token)
	s.Queries.rejectNodeHandoff = materialGuard(c.Boundary.CredentialNames, protected...)
	checks, hasChecks := s.Executor.Checks.(verification.Checks)
	if hasChecks {
		checks.TransportCredentialNames = append(slices.Clone(checks.TransportCredentialNames), c.Boundary.CredentialNames...)
		checks.TransportCredentialValues = hostCheckCredentialValues(checks, protected)
	}
	s.stripLauncherCredentials(c.Boundary.CredentialNames, protected...)
	cfg, err := readSettings(layout)
	if err != nil {
		return nil, errors.Join(err, closeAll())
	}
	adapter := providerAdapter(layout, cfg)
	adapter.Config.Env = s.LauncherEnvironment()
	adapter.Config.ManagedBin = "" // Discovery derives the managed directory from the launch environment.
	adapter.Config.TransportCredentialNames = append(adapter.Config.TransportCredentialNames, c.Boundary.CredentialNames...)
	adapter.Config.TransportCredentialValues = protected
	versions := &provider.WorkerVersions{Adapter: adapter, Config: cfg.WorkerReleases, Maintenance: s.Local.LockWorkerMaintenance,
		ObserveStorage: func() *ports.WorkerDiagnosticFact { return nodeWorktreeStorageFact(layout) }}
	if err := versions.Recover(ctx); err != nil {
		var api *ports.APIError
		if !errors.As(err, &api) || api.Code != ports.ErrBusy && api.Code != ports.ErrStateCorrupt {
			return nil, errors.Join(err, closeAll())
		}
	}
	_, err = versions.Refresh(ctx)
	if err != nil {
		return nil, errors.Join(err, closeAll())
	}
	var node *cluster.Node

	if embedded == nil {
		s.Queries.Repos = c.Boundary.Repositories
	}
	aliases := make([]ports.RepoAlias, 0, len(c.Boundary.Repositories))
	for alias := range c.Boundary.Repositories {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)
	observation := func(b ports.NodeBinding) cluster.NodeObserver {
		return cluster.NodeObserver{Binding: b, Aliases: aliases, Capacity: c.Capacity, Witnesses: s.Local,
			RepositoryStates: func(ctx context.Context) []ports.RepositoryState {
				states := make([]ports.RepositoryState, 0, len(aliases))
				for _, alias := range aliases {
					// A concurrent fetch can finish while Git reads local refs.
					// Snapshot it first so its timestamp cannot postdate the sample.
					var fetch *ports.BaseFetchObservation
					if node != nil {
						fetch = node.LastBaseFetch(alias)
					}
					state := c.AutoFetch.ObserveRepository(ctx, c.Boundary.Repositories[alias])
					if fetch != nil && fetch.ValidAt(state.ObservedAt) {
						state.BaseFetch = fetch
					}
					states = append(states, state)
				}
				return states
			},
			Runtime: func(ctx context.Context) (ports.RuntimeInstance, error) {
				now := time.Now().UTC()
				v := ports.RuntimeInstance{Binding: &b, Process: &process, ObservedAt: &now,
					Declaration: ports.RuntimeDeclaration{Role: "node", Version: Version, Schema: ports.LocalSchemaVersion,
						Handover: ports.RuntimeHandoverVersion, Policy: ports.ObserverOnly}, State: ports.ObservationUnknown}
				obs, err := inspector.Inspect(ctx, process)
				if err != nil {
					return v, err
				}
				draining, err := s.Local.IsDraining(ctx)
				if err != nil {
					return v, err
				}
				v.Current = obs.Identity == process && obs.Disposition == ports.ProcessLive
				if v.Current && !draining {
					v.State = ports.ObservationWitnessed
				}
				return v, nil
			},
			WorkerReceipts: func(ctx context.Context, node ports.NodeBinding) ([]ports.WorkerDiagnosticReceipt, error) {
				return s.Local.WorkerDiagnosticReceipts(ctx, &node, c.Boundary.Repositories)
			},
			Capabilities: func(context.Context) (ports.DoctorReport, error) {
				return versions.Cached(), nil
			},
		}
	}
	var workspaceDir string
	if embedded != nil {
		workspaceDir = s.App.WorkspaceDir
	}
	node, err = cluster.BindNode(ctx, authority.ClusterID(), c.ID, cluster.NodeDependencies{
		WorkspaceDir: workspaceDir,
		Authority:    authority, Parents: authority, Mirror: parents, Journal: journal, Tasks: s.Local,
		Launcher: s.App.Launcher, Host: s.Runtime, Git: s.Queries.Git, GitAuthority: authority,

		Bundles: cluster.Bundles{Directory: filepath.Join(filepath.Dir(layout.NodeJournalDB), "bundles"),
			Locks: platform.Locks{}},
		Codec: codec, Repositories: c.Boundary.Repositories, AutoFetch: c.AutoFetch, ManagedRoot: c.ManagedRoot,
		Observe: func(ctx context.Context, b ports.NodeBinding) (ports.NodeObservation, error) {
			return observation(b).Observe(ctx)
		},
	})
	if err != nil {
		return nil, errors.Join(err, closeAll())
	}
	if embedded != nil {
		node.Repositories, err = embedded.EmbeddedRepositories(ctx, node.Binding, enroll)
		if err != nil {
			return nil, errors.Join(err, closeAll())
		}
		aliases = aliases[:0]
		for alias := range node.Repositories {
			aliases = append(aliases, alias)
		}
		slices.Sort(aliases)
		c.Boundary.Repositories = node.Repositories
	}
	if err = observation(node.Binding).Bind(ctx, authority, c.Boundary.Repositories, c.Token); err != nil {
		return nil, errors.Join(err, closeAll())
	}
	proxy := c.BudgetProxy
	if proxy == nil {
		proxy, _ = authority.(*cluster.NodeProxyClient)
	}
	if proxy != nil {
		s.bindExecutionBudget(proxy.ExecutionBudget(node.Binding))
	}
	node.Parent.Integration.Observe = s.Queries.cachePreview
	node.Parent.Preview = func(ctx context.Context, ex ports.ChildExecution, query ports.MergePreviewQuery) (ports.EvidenceView, error) {
		return s.Queries.runPreview(ctx, ex.Child.Task, query, func(refresh bool) (previewPlan, error) {
			snapshot := ex.Authority
			if refresh {
				updated, err := authority.Parent(ctx, ex.Parent)
				if err != nil {
					return previewPlan{}, err
				}
				if snapshot == nil || snapshot.Definition.Digest != updated.Definition.Digest || !bytes.Equal(snapshot.Document, updated.Document) {
					return previewPlan{}, contract.Error(ports.ErrBindingChanged, nil)
				}
				snapshot = &updated
			}
			return s.Queries.previewPlan(ctx, ex.Child.Task, snapshot, &ex.Child, query)
		})
	}
	node.BoardObservations = s.boardSamples
	if hasChecks {
		checks.Env = s.LauncherEnvironment()
		node.HostChecks = &cluster.NodeHostChecks{Store: s.Local, Git: s.Queries.Git, Checks: checks, ActionPolicy: cfg.actionPolicy,
			Root: root, Locks: platform.Locks{}, Inspector: inspector, Lifetime: ctx, Continue: s.App.ContinueHostCheck}
	}
	node.WorkerVersions = versions
	s.Node = node
	s.Runtime.Node = &node.Binding
	s.Runtime.Embedded = embedded != nil
	s.App.RejectMaterial = materialGuard(c.Boundary.CredentialNames, protected...)
	if embedded != nil {
		node.ReconcileExecutor = s.reconcileExecutor
		return closeAll, nil
	}
	s.NodeRPC = cluster.RPCHandler{Node: node, ProjectNode: resourceNode, ResolveRepository: s.App.ResolveRepository,
		ControllerToken: c.Token, AllowedHosts: c.Boundary.AllowedHosts,
		AllowedOrigins: c.Boundary.AllowedOrigins, MaxBodyBytes: c.Boundary.MaxBodyBytes}
	return closeAll, nil
}

func hostCheckCredentialValues(checks verification.Checks, protected []string) []string {
	values := append(slices.Clone(checks.TransportCredentialValues), protected...)
	for _, name := range checks.TransportCredentialNames {
		if value := os.Getenv(name); value != "" {
			values = append(values, value)
		}
	}
	return values
}

func (s *Services) boardSamples(ctx context.Context, after ports.TaskID) ([]ports.BoardObservation, error) {
	rows, err := s.Local.BoardObservations(ctx, after)
	if err != nil {
		return nil, err
	}
	report, _ := s.Layout.ObserverStatus(ctx)
	for i := range rows {
		if stall := rows[i].Stall; stall != nil && !currentObserverSample(report, &stall.ObservedAt) {
			rows[i].Stall = nil
		}
	}
	return rows, nil
}
