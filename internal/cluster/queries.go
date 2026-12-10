package cluster

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/parentactivity"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

func contains(v any, secret string) bool {
	switch x := v.(type) {
	case string:
		return strings.Contains(x, secret)
	case []any:
		for _, d := range x {
			if contains(d, secret) {
				return true
			}
		}
	case map[string]any:
		for k, d := range x {
			if strings.Contains(k, secret) || contains(d, secret) {
				return true
			}
		}
	}
	return false
}

func publicTask(b ports.TaskBinding) ports.TaskBinding {
	b.Repository.Root, b.Repository.Key = "", ""
	return b
}

func publicDocument(doc ports.JSONDocument) ports.JSONDocument {
	if len(doc) == 0 {
		return nil
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(doc, &obj) == nil && obj != nil {
		for k, v := range obj {
			switch strings.ToLower(k) {
			case "path", "repo", "spec_directory", "root", "key", "repo_root", "repo_key", "worktree_path", "worktree", "previous_worktree", "cwd":
				var value string
				if json.Unmarshal(v, &value) == nil && strings.HasPrefix(value, "/") {
					obj[k] = json.RawMessage(`"[host-path]"`)
					continue
				}
			case "recovery_token", "controller_token", "token_sha256", "origin_session_id", "native_thread_id", "native_turn_id", "quota_binding":
				delete(obj, k)
				continue
			}
			obj[k] = publicDocument(v)
		}
		data, _ := json.Marshal(obj)
		return data
	}
	var arr []json.RawMessage
	if json.Unmarshal(doc, &arr) == nil && arr != nil {
		for i, v := range arr {
			arr[i] = publicDocument(v)
		}
		data, _ := json.Marshal(arr)
		return data
	}
	return doc
}

func childSummary(ch ports.ChildSnapshot, p ports.ParentSnapshot) ports.TaskSummary {
	reason := record.Get[*ports.ErrorCode](record.Get[record.Object](record.Object{"child": ch.Document}, "child"), "error")
	return ports.TaskSummary{Task: publicTask(ch.Task), State: ports.TaskState(ch.State), Blocker: reason, Updated: p.Updated}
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
		out.RequirementCoverage = parent.ReadRequirementCoverage(ctx, *p, s.Authority, s.Auth, c, func(member ports.ChildSnapshot) *ports.StatusView {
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
		})
	}
	if q.Overview && p != nil && ch == nil {
		activity := parentactivity.Summary(*p, s.parentActivity(ctx, *p, c), time.Now().UTC())
		p.Activity = &activity
		return ports.StatusView{Task: parentSummary(*p), Parent: p, RequirementCoverage: out.RequirementCoverage}, nil
	}
	_, recoveryErr := s.authorize(ctx, c, ports.OpRecover, &q.Target, nil, nil)
	q.IncludeRecovery = recoveryErr == nil
	if p == nil {
		t, err := s.Authority.ClusterTask(ctx, b.ID)
		if err != nil {
			return out, err
		}
		if t.Snapshot != nil {
			out = *t.Snapshot
		}
		out.Task = ports.TaskSummary{Task: publicTask(b), State: t.Status, Blocker: t.Fault, Updated: out.Task.Updated}
		out.Commands, err = s.Authority.CommandHistory(ctx, b.ID, q.Commands)
		if err != nil {
			return out, err
		}
		for i := range out.Commands.Items {
			out.Commands.Items[i].Payload = nil
			out.Commands.Items[i].Result = commandResult(out.Commands.Items[i].Result, q.IncludeRecovery)
		}
		out.Execution.Policy = ports.ObserverOnly
		out.Execution.Current = false
		out.Execution.Activity = ports.ObservationUnknown
		out.Execution.At = t.ObservedAt
		out.Execution.Source = "cluster_snapshot"
		out.Document = publicDocument(out.Document)
		document := record.Get[record.Object](record.Object{"task": out.Document}, "task")
		if occurrence := record.Get[*ports.DecisionOccurrence](document, "acceptance_occurrence"); occurrence != nil {
			occurrence.TaskID = b.ID
			out.AcceptanceOccurrence = occurrence
		}
		out.Execution.Environment = nil
		out.Execution.CheckProgress = nil
		out.Execution.Verification = record.Get[*ports.VerificationLedger](document, "verification_ledger")
		out.Execution.HostCheck = record.Get[*ports.HostCheckProgress](document, "host_check_handoff")
		if out.Task.Blocker == nil && t.Status == "blocked" && record.Get[ports.ErrorCode](document, "reason") == ports.ErrHostCheckHandoffPending {
			reason := ports.ErrHostCheckHandoffPending
			out.Task.Blocker = &reason
		}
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
		if t.Placement.Node.Instance != "" && (run != nil || q.CheckHistory) {
			backend := RemoteBackend{Timeout: s.RPCTimeout}
			call, cancel, callErr := backend.callContext(ctx, ports.ChildExecution{})
			if callErr != nil {
				protectStatusWorkerBlocker(&out, s.protectedValues())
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
					if q.Surface && out.Execution.Source == "node_read" {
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
		protectStatusWorkerBlocker(&out, s.protectedValues())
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
		protectStatusWorkerBlocker(&out, s.protectedValues())
		if q.Surface {
			ch.Observation = &out
			return presentation.MemberSurfaceView(*p, *ch), nil
		}
		return out, nil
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
	cmds, err := s.Authority.ParentCommandHistory(ctx, p.Task.ID, q.Commands)
	if err != nil {
		return out, err
	}
	for i := range cmds.Items {
		cmds.Items[i].Arguments = nil
		cmds.Items[i].Result = commandResult(cmds.Items[i].Result, q.IncludeRecovery)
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
	if history, ok := s.Authority.(record.ParentNoticeHistory); ok {
		notices, err := history.ParentNoticeHistory(ctx, p.Task.ID)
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
			protectStatusWorkerBlocker(&status, protected)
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
		if q.Surface && out.Execution.Source == "node_read" {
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

// The caller binds the RPC to the frozen node instance. PG owns task status
// and the expected run; the node contributes only matched read evidence.
// Older nodes reject unknown status options. Preserve the full status response
// when only the optional live summary was requested.
func readStatusEvidence(request ports.NodeEvidenceRequest, read func(ports.NodeEvidenceRequest) (ports.NodeEvidence, error)) (ports.NodeEvidence, error) {
	result, err := read(request)
	if err != nil && request.Status.Activity != nil && request.Status.Activity.Limit == 0 {
		fallback := *request.Status
		fallback.Activity = nil
		request.Status = &fallback
		return read(request)
	}
	return result, err
}

func (s Service) mergeNodeStatus(out, observed *ports.StatusView, local ports.TaskID, run ports.RunID, generation *ports.Generation) {
	if observed == nil || observed.Run == nil || observed.Task.Task.ID != local {
		return
	}
	binding := observed.Run.Binding
	if binding.RunID != run || binding.Task.ID != local ||
		!record.Equal(binding.Task.Generation, generation) ||
		!record.Equal(observed.Task.Task.Generation, generation) {
		return
	}
	out.Run = &ports.RunRecord{
		Binding: ports.RunBinding{Task: out.Task.Task, RunID: run, Attempt: binding.Attempt},
		State:   observed.Run.State, Stop: observed.Run.Stop, StartedAt: observed.Run.StartedAt, FinishedAt: observed.Run.FinishedAt,
		Stage: parentactivity.PublicStage(observed.Run.Stage, run),
	}
	if page := observed.Activity; page != nil {
		protected := s.protectedValues()
		page.ProtectText(func(s string) bool {
			return slices.ContainsFunc(protected, func(v string) bool { return v != "" && strings.Contains(s, v) })
		})
		out.Activity = page
	}
	out.Execution.Source = "node_read"
	var reason ports.ErrorCode
	if observed.Task.Blocker != nil {
		reason = *observed.Task.Blocker
	}
	observedDocument := record.Get[record.Object](record.Object{"status": observed.Document}, "status")
	out.Intervention = boundIntervention(record.Get[*ports.InterventionNotice](observedDocument, "intervention_notice"),
		ports.ExecutionBinding{TaskID: out.Task.Task.ID, RunID: &run, Generation: generation},
		local, out.Task.State, reason)
	out.Execution.At = observed.Execution.At
	inputs := observed.Execution.Inputs
	if out.Execution.Inputs.Stored > inputs.Stored {
		inputs.Stored = out.Execution.Inputs.Stored
		inputs.Pending = inputs.Covered == nil || *inputs.Covered < inputs.Stored
	}
	out.Execution.Inputs = inputs
	out.Execution.Environment = observed.Execution.Environment
	if check := observed.Execution.HostCheck; check != nil && check.Open.TaskID == local && record.Equal(check.Open.RunID, &run) {
		copy := *check
		copy.Open.TaskID = out.Task.Task.ID
		out.Execution.HostCheck = &copy
	}
	out.HostCheckHandoff = boundHostCheckGuidance(observed.HostCheckHandoff, &run)
	if g := out.HostCheckHandoff; g != nil && (out.Task.State == "waiting_input" || out.Task.State == "completed" || out.Task.State == "passed" || out.Run.Stop) {
		g.Phase, g.Owner, g.Next, g.Assignee, g.LeaseUntil, g.Missing = "", "", "", nil, nil, nil
	}
	if observed.Execution.Verification != nil {
		out.Execution.Verification = observed.Execution.Verification
	}
	if progress := observed.Execution.CheckProgress; progress != nil {
		bind := func(check *ports.CheckExecution) *ports.CheckExecution {
			if check == nil || check.Task != local || check.Run != run || !record.Equal(check.Generation, generation) {
				return nil
			}
			copy := *check
			copy.Task = out.Task.Task.ID
			return &copy
		}
		current, settled := bind(progress.Current), bind(progress.LastSettled)
		if current != nil || settled != nil {
			out.Execution.CheckProgress = &ports.CheckProgress{Current: current, LastSettled: settled}
		}
	}
	if coverage := observed.Execution.InputCoverage; coverage != nil && coverage.Run == run &&
		record.Equal(coverage.Generation, generation) {
		out.Execution.InputCoverage = coverage
	}
	if proof := observed.Execution.Handoff; proof != nil &&
		proof.Binding.RunID == run && proof.Binding.Task.ID == local &&
		proof.Binding.Attempt == binding.Attempt && record.Equal(proof.Binding.Task.Generation, generation) {
		out.Execution.Handoff = &ports.Handoff{
			Version: proof.Version, Status: proof.Status, Binding: out.Run.Binding,
			Inputs: ports.InputSnapshot{Revision: proof.Inputs.Revision},
		}
		if proof.Dispatch != nil && proof.Dispatch.TaskID == local && record.Equal(proof.Dispatch.RunID, &run) {
			out.Execution.Handoff.Dispatch = &ports.EventRef{ID: proof.Dispatch.ID}
		}
	}
	fields := record.Get[record.Object](record.Object{"status": out.Document}, "status")
	if fields == nil {
		fields = make(record.Object)
	}
	for _, key := range []string{"runtime_evidence", "run_history", "execution_uncertainty", "repeated_worker_timeout", "product", "watchdog",
		"reviewer_configured", "review", "review_panel", "stop_requested", "legacy_advisory_completion", "worker_blocker"} {
		if key == "worker_blocker" {
			delete(fields, key)
		}
		if raw := observedDocument[key]; len(raw) != 0 {
			fields[key] = publicDocument(raw)
		}
	}
	out.Document, _ = contract.Encode(fields)
	out.Checks, out.Review = observed.Checks, observed.Review
	out.NodeAcceptanceSuggestions = make(map[string]ports.AcceptanceSource)
	for criterion, suggestion := range observed.NodeAcceptanceSuggestions {
		if suggestion.Task == local && suggestion.Run == run {
			out.NodeAcceptanceSuggestions[criterion] = suggestion
		}
	}
	if q := observed.Quota; q != nil && q.Run == run && q.Authorization == "ineligible" {
		out.Quota = q
	}
	if len(observed.Criteria) > 0 {
		out.Criteria = observed.Criteria
	}
}

func boundNodeRecovery(observed *ports.StatusView, id ports.TaskID, run ports.RunID, generation *ports.Generation) map[string]any {
	if observed == nil || observed.Run == nil || observed.Task.Task.ID != id || observed.Run.Binding.RunID != run ||
		observed.Run.Binding.Task.ID != id || !record.Equal(observed.Run.Binding.Task.Generation, generation) {
		return nil
	}
	status := record.Get[record.Object](record.Object{"status": observed.Document}, "status")
	recovery := record.Get[record.Object](status, "recovery")
	token := record.Get[ports.SHA256](recovery, "recovery_token")
	if record.Get[ports.RunID](recovery, "run_id") != run || !contract.ValidSHA(token) {
		return nil
	}
	return map[string]any{"run_id": run, "recovery_token": token,
		"worker_event_id": record.Get[*ports.EventID](recovery, "worker_event_id"),
		"input_ids":       record.Get[[]string](recovery, "input_ids")}
}

func mergeNodeRecovery(out, observed *ports.StatusView, id ports.TaskID, run ports.RunID, generation *ports.Generation) {
	if out.Run == nil || out.Run.Binding.RunID != run {
		return
	}
	recovery := boundNodeRecovery(observed, id, run, generation)
	if recovery == nil {
		return
	}
	status := record.Get[record.Object](record.Object{"status": out.Document}, "status")
	if status == nil {
		status = record.Object{}
	}
	_ = status.Set("recovery", recovery)
	out.Document, _ = contract.Encode(status)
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

func (s Service) RuntimeStatus(ctx context.Context, c ports.Caller) (ports.RuntimeReport, error) {
	if _, err := s.authorize(ctx, c, ports.OpRuntimeStatus, nil, nil, nil); err != nil {
		return ports.RuntimeReport{}, err
	}
	return s.Authority.RuntimeInventory(ctx)
}

func (s Service) Nodes(ctx context.Context, c ports.Caller) ([]ports.NodeObservation, error) {
	if _, err := s.authorize(ctx, c, ports.OpNodes, nil, nil, nil); err != nil {
		return nil, err
	}
	nodes, err := s.Authority.NodeInventory(ctx)
	if err != nil {
		return nil, err
	}
	out := []ports.NodeObservation{}
	for _, n := range nodes {
		repos := []ports.RepoAlias{}
		for _, repo := range n.Repositories {
			if _, err = s.authorize(ctx, c, ports.OpNodes, nil, &repo, &n.Binding.Node); err == nil {
				repos = append(repos, repo)
			} else if !missing(err) {
				return nil, err
			}
		}
		if len(repos) == 0 {
			continue
		}
		n.Repositories = repos
		witnesses := []ports.CapabilityWitness{}
		for _, w := range n.Capabilities.Witnesses {
			if !n.Current || !n.Ready || !record.BoundCapability(w, n.Binding) ||
				!slices.Contains(repos, w.Binding.Task.Repository.Alias) {
				continue
			}
			target := ports.TaskTarget{TaskID: w.Binding.Task.ID}
			scope, authErr := s.authorize(ctx, c, ports.OpNodes, &target, nil, nil)
			if err = authErr; err != nil {
				if missing(err) || errorCode(err) == ports.ErrForbidden {
					continue
				}
				return nil, err
			}
			if scope.Task == nil || scope.Task.ID != w.Binding.Task.ID {
				continue
			}
			if scope.Node != nil && *scope.Node != n.Binding ||
				scope.Repo != nil && scope.Repo.Alias != w.Binding.Task.Repository.Alias ||
				scope.Task.Generation != nil && !record.Equal(scope.Task.Generation, w.Binding.Task.Generation) {
				continue
			}
			w.Binding.Task = publicTask(w.Binding.Task)
			w.Native = nil
			witnesses = append(witnesses, w)
		}
		n.Capabilities.Witnesses = witnesses
		for i := range n.Capabilities.Diagnostics {
			n.Capabilities.Diagnostics[i].Path = nil
			n.Capabilities.Diagnostics[i].Detail = ""
		}
		out = append(out, n)
	}
	return out, nil
}

func (s Service) Repositories(ctx context.Context, c ports.Caller) ([]ports.RepoAlias, error) {
	if _, err := s.authorize(ctx, c, ports.OpRepositories, nil, nil, nil); err != nil {
		return nil, err
	}
	nodes, err := s.Nodes(ctx, c)
	if err != nil {
		return nil, err
	}
	out := []ports.RepoAlias{}
	for _, n := range nodes {
		out = append(out, n.Repositories...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func (s Service) Binding(ctx context.Context, c ports.Caller, id ports.TaskID) (ports.AgentBinding, error) {
	var out ports.AgentBinding
	b, p, ch, err := s.target(ctx, c, ports.OpStatus, ports.TaskTarget{TaskID: id}, "")
	if err != nil {
		return out, err
	}
	var spec ports.FrozenSpec
	if p == nil {
		t, err := s.Authority.ClusterTask(ctx, b.ID)
		if err != nil {
			return out, err
		}
		spec = t.Spec
	} else if ch == nil {
		spec = p.Definition.Spec
	} else {
		d, err := definition(*p, ch.Task.ChildName)
		if err != nil {
			return out, err
		}
		spec = d.Spec
	}
	return ports.AgentBinding{TaskID: id, Worker: spec.Contract.Agent, Reviewer: spec.Reviewer}, nil
}

func (s Service) InputList(ctx context.Context, c ports.Caller, q ports.InputListRequest) (ports.InputListView, error) {
	b, p, _, err := s.target(ctx, c, ports.OpInputList, q.Target, "")
	if err != nil {
		return ports.InputListView{}, err
	}
	var rows []ports.InputRecord
	if p == nil {
		rows, err = s.Authority.ClusterInputs(ctx, b.ID)
	} else {
		rows, err = s.Authority.ReadParentInputs(ctx, b)
	}
	if err != nil {
		return ports.InputListView{}, err
	}
	return task.InputPage(b.ID, rows, q.Page)
}

func (s Service) Receipts(ctx context.Context, c ports.Caller, q ports.ReceiptsRequest) (ports.ReceiptsView, error) {
	return (parent.Service{Authority: s.Authority, Auth: s.Auth}).Receipts(ctx, c, q)
}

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
func (s Service) Evidence(ctx context.Context, c ports.Caller, q ports.EvidenceRequest) (ports.EvidenceView, error) {
	var section string
	if q.Section != nil {
		section = string(*q.Section)
	}
	b, p, ch, err := s.target(ctx, c, ports.OpEvidence, q.Target, section)
	if err != nil {
		return ports.EvidenceView{}, err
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
		case "usage", "incidents", "run_usage", "execution_timeline", "checks":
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

func closedStandaloneInbox(row ports.ClusterTask) bool {
	return row.Desired == "stop" || slices.Contains([]ports.TaskState{"completed", "stopped", "cancelled", "awaiting_acceptance"}, row.Status)
}

func closedParentInbox(p ports.ParentSnapshot, ch ports.ChildSnapshot) bool {
	if p.Stop || slices.Contains([]ports.TaskState{"completed", "notifying", "stopped", "cancelled"}, p.Status) {
		return true
	}
	return slices.Contains([]string{"stopped", "cancelled", "passed", "awaiting_acceptance", "invalidating", "invalidated", "resetting"}, ch.State)
}

func validInboxPage(page ports.InputPage) error {
	cursor, limit := int64(0), 100
	if page.Cursor != nil {
		cursor = *page.Cursor
	}
	if page.Limit != nil {
		limit = *page.Limit
	}
	if cursor < 0 || limit < 1 || limit > 100 {
		return contract.Error(ports.ErrUsage, nil)
	}
	return nil
}

func emptyInboxPage(id ports.TaskID) ports.Page[ports.Question] {
	total := int64(0)
	return ports.Page[ports.Question]{Items: []ports.Question{}, InboxTask: &id, InboxTotal: &total}
}

func (s Service) Inbox(ctx context.Context, c ports.Caller, q ports.InboxRequest) (ports.Page[ports.Question], error) {
	var out ports.Page[ports.Question]
	if q.Target == nil {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	binding, p, ch, err := s.target(ctx, c, ports.OpInbox, *q.Target, "")
	if err != nil {
		return out, err
	}
	if q.CurrentOnly && p != nil && ch == nil {
		return out, contract.Error(ports.ErrParentTaskControl, nil)
	}
	if p == nil || q.CurrentOnly && ch != nil {
		var expectedRun *ports.RunID
		var localTask ports.TaskID
		if q.CurrentOnly {
			if err := validInboxPage(q.Page); err != nil {
				return out, err
			}
			if ch != nil {
				if closedParentInbox(*p, *ch) || ch.RunID == nil {
					return emptyInboxPage(binding.ID), nil
				}
				expectedRun = ch.RunID
			} else {
				row, err := s.Authority.ClusterTask(ctx, binding.ID)
				if err != nil {
					return out, err
				}
				if closedStandaloneInbox(row) {
					return emptyInboxPage(binding.ID), nil
				}
				expectedRun = snapshotRunID(row)
				localTask = row.Placement.LocalTaskID
			}
		}
		data, err := s.readBound(ctx, binding, p, ch, ports.NodeEvidenceRequest{Operation: ports.OpInbox, Inbox: &q})
		if err != nil {
			return out, err
		}
		if data.Inbox == nil {
			return out, contract.Error(ports.ErrNodeProtocolError, nil)
		}
		if q.CurrentOnly {
			filtered := make([]ports.Question, 0, len(data.Inbox.Items))
			dropped := false
			for _, question := range data.Inbox.Items {
				if ch != nil && question.TaskID != ch.Task.ID {
					return out, contract.Error(ports.ErrNodeProtocolError, nil)
				}
				if ch == nil && question.TaskID != localTask && question.TaskID != binding.ID {
					return out, contract.Error(ports.ErrNodeProtocolError, nil)
				}
				if !record.Equal(question.RunID, expectedRun) {
					dropped = true
					continue
				}
				filtered = append(filtered, question)
			}
			if dropped {
				if len(filtered) == 0 {
					return emptyInboxPage(binding.ID), nil
				}
				data.Inbox.Items = filtered
				total := int64(len(filtered))
				data.Inbox.InboxTotal = &total
				data.Inbox.NextCursor = nil
			}
		}
		data.Inbox.InboxTask = &binding.ID
		for i := range data.Inbox.Items {
			data.Inbox.Items[i].TaskID = binding.ID
			if o := data.Inbox.Items[i].Occurrence; o != nil {
				public := *o
				public.TaskID = binding.ID
				data.Inbox.Items[i].Occurrence = &public
			}
		}
		return *data.Inbox, nil
	}
	out.InboxTask = &q.Target.TaskID
	members := append(slices.Clone(p.Children), p.Final)
	if ch != nil {
		members = []ports.ChildSnapshot{*ch}
	}
	var rows []ports.Question
	var limit int = 100
	var cursor int64
	if q.Page.Limit != nil {
		limit = *q.Page.Limit
	}
	if q.Page.Cursor != nil {
		cursor = *q.Page.Cursor
	}
	if limit < 1 || limit > 100 || cursor < 0 {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	for _, member := range members {
		if member.RunID == nil {
			continue
		}
		t := ports.TaskTarget{TaskID: p.Task.ID, ChildTaskID: &member.Task.ID}
		r := ports.InboxRequest{Target: &t}
		var memberRows []ports.Question
		for {
			data, err := s.read(ctx, c, t, "", ports.NodeEvidenceRequest{Operation: ports.OpInbox, Inbox: &r})
			if err != nil {
				code := errorCode(err)
				switch code {
				case ports.ErrNodeUnavailable, ports.ErrNodeTimeout, ports.ErrNodeProtocolError, ports.ErrNodeIdentityMismatch, ports.ErrNodeAuthRequired, ports.ErrUnsupportedVersion:
					node, _ := site(*p, member.Task.ChildName, false)
					out.Unavailable = append(out.Unavailable, ports.InboxUnavailable{Task: member.Task.ID, Node: node, Code: code})
					memberRows = nil
				default:
					return out, err
				}
				break
			}
			if data.Inbox == nil {
				return out, contract.Error(ports.ErrNodeProtocolError, nil)
			}
			for _, question := range data.Inbox.Items {
				if question.TaskID == member.Task.ID && record.Equal(question.RunID, member.RunID) {
					memberRows = append(memberRows, question)
				}
			}
			if !data.Inbox.HasMore {
				break
			}
			next := data.Inbox.NextCursor
			if next == nil || r.Page.Cursor != nil && *next <= *r.Page.Cursor {
				return out, contract.Error(ports.ErrNodeProtocolError, nil)
			}
			r.Page.Cursor = next
		}
		rows = append(rows, memberRows...)
	}
	slices.SortFunc(rows, func(a, b ports.Question) int {
		if n := b.OpenedAt.Compare(a.OpenedAt); n != 0 {
			return n
		}
		return strings.Compare(string(a.ID), string(b.ID))
	})
	if cursor > int64(len(rows)) {
		return out, contract.Error(ports.ErrStaleRequest, nil)
	}
	total := int64(len(rows))
	if len(out.Unavailable) == 0 {
		out.InboxTotal = &total
	}
	end := min(cursor+int64(limit), total)
	out.Items, out.HasMore = rows[cursor:end], end < total
	if out.HasMore {
		out.NextCursor = &end
	}
	return out, nil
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

func (s Service) List(ctx context.Context, c ports.Caller, q ports.ListRequest) (ports.TaskList, error) {
	var out ports.TaskList
	if _, err := s.authorize(ctx, c, ports.OpList, nil, q.Repo, q.Node); err != nil {
		return out, err
	}
	limit := 100
	if q.Limit != nil {
		limit = *q.Limit
	}
	if q.LocalRepoPath != nil || limit < 1 || limit > 100 {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if q.Cursor != nil {
		if err := contract.RequireID(string(*q.Cursor), "task"); err != nil {
			return out, err
		}
	}
	var rows []ports.TaskSummary
	match := func(t ports.TaskSummary, n *ports.NodeID) bool {
		return (q.Cursor == nil || t.Task.ID > *q.Cursor) && (q.Repo == nil || t.Task.Repository.Alias == *q.Repo) && (q.Node == nil || n != nil && *n == *q.Node)
	}
	appendMembers := func(p ports.ParentSnapshot) error {
		for _, ch := range append(slices.Clone(p.Children), p.Final) {
			row := childSummary(ch, p)
			node, err := site(p, ch.Task.ChildName, false)
			if err != nil {
				return err
			}
			if match(row, &node) {
				rows = append(rows, row)
			}
		}
		return nil
	}
	if q.ParentTaskID != nil {
		target := ports.TaskTarget{TaskID: *q.ParentTaskID}
		_, p, ch, err := s.target(ctx, c, ports.OpStatus, target, "")
		if err != nil {
			return out, err
		}
		if p == nil || ch != nil {
			return out, contract.Error(ports.ErrNotFound, nil)
		}
		if err := appendMembers(*p); err != nil {
			return out, err
		}
	} else {
		if s.Index == nil {
			return out, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		step := 100
		cursor := q.Cursor
		for len(rows) <= limit {
			tasks, err := s.Authority.ClusterTasks(ctx, ports.ListRequest{Repo: q.Repo, Node: q.Node, Cursor: cursor, Limit: &step})
			if err != nil {
				return out, err
			}
			for _, t := range tasks {
				id := t.Task.ID
				if cursor != nil && id <= *cursor {
					return out, contract.Error(ports.ErrStateCorrupt, nil)
				}
				cursor = &id
				target := ports.TaskTarget{TaskID: id}
				_, err = s.authorize(ctx, c, ports.OpList, &target, nil, nil)
				if err != nil {
					if missing(err) {
						continue
					}
					return out, err
				}
				row := ports.TaskSummary{Task: publicTask(t.Task), State: t.Status, Blocker: t.Fault}
				if t.Snapshot != nil {
					row.Updated = t.Snapshot.Task.Updated
				}
				if match(row, &t.Placement.Node.Node) {
					rows = append(rows, row)
				}
			}
			if len(tasks) < step {
				break
			}
		}
		// Member IDs are hashes of parent ID and child name. They can sort
		// before their owning parent, so apply the public cursor after expansion.
		cursor = nil
		for {
			ids, err := s.Index.ParentIDs(ctx, cursor, step)
			if err != nil {
				return out, err
			}
			for _, id := range ids {
				if cursor != nil && id <= *cursor {
					return out, contract.Error(ports.ErrStateCorrupt, nil)
				}
				cursor = &id
				target := ports.TaskTarget{TaskID: id}
				_, err = s.authorize(ctx, c, ports.OpList, &target, nil, nil)
				if err != nil {
					if missing(err) {
						continue
					}
					return out, err
				}
				p, err := s.Authority.Parent(ctx, id)
				if err != nil {
					return out, err
				}
				if row := parentSummary(p); match(row, p.Definition.FinalExecution) {
					rows = append(rows, row)
				}
				if err := appendMembers(p); err != nil {
					return out, err
				}
			}
			if len(ids) < step {
				break
			}
		}
	}
	slices.SortFunc(rows, func(a, b ports.TaskSummary) int { return strings.Compare(string(a.Task.ID), string(b.Task.ID)) })
	for i := 1; i < len(rows); i++ {
		if rows[i-1].Task.ID == rows[i].Task.ID {
			return out, contract.Error(ports.ErrTaskIDCollision, &rows[i].Task.ID)
		}
	}
	out.HasMore = len(rows) > limit
	out.Tasks = rows[:min(len(rows), limit)]
	if out.HasMore {
		out.NextCursor = &out.Tasks[len(out.Tasks)-1].Task.ID
	}
	return out, nil
}

// A continuation supersedes its original run as the source of current guidance.
func boundHostCheckGuidance(g *ports.HostCheckGuidance, run *ports.RunID) *ports.HostCheckGuidance {
	if g.BindsRun(run) {
		current := g.At(time.Now())
		return &current
	}
	return nil
}
