package host

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

// Notification consumers can outlive both the submitting process and the
// original grant. Rebuild the operator's view for each read and send fence.
type deploymentDecisions struct{ host *Services }

func (d deploymentDecisions) service(ctx context.Context, c ports.Caller, op ports.Operation) (cluster.Service, error) {
	var empty cluster.Service
	if !auth.PolicyCurrent(ctx) {
		return empty, contract.Error(ports.ErrStaleRequest, nil)
	}
	// The enrolled CLI reader has no worker runtime. Its local owner
	// needs only the pinned inventory and policy for this decision.
	s := d.host
	if c != auth.LocalCaller() {
		if s.Runtime == nil {
			return empty, contract.Error(ports.ErrForbidden, nil)
		}
		s = s.requestSession()
		if _, err := s.Queries.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op}); err != nil {
			return empty, err
		}
	}
	store := s.Controller.Session()
	binding, repos, err := store.EmbeddedInventory(ctx)
	if err != nil {
		return empty, err
	}
	node := &cluster.Node{Binding: binding, Repositories: repos}
	var grants map[ports.PrincipalID]cluster.PrincipalGrant
	if c == auth.LocalCaller() {
		if binding.Node != "local" || binding.Cluster != store.Cluster {
			return empty, contract.Error(ports.ErrNodeIdentityMismatch, nil)
		}
		grants = embeddedOwnerGrant(binding.Node, repos, store.EmbeddedPeers())
	} else {
		p, _ := auth.PrincipalFromContext(ctx)
		grant := s.requestGrant(ctx, p, node, c, op, "")
		grants = map[ports.PrincipalID]cluster.PrincipalGrant{c.Principal: grant}
	}
	service := cluster.Service{Authority: store, Auth: cluster.Grants{Authority: store, Principals: grants}}
	if cfg, ok := auth.ConfigFromContext(ctx); ok {
		service.CurrentProtectedValues = cfg.ProtectedTokens
	}
	return service, nil
}

func (d deploymentDecisions) Authorize(ctx context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	service, err := d.service(ctx, r.Caller, r.Operation)
	if err != nil {
		return ports.AuthorizedScope{}, err
	}
	r.Caller.Authority = ports.ClusterAuthority
	return service.Auth.Authorize(ctx, r)
}

func (d deploymentDecisions) ReadExecutionBoard(ctx context.Context, c ports.Caller, q ports.ExecutionBoardQuery) (ports.ExecutionBoardSnapshot, error) {
	// The task gateway has already translated enrolled callers for dispatch.
	// Authorize against the listener identity again, just as for an outbox
	// read, before projecting the controller's authorized rows.
	c.Authority = ports.LocalAuthority
	service, err := d.service(ctx, c, ports.OpStatus)
	if err != nil {
		return ports.ExecutionBoardSnapshot{}, err
	}
	c.Authority = ports.ClusterAuthority
	return service.ReadExecutionBoard(ctx, c, q)
}

// Only trusted host admissions create a private origin route. Network
// operators always use the configured, currently approved destinations.
func desktopOrigin(c ports.Caller, r ports.NotificationRoute) bool {
	local := auth.LocalCaller()
	return c == local && r.Owner == local.Principal && r.Channel == ports.ChannelCodex &&
		r.Root == r.Task && r.ID == contract.SubmissionRouteID(r.Task)
}

func (s *Services) configureDeploymentDecisions() {
	s.Controller.Projects = s.ProjectStore
	access := deploymentDecisions{host: s}
	decide := auth.NotificationDecisionGrant(access)
	read := auth.NotificationOperatorGrant(access)
	board := application.ExecutionBoard{Reader: access}
	s.Gateway.Backend.Board = board
	s.Gateway.Backend.FailureMuted = s.Controller.TaskFailureMuted
	s.Gateway.Backend.PreviewOrigin = SubmissionOrigin
	s.Gateway.Backend.OriginPolicy = s.Layout.submissionOriginPolicy
	s.Gateway.Backend.SubmissionOrigin = submissionOriginLookup(s.Controller, s.Controller.BoardNotifications())
	mute := s.Layout.boardDeliveryMute(access)
	s.Gateway.Backend.Notification = application.BoardNotifications{
		Store: s.Controller.BoardNotifications(), Board: board,
		AuthorizeTarget: func(ctx context.Context, c ports.Caller, r ports.NotificationRoute) bool {
			return desktopOrigin(c, r) || auth.AuthorizeNotificationTarget(ctx, c, r)
		},
		CanDecide: func(ctx context.Context, c ports.Caller, r ports.NotificationRoute, id ports.TaskID, op ports.Operation) bool {
			if !desktopOrigin(c, r) {
				return decide(ctx, c, r, id, op)
			}
			_, err := access.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op, Task: &ports.TaskTarget{TaskID: id}})
			return err == nil
		},
		QuestionActor: auth.NotificationQuestionActor,
		CanReadRoute: func(ctx context.Context, c ports.Caller, r ports.NotificationRoute) bool {
			return desktopOrigin(c, r) || read(ctx, c, r)
		},
		PolicyCurrent:          auth.NotificationPolicyCurrent,
		OriginCompletionPolicy: s.Layout.originCompletionPolicy(access),
		DeliveryMute:           mute,
		StallCurrent: func(ctx context.Context, at *time.Time) bool {
			report, _ := s.Layout.ObserverStatus(ctx)
			return currentObserverSample(report, at)
		},
		CodexReady: s.Layout.codexRouteReady, ParentOrigin: s.Controller.ParentBlockerDelivery,
	}
}

// The desktop driver releases its execution lock while a question is open.
// Observe the enrolled execution ledger independently of dispatch. Never
// contact peers or renew their receipts on the strength of a local read.
func (s *Services) observeDesktopDecisions(ctx context.Context) error {
	store := s.Controller.Session()
	binding, _, err := store.EmbeddedInventory(ctx)
	if err != nil {
		return err
	}
	instance, err := s.Local.ExecutionInstance(ctx)
	if err != nil {
		return err
	}
	if binding.Node != "local" || binding.Cluster != store.Cluster || binding.Instance != instance || instance == "" {
		return contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	sites, err := store.NodeInventory(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(sites, func(site ports.NodeObservation) bool { return site.Binding == binding })
	if i < 0 {
		return contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	site := sites[i]
	sample := cluster.NodeObserver{
		Binding: binding, Aliases: site.Repositories, Capacity: embeddedCapacity, Witnesses: s.Local,
		Runtime: func(ctx context.Context) (ports.RuntimeInstance, error) {
			draining, err := s.Local.IsDraining(ctx)
			now := time.Now().UTC()
			r := ports.RuntimeInstance{Binding: &binding, ObservedAt: &now, Current: true, State: ports.ObservationUnknown,
				Declaration: ports.RuntimeDeclaration{Role: "node", Version: Version, Schema: ports.LocalSchemaVersion,
					Handover: ports.RuntimeHandoverVersion, Policy: ports.ObserverOnly}}
			if !draining {
				r.State = ports.ObservationWitnessed
			}
			return r, err
		},
		Capabilities:     func(context.Context) (ports.DoctorReport, error) { return site.Capabilities, nil },
		RepositoryStates: func(context.Context) []ports.RepositoryState { return site.RepositoryStates },
	}
	// Keep one cursor until the entire local ledger has been sampled. Each
	// page still passes the normal node, run and generation write fences.
	node := &cluster.Node{Binding: binding, Observation: sample.Observe}
	more := true
	node.BoardObservations = func(ctx context.Context, after ports.TaskID) ([]ports.BoardObservation, error) {
		rows, err := s.boardSamples(ctx, after)
		more = len(rows) == ports.BoardObservationBatchSize
		return rows, err
	}
	for more {
		if err := node.RecordHeartbeat(ctx, store); err != nil {
			return err
		}
	}
	return nil
}

func (s *Services) pollDeploymentOrigins(ctx context.Context, sender observer.BoardCodexSender) error {
	notices, ok := s.Gateway.Backend.Notification.(application.BoardNotifications)
	if !ok || notices.Store == nil {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	// Private CLI origins share one controller outbox with ordinary routes.
	// VerifyAttempt rechecks the current task and occurrence before sending.
	return pollBoardCodex(ctx, notices, auth.LocalCaller(), func(ctx context.Context) context.Context { return ctx }, sender)
}
