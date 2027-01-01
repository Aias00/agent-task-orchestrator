// Package application implements the local standalone command use cases. It
// delegates parent and cluster operations to their respective task authority.
package application

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	atoruntime "github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

type Local struct {
	// ControllerSubmit replaces standalone authority on an embedded host.
	ControllerSubmit func(context.Context, ports.Caller, ports.SubmitRequest) (ports.SubmissionReceipt, error)
	ActionPolicy     contract.ActionPolicy
	Rows             ports.TaskRows
	Runs             ports.LocalRunTx
	Control          ports.LocalControlTx
	Material         ports.TaskMaterialTx
	Journal          ports.RequestJournal
	Authorization    ports.Authorizer
	Codec            ports.ContractCodec
	Worktrees        ports.Worktrees
	Products         ports.Products
	Launcher         ports.RunLauncher
	Executor         ports.RunExecutor
	Stopper          atoruntime.Stopper
	Locks            ports.HostLocks
	StateRoot        string
	WorkspaceDir     string
	CreateWorkspace  func(context.Context, ports.Repository) error
	FollowupVersion  string

	RemoteDeliveryJournal ports.RemoteDeliveryJournal
	RemoteDeliveryOrigin  func(context.Context, ports.Repository) (ports.SHA256, ports.RemoteDeliveryProbe, error)

	Parent  ports.TaskCommands
	Cluster ports.TaskCommands
	// ResolveRepository establishes the canonical Git primary root and
	// repository key before request lookup. CLI aliases require policy.
	ResolveRepository func(context.Context, string) (ports.Repository, error)
	// Origin is derived from trusted local submission context or authorized
	// transport config. A business request cannot supply a native session.
	Origin func(context.Context, ports.Caller) (ports.SubmissionOrigin, error)
	// Preflight checks declared/configured worker support before worktree
	// creation or resume, including the baseline DSH policy gate.
	Preflight func(context.Context, ports.FrozenSpec) error
	// PreflightPreview collects read-only pre-dispatch environment evidence
	// for Validate previews without touching credentials or invoking probes.
	PreflightPreview func(context.Context, ports.PreflightPreviewRequest) (*ports.PreflightSummary, error)
	// NodeStore is selected by the host composition root. Local API calls
	// cannot treat a node mirror as an independent standalone authority.
	NodeStore bool
	// GlobalInboxQuestions applies parent authority visibility before pagination.
	GlobalInboxQuestions func(context.Context) ([]ports.Question, error)
	// RejectMaterial checks configured secrets in text, references and source provenance.
	RejectMaterial func([]byte) bool
}

var _ ports.TaskCommands = (*Local)(nil)

const (
	rpcTimeout = 5 * time.Second
	// Placement includes multiple Git probes and, on submit, worktree creation.
	placementTimeout = 15 * time.Second
)

func rpc(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, rpcTimeout)
}

func api(code ports.ErrorCode) error { return contract.Error(code, nil) }

func trustedLocal(c ports.Caller) bool {
	return c.Authority == ports.LocalAuthority && c.Origin == ports.OriginCLI && c.Principal == "@local"
}

func (a *Local) authorize(ctx context.Context, caller ports.Caller, op ports.Operation, target *ports.TaskTarget,
	repo *ports.RepoAlias, node *ports.NodeID) (ports.AuthorizedScope, error) {
	if caller.Principal == "" {
		return ports.AuthorizedScope{}, api(ports.ErrAuthRequired)
	}
	if a.Authorization == nil {
		return ports.AuthorizedScope{}, api(ports.ErrUnsupportedCapability)
	}
	return a.Authorization.Authorize(ctx, ports.AuthorityRequest{Caller: caller, Operation: op, Task: target, Repo: repo, Node: node})
}

func (a *Local) selectTask(ctx context.Context, c ports.Caller, op ports.Operation, target ports.TaskTarget) (ports.TaskRecord, ports.TaskCommands, error) {
	if err := contract.RequireID(string(target.TaskID), "task"); err != nil {
		return ports.TaskRecord{}, nil, err
	}
	if target.ChildTaskID != nil {
		if err := contract.RequireID(string(*target.ChildTaskID), "task"); err != nil {
			return ports.TaskRecord{}, nil, err
		}
	}
	scope, err := a.authorize(ctx, c, op, &target, nil, nil)
	if err != nil {
		return ports.TaskRecord{}, nil, err
	}
	if c.Authority == ports.ClusterAuthority {
		if a.Cluster == nil {
			return ports.TaskRecord{}, nil, api(ports.ErrClusterTaskConfigRequired)
		}
		return ports.TaskRecord{}, a.Cluster, nil
	}
	if c.Authority != ports.LocalAuthority {
		return ports.TaskRecord{}, nil, api(ports.ErrForbidden)
	}
	if scope.Task != nil && scope.Task.Kind != ports.StandaloneTask {
		if a.Parent == nil {
			return ports.TaskRecord{}, nil, api(ports.ErrParentTaskControl)
		}
		return ports.TaskRecord{}, a.Parent, nil
	}
	if target.ChildTaskID != nil {
		return ports.TaskRecord{}, nil, api(ports.ErrUsage)
	}
	if a.NodeStore {
		return ports.TaskRecord{}, nil, api(ports.ErrClusterTaskConfigRequired)
	}
	record, err := a.Rows.Task(ctx, target.TaskID)
	if err != nil {
		return record, nil, err
	}
	if record.Summary.Task.Kind != ports.StandaloneTask {
		return ports.TaskRecord{}, nil, api(ports.ErrParentTaskControl)
	}
	if record.Summary.Task.Node != nil || record.Origin.Kind == "cluster_host_git" || record.Origin.Kind == "cluster" {
		return ports.TaskRecord{}, nil, api(ports.ErrClusterTaskConfigRequired)
	}
	if scope.Task != nil && !sameTask(*scope.Task, record.Summary.Task) {
		return ports.TaskRecord{}, nil, api(ports.ErrBindingChanged)
	}
	if scope.Task == nil && !trustedLocal(c) {
		return ports.TaskRecord{}, nil, api(ports.ErrForbidden)
	}
	ports.BindIngress(ctx, record.Summary.Task, nil, nil)
	return record, nil, nil
}

func sameTask(a, b ports.TaskBinding) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.Repository.Root == b.Repository.Root && a.Repository.Key == b.Repository.Key
}

// External nodes are never trusted path resolvers. The CLI that owns an
// in-process controller still resolves paths under its normal host grants.
func (a *Local) executionReplica(c ports.Caller) bool {
	return a.NodeStore && !(a.ControllerSubmit != nil && trustedLocal(c))
}

// LocalRepository resolves a trusted host selection before controller admission.
func (a *Local) LocalRepository(ctx context.Context, c ports.Caller, src ports.SpecSource) (ports.Repository, error) {
	if !trustedLocal(c) || src.Node != nil {
		return ports.Repository{}, api(ports.ErrForbidden)
	}
	if a.workspaceSource(c, src) {
		return ports.Repository{}, a.workspaceAuthorized(ctx, c, ports.OpSubmit, src)
	}
	return a.repository(ctx, c, ports.OpSubmit, src)
}

func (a *Local) repository(ctx context.Context, c ports.Caller, op ports.Operation, src ports.SpecSource) (ports.Repository, error) {
	var alias *ports.RepoAlias
	if src.RepoAlias != "" {
		if !contract.ValidAlias(string(src.RepoAlias)) {
			return ports.Repository{}, api(ports.ErrInvalidRepo)
		}
		alias = &src.RepoAlias
	}
	auth, err := a.authorize(ctx, c, op, nil, alias, src.Node)
	if err != nil {
		return ports.Repository{}, err
	}
	if c.Authority != ports.LocalAuthority || src.Node != nil || a.executionReplica(c) {
		return ports.Repository{}, api(ports.ErrClusterTaskConfigRequired)
	}
	selected := src.LocalRepoPath
	if selected != "" && !trustedLocal(c) || src.SpecDirectory != "" && !trustedLocal(c) {
		return ports.Repository{}, api(ports.ErrForbidden)
	}
	var bound ports.Repository
	if auth.Repo != nil {
		bound = *auth.Repo
	} else {
		if alias != nil || !trustedLocal(c) || selected == "" {
			return ports.Repository{}, api(ports.ErrForbidden)
		}
		if a.ResolveRepository == nil {
			return ports.Repository{}, api(ports.ErrUnsupportedCapability)
		}
		bound, err = a.ResolveRepository(ctx, selected)
		if err != nil {
			return bound, err
		}
	}
	if attempt := ports.Ingress(ctx); attempt != nil {
		attempt.Repository = src.RepoAlias
	}
	bound.Alias = src.RepoAlias
	return bound, nil
}

func (a *Local) workspaceSource(c ports.Caller, src ports.SpecSource) bool {
	return c.Authority == ports.LocalAuthority && src.RepoAlias == "" && src.LocalRepoPath == ""
}

func (a *Local) workspaceAuthorized(ctx context.Context, c ports.Caller, op ports.Operation, src ports.SpecSource) error {
	if a.executionReplica(c) || src.Node != nil {
		return api(ports.ErrClusterTaskConfigRequired)
	}
	if a.WorkspaceDir == "" || a.CreateWorkspace == nil {
		return api(ports.ErrUnsupportedCapability)
	}
	if a.Authorization == nil {
		return api(ports.ErrUnsupportedCapability)
	}
	_, err := a.Authorization.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op, Workspace: true})
	return err
}

func (a *Local) WorkspaceSpec(src ports.SpecSource, repo ports.Repository) (ports.FrozenSpec, []string, error) {
	spec, materials, err := contract.NormalizeWorkspace(src, repo)
	if err != nil {
		return spec, nil, err
	}
	total := 0
	for _, material := range materials {
		payload, err := task.InputPayload(ports.InputAddRequest{Text: material}, nil)
		if err != nil {
			return spec, nil, err
		}
		total += len(payload)
		if total > task.MaxInputBytes {
			return spec, nil, api(ports.ErrInputLimit)
		}
		if a.RejectMaterial != nil && a.RejectMaterial(payload) {
			return spec, nil, api(ports.ErrInvalidEvidence)
		}
	}
	return spec, materials, validateLocalTaskPolicy(spec)
}

func (a *Local) Validate(ctx context.Context, c ports.Caller, src ports.SpecSource) (ports.ValidationReceipt, error) {
	call, cancel := context.WithTimeout(ctx, placementTimeout)
	defer cancel()
	if err := a.retryAccess(c, src.RetryFrom); err != nil {
		return ports.ValidationReceipt{}, err
	}
	if a.workspaceSource(c, src) {
		if src.RetryFrom != nil {
			return ports.ValidationReceipt{}, api(ports.ErrUsage)
		}
		if err := a.workspaceAuthorized(call, c, ports.OpValidate, src); err != nil {
			return ports.ValidationReceipt{}, err
		}
		spec, _, err := a.WorkspaceSpec(src, ports.Repository{})
		if err != nil {
			return ports.ValidationReceipt{}, err
		}
		preview, err := contract.ValidationPreview(spec, ports.SpecNormalization{Source: src})
		if err == nil {
			preview, err = a.attachPreflightPreview(call, preview, ports.PreflightPreviewRequest{Spec: &spec, Workspace: true})
		}
		return ports.ValidationReceipt{Spec: &spec, Preview: preview}, err
	}
	repo, err := a.repository(call, c, ports.OpValidate, src)
	if err != nil {
		return ports.ValidationReceipt{}, err
	}
	request := ports.SpecNormalization{Source: src, Repository: repo}
	isParent, err := contract.IsParentSpec(src.RawSpec)
	if err != nil {
		return ports.ValidationReceipt{}, err
	}
	if isParent {
		if src.RetryFrom != nil {
			return ports.ValidationReceipt{}, api(ports.ErrUsage)
		}
		definition, err := a.Codec.NormalizeParent(call, request)
		if err != nil {
			return ports.ValidationReceipt{}, err
		}
		for _, child := range definition.Children {
			if err := validateLocalTaskPolicy(child.Spec); err != nil {
				return ports.ValidationReceipt{}, err
			}
		}
		if err := validateLocalTaskPolicy(definition.Spec); err != nil {
			return ports.ValidationReceipt{}, err
		}
		preview, err := contract.ParentValidationPreview(definition)
		if err == nil {
			preview, err = a.attachPreflightPreview(call, preview, ports.PreflightPreviewRequest{Parent: &definition, Repo: repo})
		}
		return ports.ValidationReceipt{Parent: &definition, Preview: preview}, err
	}
	spec, err := a.Codec.NormalizeTask(call, request)
	if err != nil {
		return ports.ValidationReceipt{}, err
	}
	if err := validateLocalTaskPolicy(spec); err != nil {
		return ports.ValidationReceipt{}, err
	}
	if err := a.validateRetrySource(call, c, spec, src.RetryFrom); err != nil {
		return ports.ValidationReceipt{}, err
	}
	preview, err := contract.ValidationPreview(spec, request)
	if err == nil {
		preview, err = a.attachPreflightPreview(call, preview, ports.PreflightPreviewRequest{Spec: &spec, Repo: repo})
	}
	return ports.ValidationReceipt{Spec: &spec, Preview: preview}, err
}

func (a *Local) attachPreflightPreview(ctx context.Context, preview ports.JSONDocument, req ports.PreflightPreviewRequest) (ports.JSONDocument, error) {
	if a.PreflightPreview == nil {
		return preview, nil
	}
	summary, err := a.PreflightPreview(ctx, req)
	if err != nil || summary == nil {
		return preview, err
	}
	return contract.AttachPreflightPreview(preview, *summary)
}

// Validation is static and remains available without installed providers.
func validateLocalTaskPolicy(spec ports.FrozenSpec) error {
	if spec.Contract.Agent.Kind == ports.ProviderDSH &&
		spec.Contract.Sandbox.NetworkAccess != nil && !*spec.Contract.Sandbox.NetworkAccess {
		return api(ports.ErrUnsupportedCapability)
	}
	return nil
}

func targetOf(id ports.TaskID) ports.TaskTarget { return ports.TaskTarget{TaskID: id} }

func receiptFor(t ports.TaskBinding, run *ports.RunID, state ports.EffectState, detail ports.JSONDocument) ports.ControlReceipt {
	return ports.ControlReceipt{Task: t, RunID: run, State: state, Detail: detail}
}

func (a *Local) launch(ctx context.Context, p ports.RunPreparation) ports.LaunchReceipt {
	owned, cancel := rpc(context.WithoutCancel(ctx))
	defer cancel()
	l, err := a.Launcher.Launch(owned, p)
	if err != nil && l.State == "" {
		l.State = ports.EffectUnknown
	}
	return l
}

func (a *Local) preparedRequest(ctx context.Context, b ports.TaskBinding, old ports.RequestRecord) (ports.RunRecord, error) {
	lookup, ok := a.Runs.(ports.RunRequestLookup)
	if !ok {
		return ports.RunRecord{}, api(ports.ErrRequestUnresolved)
	}
	return lookup.PreparedRequestRun(ctx, b, old.Intent)
}

func (a *Local) reconcileLaunch(ctx context.Context, run ports.RunRecord) (ports.LaunchReceipt, error) {
	l, err := a.Launcher.ReconcileLaunch(ctx, ports.RunPreparation{Task: run.Binding.Task, RunID: run.Binding.RunID, Kind: run.Kind})
	if err != nil || l.State != ports.EffectApplied && l.State != ports.EffectNotIssued && l.State != ports.EffectRejected {
		return l, api(ports.ErrRequestUnresolved)
	}
	return l, nil
}

func launchJournalError(i *ports.RequestIntent, l ports.LaunchReceipt) error {
	if i != nil && (l.State == ports.EffectUnknown || l.State == ports.EffectPrepared) {
		return api(ports.ErrRequestUnresolved)
	}
	return nil
}

func launchDetail(l ports.LaunchReceipt) ports.JSONDocument {
	state := "pending"
	if l.State == ports.EffectApplied {
		state = "started"
	}
	if l.State == ports.EffectNotIssued || l.State == ports.EffectRejected {
		state = "failed"
	}
	raw, _ := contract.Encode(map[string]any{"dispatch": state, "launch_state": l.State, "reason": l.Reason,
		"execution_policy": ports.ObserverOnly, "execution_deadline": nil})
	return raw
}

func (a *Local) AwaitRun(ctx context.Context, id ports.RunID) (ports.JSONDocument, error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		call, cancel := rpc(ctx)
		r, err := a.Rows.Run(call, id)
		cancel()
		if err != nil {
			return nil, err
		}
		if r.State == ports.RunSettled {
			return contract.Encode(map[string]any{"dispatch": "started", "run_id": id, "run_state": r.State, "outcome": r.Outcome,
				"reason": r.Reason, "execution_policy": ports.ObserverOnly, "execution_deadline": nil})
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
