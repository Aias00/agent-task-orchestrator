package cluster

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func (s Service) PrepareProjectSubmission(ctx context.Context, caller ports.Caller, source ports.SpecSource) (*ports.Repository, error) {
	if _, err := s.authorize(ctx, caller, ports.OpSubmit, nil, nil, nil); err != nil {
		return nil, err
	}
	if err := s.checkSubmissionDocument(source.RawSpec); err != nil {
		return nil, err
	}
	// Native cluster admission owns its configuration, repository and node
	// bindings. The outbox retains the requested alias and placement.
	_, _, err := s.normalize(ctx, caller, ports.OpSubmit, source)
	return nil, err
}

// LookupProjectSubmission is an internal authority reconciliation operation.
// The host passes the exact frozen request. It performs no task action.
func (s Service) LookupProjectSubmission(ctx context.Context, caller ports.Caller, q ports.SubmitRequest) (*ports.TaskBinding, error) {
	isParent, err := contract.IsParentSpec(q.RawSpec)
	if err != nil {
		return nil, err
	}
	if q.Foreground || q.LocalRepoPath != "" || q.SpecDirectory != "" || (q.Node == nil) != isParent || q.ExpectedRepository != nil {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	args := map[string]any{"repo": q.RepoAlias, "spec": q.RawSpec}
	if q.Node != nil {
		args["node"] = *q.Node
	}
	intent, err := s.request(caller, ports.OpSubmit, q.Key, nil, args)
	if err != nil {
		return nil, err
	}
	if isParent {
		p, err := s.Authority.FindParentRequest(ctx, intent)
		if err != nil || p == nil {
			return nil, err
		}
		return &p.Task, nil
	}
	receipt, err := s.Authority.FindClusterRequest(ctx, intent)
	if err != nil || receipt == nil {
		return nil, err
	}
	return &receipt.Task, nil
}

// TriggerStatus checks the durable controller row in addition to observations.
// The command admission separately checks desired STOP and eligibility under lock.
func (s Service) TriggerStatus(ctx context.Context, c ports.Caller, target ports.TaskTarget) (ports.StatusView, error) {
	b, p, _, err := s.target(ctx, c, ports.OpStatus, target, "")
	if err != nil {
		return ports.StatusView{}, err
	}
	if p != nil {
		return ports.StatusView{Task: ports.TaskSummary{Task: b, State: p.Status}, Parent: p}, nil
	}
	t, err := s.Authority.ClusterTask(ctx, b.ID)
	if err != nil {
		return ports.StatusView{}, err
	}
	view := ports.StatusView{Task: ports.TaskSummary{Task: publicTask(b), State: t.Status}}
	if t.Desired == "stop" {
		view.Task.State = "stop_requested"
		return view, nil
	}
	if t.Status != "blocked" {
		view.Execution.Current = t.Status == "waiting_input" || t.Status == "awaiting_acceptance"
		return view, nil
	}
	if s.NodesRPC == nil || t.Snapshot == nil || t.Placement.Node.Instance == "" {
		return view, nil
	}
	var snapshot struct {
		Execution struct {
			Run  *ports.RunID `json:"run_id"`
			Stop bool         `json:"stop_requested"`
		} `json:"execution"`
	}
	if err := json.Unmarshal(t.Snapshot.Document, &snapshot); err != nil {
		return view, nil
	}
	if snapshot.Execution.Stop {
		view.Task.State = "stop_requested"
		return view, nil
	}
	backend := RemoteBackend{Timeout: s.RPCTimeout}
	call, cancel, err := backend.callContext(ctx, ports.ChildExecution{})
	if err != nil {
		return view, err
	}
	defer cancel()
	q := ports.StatusRequest{Target: target}
	observed, err := s.NodesRPC.Evidence(call, t.Placement.Node, bindEvidence(ports.NodeEvidenceRequest{TaskID: b.ID, Operation: ports.OpStatus, Status: &q}))
	if err != nil || observed.Status == nil || observed.Status.Task.Task.ID != t.Placement.LocalTaskID ||
		observed.Status.Task.State != t.Status {
		return view, nil
	}
	if observed.Status.Run == nil && snapshot.Execution.Run != nil || observed.Status.Run != nil &&
		(snapshot.Execution.Run == nil || observed.Status.Run.Binding.RunID != *snapshot.Execution.Run) {
		return view, nil
	}
	view.Run, view.Execution = observed.Status.Run, observed.Status.Execution
	return view, nil
}

func (s Service) LookupProjectResume(ctx context.Context, c ports.Caller, q ports.ResumeRequest) (*ports.ControlReceipt, error) {
	id := q.Target.TaskID
	if !q.Automatic || q.Key == nil || q.Target.ChildTaskID != nil || q.Foreground || q.LegacyTimeoutSeconds != nil ||
		c.Authority != ports.ClusterAuthority || !contract.ValidID(string(id), "task") {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	args := map[string]any{"task_id": id, "automatic": true}
	if q.Expected != nil {
		args["expected_binding"] = map[string]any{"run_id": q.Expected.Run, "generation": q.Expected.Generation, "control_epoch": q.Expected.Epoch}
	}
	intent, err := s.request(c, ports.OpResume, q.Key, &id, args)
	if err != nil {
		return nil, err
	}
	_, err = s.Authority.Parent(ctx, id)
	var receipt *ports.AdmissionReceipt
	switch {
	case err == nil:
		lookup, ok := s.Authority.(interface {
			FindParentControlRequest(context.Context, ports.RequestIntent) (*ports.AdmissionReceipt, error)
		})
		if !ok {
			return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		receipt, err = lookup.FindParentControlRequest(ctx, intent)
	case missing(err):
		receipt, err = s.Authority.FindClusterRequest(ctx, intent)
	default:
		return nil, err
	}
	if err != nil || receipt == nil {
		return nil, err
	}
	return &ports.ControlReceipt{Task: publicTask(receipt.Task), Command: &receipt.Command.ID, State: ports.EffectPrepared}, nil
}

func (s Service) LookupProjectRepairResume(ctx context.Context, c ports.Caller, q ports.ResumeRequest) (*ports.ControlReceipt, error) {
	return s.LookupProjectResume(ctx, c, q)
}

func (s Service) ProjectRepairInputs(ctx context.Context, id ports.TaskID) ([]ports.InputRecord, error) {
	return s.Authority.ClusterInputs(ctx, id)
}
