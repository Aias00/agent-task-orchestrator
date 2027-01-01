package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s Service) Evidence(ctx context.Context, c ports.Caller, q ports.EvidenceRequest) (ports.EvidenceView, error) {
	var section string
	if q.Section != nil {
		section = string(*q.Section)
	}
	b, p, ch, err := s.target(ctx, c, ports.OpEvidence, q.Target, section)
	if err != nil {
		return ports.EvidenceView{}, err
	}
	if section == string(ports.EvidenceMergePreview) {
		return s.mergeEvidence(ctx, c, q, b, p, ch)
	}
	if section == string(ports.EvidenceStallDiagnosis) {
		return s.stallEvidence(ctx, c, q, b, p, ch)
	}
	if q.Timeline != nil && section != string(ports.EvidenceTrace) {
		return ports.EvidenceView{}, contract.Error(ports.ErrUsage, nil)
	}
	if section == string(ports.EvidenceDelivery) && (b.Kind != ports.StandaloneTask || q.Target.ChildTaskID != nil) {
		return ports.EvidenceView{}, contract.Error(ports.ErrNotFound, nil)
	}
	if p != nil && ch == nil {
		if q.RunEnvironment != nil {
			return ports.EvidenceView{}, contract.Error(ports.ErrParentTaskControl, &b.ID)
		}
		switch section {
		case "", "manifest":
			doc, err := contract.Encode(presentation.New().ParentSnapshot(p))
			return ports.EvidenceView{Target: publicTask(p.Task), Section: ports.EvidenceManifest, Document: doc}, err
		case "spec":
			if q.ParentSpecOnly {
				view, err := presentation.New().SpecEvidence(publicTask(b), p.Definition.Spec, p.Definition.Digest)
				view.Document = publicDocument(view.Document)
				return view, err
			}
			return s.aggregateEvidence(ctx, c, *p, q, section)
		case "usage", "incidents", "run_usage", "execution_timeline", "checks", "context", "run_eval", "attribution":
			return ports.EvidenceView{}, contract.Error(ports.ErrParentTaskControl, &p.Task.ID)
		default:
			return s.aggregateEvidence(ctx, c, *p, q, section)
		}
	}
	if ch != nil && section == string(ports.EvidenceHistory) {
		view, err := presentation.MemberHistory(publicTask(b), *ch, q)
		view.Document = publicDocument(view.Document)
		return view, err
	}
	if p != nil && ch != nil && (section == "" || section == "manifest" || section == "spec") {
		member := *ch
		if section != string(ports.EvidenceSpec) {
			member = parent.VisibleMemberManifest(ctx, s.Auth, c, *p, member)
		}
		member.Task = publicTask(b)
		view, err := presentation.New().MemberEvidence(p, member, ports.EvidenceSection(section))
		view.Document = publicDocument(view.Document)
		return view, err
	}
	if p == nil && section == string(ports.EvidenceSpec) {
		row, err := s.Authority.ClusterTask(ctx, b.ID)
		if err != nil {
			return ports.EvidenceView{}, err
		}
		view, err := presentation.New().SpecEvidence(publicTask(b), row.Spec, row.Spec.Digest)
		view.Document = publicDocument(view.Document)
		return view, err
	}
	if section == string(ports.EvidenceVersionDiff) && ch == nil {
		return ports.EvidenceView{}, contract.Error(ports.ErrTaskControlUnsupported, &b.ID)
	}
	if q.CheckWaitSeconds > 0 {
		// Leave time for the node request and response within the caller's
		// configured RPC budget. A short response can be polled by ID.
		q.CheckWaitSeconds = min(q.CheckWaitSeconds, max(0, int((s.RPCTimeout-250*time.Millisecond)/time.Second)))
	}
	nodeReq := ports.NodeEvidenceRequest{Operation: ports.OpEvidence, Evidence: &q}
	if q.Timeline != nil {
		nodeReq.TimelinePrincipal = c.Principal
	}
	data, err := s.readBound(ctx, b, p, ch, nodeReq)
	if err != nil {
		return ports.EvidenceView{}, err
	}
	if data.Evidence == nil || data.Evidence.Target.ID != b.ID {
		return ports.EvidenceView{}, contract.Error(ports.ErrNodeProtocolError, nil)
	}
	if section == string(ports.EvidenceDelivery) {
		var facts ports.StandaloneDelivery
		if data.Evidence.Section != ports.EvidenceDelivery ||
			json.Unmarshal(data.Evidence.Document, &facts) != nil ||
			facts.Run != nil && !record.Equal(&facts.Run.ID, q.Run) ||
			!record.Equal(data.Evidence.Target.Generation, b.Generation) {
			return ports.EvidenceView{}, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		// Project the typed, path-free fields only.
		data.Evidence.Target = publicTask(b)
		data.Evidence.Document, err = json.Marshal(facts)
		return *data.Evidence, err
	}
	if q.Attempt != nil {
		var fields struct {
			Diff *ports.AttemptDiff `json:"attempt_diff"`
		}
		if data.Evidence.Section != ports.EvidenceDiff || json.Unmarshal(data.Evidence.Document, &fields) != nil ||
			fields.Diff == nil || !boundAttemptDiff(*fields.Diff, *q.Attempt, b, ch) {
			return ports.EvidenceView{}, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
	}
	if section == string(ports.EvidenceVersionDiff) {
		before, after, ok := presentation.AcceptanceDiffTrees(*ch)
		fields := record.Get[record.Object](record.Object{"diff": data.Evidence.Document}, "diff")
		if !ok || data.Evidence.Section != ports.EvidenceVersionDiff ||
			!record.Equal(data.Evidence.Target.Generation, &ch.Generation) ||
			!record.Equal(record.Get[*ports.Generation](fields, "generation"), &ch.Generation) ||
			!record.Equal(record.Get[*ports.RunID](fields, "run_id"), ch.RunID) ||
			record.Get[ports.GitOID](fields, "before_tree") != before || record.Get[ports.GitOID](fields, "after_tree") != after {
			return ports.EvidenceView{}, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
	}
	if q.Timeline != nil {
		if data.Evidence.Section != ports.EvidenceTrace {
			return ports.EvidenceView{}, contract.Error(ports.ErrNodeProtocolError, nil)
		}
		if err := verifyRunTimeline(data.Evidence.Timeline, b, q.Timeline); err != nil {
			return ports.EvidenceView{}, err
		}
		data.Evidence.Target = publicTask(b)
		data.Evidence.Timeline = s.protectTimelineWorkerBlockers(data.Evidence.Timeline)
		return *data.Evidence, nil
	}
	if q.RunEnvironment != nil {
		if data.Evidence.Section != ports.EvidenceExecution || data.Evidence.Environment == nil ||
			data.Evidence.Environment.Evidence.RunID != q.RunEnvironment.RunID {
			return ports.EvidenceView{}, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		data.Evidence.Target = publicTask(b)
		data.Evidence.Document, _ = contract.Encode(map[string]any{"run_id": q.RunEnvironment.RunID})
		return *data.Evidence, nil
	}
	if section == string(ports.EvidenceChecks) {
		var check ports.CheckExecution
		if data.Evidence.Section != ports.EvidenceChecks || json.Unmarshal(data.Evidence.Document, &check) != nil ||
			check.Task != b.ID || q.CheckID != "" && q.CheckID != check.ID ||
			ch != nil && q.CheckID == "" && check.ID != "" &&
				(!record.Equal(check.Generation, &ch.Generation) || !record.Equal(&check.Run, ch.RunID)) {
			return ports.EvidenceView{}, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
	}
	if section == string(ports.EvidenceRunUsage) || section == string(ports.EvidenceTimeline) {
		if string(data.Evidence.Section) != section || !record.Equal(data.Evidence.Target.Generation, b.Generation) {
			return ports.EvidenceView{}, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
	}
	if section == string(ports.EvidenceExecution) && ch != nil {
		if data.Evidence.Section != ports.EvidenceExecution {
			return ports.EvidenceView{}, contract.Error(ports.ErrNodeProtocolError, nil)
		}
		var observed *ports.RunID
		if raw := strings.TrimSpace(string(data.Evidence.Document)); raw != "" && raw != "null" {
			fields, err := record.Decode[record.Object](raw)
			if err != nil {
				return ports.EvidenceView{}, contract.Error(ports.ErrNodeProtocolError, nil)
			}
			observed = record.Get[*ports.RunID](fields, "run_id")
			if observed == nil {
				return ports.EvidenceView{}, contract.Error(ports.ErrNodeProtocolError, nil)
			}
		}
		if !record.Equal(ch.RunID, observed) || !record.Equal(data.Evidence.Target.Generation, ch.Task.Generation) {
			return ports.EvidenceView{}, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
	}
	data.Evidence.Target = publicTask(data.Evidence.Target)
	data.Evidence.Document = publicEvidenceDocument(*data.Evidence)
	return *data.Evidence, nil
}

func (s Service) aggregateEvidence(ctx context.Context, c ports.Caller, p ports.ParentSnapshot, q ports.EvidenceRequest, section string) (ports.EvidenceView, error) {
	out := ports.EvidenceView{Target: publicTask(p.Task), Section: ports.EvidenceSection(section)}
	if out.Section == ports.EvidenceRuntime {
		var members []presentation.MemberRuntimeEvidence
		for _, child := range append(slices.Clone(p.Children), p.Final) {
			member := presentation.MemberRuntimeEvidence{Task: child.Task.ID, Final: child.Task.Kind == ports.FinalTask}
			if child.RunID != nil {
				target := ports.TaskTarget{TaskID: p.Task.ID, ChildTaskID: &child.Task.ID}
				req := ports.EvidenceRequest{Target: target, Section: &out.Section}
				data, err := s.read(ctx, c, target, section, ports.NodeEvidenceRequest{Operation: ports.OpEvidence, Evidence: &req})
				if err != nil && !mayBeUnknown(err) && !missing(err) {
					return out, err
				}
				if err == nil && data.Evidence != nil && data.Evidence.Target.ID == child.Task.ID && data.Evidence.Section == out.Section {
					member.Document = publicDocument(data.Evidence.Document)
				}
			}
			members = append(members, member)
		}
		var err error
		out.Document, err = contract.Encode(presentation.ParentRuntimeEvidence(p.Task.ID, members))
		return out, err
	}
	var rows []map[string]any
	for _, ch := range append(slices.Clone(p.Children), p.Final) {
		t := ports.TaskTarget{TaskID: p.Task.ID, ChildTaskID: &ch.Task.ID}
		data, err := s.read(ctx, c, t, section, ports.NodeEvidenceRequest{Operation: ports.OpEvidence, Evidence: &q})
		if err != nil {
			if !mayBeUnknown(err) && !missing(err) {
				return out, err
			}
			rows = append(rows, map[string]any{"task_id": ch.Task.ID, "error": errorCode(err)})
		} else if data.Evidence != nil {
			rows = append(rows, map[string]any{"task_id": ch.Task.ID, "evidence": publicEvidenceDocument(*data.Evidence)})
		}
	}
	var err error
	out.Document, err = contract.Encode(map[string]any{"task_id": p.Task.ID, "members": rows})
	return out, err
}

func (s Service) stallEvidence(ctx context.Context, c ports.Caller, q ports.EvidenceRequest, b ports.TaskBinding, p *ports.ParentSnapshot, ch *ports.ChildSnapshot) (ports.EvidenceView, error) {
	changed := func() (ports.EvidenceView, error) {
		return ports.EvidenceView{}, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	var graph parent.StallGraph
	var row ports.ClusterTask
	var controlFence []byte
	var obs task.StallObservation
	var members []presentation.StallMember
	if p != nil {
		graph = parent.StallGraphFacts(ctx, s.Auth, c, *p)
		if ch != nil && !graph.CanRead(ch.Task.ID) {
			return ports.EvidenceView{}, contract.Error(ports.ErrForbidden, nil)
		}
	}
	if p != nil && ch == nil {
		if q.Run != nil {
			return ports.EvidenceView{}, contract.Error(ports.ErrParentTaskControl, &b.ID)
		}
		obs.Goal = graph.Goal(*p, ch)
		obs.Facts = graph.Root
		members = presentation.StallMembers(graph.Members)
	} else if f, ok := graph.UndispatchedStall(ch, q.Run); ok {
		obs.Facts = f
		obs.Goal = graph.Goal(*p, ch)
	} else {
		var active *ports.RunID
		local := b.ID
		if ch != nil {
			active = ch.RunID
		} else {
			var err error
			row, err = s.Authority.ClusterTask(ctx, b.ID)
			if err != nil {
				return ports.EvidenceView{}, err
			}
			if row.Task.ID != b.ID || b.Node == nil || row.Placement.Node != *b.Node || row.Task.Repository != b.Repository {
				return changed()
			}
			active = snapshotRunID(row)
			controlFence = stallAuthorityFence(row)
			local = row.Placement.LocalTaskID
		}
		result, err := s.readBound(ctx, b, p, ch, ports.NodeEvidenceRequest{Operation: ports.OpEvidence, Evidence: &q})
		if err != nil {
			return ports.EvidenceView{}, err
		}
		v := result.Evidence
		if v == nil || v.Section != ports.EvidenceStallDiagnosis || json.Unmarshal(v.Document, &obs) != nil || obs.Facts.Binding.Revision == nil {
			return ports.EvidenceView{}, contract.Error(ports.ErrUnsupportedCapability, &b.ID)
		}
		if v.Target.ID != b.ID || !record.Equal(v.Target.Node, b.Node) || !record.Equal(v.Target.ParentID, b.ParentID) || !record.Equal(v.Target.Generation, b.Generation) || !record.Equal(obs.Facts.Binding.Generation, b.Generation) ||
			q.Run != nil && obs.Facts.Binding.Run != *q.Run || obs.Facts.Historical != (q.Run != nil && !record.Equal(q.Run, obs.Current)) ||
			q.Run == nil && (obs.Current != nil && obs.Facts.Binding.Run != *obs.Current || obs.Current == nil && obs.Facts.Binding.Run != "") ||
			!record.Equal(active, obs.Current) {
			return changed()
		}
		source := b
		source.ID = local
		if !obs.BindSource(source, b) {
			return changed()
		}
		// The node has its own ledger. Reobserve the pinned target before
		// checking the graph and control record, even if PG has not advanced.
		first := bytes.Clone(v.Document)
		firstTarget := v.Target
		second, e := s.readBound(ctx, b, p, ch, ports.NodeEvidenceRequest{Operation: ports.OpEvidence, Evidence: &q})
		if e != nil && (errorCode(e) == ports.ErrBindingChanged || errorCode(e) == ports.ErrStaleRequest || errorCode(e) == ports.ErrNotFound) {
			return changed()
		}
		if e != nil && errorCode(e) == ports.ErrForbidden {
			return ports.EvidenceView{}, e
		}
		verified := second.Evidence
		var confirmed task.StallObservation
		if e != nil || verified == nil || verified.Section != ports.EvidenceStallDiagnosis || json.Unmarshal(verified.Document, &confirmed) != nil || confirmed.Facts.Binding.Revision == nil {
			obs.Facts.Missing = append(obs.Facts.Missing, task.StallGap{Scope: "snapshot", Reason: "node_version_unavailable", Critical: true})
		} else if !reflect.DeepEqual(verified.Target, firstTarget) || !bytes.Equal(verified.Document, first) {
			return changed()
		}
		if ch == nil {
			mergeStallAuthority(&obs.Facts, row)
		} else {
			graph.JoinStallMember(&obs.Facts)
		}
	}
	again, latest, _, err := s.target(ctx, c, ports.OpEvidence, q.Target, string(ports.EvidenceStallDiagnosis))
	if err != nil {
		return ports.EvidenceView{}, err
	}
	if !reflect.DeepEqual(b, again) || !reflect.DeepEqual(p, latest) || latest != nil && !reflect.DeepEqual(graph, parent.StallGraphFacts(ctx, s.Auth, c, *latest)) {
		return changed()
	}
	if p == nil {
		current, err := s.Authority.ClusterTask(ctx, b.ID)
		if err != nil {
			return ports.EvidenceView{}, err
		}
		if len(controlFence) == 0 || !bytes.Equal(stallAuthorityFence(current), controlFence) {
			return changed()
		}
	}
	presentation.SanitizeStall(&obs, s.protectedValues()...)
	return presentation.StallView(publicTask(b), obs, members)
}

// Copy the control fields before the RPC. Reconciliation and new input
// may change the snapshot without advancing the command version.
func stallAuthorityFence(row ports.ClusterTask) []byte {
	// Exclude lease heartbeats and unrelated scheduler timestamps. Keep the
	// whole authoritative document, including stop and execution observations.
	data, _ := json.Marshal([]any{row.Task, row.Placement, row.Version, row.Status, row.Desired, row.Fault, row.Snapshot, row.PublishRun})
	return data
}

func mergeStallAuthority(f *task.StallFacts, row ports.ClusterTask) {
	if f.Historical {
		return
	}
	var cp standaloneActionCheckpoint
	var extra struct {
		Execution struct {
			Stop bool `json:"stop_requested"`
		} `json:"execution"`
		Uncertainty json.RawMessage `json:"execution_uncertainty"`
	}
	if row.Snapshot != nil {
		raw := row.Snapshot.Document
		if json.Unmarshal(raw, &cp) != nil || json.Unmarshal(raw, &extra) != nil {
			f.Missing = append(f.Missing, task.StallGap{Scope: "snapshot", Reason: "control_snapshot_unreadable", Critical: true})
		}
	}
	// Preserve uncertainty independently of ordinary faults. A completed
	// status on either side cannot certify the other side's process state.
	uncertain := task.UnknownActionState(string(f.State), &f.Reason) || f.State == "reconciling" ||
		task.UnknownActionState(cp.Status, cp.Reason) || cp.Status == "reconciling" ||
		task.UnknownActionState(string(row.Status), row.Fault) || row.Status == "reconciling" ||
		cp.Execution.State == "unknown" || len(extra.Uncertainty) > 0 && string(extra.Uncertainty) != "null"
	if f.State == "dispatch_unknown" || row.Status == "dispatch_unknown" || cp.Status == "dispatch_unknown" {
		f.Uncertainty = "DISPATCH_UNKNOWN"
	} else if uncertain && !task.UnknownActionState(string(f.Uncertainty), &f.Uncertainty) {
		f.Uncertainty = ports.ErrExecutionUnknown
	}
	if row.Status != "" && row.Status != f.State {
		f.State = row.Status
		f.Question = nil
		f.Reason = ""
	}
	if cp.Reason != nil {
		f.Reason = *cp.Reason
	}
	if row.Fault != nil && (f.Reason == "" || *row.Fault == ports.ErrInputPending || task.UnknownActionState("", row.Fault)) {
		f.Reason = *row.Fault
	}
	if f.Reason == ports.ErrInputPending {
		f.State = "blocked"
		f.Question = nil
	}
	f.StopRequested = f.StopRequested || row.Status == "stop_requested" || (row.Desired == "stop" || extra.Execution.Stop || cp.Status == "stop_requested") && row.Status != "stopped"
	if f.StopRequested || f.State == "running" || f.State == "queued" || f.Reason == ports.ErrInputPending {
		f.Question = nil
		f.RepairEligible = false
	}
}

// Route through the frozen integration placement. A preview never transfers
// bundles or fetches objects to compensate for missing node inputs.
func (s Service) mergeEvidence(ctx context.Context, c ports.Caller, q ports.EvidenceRequest, b ports.TaskBinding, p *ports.ParentSnapshot, ch *ports.ChildSnapshot) (ports.EvidenceView, error) {
	if q.Preview == nil {
		return ports.EvidenceView{}, contract.Error(ports.ErrUsage, nil)
	}
	query := *q.Preview
	if err := parent.AuthorizePreview(ctx, s.Auth, c, p, ch, query); err != nil {
		return ports.EvidenceView{}, err
	}
	if query.Mode == "scope" && p != nil {
		return presentation.ScopeEvidence(ctx, s.Auth, c, publicTask(b), *p)
	}
	if s.NodesRPC == nil || query.Mode == "scope" {
		return presentation.MergeEvidence(publicTask(b), nil, query.Cached, false)
	}
	target := ch
	if p != nil && target == nil {
		target = &p.Final
	}
	bound := b
	if target != nil {
		bound = target.Task
	}
	out, err := s.readBound(ctx, bound, p, target, ports.NodeEvidenceRequest{Operation: ports.OpEvidence, Evidence: &q})
	if err != nil || out.Evidence == nil || out.Evidence.Target.ID != bound.ID || out.Evidence.Section != ports.EvidenceMergePreview {
		return presentation.MergeEvidence(publicTask(b), nil, query.Cached, query.Cached)
	}
	next, fresh, member, err := s.target(ctx, c, ports.OpEvidence, q.Target, string(ports.EvidenceMergePreview))
	if err != nil {
		return ports.EvidenceView{}, err
	}
	if err := parent.AuthorizePreview(ctx, s.Auth, c, fresh, member, query); err != nil {
		return ports.EvidenceView{}, err
	}
	if !reflect.DeepEqual(b, next) || (p == nil) != (fresh == nil) || p != nil && (p.Task.ID != fresh.Task.ID || p.Definition.Digest != fresh.Definition.Digest || !bytes.Equal(p.Document, fresh.Document)) {
		return presentation.MergeEvidence(publicTask(b), nil, query.Cached, true)
	}
	var standaloneBase ports.GitOID
	if fresh == nil && query.Base == "" {
		row, err := s.Authority.ClusterTask(ctx, b.ID)
		if err != nil || !reflect.DeepEqual(row.Task, next) || row.Spec.Repo != next.Repository {
			return presentation.MergeEvidence(publicTask(b), nil, query.Cached, true)
		}
		standaloneBase = row.Spec.Base
	}
	// The controller's child binding describes the execution checkout.
	// The node calculated Git evidence at the frozen integration placement.
	if fresh != nil && fresh.Definition.Integration != nil {
		if member == nil {
			member = &fresh.Final
		}
		site := fresh.Definition.Placement(member.Task.ChildName, true)
		next.Repository = fresh.Definition.NodeRepositories[site]
	}
	expected, err := parent.PreviewInput(next, fresh, member, standaloneBase, query)
	if err != nil {
		return presentation.MergeEvidence(publicTask(b), nil, query.Cached, true)
	}
	return presentation.RelayMergeEvidence(publicTask(b), out.Evidence.Document, expected, query.Cached)
}

func successorView(b ports.TaskBinding, obs task.StallObservation) (ports.EvidenceView, error) {
	return presentation.StallView(b, obs, nil)
}
