package cluster

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s Service) read(ctx context.Context, c ports.Caller, t ports.TaskTarget, section string, r ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	b, p, ch, err := s.target(ctx, c, r.Operation, t, section)
	if err != nil {
		return ports.NodeEvidence{}, err
	}
	return s.readBound(ctx, b, p, ch, r)
}

func (s Service) readBound(ctx context.Context, b ports.TaskBinding, p *ports.ParentSnapshot, ch *ports.ChildSnapshot, r ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	r.TaskID = b.ID
	r = bindEvidence(r)
	backend := RemoteBackend{Authority: s.Authority, Inventory: s.Authority, Nodes: s.NodesRPC, Timeout: s.RPCTimeout}
	if p != nil {
		if ch == nil {
			return ports.NodeEvidence{}, contract.Error(ports.ErrTaskControlUnsupported, &b.ID)
		}
		ex, err := parent.Execution(*p, ch.Task.ChildName, nil)
		if err != nil {
			return ports.NodeEvidence{}, err
		}
		return backend.Evidence(ctx, ex, r)
	}
	row, err := s.Authority.ClusterTask(ctx, b.ID)
	if err != nil {
		return ports.NodeEvidence{}, err
	}
	call, cancel, err := backend.callContext(ctx, ports.ChildExecution{})
	if err != nil {
		return ports.NodeEvidence{}, err
	}
	defer cancel()
	timeline := r.TimelineOptions() != nil
	delivery := r.Evidence != nil && r.Evidence.Section != nil && *r.Evidence.Section == ports.EvidenceDelivery
	if timeline || delivery || r.Evidence != nil && (r.Evidence.RunEnvironment != nil ||
		r.Evidence.Section != nil && *r.Evidence.Section == ports.EvidenceChecks) {
		if row.Task.Repository != b.Repository || b.Node != nil && row.Placement.Node != *b.Node {
			return ports.NodeEvidence{}, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		if timeline && row.Placement.Node.Instance == "" {
			target := row.Task
			target.Node = &row.Placement.Node
			r.TimelineTask = &target
			return unobservedTimeline(r)
		}
	}
	data, err := s.NodesRPC.Evidence(call, row.Placement.Node, r)
	if delivery && (errorCode(err) == ports.ErrNodeUnavailable || errorCode(err) == ports.ErrNodeTimeout) {
		facts := ports.StandaloneDelivery{Instance: row.Placement.Node.Instance, Offline: true, ObservedAt: row.ObservedAt}
		if row.Snapshot != nil && row.ObservedAt != nil {
			fields := record.Get[record.Object](record.Object{"task": row.Snapshot.Document}, "task")
			facts.Disposition.State = record.Get[string](fields, "worktree_state")
		}
		doc, err := json.Marshal(facts)
		return ports.NodeEvidence{Evidence: &ports.EvidenceView{Target: b, Section: ports.EvidenceDelivery, Document: doc}}, err
	}
	if offlineTimeline(err, r) {
		return timelineUnavailable(ctx, s.Authority.NodeInventory, b, row.Placement.Node, r), nil
	}
	if err == nil {
		if r.Operation == ports.OpInbox && data.Inbox != nil {
			for i, question := range data.Inbox.Items {
				data.Inbox.Items[i], err = publicInboxQuestion(question, row.Placement.LocalTaskID, b.ID, nil)
				if err != nil {
					return ports.NodeEvidence{}, err
				}
			}
		}
		filterRunEnvironment(&data, row.Placement.Node, row.Placement.LocalTaskID, nil, environmentRun(r, snapshotRunID(row)))
	}
	return data, err
}

func bindEvidence(r ports.NodeEvidenceRequest) ports.NodeEvidenceRequest {
	t := ports.TaskTarget{TaskID: r.TaskID}
	if r.Status != nil {
		q := *r.Status
		q.Target = t
		r.Status = &q
	}
	if r.Diff != nil {
		q := *r.Diff
		q.Target = t
		r.Diff = &q
	}
	if r.Trace != nil {
		q := *r.Trace
		q.Target = t
		r.Trace = &q
	}
	if r.Reviews != nil {
		q := *r.Reviews
		q.Target = t
		r.Reviews = &q
	}
	if r.Inbox != nil {
		q := *r.Inbox
		q.Target = &t
		r.Inbox = &q
	}
	if r.Evidence != nil {
		q := *r.Evidence
		q.Target = t
		r.Evidence = &q
	}
	if r.Artifact != nil {
		q := *r.Artifact
		q.TaskID = r.TaskID
		r.Artifact = &q
	}
	return r
}

func (s Service) Diff(ctx context.Context, c ports.Caller, q ports.DiffRequest) (ports.DiffView, error) {
	b, p, ch, err := s.target(ctx, c, ports.OpDiff, q.Target, "")
	if err != nil {
		return ports.DiffView{}, err
	}
	data, err := s.readBound(ctx, b, p, ch, ports.NodeEvidenceRequest{Operation: ports.OpDiff, Diff: &q})
	if err != nil {
		return ports.DiffView{}, err
	}
	if data.Diff == nil {
		return ports.DiffView{}, contract.Error(ports.ErrNodeProtocolError, nil)
	}
	if q.Attempt != nil && (data.Diff.Attempt == nil || !boundAttemptDiff(*data.Diff.Attempt, *q.Attempt, b, ch)) {
		return ports.DiffView{}, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	data.Diff.Summary = publicDocument(data.Diff.Summary)
	return *data.Diff, nil
}
func boundAttemptDiff(diff ports.AttemptDiff, sel ports.AttemptSelector, task ports.TaskBinding, child *ports.ChildSnapshot) bool {
	if diff.Task != task.ID || diff.AttemptSelector != sel {
		return false
	}
	if diff.CurrentProduct == "" {
		return diff.CurrentRun == ""
	}
	if !contract.ValidID(string(diff.CurrentRun), "run") || !record.Equal(diff.Generation, task.Generation) {
		return false
	}
	return child == nil || currentMemberAttempt(diff, *child)
}

func (s Service) Trace(ctx context.Context, c ports.Caller, q ports.TraceRequest) (ports.TraceView, error) {
	binding, parent, child, err := s.target(ctx, c, ports.OpTrace, q.Target, "")
	if err != nil {
		return ports.TraceView{}, err
	}
	nodeReq := ports.NodeEvidenceRequest{Operation: ports.OpTrace, Trace: &q}
	if q.Timeline != nil {
		nodeReq.TimelinePrincipal = c.Principal
	}
	data, err := s.readBound(ctx, binding, parent, child, nodeReq)
	if err != nil {
		return ports.TraceView{}, err
	}
	if data.Trace == nil {
		return ports.TraceView{}, contract.Error(ports.ErrNodeProtocolError, nil)
	}
	if q.Timeline != nil {
		if err := verifyRunTimeline(data.Trace.Timeline, binding, q.Timeline); err != nil {
			return ports.TraceView{}, err
		}
		data.Trace.Timeline = s.protectTimelineWorkerBlockers(data.Trace.Timeline)
		return *data.Trace, nil
	}
	data.Trace.TaskID = binding.ID
	for i := range data.Trace.Events {
		event := &data.Trace.Events[i]
		event.Ref.TaskID = binding.ID
		if event.Kind == "worker_finished" {
			event.Detail = record.StripWorkerBlockerDetail(event.Detail)
		}
		event.Detail = publicDocument(event.Detail)
	}
	return *data.Trace, nil
}
func (s Service) Reviews(ctx context.Context, c ports.Caller, q ports.ReviewsRequest) (ports.ReviewPage, error) {
	data, err := s.read(ctx, c, q.Target, "", ports.NodeEvidenceRequest{Operation: ports.OpReviews, Reviews: &q})
	if err != nil {
		return ports.ReviewPage{}, err
	}
	if data.Reviews == nil {
		return ports.ReviewPage{}, contract.Error(ports.ErrNodeProtocolError, nil)
	}
	for i, v := range data.Reviews.Items {
		data.Reviews.Items[i] = publicDocument(v)
	}
	return *data.Reviews, nil
}

func (s Service) Artifact(ctx context.Context, c ports.Caller, id ports.TaskID) (ports.ArtifactManifest, error) {
	data, err := s.read(ctx, c, ports.TaskTarget{TaskID: id}, "", ports.NodeEvidenceRequest{Operation: ports.OpArtifact})
	if err != nil {
		return ports.ArtifactManifest{}, err
	}
	if data.Artifact == nil {
		return ports.ArtifactManifest{}, contract.Error(ports.ErrNodeProtocolError, nil)
	}
	return *data.Artifact, nil
}
func (s Service) ArtifactRead(ctx context.Context, c ports.Caller, q ports.ArtifactReadRequest) (ports.ArtifactChunk, error) {
	data, err := s.read(ctx, c, ports.TaskTarget{TaskID: q.TaskID}, "", ports.NodeEvidenceRequest{Operation: ports.OpArtifactRead, Artifact: &q})
	if err != nil {
		return ports.ArtifactChunk{}, err
	}
	if data.Chunk == nil {
		return ports.ArtifactChunk{}, contract.Error(ports.ErrNodeProtocolError, nil)
	}
	return *data.Chunk, nil
}
