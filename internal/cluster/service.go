package cluster

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

type ServiceAuthority interface {
	AdmitLand(context.Context, ports.TaskBinding, ports.RequestIntent) (ports.AdmissionReceipt, error)
	ports.ClusterAuthorityTx
	ports.ClusterParentTx
	ports.ParentAuthority
	ports.ServiceHealth
}

type ParentIndex interface {
	// ParentIDs is a task-ID keyset over all visible and historical parent
	// identities. It must include completed, stopped and blocked parents.
	ParentIDs(context.Context, *ports.TaskID, int) ([]ports.TaskID, error)
}

type Service struct {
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
	var out ports.ValidationReceipt
	if source.RepoAlias == "" || source.LocalRepoPath != "" || source.SpecDirectory != "" ||
		len(source.RawSpec) == 0 || s.RPCTimeout <= 0 {
		return out, nil, contract.Error(ports.ErrInvalidSpec, nil)
	}
	isParent, err := contract.IsParentSpec(source.RawSpec)
	if err != nil {
		return out, nil, err
	}
	if !isParent {
		if source.Node == nil {
			return out, nil, contract.Error(ports.ErrUsage, nil)
		}
		node, err := s.healthNode(ctx, caller, op, source, *source.Node)
		if err != nil {
			return out, nil, err
		}
		c, cancel := context.WithTimeout(ctx, s.RPCTimeout)
		defer cancel()
		v, err := s.NodesRPC.Validate(c, node.Binding, source)
		if err != nil {
			return out, nil, err
		}
		if v.Spec.Repo.Alias != source.RepoAlias || v.Spec.Repo.Root == "" || v.Spec.Repo.Key == "" {
			return out, nil, contract.Error(ports.ErrBindingChanged, nil)
		}
		out.Spec, out.Preview = &v.Spec, v.Preview
		return out, &node.Binding, nil
	}
	placement, err := contract.ClusterParentPlacement(source)
	if err != nil {
		return out, nil, err
	}
	sites := map[ports.NodeID]ports.ParentDefinition{}
	caps := map[ports.NodeID]ports.JSONDocument{}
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
			return out, nil, err
		}
	}
	for _, id := range ids {
		node, err := s.healthNode(ctx, caller, op, source, id)
		if err != nil {
			return out, nil, err
		}
		c, cancel := context.WithTimeout(ctx, s.RPCTimeout)
		v, err := s.NodesRPC.ValidateParent(c, node.Binding, source)
		cancel()
		if err != nil {
			return out, nil, err
		}
		if v.Runtime.Binding == nil || *v.Runtime.Binding != node.Binding || v.Runtime.Declaration != node.Runtime.Declaration || v.Repository != v.Definition.Spec.Repo {
			return out, nil, contract.Error(ports.ErrBindingChanged, nil)
		}
		// Pin a moving branch once for every subsequent placement.
		if !contract.ValidOID(placement.Spec.Base) {
			if !contract.ValidOID(v.Definition.Spec.Base) {
				return out, nil, contract.Error(ports.ErrBindingChanged, nil)
			}
			placement.Spec.Base = v.Definition.Spec.Base
			source, err = contract.ResolveNodeSource(source, func(string) ports.GitOID { return placement.Spec.Base })
			if err != nil {
				return out, nil, err
			}
		}
		checked, err := contract.ReadNodeParent(v.Definition.Document, v.Repository, placement)
		if err != nil || checked.Digest != v.Definition.Digest {
			return out, nil, contract.Error(ports.ErrBindingChanged, nil)
		}
		sites[id] = checked
		// A placement freezes runtime identity and baseline diagnostics.
		// Other task runs' operation receipts are scoped to those runs.
		capabilities := record.PublicCapabilities(v.Capabilities.WithoutWorkerDiagnostics(), node.Binding)
		capabilities.Witnesses = nil
		capabilities.WorkerCapabilities = nil
		caps[id], err = canonicalStruct(map[string]any{"runtime": map[string]any{"execution_policy": v.Runtime.Declaration.Policy,
			"role": v.Runtime.Declaration.Role, "schema_version": v.Runtime.Declaration.Schema, "handover_protocol": v.Runtime.Declaration.Handover,
			"version": v.Runtime.Declaration.Version}, "instance_id": node.Binding.Instance, "ato_capability_witness_v1": capabilities})
		if err != nil {
			return out, nil, err
		}
	}
	d, err := contract.AssembleClusterParent(source.RepoAlias, placement, sites, caps)
	if err != nil {
		return out, nil, err
	}
	out.Parent = &d
	out.Preview, err = contract.ParentValidationPreview(d)
	return out, nil, err
}

func (s Service) Validate(ctx context.Context, caller ports.Caller, source ports.SpecSource) (ports.ValidationReceipt, error) {
	if source.RetryFrom != nil {
		return ports.ValidationReceipt{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	v, _, err := s.normalize(ctx, caller, ports.OpValidate, source)
	if err != nil {
		return v, err
	}
	// Preview is the public contract. Normalized documents are private to PG
	// and may contain checkout and repository paths.
	return ports.ValidationReceipt{Preview: publicDocument(v.Preview)}, nil
}

func (s Service) Submit(ctx context.Context, caller ports.Caller, q ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	var out ports.SubmissionReceipt
	if q.RetryFrom != nil {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if _, err := s.authorize(ctx, caller, ports.OpSubmit, nil, nil, nil); err != nil {
		return out, err
	}
	isParent, err := contract.IsParentSpec(q.RawSpec)
	if err != nil {
		return out, err
	}
	if q.Foreground || q.LocalRepoPath != "" || q.SpecDirectory != "" || (q.Node == nil) != isParent {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if err := s.checkSubmissionDocument(q.RawSpec); err != nil {
		return out, err
	}
	args := map[string]any{"repo": q.RepoAlias, "spec": q.RawSpec}
	if q.Node != nil {
		args["node"] = *q.Node
	}
	intent, err := s.request(caller, ports.OpSubmit, q.Key, nil, args)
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
		if _, err = s.authorize(ctx, caller, ports.OpSubmit, nil, &q.RepoAlias, q.Node); err != nil {
			return out, err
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
	v, node, err := s.normalize(ctx, caller, ports.OpSubmit, q.SpecSource)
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
	b := ports.TaskBinding{ID: ports.TaskID(id), Kind: ports.StandaloneTask, Repository: v.Spec.Repo, Node: node, Owner: caller.Principal}
	f := ports.ClusterTask{Task: b, Placement: ports.Placement{Node: *node, Repo: q.RepoAlias, LocalTaskID: b.ID, Reserved: true}, Spec: *v.Spec, RawSpec: q.RawSpec}
	r, err := s.Authority.AdmitCommand(ctx, ports.ClusterAdmission{Request: intent, Kind: ports.CommandSubmit, Task: b, Frozen: &f, BusinessOrigin: origin.Kind})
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
	out := ports.SubmissionReceipt{Task: publicTask(p.Task), Final: &f}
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
	return ports.ControlReceipt{Task: publicTask(r.Task), Command: &r.Command.ID, State: ports.EffectPrepared, Detail: publicDocument(r.Data)}, nil
}

func (s Service) admitControl(ctx context.Context, caller ports.Caller, op ports.Operation, m ports.Mutation, args map[string]any) (ports.AdmissionReceipt, error) {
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
		if op == ports.OpAccept {
			if _, found := args["product_id"]; found {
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
	if q.Binding != nil && (!contract.ValidProduct(q.Binding.ProductID) || !contract.ValidID(string(q.Binding.RunID), "run")) {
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
	contract.NoteIntent(ctx, intent)
	ports.BindIngress(ctx, b, nil, nil)
	if p != nil {
		return s.Authority.AppendParentInput(ctx, b, intent, q)
	}
	return s.Authority.AppendClusterInput(ctx, b, intent, q)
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
