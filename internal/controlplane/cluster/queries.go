package cluster

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func childSummary(ch ports.ChildSnapshot, p ports.ParentSnapshot) ports.TaskSummary {
	reason := record.Get[*ports.ErrorCode](record.Get[record.Object](record.Object{"child": ch.Document}, "child"), "error")
	binding := publicTask(ch.Task)
	binding.Generation = &ch.Generation
	// The checkpoint stores placement in the frozen definition, even
	// before a node has reported its first observation.
	node := p.Definition.Placement(ch.Task.ChildName, false)
	if node != "" && (binding.Node == nil || binding.Node.Node != node) {
		binding.Node = &ports.NodeBinding{Node: node}
	}
	return ports.TaskSummary{Task: binding, State: ports.TaskState(ch.State), Blocker: reason, Updated: p.Updated}
}

func standaloneSummary(t ports.ClusterTask) ports.TaskSummary {
	row := ports.TaskSummary{Task: publicTask(t.Task), State: t.Status, Blocker: t.Fault}
	if t.Snapshot != nil {
		row.Updated = t.Snapshot.Task.Updated
		var observed record.ClusterObservation
		if row.Blocker == nil && json.Unmarshal(t.Snapshot.Document, &observed) == nil &&
			observed.Status == t.Status && observed.Reason != nil {
			reason := *observed.Reason
			if contract.SafeErrorCode(reason) == reason || reason == "WORKER_FAILED" || reason == "WORKER_BLOCKED" {
				row.Blocker = observed.Reason
			}
		}
	}
	return row
}

func parentSummary(p ports.ParentSnapshot) ports.TaskSummary {
	reason := record.Get[*ports.ErrorCode](record.Get[record.Object](record.Object{"parent": p.Document}, "parent"), "reason")
	return ports.TaskSummary{Task: publicTask(p.Task), State: p.Status, Blocker: reason, Updated: p.Updated}
}

func unavailableCriteria(spec ports.FrozenSpec, reason string) []ports.CriterionEvidence {
	rows := make([]ports.CriterionEvidence, 0, len(spec.Contract.Acceptance))
	for _, c := range spec.Contract.Acceptance {
		rows = append(rows, ports.CriterionEvidence{Criterion: c, State: "pending", Reason: &reason})
	}
	return rows
}

func (s Service) Status(ctx context.Context, c ports.Caller, q ports.StatusRequest) (ports.StatusView, error) {
	var out ports.StatusView
	b, p, ch, err := s.target(ctx, c, ports.OpStatus, q.Target, "")
	if err != nil {
		return out, err
	}
	if p != nil && ch == nil && q.Activity != nil && q.Activity.Limit > 0 {
		return ports.StatusView{Task: parentSummary(*p)}, nil
	}
	requirementObservations := make(map[ports.TaskID]*ports.StatusView)
	if p != nil && ch == nil {
		observeEvidence := func(member ports.ChildSnapshot) *ports.StatusView {
			if s.NodesRPC == nil {
				return nil
			}
			observed := ports.StatusView{Task: childSummary(member, *p)}
			s.memberObservation(ctx, *p, member, ports.StatusRequest{VerifyRequirementProduct: true}, &observed)
			// Older RPC peers reject the optional request field. Leave
			// their ordinary status read available for runtime summaries.
			if observed.Execution.Source == "node_read" {
				requirementObservations[member.Task.ID] = &observed
			}
			return &observed
		}
		if q.Overview {
			p.RequirementChecks = make(map[string]ports.RequirementVerification)
		}
		out.RequirementCoverage = parent.ReadRequirementCoverage(ctx, *p, s.Authority, s.Auth, c, observeEvidence)
		if q.Overview {
			rejection := parent.ReadFinalReviewRejection(ctx, *p, s.Authority, s.Auth, c, observeEvidence)
			activity := parentactivity.Summary(*p, s.parentActivity(ctx, *p, c), time.Now().UTC())
			p.Activity = &activity
			return ports.StatusView{Task: parentSummary(*p), Parent: p, RequirementCoverage: out.RequirementCoverage,
				FinalReviewRejection: rejection}, nil
		}
	}
	_, recoveryErr := s.authorize(ctx, c, ports.OpRecover, &q.Target, nil, nil)
	q.IncludeRecovery = recoveryErr == nil && !q.HideRecovery
	// A settled answer is still a human decision. Honor the personal
	// workbench ceiling without changing native recovery or stored commands.
	showDecisions := recoveryErr == nil && !q.HideAnswers
	if p == nil {
		t, err := s.Authority.ClusterTask(ctx, b.ID)
		if err != nil {
			return out, err
		}
		if t.Snapshot != nil {
			out = *t.Snapshot
		}
		out.Task = standaloneSummary(t)
		out.Task.Task = publicTask(b)
		// The authorized PG placement owns the node identity and local mapping.
		out.Task.Task.Node = &t.Placement.Node
		localID := t.Placement.LocalTaskID
		out.Task.Task.LocalTaskID = &localID
		out.Commands, err = s.Authority.CommandHistory(ctx, b.ID, q.Commands)
		if err != nil {
			return out, err
		}
		for i := range out.Commands.Items {
			out.Commands.Items[i].Payload = nil
			out.Commands.Items[i].Result = commandResult(out.Commands.Items[i].Result, showDecisions)
		}
		out.Execution.Policy = ports.ObserverOnly
		out.Execution.Current = false
		out.Execution.Activity = ports.ObservationUnknown
		out.Execution.At = t.ObservedAt
		out.Execution.Source = "cluster_snapshot"
		out.Document = publicDocument(out.Document)
		// A checkpoint can identify the run to query, but cannot establish
		// that a decision is still open. Only a bound node read can do that.
		cached := record.Get[record.Object](record.Object{"snapshot": out.Document}, "snapshot")
		if cached != nil {
			delete(cached, "pending")
			delete(cached, "recovery")
			_ = cached.Set("pending_current", false)
			if t.Status == "waiting_input" || record.Get[string](cached, "reason") == "REVIEW_CHANGES_REQUESTED" ||
				t.Fault != nil && *t.Fault == "REVIEW_CHANGES_REQUESTED" {
				delete(cached, "next_step")
			}
			out.Document, _ = contract.Encode(cached)
		}
		document := record.Get[record.Object](record.Object{"task": out.Document}, "task")
		if occurrence := record.Get[*ports.DecisionOccurrence](document, "acceptance_occurrence"); occurrence != nil {
			occurrence.TaskID = b.ID
			out.AcceptanceOccurrence = occurrence
		}
		out.Execution.Environment = nil
		out.Execution.CheckProgress = nil
		out.Execution.Verification = record.Get[*ports.VerificationLedger](document, "verification_ledger")
		out.Execution.HostCheck = record.Get[*ports.HostCheckProgress](document, "host_check_handoff")
		out.Quota = nil
		out.NodeAcceptanceSuggestions = nil
		run := snapshotRunID(t)
		reason := record.Get[ports.ErrorCode](document, "reason")
		if out.Task.Blocker != nil {
			reason = *out.Task.Blocker
		}
		out.Intervention = boundIntervention(record.Get[*ports.InterventionNotice](document, "intervention_notice"),
			ports.ExecutionBinding{TaskID: b.ID, RunID: run}, t.Placement.LocalTaskID, t.Status, reason)
		out.HostCheckHandoff = boundHostCheckGuidance(record.Get[*ports.HostCheckGuidance](document, "host_check_guidance"), run)
		if q.Surface {
			out.SurfaceRun = run
		}
		out.Criteria = unavailableCriteria(t.Spec, "source_unavailable")
		if s.NodesRPC != nil && t.Placement.Node.Instance != "" && (run != nil || q.CheckHistory) {
			backend := RemoteBackend{Timeout: s.RPCTimeout}
			call, cancel, callErr := backend.callContext(ctx, ports.ChildExecution{})
			if callErr != nil {
				protectStatusDocument(&out, s.protectedValues())
				return out, nil
			}
			request := bindEvidence(ports.NodeEvidenceRequest{TaskID: b.ID, Operation: ports.OpStatus, Status: &q})
			read := func(request ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
				return s.NodesRPC.Evidence(call, t.Placement.Node, request)
			}
			r, err := readStatusEvidence(request, read)
			cancel()
			if err == nil && r.Status != nil && r.Status.Task.Task.ID == t.Placement.LocalTaskID {
				if q.CheckHistory && run == nil && r.Status.Run == nil {
					out.Checks = r.Status.Checks
				}
				if run != nil && r.Status.Task.State == t.Status {
					filterRunEnvironment(&r, t.Placement.Node, t.Placement.LocalTaskID, nil, run)
					s.mergeNodeStatus(&out, r.Status, t.Placement.LocalTaskID, *run, nil)
					if out.Execution.Source == "node_read" {
						out.Execution.Explanation.State = r.Status.Execution.Explanation.State
						out.Execution.Activity = r.Status.Execution.Activity
						out.Execution.Current = r.Status.Execution.Current
					}
					if q.IncludeRecovery {
						mergeNodeRecovery(&out, r.Status, t.Placement.LocalTaskID, *run, nil)
					}
				}
			}
		}
		s.acceptanceSources(ctx, c, &out, t.Spec, t.Placement.LocalTaskID)
		protectStatusDocument(&out, s.protectedValues())
		return out, nil
	}
	if ch != nil {
		out.Task = childSummary(*ch, *p)
		out.AcceptanceOccurrence = task.PendingMemberDecision(p.Stop, *ch)
		out.Execution = ports.ExecutionView{Policy: ports.ObserverOnly, Source: "parent_checkpoint", At: &p.Updated, Activity: ports.ObservationUnknown, Inputs: ch.Input}
		d, definitionErr := definition(*p, ch.Task.ChildName)
		if definitionErr == nil {
			out.Criteria = unavailableCriteria(d.Spec, "source_unavailable")
		}
		out.Execution.Explanation = explainMember(*p, *ch, out.Task)
		s.memberObservation(ctx, *p, *ch, q, &out)
		parent.ApplyAcceptanceEvidence(*p, *ch, out.Criteria)
		if definitionErr == nil {
			d.Spec.Digest = p.Definition.Digest
			s.acceptanceSources(ctx, c, &out, d.Spec, ch.Task.ID)
		}
		protectStatusDocument(&out, s.protectedValues())
		if q.Surface {
			ch.Task.Node = out.Task.Task.Node
			ch.Observation = &out
			return presentation.MemberSurfaceView(*p, *ch), nil
		}
		out.FollowThrough, err = parent.ReadMemberFollowThrough(ctx, s.Authority, c, *p, *ch)
		return out, err
	}
	out.Task = parentSummary(*p)
	out.SummaryParent = p
	activity := parentactivity.Summary(*p, s.parentActivity(ctx, *p, c), time.Now().UTC())
	out.ParentActivity = &activity
	if q.Surface {
		p.Activity = &activity
	}
	out.ParentExceptionInbox, err = parent.ReadExceptionInbox(ctx, s.Authority, c, p.Task.ID, s.ParentNoticePolicy)
	if err != nil {
		return out, err
	}
	out.FollowThrough, err = parent.ReadFollowThrough(ctx, s.Authority, c, *p)
	if err != nil {
		return out, err
	}
	cmds, err := s.Authority.ParentCommandHistory(ctx, p.Task.ID, q.Commands)
	if err != nil {
		return out, err
	}
	for i := range cmds.Items {
		cmds.Items[i].Arguments = nil
		cmds.Items[i].Result = commandResult(cmds.Items[i].Result, showDecisions)
	}
	out.ParentCommands = &cmds
	statuses := make([]map[string]any, 0, len(p.Children))
	runtimeMembers := make([]presentation.MemberRuntimeEvidence, 0, len(p.Children)+1)
	describe := func(member ports.ChildSnapshot) map[string]any {
		if (member.State == "awaiting_acceptance" || member.Approval != nil) && !parent.MemberStatusAllowed(ctx, s.Auth, c, member) {
			member.Artifact, member.Approval = nil, nil
		}
		return memberDocument(*p, member)
	}
	for _, child := range p.Children {
		statuses = append(statuses, describe(child))
	}
	if q.Surface {
		out.Parent = p
		out.Execution.Source = "parent_checkpoint"
	} else {
		p.Children = slices.Clone(p.Children)
		for i := range p.Children {
			child := &p.Children[i]
			runtimeMembers = append(runtimeMembers, s.memberRuntime(ctx, c, *p, child, requirementObservations[child.Task.ID]))
		}
		runtimeMembers = append(runtimeMembers, s.memberRuntime(ctx, c, *p, &p.Final, requirementObservations[p.Final.Task.ID]))
	}
	fields := map[string]any{"task_id": p.Task.ID, "status": p.Status, "reason": out.Task.Blocker, "role": "parent", "backend": "cluster",
		"control_epoch": p.Epoch, "stop_requested": p.Stop, "graph_revision": len(p.Graph), "children": statuses, "final_acceptance": describe(p.Final),
		"runtime_evidence": presentation.ParentRuntimeEvidence(p.Task.ID, runtimeMembers),
		"execution_policy": ports.ObserverOnly, "execution_deadline": nil}
	if history, ok := s.Authority.(record.ControllerNoticeHistory); ok {
		notices, err := history.ParentNoticeHistory(ctx, p.Task.ID, c)
		if err != nil {
			return out, err
		}
		if len(notices) != 0 {
			fields["parent_exception_delivery"] = notices
		}
	}
	out.Document, err = contract.Encode(fields)
	if err == nil && q.Surface {
		s.observeParentMembers(ctx, c, p)
	}
	return out, err
}

// Parent surface reads use one deadline for member enrichment. Individual
// failures leave the authoritative checkpoint available for the first screen.
func (s Service) observeParentMembers(ctx context.Context, c ports.Caller, p *ports.ParentSnapshot) {
	if s.NodesRPC == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	snapshot := *p
	p.Children = slices.Clone(snapshot.Children)
	observe := func(ch *ports.ChildSnapshot) {
		if ch.Task.ID == "" || ch.RunID == nil || ctx.Err() != nil {
			return
		}
		target := ports.TaskTarget{TaskID: ch.Task.ID}
		if _, err := s.authorize(ctx, c, ports.OpEvidence, &target, nil, nil); err != nil {
			return
		}
		wg.Go(func() {
			select {
			case <-ctx.Done():
				return
			case slots <- struct{}{}:
				defer func() { <-slots }()
			}
			status := ports.StatusView{Task: childSummary(*ch, snapshot)}
			s.memberObservation(ctx, snapshot, *ch, ports.StatusRequest{Surface: true}, &status)
			if d, err := definition(snapshot, ch.Task.ChildName); err == nil {
				d.Spec.Digest = snapshot.Definition.Digest
				s.acceptanceSources(ctx, c, &status, d.Spec, ch.Task.ID)
			}
			if status.Run != nil {
				ch.Observation = &status
			}
		})
	}
	for i := range p.Children {
		observe(&p.Children[i])
	}
	observe(&p.Final)
	wg.Wait()
	// A later member's read can overlap a credential rotation after an earlier
	// member has already returned. Use the live history after all reads finish.
	protected := s.protectedValues()
	protect := func(ch *ports.ChildSnapshot) {
		if ch.Observation != nil {
			status := *ch.Observation
			protectStatusDocument(&status, protected)
			ch.Observation = &status
		}
	}
	for i := range p.Children {
		protect(&p.Children[i])
	}
	protect(&p.Final)
}

func (s Service) memberObservation(ctx context.Context, p ports.ParentSnapshot, ch ports.ChildSnapshot, q ports.StatusRequest, out *ports.StatusView) {
	if ch.RunID == nil || s.NodesRPC == nil {
		return
	}
	ex, err := parent.Execution(p, ch.Task.ChildName, nil)
	if err != nil {
		return
	}
	backend := RemoteBackend{Authority: s.Authority, Inventory: s.Authority, Nodes: s.NodesRPC, Timeout: s.RPCTimeout}
	request := bindEvidence(ports.NodeEvidenceRequest{TaskID: ch.Task.ID, Operation: ports.OpStatus, Status: &q})
	r, err := readStatusEvidence(request, func(request ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
		return backend.Evidence(ctx, ex, request)
	})
	if err == nil {
		s.mergeNodeStatus(out, r.Status, ch.Task.ID, *ch.RunID, &ch.Generation)
		if q.VerifyRequirementProduct && out.Execution.Source == "node_read" &&
			record.Equal(r.Status.Task.Task.ParentID, ch.Task.ParentID) &&
			r.Status.Task.Task.Kind == ch.Task.Kind && r.Status.Task.Task.ChildName == ch.Task.ChildName {
			out.RequirementProduct = r.Status.RequirementProduct
		}
		if out.Execution.Source == "node_read" && (q.Surface || out.Task.State == r.Status.Task.State || out.Task.State == "passed" && r.Status.Task.State == "completed") {
			out.Execution.Explanation.State = r.Status.Execution.Explanation.State
			out.Execution.Activity = r.Status.Execution.Activity
			out.Execution.Current = r.Status.Execution.Current
		}
		if q.IncludeRecovery {
			mergeNodeRecovery(out, r.Status, ch.Task.ID, *ch.RunID, &ch.Generation)
		}
	}
}

func (s Service) memberRuntime(ctx context.Context, c ports.Caller, p ports.ParentSnapshot, ch *ports.ChildSnapshot, observed *ports.StatusView) presentation.MemberRuntimeEvidence {
	if observed == nil {
		observed = &ports.StatusView{Task: childSummary(*ch, p)}
		s.memberObservation(ctx, p, *ch, ports.StatusRequest{}, observed)
	}
	if observed.Run != nil {
		if d, err := definition(p, ch.Task.ChildName); err == nil {
			d.Spec.Digest = p.Definition.Digest
			s.acceptanceSources(ctx, c, observed, d.Spec, ch.Task.ID)
		}
		ch.Observation = observed
	}
	return presentation.MemberRuntimeEvidence{Task: ch.Task.ID, Final: ch.Task.Kind == ports.FinalTask,
		Document: record.Get[ports.JSONDocument](record.Get[record.Object](record.Object{"status": observed.Document}, "status"), "runtime_evidence")}
}

func explainMember(p ports.ParentSnapshot, ch ports.ChildSnapshot, summary ports.TaskSummary) ports.Explanation {
	deps := parent.DependencyEvidence(p, ch)
	return task.Explain(task.StatusFacts{Task: summary, RunID: ch.RunID, ReportedState: ch.State, HasExecution: ch.RunID != nil,
		Stop: p.Stop, Source: "parent_checkpoint", ObservedAt: &p.Updated, Dependencies: deps, Inputs: ch.Input}).Explanation
}

func memberDocument(p ports.ParentSnapshot, ch ports.ChildSnapshot) map[string]any {
	node, _ := site(p, ch.Task.ChildName, false)
	out := map[string]any{"task_id": ch.Task.ID, "parent_task_id": p.Task.ID, "child_key": ch.Task.ChildName, "role": ch.Task.Kind,
		"state": ch.State, "generation": ch.Generation, "run_id": ch.RunID, "reason": childSummary(ch, p).Blocker, "execution_node_id": node}
	if o := task.PendingMemberDecision(p.Stop, ch); o != nil {
		raw, _ := json.Marshal(o)
		out["acceptance_occurrence"] = json.RawMessage(raw)
	}
	return out
}

// A continuation supersedes its original run as the source of current guidance.
func boundHostCheckGuidance(g *ports.HostCheckGuidance, run *ports.RunID) *ports.HostCheckGuidance {
	if g.BindsRun(run) {
		current := g.At(time.Now())
		return &current
	}
	return nil
}

func (s Service) PendingAcceptance(ctx context.Context, c ports.Caller, target ports.TaskTarget, view ports.StatusView) (*ports.PendingAcceptance, error) {
	if _, err := s.authorize(ctx, c, ports.OpAccept, &target, nil, nil); err != nil {
		return nil, err
	}
	return parent.PendingMemberAcceptance(view), nil
}
