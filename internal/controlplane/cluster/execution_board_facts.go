package cluster

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type boardView struct {
	authority ports.ClusterBoardAuthorityView
	principal ports.PrincipalID
	grant     PrincipalGrant
	protected []string
}

func (v boardView) project(id ports.TaskID) (*ports.ProjectID, bool) {
	p, linked := v.authority.Projects[id]
	if !linked {
		return nil, true
	}
	return &p, p != ""
}

func (v boardView) canSeeParent(p ports.ParentSnapshot) bool {
	for node, repo := range p.Definition.NodeRepositories {
		if !v.grant.Repositories[node][repo.Alias] {
			return false
		}
	}
	return true
}

func (v boardView) title(spec ports.FrozenSpec, fallback string) string {
	title, _, _ := strings.Cut(strings.TrimSpace(spec.Contract.Objective), "\n")
	for _, secret := range v.protected {
		if secret != "" {
			title = strings.ReplaceAll(title, secret, "[redacted]")
		}
	}
	for len(title) > 320 {
		_, size := utf8.DecodeLastRuneInString(title)
		title = title[:len(title)-size]
	}
	if title == "" {
		return fallback
	}
	return title
}

func (v boardView) standalone(row ports.ClusterTask) ports.ExecutionBoardGroupSnapshot {
	f := ports.ExecutionPhaseFacts{
		ExecutionProductBinding: ports.ExecutionProductBinding{ExecutionBinding: ports.ExecutionBinding{TaskID: row.Task.ID}},
		ControlEpoch:            row.Task.ControlEpoch,
		TaskLifecycleTimes:      row.Lifecycle,
		Kind:                    ports.StandaloneTask, RawStatus: row.Status, Node: &row.Placement.Node.Node,
		Title: v.title(row.Spec, ""), LastObservedAt: row.ObservedAt, StopRequested: row.Desired == "stop",
		StopSettled: row.Status == "stopped" || row.Status == "cancelled", DependenciesReady: true,
		Responsible: ports.ResponsibleNode, Technical: execution.ExecutionTechnicalContract(row.Spec),
	}
	if row.Fault != nil {
		f.RawReason, f.Responsible = *row.Fault, ports.ResponsibleController
	}
	if row.Snapshot != nil {
		var cp standaloneActionCheckpoint
		valid := json.Unmarshal(row.Snapshot.Document, &cp) == nil
		if cp.Reason != nil && f.RawReason == "" && cp.Status == string(row.Status) {
			f.RawReason = *cp.Reason
		}
		f.RunID = cp.Execution.RunID
		if valid && row.Status == "blocked" && row.Desired != "stop" && row.Fault == nil &&
			cp.Status == "blocked" && cp.Execution.State == "idle" && string(cp.Execution.Verified) == "true" && string(cp.Execution.Stop) == "false" {
			f.NoticeEvidence = notice.ReadObservation(cp.NoticeEvidence, f.RunID, 0, f.RawReason)
		}
		if f.RunID != nil && *f.RunID == cp.Product.RunID && contract.ValidProduct(cp.Product.ID) {
			f.ProductID = cp.Product.ID
			input := cp.Product.InputSHA
			if input == nil {
				input = cp.ActionDetails.InputSHA
			}
			if input == nil {
				input = cp.Product.TaskInput.SHA
			}
			if input != nil {
				f.InputSHA = *input
			}
			if !f.StopRequested && cp.manualPending(row.Spec) && cp.Status == string(row.Status) {
				binding := f.ExecutionProductBinding
				f.ManualPending = &binding
			}
		}
	}
	f.AllowedActions = v.actions(true)
	questionsCurrent := row.Desired != "stop" && row.Status != "queued" && row.Status != "dispatch_unknown" &&
		row.Status != "reconciling" && row.Fault == nil && !boardTerminal(row.Status)
	count := v.observe(&f, row.Placement.Node, row.Placement.LocalTaskID, questionsCurrent, row.Spec.Reviewer, "")
	v.authorityPhase(&f, f.StopRequested)
	return ports.ExecutionBoardGroupSnapshot{Root: f, Summary: ports.ExecutionGroupSummary{TotalCount: 1, ExecutionCount: count, WorkerStarts: f.WorkerStarts}}
}

func boundIntervention(n *ports.InterventionNotice, b ports.ExecutionBinding, local ports.TaskID, state ports.TaskState, reason ports.ErrorCode) *ports.InterventionNotice {
	if n == nil || n.TaskID != local || !record.Equal(n.RunID, b.RunID) || !record.Equal(n.Generation, b.Generation) {
		return nil
	}
	switch n.Event {
	case ports.BoardNoticeStalled:
		now := time.Now()
		if state != "running" || n.ObservedAt == nil || n.ExpiresAt == nil || now.Before(*n.ObservedAt) || now.After(*n.ExpiresAt) ||
			n.ExpiresAt.Sub(*n.ObservedAt) > 2*time.Hour || !contract.ValidID(n.Occurrence, "alert") || n.Reason != ports.WatchdogStalled {
			return nil
		}
	case ports.BoardNoticeBlocked, ports.BoardNoticeFailed:
		if string(state) != string(n.Event) || n.Reason != reason {
			return nil
		}
	default:
		return nil
	}
	copy := *n
	copy.ExecutionBinding = b
	return &copy
}

func (v boardView) parent(p ports.ParentSnapshot) ports.ExecutionBoardGroupSnapshot {
	root := execution.ParentExecutionPhaseFacts(p)
	root.Title, root.AllowedActions = v.title(p.Definition.Spec, ""), v.actions(p.Task.Owner == v.principal)
	v.authorityPhase(&root, p.Stop)
	group := ports.ExecutionBoardGroupSnapshot{Root: root, Summary: ports.ExecutionGroupSummary{MaxParallel: p.Definition.MaxParallel}}

	frozen := make(map[string]ports.ChildDefinition, len(p.Definition.Children)+1)
	for _, def := range p.Definition.Children {
		frozen[def.Name] = def
	}
	final, _ := definition(p, "__final__")
	frozen[final.Name] = final

	byKey := make(map[string]*ports.ExecutionPhaseFacts, len(frozen))
	seen := make(map[ports.TaskID]bool, len(frozen))
	sites := record.Get[map[ports.NodeID]record.Object](record.Get[record.Object](
		record.Object{"definition": p.Definition.Document}, "definition"), "capabilities")
	var active int
	for _, ch := range append(slices.Clone(p.Children), p.Final) {
		def, defined := frozen[ch.Task.ChildName]
		if !defined || ch.Task.ID == "" || def.Execution == nil || byKey[def.Name] != nil || seen[ch.Task.ID] {
			continue
		}
		nodeID := *def.Execution
		repo, ok := p.Definition.NodeRepositories[nodeID]
		if !ok || !v.grant.Repositories[nodeID][repo.Alias] {
			continue
		}
		f := execution.MemberExecutionPhaseFacts(p, ch, boardRepairAuthorized(p, ch, def))
		f.Node, f.Title = &nodeID, v.title(def.Spec, def.Name)
		f.Technical = execution.ExecutionTechnicalContract(def.Spec)
		f.LastObservedAt = task.ParentActionObservation(ch).ObservedAt
		f.AllowedActions = v.actions(p.Task.Owner == v.principal)
		node := v.authority.Nodes[nodeID].Binding
		node.Node = nodeID
		if pinned := record.Get[ports.InstanceID](sites[nodeID], "instance_id"); pinned != "" {
			node.Instance = pinned
		}
		var manifest ports.SHA256
		if ch.Manifest != nil {
			manifest = ch.Manifest.Digest
		}
		questionsCurrent := !p.Stop && !slices.Contains([]ports.TaskState{"completed", "notifying", "stopped", "cancelled"}, p.Status) &&
			slices.Contains([]string{"waiting_input", "running", "blocked", "unknown"}, ch.State)
		group.Summary.ExecutionCount += v.observe(&f, node, ch.Task.ID, questionsCurrent, def.Spec.Reviewer, manifest)
		if f.ActiveWorker != nil {
			group.Summary.ObservedMembers++
			if *f.ActiveWorker {
				active++
			}
		}
		byKey[def.Name] = &f
		seen[ch.Task.ID] = true
	}
	clear(seen)
	visibleDeliverables := make(map[string][]string, len(byKey))
	for name := range byKey {
		visibleDeliverables[name] = frozen[name].Deliverables
	}
	for _, ch := range append(slices.Clone(p.Children), p.Final) {
		f := byKey[ch.Task.ChildName]
		if f == nil || f.TaskID != ch.Task.ID || seen[ch.Task.ID] {
			continue
		}
		seen[ch.Task.ID] = true
		def := frozen[ch.Task.ChildName]
		f.Deliverables = def.Deliverables
		f.PlannedHandoffs = contract.ChildPlannedHandoffs(def, visibleDeliverables)
		v.dependencies(f, def, ch.Manifest, byKey)
		v.authorityPhase(f, p.Stop)
		if f.Kind == ports.FinalTask || f.ChildKey == "__final__" {
			group.FinalAcceptance = f
			continue
		}
		group.Members = append(group.Members, *f)
	}
	if group.Summary.ObservedMembers > 0 {
		group.Summary.ActiveWorkers = &active
	}
	group.Summary.Passed, group.Summary.ChildCount = execution.ExecutionChildProgress(p.Definition, group.Members)
	observed := group.Members
	group.Summary.TotalCount = 1 + len(group.Members)
	if group.FinalAcceptance != nil {
		group.Summary.TotalCount++
		observed = append(slices.Clone(observed), *group.FinalAcceptance)
	}
	group.Summary.WorkerStarts = execution.ExecutionWorkerStarts(observed)
	return group
}

func (v boardView) actions(controlOwner bool) []string {
	out := []string{"inspect"}
	if v.grant.Scopes[ports.ScopeHuman] {
		out = append(out, "answer")
	}
	if controlOwner && v.grant.Scopes[ports.ScopeControl] {
		out = append(out, "resume", "stop", "input_add")
	}
	return out
}

func (v boardView) dependencies(f *ports.ExecutionPhaseFacts, def ports.ChildDefinition, manifest *ports.IntegrationManifest, visible map[string]*ports.ExecutionPhaseFacts) {
	for _, name := range def.DependsOn {
		upstream := visible[name]
		if upstream == nil {
			f.DependenciesPending = true
			continue
		}
		edge := ports.ExecutionDependency{UpstreamTaskID: upstream.TaskID, UpstreamKey: name}
		var passed *ports.ExecutionProductBinding
		if upstream.ParentCheckpoint != nil {
			passed = upstream.ParentCheckpoint.Passed
		}
		if passed != nil {
			edge.Product = passed
		}
		satisfied := passed != nil
		if satisfied && manifest != nil && manifest.Base != "" {
			satisfied = slices.ContainsFunc(manifest.Dependencies, func(d ports.DependencyProduct) bool {
				return d.ChildName == name && d.TaskID == passed.TaskID && d.ProductID == passed.ProductID &&
					passed.RunID != nil && d.RunID == *passed.RunID && passed.Generation != nil && d.Generation == *passed.Generation
			})
		}
		f.Dependencies = append(f.Dependencies, edge)
		if !satisfied {
			f.WaitingFor = append(f.WaitingFor, edge)
			f.DependenciesPending = true
		}
	}
	f.DependenciesReady = !f.DependenciesPending
	if f.RawStatus == "invalidating" || f.RawStatus == "invalidated" || f.RawStatus == "resetting" {
		f.Reconciliation = &ports.ExecutionReconciliation{Reason: f.RawReason, Affected: f.WaitingFor}
		if f.ProductID != "" {
			product := f.ExecutionProductBinding
			f.Reconciliation.Product = &product
		}
	}
}

func (v boardView) authorityPhase(f *ports.ExecutionPhaseFacts, authorityStop bool) {
	if f.PhaseSince != nil {
		return
	}
	phase := execution.ProjectExecutionPhase("", *f).DisplayPhase
	switch phase {
	case ports.PhaseUnknown, ports.PhaseWaitingDependency, ports.PhaseAwaitingParentReceipt, ports.PhaseNeedsInput:
		return
	case ports.PhaseRunning, ports.PhaseVerifying:
		if f.Kind != ports.ParentTask && f.RawStatus != "integrating" {
			return
		}
	}
	p, found := v.authority.Phases[f.TaskID]
	if found && p.Stop == authorityStop && p.State == f.RawStatus &&
		record.Equal(p.Generation, f.Generation) && record.Equal(p.RunID, f.RunID) {
		f.PhaseSince = &p.Since
	}
}

func boardRepairAuthorized(p ports.ParentSnapshot, ch ports.ChildSnapshot, def ports.ChildDefinition) bool {
	rc := record.CurrentConflictRepair(p.Task.ID, ch, record.Get[record.Object](record.Object{"child": ch.Document}, "child"))
	return record.RepairAllowed(p.Task.ID) && rc.Authorization != "" &&
		rc.Authorization == task.ConflictRepairAuthorization(p.Definition.Spec.Contract, def.Spec.Contract)
}

func boardTerminal(state ports.TaskState) bool {
	return slices.Contains([]ports.TaskState{"passed", "completed", "stopped", "cancelled"}, state)
}

func (v boardView) observe(f *ports.ExecutionPhaseFacts, node ports.NodeBinding, local ports.TaskID, questionsCurrent bool,
	reviewer *ports.ReviewerConfig, manifest ports.SHA256) int {
	sample, present := v.authority.Observations[f.TaskID]
	intended := v.authority.Nodes[node.Node]
	bound := present && sample.Node.Node == node.Node && sample.TaskID == local &&
		record.Equal(sample.RunID, f.RunID) && record.Equal(sample.Generation, f.Generation)
	if bound {
		f.LastObservedAt = &sample.ObservedAt
		if sample.Node == node && f.Technical != nil {
			boardTechnicalProof(f, reviewer, manifest, sample.Product)
		}
	}
	// Nodes stop exporting settled tasks after five minutes. Old rows can lack
	// lifecycle times, in which case the last observation is the best anchor.
	exportAnchor := f.TaskLifecycleTimes.UpdatedAt
	if exportAnchor == nil {
		exportAnchor = f.LastObservedAt
	}
	quietTerminal := !questionsCurrent && boardTerminal(f.RawStatus) &&
		(exportAnchor == nil || v.authority.Now.Sub(*exportAnchor) > 5*time.Minute+task.ActionObservationTTL)
	gap := func(code string) {
		source := node
		if bound {
			source = sample.Node
		}
		f.MissingSources = append(f.MissingSources, ports.ActionItemGap{
			Source: string(source.Node), SourceInstance: source.Instance, TaskID: f.TaskID, ObservedAt: f.LastObservedAt, Code: code,
		})
	}
	switch {
	case node.Instance == "" || intended.Binding != node || bound && sample.Node != node:
		gap("source_binding_unavailable")
	case !intended.Current || !intended.Ready:
		gap("source_unavailable")
	case f.RunID == nil:
		return 0
	case !bound:
		if !quietTerminal {
			gap("checkpoint_unavailable")
		}
	case !boardFresh(v.authority.Now, sample.ObservedAt, task.ActionObservationTTL):
		if !quietTerminal {
			gap("checkpoint_stale")
		}
	default:
		// Event times are validated on ingest in the node's clock. The
		// admitted source clock can lead the receipt clock by one TTL.
		eventCutoff := sample.ObservedAt.Add(task.ActionObservationTTL)
		if stall := sample.Stall; stall != nil && sample.RunActive && sample.Activity == "quiet" && f.RawStatus == "running" &&
			contract.ValidID(stall.AlertID, "alert") && !v.authority.Now.Before(stall.ObservedAt) && !v.authority.Now.After(stall.ExpiresAt) {
			f.Intervention = &ports.InterventionNotice{ExecutionBinding: f.ExecutionBinding,
				Event: ports.BoardNoticeStalled, Occurrence: stall.AlertID, Reason: ports.WatchdogStalled,
				ObservedAt: &stall.ObservedAt, ExpiresAt: &stall.ExpiresAt,
				Deliveries: []ports.InterventionDelivery{{Destination: "workbench", State: ports.NoticeUnsupported, Reason: "NO_ORIGIN_DESTINATION"}}}
		}
		if sample.HostCheck.BindsRun(f.RunID) {
			current := sample.HostCheck.At(v.authority.Now)
			f.HostCheck = &current
		}
		if sample.DiffUnavailableAt != nil && boardFresh(v.authority.Now, *sample.DiffUnavailableAt, ports.WorkerActivityTTL) {
			f.MissingSources = append(f.MissingSources, ports.ActionItemGap{
				Source: string(node.Node), SourceInstance: node.Instance, TaskID: f.TaskID,
				ObservedAt: sample.DiffUnavailableAt, Code: "diff_unavailable",
			})
		}
		activity := sample.Activity
		settledExit := activity == execution.BoardSettledExitActivity && sample.ActiveWorker != nil && !*sample.ActiveWorker && !sample.RunActive
		if activity == execution.BoardSettledExitActivity {
			activity = "exited"
		}
		at := sample.ActiveWorkerAt
		workerCurrent := at != nil && !at.IsZero() &&
			(boardFresh(v.authority.Now, *at, ports.WorkerActivityTTL) || settledExit && !at.After(sample.ObservedAt))
		if workerCurrent {
			f.ActiveWorker, f.ActiveWorkerAt, f.Activity = sample.ActiveWorker, at, activity
		}
		// A persisted handoff needs the bound stage even without worker telemetry.
		if workerCurrent || f.RawStatus == "blocked" && f.RawReason == ports.ErrHostFinalizationPending && sample.Stage == "host_finalization" {
			f.Run = &ports.ExecutionRunObservation{ExecutionBinding: f.ExecutionBinding, Current: true,
				Active: workerCurrent && sample.RunActive, Stage: sample.Stage, ChecksOnly: sample.ChecksOnly}
		}
		if questionsCurrent {
			seen := make(map[ports.RequestID]bool, len(sample.Questions))
			var opened *time.Time
			for _, q := range sample.Questions {
				if seen[q.ID] {
					continue
				}
				seen[q.ID] = true
				occurrence := task.PublicActionOccurrence(q.Occurrence, local, f.TaskID)
				if occurrence != nil && q.OpenedAt != nil && !q.OpenedAt.After(eventCutoff) && (opened == nil || q.OpenedAt.Before(*opened)) {
					opened = q.OpenedAt
				}
				var kind string
				if q.ReviewBudget {
					kind = ports.ReviewBudgetQuestion
				}
				var topic string
				if len(q.Topic) > 0 && (len(q.Topic) > 64 || json.Unmarshal(q.Topic, &topic) != nil) {
					topic = ""
				}
				f.Questions = append(f.Questions, ports.ExecutionQuestion{Topic: topic,
					Item: ports.ActionItem{QuestionKind: kind, Type: ports.ActionQuestion, ID: string(q.ID), TaskID: f.TaskID,
						RunID: f.RunID, Generation: f.Generation, Source: string(node.Node), SourceInstance: node.Instance,
						ObservedAt: f.LastObservedAt, Freshness: "current", Occurrence: occurrence},
					CanAnswer: v.grant.Scopes[ports.ScopeHuman],
				})
			}
			if opened != nil && execution.ProjectExecutionPhase("", *f).DisplayPhase == ports.PhaseNeedsInput {
				f.PhaseSince = opened
			}
			if sample.QuestionsPartial {
				gap("question_refs_incomplete")
			} else if len(f.Questions) == 0 && f.RawStatus == "waiting_input" {
				gap("question_refs_unavailable")
			}
		}
		if f.Run != nil && f.Run.Active && sample.StageSince != nil && !sample.StageSince.After(eventCutoff) && f.RawStatus != "integrating" {
			phase := execution.ProjectExecutionPhase("", *f).DisplayPhase
			if phase == ports.PhaseRunning && f.ConflictRepair == nil || phase == ports.PhaseVerifying {
				f.PhaseSince = sample.StageSince
			}
		}
	}
	if present && sample.Node == node && sample.TaskID == local &&
		(f.Generation == nil || sample.Generation != nil && *sample.Generation <= *f.Generation) {
		if bound {
			f.WorkerStarts = sample.WorkerStarts
		}
		return sample.ExecutionCount
	}
	if f.Generation != nil && *f.Generation == 0 && f.RunID == nil {
		f.WorkerStarts = new(int)
	}
	return 0
}

func boardTechnicalProof(f *ports.ExecutionPhaseFacts, reviewer *ports.ReviewerConfig, manifest ports.SHA256, proof *ports.BoardVerifiedProduct) {
	if proof == nil || !contract.ValidProduct(proof.ID) {
		return
	}
	if f.Generation == nil {
		if f.ProductID != proof.ID || f.InputSHA != proof.InputSHA {
			return
		}
	} else {
		if manifest == "" || proof.ManifestSHA != manifest || f.ProductID != "" && f.ProductID != proof.ID {
			return
		}
		f.ProductID, f.InputSHA = proof.ID, manifest
	}
	if proof.ChecksPassedAt != nil {
		f.ChecksPassedAt = proof.ChecksPassedAt
		f.Technical.Checks = &ports.ExecutionCheckEvidence{Binding: f.ExecutionProductBinding, PassedCriteria: f.Technical.CommandCriteria}
	}
	if reviewer != nil && reviewer.Digest != "" && proof.ReviewerSHA == reviewer.Digest {
		binding := f.ExecutionProductBinding
		f.Technical.ReviewPassed = &binding
	}
}

func boardFresh(now, at time.Time, ttl time.Duration) bool {
	age := now.Sub(at)
	return age >= -time.Second && age <= ttl
}
