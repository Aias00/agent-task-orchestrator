package host

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

type notificationReader struct {
	layout     Layout
	caller     ports.Caller
	authorizer ports.Authorizer
	gateway    *gateway.Gateway
}

// Keep the public binding separate from the checkout selected for delivery.
// A member uses its own placement even though its origin belongs to the root.
type notificationTask struct {
	binding    ports.TaskBinding
	policyRepo ports.Repository
}

func (s *Services) localNotificationReader() (notificationReader, error) {
	if s.Local == nil || s.App == nil || s.App.NodeStore && s.Controller == nil {
		return notificationReader{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	access := s.App.Authorization
	if s.Controller != nil {
		access = deploymentDecisions{host: s}
	}
	return notificationReader{layout: s.Layout, caller: auth.LocalCaller(), authorizer: access, gateway: s.Gateway}, nil
}

func (r notificationReader) authorize(ctx context.Context, id ports.TaskID, op ports.Operation) (notificationTask, error) {
	var task notificationTask
	if err := contract.RequireID(string(id), "task"); err != nil {
		return task, err
	}
	if r.authorizer == nil {
		return task, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if r.caller.Authority == ports.ClusterAuthority {
		p, ok := auth.PrincipalFromContext(ctx)
		if !ok || p.Authority != ports.ClusterAuthority || !p.HasScope(op) ||
			r.caller != auth.NetworkCaller(p, r.caller.Origin, p.Authority) || !auth.PolicyCurrent(ctx) {
			return task, contract.Error(ports.ErrForbidden, nil)
		}
	}
	scope, err := r.authorizer.Authorize(ctx, ports.AuthorityRequest{
		Caller: r.caller, Operation: op, Task: &ports.TaskTarget{TaskID: id},
	})
	if err != nil {
		return task, err
	}
	if scope.Task == nil || scope.Task.ID != id {
		return task, contract.Error(ports.ErrBindingChanged, &id)
	}
	task.binding, task.policyRepo = *scope.Task, scope.Task.Repository
	if scope.Repo != nil {
		task.policyRepo = *scope.Repo
	}
	return task, nil
}

// ControllerWake is the trusted local read entry point for a live controller
// preflight. Callers supply only a public task ID. Historical projections must
// use stored evidence instead of taking another sample.
func (s *Services) ControllerWake(ctx context.Context, id ports.TaskID) (ports.ControllerWakeDiagnostic, error) {
	reader, err := s.localNotificationReader()
	if err != nil {
		return ports.ControllerWakeDiagnostic{}, err
	}
	return reader.controllerWake(ctx, id)
}

// ClusterControllerWake runs on the standalone controller host. Pass the
// NewClusterGateway instance and the same authenticated context and caller
// used for cluster status. The gateway resolves both grants and the original
// route. No local execution store or caller-supplied destination is needed.
func (l Layout) ClusterControllerWake(ctx context.Context, g *gateway.Gateway, caller ports.Caller, id ports.TaskID) (ports.ControllerWakeDiagnostic, error) {
	if caller.Authority != ports.ClusterAuthority || g == nil {
		return ports.ControllerWakeDiagnostic{}, contract.Error(ports.ErrForbidden, nil)
	}
	reader := notificationReader{layout: l, caller: caller, authorizer: g.Backend.Authorizer, gateway: g}
	return reader.controllerWake(ctx, id)
}

func (r notificationReader) controllerWake(ctx context.Context, id ports.TaskID) (ports.ControllerWakeDiagnostic, error) {
	task, err := r.authorize(ctx, id, ports.OpStatus)
	if err != nil {
		return ports.ControllerWakeDiagnostic{}, err
	}
	cfg, err := readSettings(r.layout)
	if err != nil {
		return ports.ControllerWakeDiagnostic{}, err
	}
	return r.taskControllerWake(ctx, task, hostWakeDiagnostic(cfg, cfg.muted(task.policyRepo.Root))), nil
}

// Discover executables without starting a provider or selecting a thread.
// Presence alone cannot establish either queue support or deliverability.
func hostWakeDiagnostic(cfg settings, repoMuted bool) ports.ControllerWakeDiagnostic {
	d := ports.ControllerWakeDiagnostic{
		Capabilities: ports.ControllerWakeCapabilities{
			QueueRead: ports.WakeUnknown, NotificationDelivery: ports.WakeUnknown,
			NativeWakeAck: ports.WakeUnsupported, ReadAck: ports.WakeUnsupported,
		},
		Reachability: ports.ControllerUnknown, Source: "host_commands", ObservedAt: time.Now().UTC(),
	}
	d.Capabilities.QueueReadCommand = (provider.Adapter{}).ResolveExecutable(ports.ProviderCodex) != ""
	if !d.Capabilities.QueueReadCommand {
		d.Capabilities.QueueRead = ports.WakeUnavailable
	}
	binary, err := queueBinary(cfg.QueueBin)
	d.Capabilities.NotificationCommand = err == nil && binary != ""
	if !d.Capabilities.NotificationCommand || !d.Capabilities.QueueReadCommand {
		d.Capabilities.NotificationDelivery = ports.WakeUnavailable
	}
	if !cfg.noticePolicy().Enabled || repoMuted {
		d.Source, d.Reachability = "notification_policy", ports.ControllerMuted
		d.Capabilities.NotificationDelivery = ports.WakeBlocked
	}
	return d
}

func (r notificationReader) taskControllerWake(ctx context.Context, task notificationTask, d ports.ControllerWakeDiagnostic) ports.ControllerWakeDiagnostic {
	if d.Reachability == ports.ControllerMuted {
		return d
	}
	d.Source = "submission_origin"
	if r.gateway == nil || r.gateway.Backend.SubmissionOrigin == nil || ctx.Err() != nil || !r.gateway.ResponseCurrent(ctx) {
		return d
	}
	root := task
	if task.binding.ParentID != nil {
		parent, err := r.authorize(ctx, *task.binding.ParentID, ports.OpStatus)
		if err != nil || parent.binding.Kind != ports.ParentTask {
			return d
		}
		root = parent
	}
	if root.binding.Kind != ports.ParentTask && root.binding.Kind != ports.StandaloneTask {
		return d
	}
	origin, err := r.gateway.Backend.SubmissionOrigin(ctx, root.binding)
	d.ObservedAt = time.Now().UTC()
	if err != nil || ctx.Err() != nil || !r.gateway.ResponseCurrent(ctx) {
		return d
	}
	switch {
	case origin.Kind == "" || origin.Kind == "cli" || origin.Kind == "codex" && (origin.SessionID == nil || *origin.SessionID == ""):
		d.Reachability, d.Capabilities.NotificationDelivery = ports.ControllerUnbound, ports.WakeBlocked
	case origin.Kind == "dsh" && root.binding.Kind == ports.ParentTask:
		d.Capabilities.QueueRead, d.Capabilities.NotificationDelivery = ports.WakeUnsupported, ports.WakeUnsupported
		if r.registeredPull(ctx, task, root, origin) {
			d.Source, d.Reachability = "dsh_registration", ports.ControllerPullOnly
		}
		d.ObservedAt = time.Now().UTC()
	case origin.Kind != "codex":
		d.Reachability, d.Capabilities.NotificationDelivery = ports.ControllerUnsupported, ports.WakeUnsupported
	case d.Capabilities.NotificationDelivery == ports.WakeUnavailable:
		d.Source, d.Reachability = "host_commands", ports.ControllerProbeUnavailable
	default:
		target := *origin.SessionID
		sender := codexNoticeSender{layout: r.layout}
		observed := sender.observeControllerQueue(ctx, target, d)
		observed.ObservedAt = time.Now().UTC()
		if r.stillBound(ctx, task, root, origin.Kind, target) {
			return observed
		}
	}
	return d
}

// The checkpoint and authenticated request can both predate a registration
// change. Recheck the workflow grants and the owner's durable registration
// after resolving the member and root again. No inbox contents are needed.
func (r notificationReader) registeredPull(ctx context.Context, task, root notificationTask, origin ports.SubmissionOrigin) bool {
	cfg, ok := auth.ConfigFromContext(ctx)
	if !ok || r.caller.Origin != ports.OriginMCP || !r.caller.DSHSession.Valid() ||
		root.binding.Owner != r.caller.Principal || origin.SessionID == nil || string(r.caller.DSHSession) != *origin.SessionID {
		return false
	}
	p, ok := cfg.Principals[r.caller.Principal]
	if !ok || p.Authority != r.caller.Authority || r.caller != auth.NetworkCaller(p, ports.OriginMCP, p.Authority) ||
		!r.stillBound(ctx, task, root, origin.Kind, *origin.SessionID) {
		return false
	}
	service, ok := r.gateway.Backend.Queries.(cluster.Service)
	if !ok || service.Authority == nil {
		return false
	}
	authority := service.Authority
	if sessions, ok := authority.(interface {
		ControllerSession() ports.ControllerAuthority
	}); ok {
		authority = sessions.ControllerSession()
	}
	if authority == nil {
		return false
	}
	parent, err := authority.Parent(ctx, root.binding.ID)
	if err != nil || parent.Task.ID != root.binding.ID || parent.Task.Owner != r.caller.Principal ||
		len(parent.Definition.NodeRepositories) == 0 || !reflect.DeepEqual(record.ParentSubmissionOrigin(parent), origin) {
		return false
	}
	return currentPullGrant(ctx, authority, parent, r.caller) && ctx.Err() == nil && r.gateway.ResponseCurrent(ctx)
}

func currentPullGrant(ctx context.Context, authority ports.ControllerAuthority, parent ports.ParentSnapshot, caller ports.Caller) bool {
	// Both standalone stores fence Parent reads against the committed policy.
	// ReloadablePolicy pins DSH registrations and workflow repository grants.
	var policy ports.JSONDocument
	var managed *postgres.Store
	switch store := authority.(type) {
	case *postgres.Store:
		policy, managed = store.Policy, store
	case *sqlite.Controller:
		// Only an embedded controller issues a distinct enrollment handle.
		if store.ControllerSession() != store {
			return embeddedPullGrant(ctx, store, parent, caller)
		}
		policy = store.Policy
	default:
		return false
	}
	var cfg struct {
		Principals map[ports.PrincipalID]json.RawMessage `json:"principals"`
	}
	var owner struct {
		Session ports.DSHSessionID                 `json:"dsh_session_id"`
		Grants  map[ports.NodeID][]ports.RepoAlias `json:"grants"`
	}
	if json.Unmarshal(policy, &cfg) != nil || json.Unmarshal(cfg.Principals[caller.Principal], &owner) != nil ||
		owner.Session != caller.DSHSession {
		return false
	}
	var dynamic map[ports.NodeID]map[ports.RepoAlias]bool
	for node, repo := range parent.Definition.NodeRepositories {
		if slices.Contains(owner.Grants[node], repo.Alias) {
			continue
		}
		if managed != nil && dynamic == nil {
			var err error
			dynamic, err = managed.ManagedRepositoryGrants(ctx, caller.Principal)
			if err != nil {
				return false
			}
		}
		if !dynamic[node][repo.Alias] {
			return false
		}
	}
	return true
}

// The embedded listener publishes registration independently of the gateway
// policy. Pin its replacement fence across the site checks and the single
// owner lookup in the controller's read-only notification transaction.
func embeddedPullGrant(ctx context.Context, store *sqlite.Controller, parent ports.ParentSnapshot, caller ports.Caller) bool {
	ledger, ok := store.BoardNotifications().(record.NotificationLedger)
	if !ok || ledger.Run == nil {
		return false
	}
	lease, err := store.PinRemoteExecutionGrants(ctx)
	if err != nil {
		return false
	}
	defer lease.Release()
	for node, repo := range parent.Definition.NodeRepositories {
		if ctx.Err() != nil || !store.ExecutionGranted(caller.Principal, node, repo.Alias) {
			return false
		}
	}
	var registered bool
	err = ledger.Run(ctx, false, func(q record.NotificationQuery) error {
		return q.Row(`SELECT json_extract(CAST(policy AS TEXT),'$.Control') = 1
			AND json_extract(CAST(policy AS TEXT),'$.Session') = ?
			FROM embedded_grants WHERE principal = ?`, caller.DSHSession, caller.Principal).Scan(&registered)
	})
	return err == nil && registered
}

// Lease contention and the provider RPC can outlive a route or a grant.
// Discard every target-specific observation if either binding has changed.
func (r notificationReader) stillBound(ctx context.Context, task, root notificationTask, kind, target string) bool {
	if ctx.Err() != nil || !r.gateway.ResponseCurrent(ctx) {
		return false
	}
	current, err := r.authorize(ctx, task.binding.ID, ports.OpStatus)
	if err != nil || !reflect.DeepEqual(current, task) {
		return false
	}
	if task.binding.ParentID != nil {
		current, err = r.authorize(ctx, root.binding.ID, ports.OpStatus)
		if err != nil || !reflect.DeepEqual(current, root) {
			return false
		}
	}
	origin, err := r.gateway.Backend.SubmissionOrigin(ctx, current.binding)
	return err == nil && origin.Kind == kind && origin.SessionID != nil && *origin.SessionID == target &&
		ctx.Err() == nil && r.gateway.ResponseCurrent(ctx)
}

// The diagnostic shares the sender's destination lease through the list.
// Release it immediately, including when the caller cancels.
func (sender codexNoticeSender) observeControllerQueue(ctx context.Context, target string, d ports.ControllerWakeDiagnostic) ports.ControllerWakeDiagnostic {
	d.Source = "codex_session_index"
	ok, err := sender.VerifyTarget(ctx, target)
	if err != nil || ctx.Err() != nil {
		d.Reachability = ports.ControllerProbeUnavailable
		return d
	}
	if !ok {
		d.Reachability, d.Capabilities.NotificationDelivery = ports.ControllerInvalidTarget, ports.WakeBlocked
		return d
	}
	d.Source = "codex_queue_list"
	lease, err := sender.AcquireQueueSlot(ctx, target)
	if lease != nil {
		err = lease.Release()
	}
	switch {
	case ports.Is(err, ports.ErrUnsupportedCapability):
		d.Reachability, d.Capabilities.QueueRead = ports.ControllerUnsupported, ports.WakeUnsupported
		d.Capabilities.NotificationDelivery = ports.WakeBlocked
	case err != nil || ctx.Err() != nil:
		d.Source = "codex_queue_slot"
		d.Reachability, d.Capabilities.QueueRead = ports.ControllerProbeUnavailable, ports.WakeUnavailable
	case lease == nil:
		d.Reachability, d.Capabilities.QueueRead = ports.ControllerQueueOccupied, ports.WakeSupported
		d.Capabilities.NotificationDelivery = ports.WakeBlocked
	default:
		d.Reachability, d.Capabilities.QueueRead = ports.ControllerCanAttempt, ports.WakeSupported
		d.Capabilities.NotificationDelivery = ports.WakeAttemptable
	}
	return d
}
