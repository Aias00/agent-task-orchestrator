package cluster

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type ServiceAuthority = ports.ControllerAuthority

type ParentIndex interface {
	// ParentIDs is a task-ID keyset over all visible and historical parent
	// identities. It must include completed, stopped and blocked parents.
	ParentIDs(context.Context, *ports.TaskID, int) ([]ports.TaskID, error)
}

type Service struct {
	// LocalSite is set only for a deployment with a proven in-process
	// execution binding. A separate API controller has no default site.
	LocalSite *Node
	// ReadHistory projects operator receipts from this deployment's authority.
	ReadHistory func(context.Context, ports.Caller, ports.TaskBinding) (*ports.TaskHistorySummary, error)
	// Wake schedules the root after durable admission on hosts without a
	// resident scheduler. Replays retry a failed handoff under the same ID.
	Wake            func(context.Context, ports.TaskID) error
	StandaloneOnly  bool
	ActionPolicy    contract.ActionPolicy
	Authority       ServiceAuthority
	Auth            ports.Authorizer
	NodesRPC        ports.NodeRPC
	RPCTimeout      time.Duration
	Index           ParentIndex
	ProtectedValues []string
	// CurrentProtectedValues supplies reloadable credentials at the point of use.
	CurrentProtectedValues func() []string
	Origin                 func(context.Context, ports.Caller) (ports.SubmissionOrigin, error)
	ParentNoticePolicy     func(context.Context, ports.Repository) (ports.NotificationPolicy, error)
}

var _ ports.TaskCommands = Service{}
var _ ports.TaskQueries = Service{}
var _ ports.ServiceHealth = Service{}

func (s Service) protectedValues() []string {
	if s.CurrentProtectedValues == nil {
		return s.ProtectedValues
	}
	return slices.Concat(s.ProtectedValues, s.CurrentProtectedValues())
}

func (s Service) request(caller ports.Caller, op ports.Operation, key *ports.RequestKey, id *ports.TaskID, args map[string]any) (ports.RequestIntent, error) {
	var i ports.RequestIntent
	if caller.Authority != ports.ClusterAuthority || caller.Principal == "" || key == nil || !contract.ValidRequestKey(string(*key)) {
		return i, contract.Error(ports.ErrUsage, id)
	}
	raw, err := contract.Encode(args)
	if err != nil {
		return i, err
	}
	canon, digest, err := contract.ClusterRequestDigest(raw)
	return ports.RequestIntent{Caller: caller, Operation: op, Key: *key, TaskID: id, Arguments: canon, Digest: digest}, err
}

func (s Service) authorize(ctx context.Context, caller ports.Caller, op ports.Operation, target *ports.TaskTarget, repo *ports.RepoAlias, node *ports.NodeID) (ports.AuthorizedScope, error) {
	if caller.Authority != ports.ClusterAuthority {
		return ports.AuthorizedScope{}, contract.Error(ports.ErrForbidden, nil)
	}
	return s.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: caller, Operation: op, Task: target, Repo: repo, Node: node})
}

func (s Service) healthNode(ctx context.Context, caller ports.Caller, op ports.Operation, source ports.SpecSource, id ports.NodeID) (ports.NodeObservation, error) {
	if _, err := s.authorize(ctx, caller, op, nil, &source.RepoAlias, &id); err != nil {
		return ports.NodeObservation{}, err
	}
	remote := RemoteBackend{Inventory: s.Authority}
	node, err := remote.node(ctx, id)
	if err != nil {
		return node, err
	}
	if node.Error != nil {
		return node, contract.Error(*node.Error, nil)
	}
	if want := source.ExpectedNodeInstances[id]; want != "" && node.Binding.Instance != want {
		return node, contract.Error(ports.ErrBindingChanged, nil)
	}
	if !node.Ready || !node.Current || node.Capacity <= 0 {
		return node, contract.Error(ports.ErrNodeUnavailable, nil)
	}
	if node.Runtime == nil || node.Runtime.Declaration.Policy != ports.ObserverOnly || node.Runtime.Declaration.Handover != ports.RuntimeHandoverVersion {
		return node, contract.Error(ports.ErrRuntimeHandoverIncompatible, nil)
	}
	return node, nil
}

func (s Service) normalize(ctx context.Context, caller ports.Caller, op ports.Operation, source ports.SpecSource) (ports.ValidationReceipt, *ports.NodeBinding, error) {
	v, binding, _, err := s.normalizeWithNodes(ctx, caller, op, source)
	return v, binding, err
}

func (s Service) normalizeWithNodes(ctx context.Context, caller ports.Caller, op ports.Operation, source ports.SpecSource) (ports.ValidationReceipt, *ports.NodeBinding, map[ports.NodeID]ports.NodeObservation, error) {
	var out ports.ValidationReceipt
	if source.RepoAlias == "" || source.LocalRepoPath != "" || source.SpecDirectory != "" ||
		len(source.RawSpec) == 0 || s.RPCTimeout <= 0 {
		return out, nil, nil, contract.Error(ports.ErrInvalidSpec, nil)
	}
	isParent, err := contract.IsParentSpec(source.RawSpec)
	if err != nil {
		return out, nil, nil, err
	}
	if !isParent {
		if source.Node == nil {
			return out, nil, nil, contract.Error(ports.ErrUsage, nil)
		}
		node, err := s.healthNode(ctx, caller, op, source, *source.Node)
		if err != nil {
			return out, nil, nil, err
		}
		c, cancel := context.WithTimeout(ctx, s.RPCTimeout)
		defer cancel()
		v, err := s.NodesRPC.Validate(c, node.Binding, source)
		if err != nil {
			return out, nil, nil, err
		}
		if v.Spec.Repo.Alias != source.RepoAlias || v.Spec.Repo.Root == "" || v.Spec.Repo.Key == "" {
			return out, nil, nil, contract.Error(ports.ErrBindingChanged, nil)
		}
		out.Spec, out.Preview = &v.Spec, v.Preview
		return out, &node.Binding, map[ports.NodeID]ports.NodeObservation{node.Binding.Node: node}, nil
	}
	if s.StandaloneOnly {
		return out, nil, nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	placement, err := contract.ClusterParentPlacement(source)
	if err != nil {
		return out, nil, nil, err
	}
	sites := map[ports.NodeID]ports.ParentDefinition{}
	caps := map[ports.NodeID]ports.JSONDocument{}
	observed := map[ports.NodeID]ports.NodeObservation{}
	var ids []ports.NodeID
	for _, ch := range placement.Children {
		ids = append(ids, *ch.Execution)
	}
	ids = append(ids, *placement.Integration, *placement.FinalExecution)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	// Resolve grants on every selected site before issuing any node request.
	for _, id := range ids {
		if _, err = s.authorize(ctx, caller, op, nil, &source.RepoAlias, &id); err != nil {
			return out, nil, nil, err
		}
	}
	for _, id := range ids {
		node, err := s.healthNode(ctx, caller, op, source, id)
		if err != nil {
			return out, nil, nil, err
		}
		observed[id] = node
		c, cancel := context.WithTimeout(ctx, s.RPCTimeout)
		v, err := s.NodesRPC.ValidateParent(c, node.Binding, source)
		cancel()
		if err != nil {
			return out, nil, nil, err
		}
		if v.Runtime.Binding == nil || *v.Runtime.Binding != node.Binding || v.Runtime.Declaration != node.Runtime.Declaration || v.Repository != v.Definition.Spec.Repo {
			return out, nil, nil, contract.Error(ports.ErrBindingChanged, nil)
		}
		// Pin a moving branch once for every subsequent placement.
		if !contract.ValidOID(placement.Spec.Base) {
			if !contract.ValidOID(v.Definition.Spec.Base) {
				return out, nil, nil, contract.Error(ports.ErrBindingChanged, nil)
			}
			placement.Spec.Base = v.Definition.Spec.Base
			source, err = contract.ResolveNodeSource(source, func(string) ports.GitOID { return placement.Spec.Base })
			if err != nil {
				return out, nil, nil, err
			}
		}
		checked, err := contract.ReadNodeParent(v.Definition.Document, v.Repository, placement)
		if err != nil || checked.Digest != v.Definition.Digest {
			return out, nil, nil, contract.Error(ports.ErrBindingChanged, nil)
		}
		sites[id] = checked
		caps[id], err = placementCapabilities(node.Binding, v.Runtime, v.Capabilities)
		if err != nil {
			return out, nil, nil, err
		}
	}
	d, err := contract.AssembleClusterParent(source.RepoAlias, placement, sites, caps)
	if err != nil {
		return out, nil, nil, err
	}
	out.Parent = &d
	out.Preview, err = contract.ParentValidationPreview(d)
	return out, nil, observed, err
}

func placementCapabilities(binding ports.NodeBinding, runtime ports.RuntimeInstance, report ports.DoctorReport) (ports.JSONDocument, error) {
	// A placement freezes runtime identity and baseline diagnostics.
	// Other task runs' operation receipts are scoped to those runs.
	capabilities := record.PublicCapabilities(report.WithoutWorkerDiagnostics(), binding)
	capabilities.Witnesses = nil
	capabilities.WorkerCapabilities = nil
	return canonicalStruct(map[string]any{"runtime": map[string]any{"execution_policy": runtime.Declaration.Policy,
		"role": runtime.Declaration.Role, "schema_version": runtime.Declaration.Schema, "handover_protocol": runtime.Declaration.Handover,
		"version": runtime.Declaration.Version}, "instance_id": binding.Instance, "ato_capability_witness_v1": capabilities})
}

func (s Service) Validate(ctx context.Context, caller ports.Caller, source ports.SpecSource) (ports.ValidationReceipt, error) {
	if err := s.checkSubmissionDocument(source.RawSpec); err != nil {
		return ports.ValidationReceipt{}, err
	}
	if s.LocalSite != nil && (source.Node == nil || *source.Node == s.LocalSite.Binding.Node) {
		local, err := implicitSite(source)
		if err != nil {
			return ports.ValidationReceipt{}, err
		}
		if local {
			source.Node = nil
			return s.validateEnrolled(ctx, caller, source)
		}
	}
	if source.RetryFrom != nil {
		return ports.ValidationReceipt{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	v, _, observed, err := s.normalizeWithNodes(ctx, caller, ports.OpValidate, source)
	if err != nil {
		return v, err
	}
	out, err := s.validationWithPreflight(ctx, caller, source.RepoAlias, v, observed)
	if err != nil {
		return out, err
	}
	if v.Parent != nil {
		out.ParentOriginRepository = new(v.Parent.NotificationRepository(""))
	}
	return out, nil
}

// Use only the authorized observations pinned during normalization. The frozen
// documents themselves can contain private checkout and repository paths.
func (s Service) validationWithPreflight(ctx context.Context, caller ports.Caller, repo ports.RepoAlias, v ports.ValidationReceipt, observed map[ports.NodeID]ports.NodeObservation) (ports.ValidationReceipt, error) {
	summary, err := s.buildClusterPreflight(ctx, caller, repo, v, observed)
	if err != nil {
		return ports.ValidationReceipt{}, err
	}
	preview := v.Preview
	if summary != nil {
		if attached, err := contract.AttachPreflightPreview(preview, *summary); err == nil {
			preview = attached
		}
	}
	return ports.ValidationReceipt{Preview: publicDocument(preview)}, nil
}

func (s Service) buildClusterPreflight(ctx context.Context, caller ports.Caller, repo ports.RepoAlias, receipt ports.ValidationReceipt, observed map[ports.NodeID]ports.NodeObservation) (*ports.PreflightSummary, error) {
	if len(observed) == 0 {
		return nil, nil
	}
	now := time.Now()
	siteFor := func(node ports.NodeObservation, specs []ports.FrozenSpec, children []ports.ChildDefinition, base ports.GitOID) (ports.PreflightSummary, error) {
		caps := record.PublicCapabilities(node.Capabilities, node.Binding)
		authorized, err := s.authorizedNodeReceipts(ctx, caller, ports.OpValidate, ports.NodeObservation{
			Binding:      node.Binding,
			Capabilities: caps,
		}, []ports.RepoAlias{repo})
		if err != nil {
			return ports.PreflightSummary{}, err
		}
		caps.WorkerReceipts = authorized
		repoAccess := clusterNodeRepoAccess(node, repo, now)
		baseline := contract.WorkerFact(ports.WorkerPassed, ports.WorkerRepositorySource, now, "none")
		label := string(repo)
		workspace := receipt.Spec != nil && s.LocalSite != nil && node.Binding == s.LocalSite.Binding &&
			contract.IsWorkspace(s.LocalSite.WorkspaceDir, receipt.Spec.Repo)
		if workspace {
			label, base = "workspace", ""
			repoAccess = contract.WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_repository")
			baseline = repoAccess
		} else if !contract.ValidOID(base) {
			baseline = contract.WorkerFact(ports.WorkerUnknown, ports.WorkerRepositorySource, now, "check_repository")
		}
		current, ready := node.Current, node.Ready
		serviceID := "cluster_node"
		if node.Runtime != nil {
			serviceID = node.Runtime.Declaration.Role
			if node.Runtime.Declaration.Version != "" {
				serviceID += ":" + node.Runtime.Declaration.Version
			}
		}
		return contract.BuildPreflightSummary(contract.PreflightInput{
			Target: ports.PreflightTarget{
				Topology:        "cluster",
				NodeID:          node.Binding.Node,
				ServiceIdentity: serviceID,
				SnapshotCurrent: &current,
				SnapshotReady:   &ready,
				Repository:      label,
				BaseCommit:      base,
				Workspace:       workspace,
			},
			Specs:            specs,
			VerificationOnly: receipt.Parent != nil,
			Children:         children,
			Capabilities:     caps,
			RepoAccess:       &repoAccess,
			Baseline:         &baseline,
			WorktreeStorage:  caps.WorktreeStorage,
			SnapshotCurrent:  node.Current,
			SnapshotReady:    node.Ready,
		}, now), nil
	}
	if receipt.Spec != nil {
		for _, node := range observed {
			summary, err := siteFor(node, []ports.FrozenSpec{*receipt.Spec}, nil, receipt.Spec.Base)
			if err != nil {
				return nil, err
			}
			return &summary, nil
		}
		return nil, nil
	}
	if receipt.Parent == nil {
		return nil, nil
	}
	ids := make([]ports.NodeID, 0, len(observed))
	for id := range observed {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := ports.PreflightSummary{
		Target: ports.PreflightTarget{
			Topology:   "cluster",
			Repository: string(repo),
			BaseCommit: receipt.Parent.Spec.Base,
		},
	}
	for _, id := range ids {
		var siteSpecs []ports.FrozenSpec
		var children []ports.ChildDefinition
		for _, child := range receipt.Parent.Children {
			if child.Execution != nil && *child.Execution == id {
				children = append(children, child)
			}
		}
		if receipt.Parent.FinalExecution != nil && *receipt.Parent.FinalExecution == id {
			siteSpecs = append(siteSpecs, receipt.Parent.Spec)
		}
		site, err := siteFor(observed[id], siteSpecs, children, receipt.Parent.Spec.Base)
		if err != nil {
			return nil, err
		}
		out.Sites = append(out.Sites, ports.PreflightSiteSummary{
			ExecutionBoundaries: site.ExecutionBoundaries,
			Target:              site.Target,
			Workers:             site.Workers,
			Reviewers:           site.Reviewers,
			Repository:          site.Repository,
		})
	}
	if len(out.Sites) == 1 {
		out.Target = out.Sites[0].Target
		out.ExecutionBoundaries = out.Sites[0].ExecutionBoundaries
		out.Workers = out.Sites[0].Workers
		out.Reviewers = out.Sites[0].Reviewers
		out.Repository = out.Sites[0].Repository
	} else {
		access := contract.WorkerFact(ports.WorkerPassed, ports.WorkerRepositorySource, now, "none")
		baseline := contract.WorkerFact(ports.WorkerPassed, ports.WorkerRepositorySource, now, "none")
		storage := contract.WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_storage")
		out.Repository = ports.PreflightRepositoryCheck{Access: access, Baseline: baseline, WorktreeStorage: storage}
	}
	return &out, nil
}

func clusterNodeRepoAccess(node ports.NodeObservation, repo ports.RepoAlias, now time.Time) ports.WorkerDiagnosticFact {
	for _, state := range node.RepositoryStates {
		if state.Alias != repo {
			continue
		}
		fact, next := ports.WorkerPassed, "none"
		switch state.Error {
		case "", ports.ErrBaseCommitUnavailable:
		case ports.ErrInvalidRepo:
			fact, next = ports.WorkerFailedState, "check_repository"
		default:
			fact, next = ports.WorkerUnknown, "inspect_evidence"
		}
		observed := state.ObservedAt
		if observed.IsZero() {
			observed = now
		}
		return contract.PreflightFactAt(contract.WorkerFact(fact, ports.WorkerRepositorySource, observed, next), now, node.Current)
	}
	return contract.PreflightFactAt(contract.WorkerFact(ports.WorkerPassed, ports.WorkerRepositorySource, now, "none"), now, node.Current)
}

func (s Service) Submit(ctx context.Context, caller ports.Caller, q ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	if s.LocalSite != nil && (q.Node == nil || *q.Node == s.LocalSite.Binding.Node) {
		local, err := implicitSite(q.SpecSource)
		if err != nil {
			return ports.SubmissionReceipt{}, err
		}
		if local {
			// Network operators can submit against an enrolled alias only.
			// Paths and spec directories belong exclusively to SubmitLocal.
			if q.LocalRepoPath != "" || q.SpecDirectory != "" || q.Foreground || q.ExpectedRepository != nil {
				return ports.SubmissionReceipt{}, contract.Error(ports.ErrUsage, nil)
			}
			q.Node = nil
			return s.submit(ctx, caller, q, s.LocalSite)
		}
	}
	return s.submit(ctx, caller, q, nil)
}

// SubmitLocal requires a host-selected, enrolled in-process node. Transport
// arguments cannot select this path or resolve a path on a controller host.
func (s Service) SubmitLocal(ctx context.Context, caller ports.Caller, q ports.SubmitRequest, local *Node) (ports.SubmissionReceipt, error) {
	if caller.Origin != ports.OriginCLI || local == nil || local.Binding.Instance == "" || q.Node != nil {
		return ports.SubmissionReceipt{}, contract.Error(ports.ErrUsage, nil)
	}
	return s.submit(ctx, caller, q, local)
}

func (s Service) submit(ctx context.Context, caller ports.Caller, q ports.SubmitRequest, local *Node) (ports.SubmissionReceipt, error) {
	var out ports.SubmissionReceipt
	if q.RetryFrom != nil || q.After != "" {
		_, enabled := s.Authority.(interface {
			ScheduleFollowup(context.Context, ports.TaskID) error
		})
		if local == nil || !enabled || caller.Principal != "@local" || caller.Origin != ports.OriginCLI {
			return out, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
	}
	if _, err := s.authorize(ctx, caller, ports.OpSubmit, nil, nil, nil); err != nil {
		return out, err
	}
	isParent, err := contract.IsParentSpec(q.RawSpec)
	if err != nil {
		return out, err
	}
	if local == nil && (q.Foreground || q.LocalRepoPath != "" || q.SpecDirectory != "" || (q.Node == nil) != isParent) {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if err := s.checkSubmissionDocument(q.RawSpec); err != nil {
		return out, err
	}
	var localRepo ports.Repository
	if local != nil {
		localRepo, err = s.bindLocalSubmission(ctx, caller, &q, local, isParent)
		if err != nil {
			return out, err
		}
	}
	intent, err := s.submissionIntent(caller, q, local, localRepo)
	if err != nil {
		return out, err
	}
	if isParent {
		p, err := s.Authority.FindParentRequest(ctx, intent)
		if err != nil {
			return out, err
		}
		if p != nil {
			t := ports.TaskTarget{TaskID: p.Task.ID}
			if _, err = s.authorize(ctx, caller, ports.OpSubmit, &t, nil, nil); err != nil {
				return out, err
			}
			contract.NoteIntent(ctx, intent)
			if a := ports.Ingress(ctx); a != nil {
				a.Duplicate = true
			}
			return parentSubmission(*p), nil
		}
	} else {
		if local == nil {
			if _, err = s.authorize(ctx, caller, ports.OpSubmit, nil, &q.RepoAlias, q.Node); err != nil {
				return out, err
			}
		}
		contract.NoteIntent(ctx, intent)
		prior, err := s.Authority.FindClusterRequest(ctx, intent)
		if err != nil {
			return out, err
		}
		if prior != nil {
			if a := ports.Ingress(ctx); a != nil {
				a.Duplicate = true
			}
			return submission(*prior), nil
		}
	}
	if err := s.ActionPolicy.Require(ports.PolicyTaskAdmission, nil); err != nil {
		return out, err
	}
	var v ports.ValidationReceipt
	var node *ports.NodeBinding
	if local == nil {
		v, node, err = s.normalize(ctx, caller, ports.OpSubmit, q.SpecSource)
	} else {
		var site *ports.NodeObservation
		v, site, err = s.normalizeLocal(ctx, caller, ports.OpSubmit, q.SpecSource, local, localRepo, isParent)
		if err == nil && !isParent {
			node = &site.Binding
		}
	}
	if err != nil {
		return out, err
	}
	contract.NoteIntent(ctx, intent)
	origin := ports.SubmissionOrigin{Kind: string(caller.Origin)}
	if isParent {
		origin, err = parent.SubmissionOrigin(ctx, caller, s.Origin)
	} else if s.Origin != nil {
		origin, err = s.Origin(ctx, caller)
	}
	if err != nil {
		return out, err
	}
	if err := contract.CheckWritePolicy(ctx); err != nil {
		return out, err
	}
	if isParent {
		p, err := s.Authority.CreateParent(ctx, ports.ParentAdmission{Definition: *v.Parent, Request: intent, Origin: origin})
		if err != nil {
			return out, err
		}
		return parentSubmission(p), nil
	}
	id, err := record.ID("task")
	if err != nil {
		return out, err
	}
	if local != nil && contract.IsWorkspace(local.WorkspaceDir, localRepo) {
		id = filepath.Base(localRepo.Root)
		if contract.WorkspaceRepository(local.WorkspaceDir, caller.Principal, ports.TaskID(id)).Root != localRepo.Root {
			return out, contract.Error(ports.ErrBindingChanged, nil)
		}
	}
	b := ports.TaskBinding{ID: ports.TaskID(id), Kind: ports.StandaloneTask, Repository: v.Spec.Repo, Node: node, Owner: caller.Principal}
	f := ports.ClusterTask{Task: b, Placement: ports.Placement{Node: *node, Repo: q.RepoAlias, LocalTaskID: b.ID, Reserved: true}, Spec: *v.Spec, RawSpec: q.RawSpec}
	admission := ports.ClusterAdmission{After: q.After, RetryFrom: q.RetryFrom, Request: intent, Kind: ports.CommandSubmit, Task: b, Frozen: &f, BusinessOrigin: origin.Kind}
	if origin.Kind == "codex" && origin.SessionID != nil && caller.Origin == ports.OriginCLI {
		admission.SubmissionTarget = origin.SessionID
	}
	r, err := s.Authority.AdmitCommand(ctx, admission)
	if err != nil {
		return out, err
	}
	if a := ports.Ingress(ctx); a != nil {
		a.Duplicate = r.Replay
	}
	return submission(r), nil
}

func (s Service) checkSubmissionDocument(raw ports.JSONDocument) error {
	for _, value := range s.protectedValues() {
		if value != "" && documentHas(raw, value) {
			return contract.Error(ports.ErrInvalidSpec, nil)
		}
	}
	return nil
}

func documentHas(raw ports.JSONDocument, secret string) bool {
	var parsed any
	if json.Unmarshal(raw, &parsed) != nil {
		return true
	}
	return contains(parsed, secret)
}

func submission(r ports.AdmissionReceipt) ports.SubmissionReceipt {
	return ports.SubmissionReceipt{Task: publicTask(r.Task), Command: &r.Command.ID, Detail: publicDocument(r.Data)}
}

func parentSubmission(p ports.ParentSnapshot) ports.SubmissionReceipt {
	f := publicTask(p.Final.Task)
	out := ports.SubmissionReceipt{Task: publicTask(p.Task), Final: &f, InterventionRepository: new(p.Definition.NotificationRepository(""))}
	for _, ch := range p.Children {
		out.Children = append(out.Children, publicTask(ch.Task))
	}
	return out
}

func (s Service) target(ctx context.Context, caller ports.Caller, op ports.Operation, t ports.TaskTarget, section string) (ports.TaskBinding, *ports.ParentSnapshot, *ports.ChildSnapshot, error) {
	scope, err := s.authorize(ctx, caller, op, &t, nil, nil)
	if err != nil {
		return ports.TaskBinding{}, nil, nil, err
	}
	if scope.Task == nil {
		return ports.TaskBinding{}, nil, nil, contract.Error(ports.ErrNotFound, nil)
	}
	b := *scope.Task
	if b.Kind == ports.StandaloneTask {
		if t.ChildTaskID != nil || b.ID != t.TaskID {
			return b, nil, nil, contract.Error(ports.ErrUsage, nil)
		}
		return b, nil, nil, nil
	}
	id := b.ID
	if b.ParentID != nil {
		id = *b.ParentID
	}
	p, err := s.Authority.Parent(ctx, id)
	if err != nil {
		return b, nil, nil, err
	}
	ch, err := task.ParentTarget(p, op, t, section)
	if err != nil {
		return b, nil, nil, err
	}
	if b.ParentID != nil && (ch == nil || ch.Task.ID != b.ID) {
		return b, nil, nil, contract.Error(ports.ErrForbidden, nil)
	}
	if ch == nil {
		return p.Task, &p, nil, nil
	}
	return ch.Task, &p, ch, nil
}

func (s Service) control(ctx context.Context, caller ports.Caller, op ports.Operation, m ports.Mutation, args map[string]any) (ports.ControlReceipt, error) {
	r, err := s.admitControl(ctx, caller, op, m, args)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	if op == ports.OpAnswer || op == ports.OpAccept {
		if receipt, ready, err := appliedDecisionAdmission(r); ready {
			return receipt, err
		}
	}
	state := ports.EffectPrepared
	if op == ports.OpStop && r.Command.State == ports.CommandAcknowledged {
		// Replay the original admission even if an asynchronous STOP has
		// since settled. Only an immediate acknowledgement was applied then.
		var admission struct {
			Dispatch ports.CommandState `json:"dispatch"`
		}
		if json.Unmarshal(r.Data, &admission) == nil && admission.Dispatch == ports.CommandAcknowledged {
			state = ports.EffectApplied
		}
	}
	return ports.ControlReceipt{Task: publicTask(r.Task), Command: &r.Command.ID, State: state, Detail: publicDocument(r.Data)}, nil
}

func (s Service) admitControl(ctx context.Context, caller ports.Caller, op ports.Operation, m ports.Mutation, args map[string]any) (ports.AdmissionReceipt, error) {
	receipt, err := s.queueControl(ctx, caller, op, m, args)
	if err == nil && s.Wake != nil {
		err = s.Wake(ctx, receipt.Task.RootID())
	}
	return receipt, err
}

func (s Service) queueControl(ctx context.Context, caller ports.Caller, op ports.Operation, m ports.Mutation, args map[string]any) (ports.AdmissionReceipt, error) {
	var out ports.AdmissionReceipt
	b, p, ch, err := s.target(ctx, caller, op, m.Target, "")
	if err != nil {
		return out, err
	}
	if args == nil {
		args = map[string]any{}
	}
	args["task_id"] = m.Target.TaskID
	if m.Target.ChildTaskID != nil {
		args["child_task_id"] = *m.Target.ChildTaskID
	}
	intent, err := s.request(caller, op, m.Key, &b.ID, args)
	if err != nil {
		return out, err
	}
	contract.NoteIntent(ctx, intent)
	ports.BindIngress(ctx, b, nil, nil)
	kind := ports.CommandKind(op)
	commandArgs := intent.Arguments
	if kind == ports.CommandAccept && ch != nil {
		if occurrence, _ := args["occurrence_id"].(string); occurrence != "" && args["product_id"] == nil {
			if prior, err := s.Authority.FindClusterRequest(ctx, intent); err != nil {
				return out, err
			} else if prior != nil {
				if a := ports.Ingress(ctx); a != nil {
					a.Duplicate = true
				}
				return *prior, nil
			}
			resolved, err := parent.ResolveMemberAcceptance(*ch, ports.AcceptRequest{OccurrenceID: occurrence})
			if err != nil {
				return out, err
			}
			args["product_id"], args["run_id"], args["generation"], args["input_sha256"] = resolved.ProductID, resolved.RunID, resolved.Generation, resolved.InputSHA256
			payload, err := contract.Encode(args)
			if err != nil {
				return out, err
			}
			// Keep the external request digest stable across retries. The
			// derived fields are part of the authority's frozen command.
			commandArgs = payload
		}
	}
	if kind == ports.CommandResume {
		var pending bool
		var next string
		if p == nil {
			current, err := s.Authority.ClusterTask(ctx, b.ID)
			if err != nil {
				return out, err
			}
			if current.Desired == "run" && current.Snapshot != nil {
				var saved struct {
					Reason   ports.ErrorCode          `json:"reason"`
					Check    *ports.HostCheckProgress `json:"host_check_handoff"`
					Guidance *ports.HostCheckGuidance `json:"host_check_guidance"`
				}
				if json.Unmarshal(current.Snapshot.Document, &saved) == nil && saved.Reason == ports.ErrHostCheckHandoffPending {
					pending = true
					if g := boundHostCheckGuidance(saved.Guidance, snapshotRunID(current)); g != nil && g.Phase != "" {
						next = g.Description()
					} else if saved.Check != nil {
						next = saved.Check.NextStep
					}
				}
			}
		} else if ch != nil && !p.Stop {
			fields := record.Object{"child": ch.Document}
			pending = record.Get[ports.ErrorCode](record.Get[record.Object](fields, "child"), "error") == ports.ErrHostCheckHandoffPending
			if pending {
				view, err := s.Status(ctx, caller, ports.StatusRequest{Target: m.Target})
				if err == nil && view.HostCheckHandoff != nil && view.HostCheckHandoff.Phase != "" {
					next = view.HostCheckHandoff.Description()
				}
			}
		}
		if pending {
			if prior, err := s.Authority.FindClusterRequest(ctx, intent); err != nil {
				return out, err
			} else if prior != nil {
				if a := ports.Ingress(ctx); a != nil {
					a.Duplicate = true
				}
				return *prior, nil
			}
			if next == "" {
				next = "Inspect the authorized host check and its receipt in task status."
			}
			return out, contract.ErrorDetail(ports.ErrHostCheckHandoffPending, &b.ID, next)
		}
	}
	if kind.StandaloneMaintenance() {
		for _, value := range s.protectedValues() {
			if value != "" && documentHas(intent.Arguments, value) {
				return out, contract.Error(ports.ErrUsage, &b.ID)
			}
		}
	}
	if err := contract.CheckWritePolicy(ctx); err != nil {
		return out, err
	}
	var r ports.AdmissionReceipt
	if p != nil {
		var name *string
		if ch != nil {
			name = &ch.Task.ChildName
		}
		if kind.StandaloneMaintenance() {
			if kind != ports.CommandRecheck || ch != nil {
				return out, contract.Error(ports.ErrParentTaskControl, &m.Target.TaskID)
			}
			name = &p.Final.Task.ChildName
			intent.TaskID = &p.Final.Task.ID
		}
		r, err = s.Authority.EnqueueParentControl(ctx, ports.ParentControlAdmission{Request: intent, ParentID: p.Task.ID, ChildName: name, Kind: kind, Arguments: commandArgs})
	} else {
		if op == ports.OpResolve {
			return out, contract.Error(ports.ErrTaskControlUnsupported, &b.ID)
		}
		if op == ports.OpAccept && args["product_id"] != nil {
			// Standalone CLI approvals pin a run and product. Generation
			// and manifest bindings belong exclusively to workflow members.
			if args["generation"] != ports.Generation(0) || args["input_sha256"] != ports.SHA256("") {
				return out, contract.Error(ports.ErrUsage, &b.ID)
			}
		}
		if kind == ports.CommandLand {
			if denied := s.ActionPolicy.Require(ports.PolicyGitPublication, &b.ID); denied != nil {
				prior, err := s.Authority.FindClusterRequest(ctx, intent)
				if err != nil {
					return out, err
				}
				if prior == nil {
					return out, denied
				}
				if a := ports.Ingress(ctx); a != nil {
					a.Duplicate = true
				}
				return *prior, nil
			}
			r, err = s.Authority.AdmitLand(ctx, b, intent)
		} else {
			r, err = s.Authority.AdmitCommand(ctx, ports.ClusterAdmission{Request: intent, Kind: kind, Task: b})
		}
	}
	if err != nil {
		return out, err
	}
	if a := ports.Ingress(ctx); a != nil {
		a.Duplicate = r.Replay
	}
	return r, nil
}

func (s Service) Stop(ctx context.Context, c ports.Caller, q ports.Mutation) (ports.ControlReceipt, error) {
	return s.control(ctx, c, ports.OpStop, q, nil)
}
func (s Service) Resume(ctx context.Context, c ports.Caller, q ports.ResumeRequest) (ports.ControlReceipt, error) {
	if q.Foreground || q.Force {
		return ports.ControlReceipt{}, contract.Error(ports.ErrUsage, nil)
	}
	args := map[string]any{}
	if q.Automatic {
		args["automatic"] = true
	}
	if q.Expected != nil {
		args["expected_binding"] = q.Expected
	}
	return s.control(ctx, c, ports.OpResume, q.Mutation, args)
}
func (s Service) Answer(ctx context.Context, c ports.Caller, q ports.AnswerRequest) (ports.ControlReceipt, error) {
	args := map[string]any{"question_id": q.QuestionID, "answer": q.Answer}
	if q.OccurrenceID != "" {
		args["occurrence_id"] = q.OccurrenceID
	}
	return s.control(ctx, c, ports.OpAnswer, q.Mutation, args)
}
func (s Service) Recover(ctx context.Context, c ports.Caller, q ports.RecoverRequest) (ports.ControlReceipt, error) {
	return s.control(ctx, c, ports.OpRecover, q.Mutation, map[string]any{"run_id": q.RunID, "recovery_token": q.RecoveryToken, "evidence_sha256": q.EvidenceSHA256})
}
func (s Service) Accept(ctx context.Context, c ports.Caller, q ports.AcceptRequest) (ports.ControlReceipt, error) {
	if len(q.Note) > contract.MaxAcceptanceNoteBytes || q.Binding != nil && (!contract.ValidProduct(q.Binding.ProductID) || !contract.ValidID(string(q.Binding.RunID), "run")) {
		return ports.ControlReceipt{}, contract.Error(ports.ErrUsage, nil)
	}
	args := map[string]any{"evidence": string(q.Note)}
	if q.OccurrenceID != "" {
		args["occurrence_id"] = q.OccurrenceID
	}
	if q.Binding != nil {
		args["product_id"], args["run_id"], args["generation"], args["input_sha256"] = q.Binding.ProductID, q.Binding.RunID, q.Binding.Generation, q.Binding.InputSHA256
	}
	return s.control(ctx, c, ports.OpAccept, q.Mutation, args)
}
func (s Service) Resolve(ctx context.Context, c ports.Caller, q ports.ResolveRequest) (ports.ControlReceipt, error) {
	return s.control(ctx, c, ports.OpResolve, q.Mutation, map[string]any{"commit": q.Commit})
}
func (s Service) InputAdd(ctx context.Context, c ports.Caller, q ports.InputAddRequest) (ports.InputRecord, error) {
	b, p, _, err := s.target(ctx, c, ports.OpInputAdd, q.Target, "")
	if err != nil {
		return ports.InputRecord{}, err
	}
	payload, err := task.InputPayload(q, s.protectedValues())
	if err != nil {
		return ports.InputRecord{}, err
	}
	args := map[string]any{"task_id": b.ID, "input": payload}
	if binding := q.ExpectedProduct; binding != nil {
		if p != nil || !task.ValidStandaloneDecisionBinding(*binding) {
			return ports.InputRecord{}, contract.Error(ports.ErrUsage, &b.ID)
		}
		args["expected_product"] = map[string]any{"product_id": binding.ProductID, "run_id": binding.RunID}
	}
	intent, err := s.request(c, ports.OpInputAdd, q.Key, &b.ID, args)
	if err != nil {
		return ports.InputRecord{}, err
	}
	if err := contract.CheckWritePolicy(ctx); err != nil {
		return ports.InputRecord{}, err
	}
	contract.NoteIntent(ctx, intent)
	ports.BindIngress(ctx, b, nil, nil)
	var input ports.InputRecord
	if p != nil {
		input, err = s.Authority.AppendParentInput(ctx, b, intent, q)
	} else {
		input, err = s.Authority.AppendClusterInput(ctx, b, intent, q)
	}
	if err == nil && s.Wake != nil {
		err = s.Wake(ctx, b.RootID())
	}
	return input, err
}
func (s Service) ReceiptAck(ctx context.Context, c ports.Caller, q ports.ReceiptAckRequest) (ports.ConsumerPosition, error) {
	return (parent.Service{Authority: s.Authority, Auth: s.Auth}).ReceiptAck(ctx, c, q)
}
func (s Service) SetDrain(ctx context.Context, c ports.Caller, q ports.DrainRequest) (ports.RuntimeReport, error) {
	if _, err := s.authorize(ctx, c, ports.OpRuntimeDrain, nil, nil, nil); err != nil {
		return ports.RuntimeReport{}, err
	}
	intent, err := s.request(c, ports.OpRuntimeDrain, q.Key, nil, map[string]any{"mode": q.Mode})
	if err != nil {
		return ports.RuntimeReport{}, err
	}
	return s.Authority.CommitClusterDrain(ctx, intent, q.Mode)
}
func (s Service) Health(ctx context.Context, c ports.Caller) (ports.HealthView, error) {
	return s.Authority.Health(ctx, c)
}
