package host

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (q *LocalQueries) Diff(ctx context.Context, c ports.Caller, req ports.DiffRequest) (ports.DiffView, error) {
	binding, _, child, err := q.readTarget(ctx, c, ports.OpDiff, req.Target, "")
	if err != nil {
		return ports.DiffView{}, err
	}
	if req.Attempt != nil {
		row, run, err := q.Store.WatchdogTarget(ctx, binding.ID)
		if err != nil {
			return ports.DiffView{}, err
		}
		return q.attemptDiff(ctx, binding, row, attemptProductRun(run, child), *req.Attempt, req.Stat)
	}
	if q.Git == nil {
		return ports.DiffView{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	row, err := q.Store.Task(ctx, binding.ID)
	if err != nil {
		return ports.DiffView{}, err
	}
	if row.Worktree == nil {
		return ports.DiffView{}, contract.Error(ports.ErrNotFound, &binding.ID)
	}
	return q.readDiff(ctx, binding, row, !req.Stat)
}

func (q *LocalQueries) readDiff(ctx context.Context, binding ports.TaskBinding, row ports.TaskRecord, patch bool) (ports.DiffView, error) {
	wt := record.BoundWorktree(binding, *row.Worktree)
	if binding.ParentID != nil && row.WorktreeState == "removed" && row.Product != nil && row.Product.RetainedCommit != nil {
		return q.Git.DiffRetained(ctx, wt, *row.Product.RetainedCommit, patch)
	}
	return q.Git.Diff(ctx, wt, patch)
}

func (q *LocalQueries) requirementProduct(ctx context.Context, row ports.TaskRecord, run *ports.RunRecord) *ports.RequirementProduct {
	member := row.Summary.Task
	p := row.Product
	checkFailed := row.Summary.State == "blocked" && row.Summary.Blocker != nil && *row.Summary.Blocker == "CHECKS_FAILED"
	reviewRejected := member.Kind == ports.FinalTask && row.Summary.State == "blocked" &&
		row.Summary.Blocker != nil && *row.Summary.Blocker == "REVIEW_CHANGES_REQUESTED"
	failedRecheck := checkFailed && run != nil && run.Kind == ports.RunRecheck
	if q.Git == nil || row.Worktree == nil || row.Stop ||
		(member.Kind != ports.ChildTask && member.Kind != ports.FinalTask) || member.ParentID == nil ||
		run == nil || run.State != ports.RunSettled || run.Stop || run.Outcome == nil ||
		(!checkFailed && !reviewRejected && (row.Summary.State != "completed" || *run.Outcome != "completed")) ||
		(reviewRejected && *run.Outcome != "blocked") ||
		p == nil || p.Base != row.Spec.Base || (p.Run.RunID != run.Binding.RunID && !failedRecheck) {
		return nil
	}
	call, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	wt, err := q.Git.Verify(call, record.BoundWorktree(member, *row.Worktree))
	if err != nil || wt.Head == nil {
		return nil
	}
	if err := verification.RequireCheckFiles(call, q.Git, wt, row.Spec); err != nil {
		return nil
	}
	current, err := q.Git.Snapshot(call, wt)
	if err != nil || current.ID != p.ID {
		return nil
	}
	witness := &ports.RequirementProduct{ID: p.ID, Base: p.Base, Head: *wt.Head, SpecSHA: row.Spec.Digest, FailedRecheck: failedRecheck}
	if p.InputRevision != nil {
		witness.InputRevision = *p.InputRevision
		witness.InputSHA256 = p.InputSHA256
	}
	if member.Kind == ports.FinalTask && (checkFailed || reviewRejected) {
		witness.HeadTree, _ = q.Git.MatchingHeadTree(call, wt)
	}
	return witness
}

func (q *LocalQueries) Trace(ctx context.Context, c ports.Caller, req ports.TraceRequest) (ports.TraceView, error) {
	binding, _, child, err := q.readTarget(ctx, c, ports.OpTrace, req.Target, "")
	if err != nil {
		return ports.TraceView{}, err
	}
	if req.Timeline != nil {
		return q.timelineTrace(ctx, c, binding, binding.ID, req)
	}
	row, run, err := q.Store.WatchdogTarget(ctx, binding.ID)
	if err != nil {
		return ports.TraceView{}, err
	}
	view, err := q.trace(ctx, req, row, run)
	if child != nil {
		view.Member = &binding
	}
	return view, err
}

func (q *LocalQueries) trace(ctx context.Context, req ports.TraceRequest, row ports.TaskRecord, run *ports.RunRecord) (ports.TraceView, error) {
	view, err := task.ReadTrace(ctx, q.Store, row.Summary.Task.ID, req.Cursor, req.Limit)
	if err != nil {
		return view, err
	}
	for i := range view.Events {
		event := &view.Events[i]
		switch event.Kind {
		case "worker_finished":
			event.Detail = record.StripWorkerBlockerDetail(event.Detail)
		case "task_input_snapshot", "task_input_offer", "native_input_ack", "native_input_offered", "native_input_rejected", "native_input_reconciled",
			"worker_input_provided", "task_input_covered":
			if req.InputReceipts {
				event.Detail = presentation.InputReceiptDetail(*event)
			} else {
				event.Detail = nil
			}
		case ports.CheckExecutionStartedEvent, ports.RunEnvironmentSnapshotEvent, "worker_dispatch_open", "worker_handoff", "dependency_manifest", "native_input_grant", "runtime_incident",
			ports.WorktreeArchiveIntentEvent, ports.WorktreeArchivedEvent, ports.WorktreeRestoreIntentEvent, ports.WorktreeRestoredEvent,
			ports.WorktreeRemovalIntentEvent, ports.WorktreeRemovalPreparedEvent:
			// These internal records can contain private paths, inputs or
			// provider metadata. Publish only the event reference in trace.
			event.Detail = nil
		}
	}
	if run != nil {
		view.RunID = &run.Binding.RunID
		if req.InputReceipts {
			return view, nil
		}
		progress, handoff, err := runtime.ReadExecutionEvidence(ctx, q.Store, q.Store, row, *run)
		if err != nil {
			return ports.TraceView{}, err
		}
		view.Execution = &ports.ExecutionView{Policy: ports.ObserverOnly, Inputs: progress, Handoff: handoff}
	}
	return view, nil
}

func (q *LocalQueries) Reviews(ctx context.Context, c ports.Caller, req ports.ReviewsRequest) (ports.ReviewPage, error) {
	binding, _, _, err := q.readTarget(ctx, c, ports.OpReviews, req.Target, "")
	if err != nil {
		return ports.ReviewPage{}, err
	}
	return q.Store.ReadReviews(ctx, binding.ID, req)
}

func (q *LocalQueries) Evidence(ctx context.Context, c ports.Caller, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	var section ports.EvidenceSection
	if req.Section != nil {
		section = *req.Section
	}
	binding, workflow, child, err := q.readTarget(ctx, c, ports.OpEvidence, req.Target, string(section))
	if err != nil {
		return ports.EvidenceView{}, err
	}
	if section == ports.EvidenceMergePreview {
		return q.mergeEvidence(ctx, c, req, binding, workflow, child)
	}
	if section == ports.EvidenceStallDiagnosis {
		return q.stallEvidence(ctx, c, req, binding, workflow, child)
	}
	if req.Timeline != nil {
		return q.timelineEvidence(ctx, c, binding, binding.ID, req)
	}
	if section == ports.EvidenceDelivery && (binding.Kind != ports.StandaloneTask || req.Target.ChildTaskID != nil) {
		return ports.EvidenceView{}, contract.Error(ports.ErrNotFound, nil)
	}
	if req.RunEnvironment != nil && workflow != nil && child == nil {
		return ports.EvidenceView{}, contract.Error(ports.ErrParentTaskControl, &binding.ID)
	}
	if workflow != nil && child == nil {
		if section == ports.EvidenceSpec && req.ParentSpecOnly {
			return presentation.New().SpecEvidence(binding, workflow.Definition.Spec, workflow.Definition.Digest)
		}
		if section == ports.EvidenceChecks || section == ports.EvidenceUsage || section == ports.EvidenceIncidents || section == ports.EvidenceRunUsage || section == ports.EvidenceTimeline || section == ports.EvidenceContext || section == ports.EvidenceRunEval || section == ports.EvidenceAttribution {
			return ports.EvidenceView{}, contract.Error(ports.ErrParentTaskControl, &binding.ID)
		}
		if section == "" || section == ports.EvidenceManifest {
			doc, err := contract.Encode(presentation.New().ParentSnapshot(workflow))
			return ports.EvidenceView{Target: binding, Section: ports.EvidenceManifest, Document: doc}, err
		}
		if section == ports.EvidenceRuntime {
			members := make([]presentation.MemberRuntimeEvidence, 0, len(workflow.Children)+1)
			for _, member := range append(slices.Clone(workflow.Children), workflow.Final) {
				evidence := presentation.MemberRuntimeEvidence{Task: member.Task.ID, Final: member.Task.Kind == ports.FinalTask}
				if member.RunID != nil {
					raw, err := q.Store.RuntimeEvidence(ctx, member.Task.ID, section, 0, 20)
					if err != nil {
						return ports.EvidenceView{}, err
					}
					evidence.Document = raw
				}
				members = append(members, evidence)
			}
			doc, err := contract.Encode(presentation.ParentRuntimeEvidence(binding.ID, members))
			return ports.EvidenceView{Target: binding, Section: section, Document: doc}, err
		}
	}
	if section == ports.EvidenceVersionDiff {
		if child == nil {
			return ports.EvidenceView{}, contract.Error(ports.ErrTaskControlUnsupported, &binding.ID)
		}
		return q.acceptanceDelta(ctx, binding, *child)
	}
	if child != nil && (section == "" || section == ports.EvidenceManifest || section == ports.EvidenceHistory || section == ports.EvidenceSpec) {
		switch section {
		case "", ports.EvidenceManifest, ports.EvidenceSpec:
			member := *child
			if section != ports.EvidenceSpec {
				member = parent.VisibleMemberManifest(ctx, q.Auth, c, *workflow, member)
			}
			member.Task = binding
			member.Task.Repository = q.publicRepository(ctx, c, binding.Repository)
			return presentation.New().MemberEvidence(workflow, member, section)
		case ports.EvidenceHistory:
			return presentation.MemberHistory(binding, *child, req)
		}
	}
	row, run, err := q.Store.WatchdogTarget(ctx, binding.ID)
	if err != nil {
		return ports.EvidenceView{}, err
	}
	if req.RunEnvironment != nil {
		expected := runID(run)
		if child != nil {
			expected = child.RunID
		}
		return q.runEnvironment(ctx, req, binding, row, run, expected)
	}
	if section == ports.EvidenceChecks && req.CheckID == "" && child != nil &&
		(!record.Equal(runID(run), child.RunID) || !record.Equal(row.Summary.Task.Generation, &child.Generation) ||
			!record.Equal(row.Summary.Task.ParentID, child.Task.ParentID)) {
		return ports.EvidenceView{}, contract.Error(ports.ErrBindingChanged, &binding.ID)
	}
	if section == ports.EvidenceDiff && req.Attempt != nil {
		return q.attemptDiffEvidence(ctx, binding, row, attemptProductRun(run, child), req)
	}
	// Read evidence with the stored run binding and present the authorized target.
	view, err := q.evidence(ctx, c, req, row, run)
	view.Target = binding
	if child != nil && (!record.Equal(runID(run), child.RunID) ||
		!record.Equal(row.Summary.Task.Generation, &child.Generation) || !record.Equal(row.Summary.Task.ParentID, child.Task.ParentID)) {
		view.Environment = nil
	}
	return view, err
}

func (q *LocalQueries) evidence(ctx context.Context, c ports.Caller, req ports.EvidenceRequest, row ports.TaskRecord, run *ports.RunRecord) (ports.EvidenceView, error) {
	section := ports.EvidenceSpec
	if req.Section != nil {
		section = *req.Section
	}
	view := ports.EvidenceView{Target: row.Summary.Task, Section: section}
	switch section {
	case ports.EvidenceDelivery:
		if row.Summary.Task.Kind != ports.StandaloneTask || req.Target.ChildTaskID != nil {
			return ports.EvidenceView{}, contract.Error(ports.ErrNotFound, nil)
		}
		facts, err := q.Store.StandaloneDeliveryFacts(ctx, row.Summary.Task, req.Run)
		if err != nil {
			return view, err
		}
		if facts.Run != nil {
			for _, c := range row.Spec.Contract.Acceptance {
				if c.Kind == ports.CommandCriterion {
					facts.Run.Criteria = append(facts.Run.Criteria, ports.DeliveryCriterion{ID: c.ID, Description: c.Description})
				}
			}
		}
		if q.App != nil && !q.App.NodeStore && q.App.RemoteDeliveryJournal != nil &&
			!contract.IsWorkspace(q.App.WorkspaceDir, row.Summary.Task.Repository) {
			if receipts, rErr := q.App.RemoteDeliveryJournal.RemoteDeliveryReceipts(ctx, row.Summary.Task.ID); rErr == nil && len(receipts) > 0 {
				facts.DeliveryReminders = presentation.BuildDeliveryReminders(receipts, string(row.Summary.State), presentation.ManualAcceptanceState(row, run))
			}
		}
		view.Document, err = json.Marshal(facts)
		return view, err
	case ports.EvidenceChecks:
		var err error
		view.Document, err = q.checkEvidence(ctx, req, row, run)
		return view, err
	case ports.EvidenceContext:
		manifest, err := runtime.ReadContextManifest(ctx, q.Store, q.Store, row, run)
		if err != nil {
			return view, err
		}
		view.Document, err = json.Marshal(manifest)
		return view, err
	case ports.EvidenceRunEval:
		taskID := row.Summary.Task.ID
		questions, err := q.Store.Questions(ctx, &taskID, nil)
		if err != nil {
			return view, err
		}
		checks, err := q.Store.CheckHistory(ctx, taskID)
		if err != nil {
			return view, err
		}
		report, err := runtime.ReadRunEval(ctx, q.Store, q.Store, row, run, questions, checks)
		if err != nil {
			return view, err
		}
		view.Document, err = json.Marshal(report)
		return view, err
	case ports.EvidenceAttribution:
		taskID := row.Summary.Task.ID
		inputs, err := q.Store.StoredInputs(ctx, taskID)
		if err != nil {
			return view, err
		}
		agent := row.Spec.Contract.Agent
		if agent.Model == nil {
			agent.Model = row.Spec.Contract.LegacyModel
		}
		if row.Summary.Task.Kind == ports.FinalTask {
			agent = ports.AgentSelection{}
		}
		usagePage, err := q.Store.RunUsage(ctx, taskID, agent, req.Run, 0, 50)
		if err != nil {
			return view, err
		}
		var deliveries []ports.RemoteDeliveryReceipt
		if row.Summary.Task.Kind == ports.StandaloneTask && q.App != nil && !q.App.NodeStore && q.App.RemoteDeliveryJournal != nil &&
			!contract.IsWorkspace(q.App.WorkspaceDir, row.Summary.Task.Repository) {
			deliveries, _ = q.App.RemoteDeliveryJournal.RemoteDeliveryReceipts(ctx, taskID)
		}
		viewer := presentation.AttributionViewer{
			Caller: c,
		}
		if viewer.Caller.Origin == "" {
			viewer.Caller.Origin = ports.OriginCLI
		}
		if viewer.Caller.Authority == "" {
			viewer.Caller.Authority = ports.LocalAuthority
		}
		if p, ok := auth.PrincipalFromContext(ctx); ok {
			if viewer.Caller.Principal == "" {
				viewer.Caller.Principal = p.Name
			}
			if viewer.Caller.Authority == "" {
				viewer.Caller.Authority = p.Authority
			}
			viewer.IsTaskOwner = p.Name == row.Summary.Task.Owner
			viewer.HasControl = p.Scopes[ports.ScopeControl]
			viewer.HasHuman = p.Scopes[ports.ScopeHuman]
			viewer.HasMaintain = p.Scopes[ports.ScopeMaintain]
			viewer.ReadOnly = !viewer.HasControl && !viewer.HasHuman && !viewer.HasMaintain
		}
		attr := presentation.BuildTaskAttribution(presentation.AttributionInput{
			Row:              row,
			Run:              run,
			Inputs:           inputs,
			Usage:            usagePage.Runs,
			RemoteDeliveries: deliveries,
			Viewer:           viewer,
		})
		view.Document, err = json.Marshal(attr)
		return view, err
	case ports.EvidenceRunUsage, ports.EvidenceTimeline:
		cursor, limit := int64(0), 20
		if req.Cursor != nil {
			cursor = *req.Cursor
		}
		if req.Limit != nil {
			limit = *req.Limit
		}
		var data any
		var err error
		if section == ports.EvidenceRunUsage {
			agent := row.Spec.Contract.Agent
			if agent.Model == nil {
				agent.Model = row.Spec.Contract.LegacyModel
			}
			if row.Summary.Task.Kind == ports.FinalTask {
				agent = ports.AgentSelection{}
			}
			data, err = q.Store.RunUsage(ctx, row.Summary.Task.ID, agent, req.Run, cursor, limit)
		} else {
			data, err = q.Store.ExecutionTimeline(ctx, row.Summary.Task.ID, cursor, limit)
		}
		if err != nil {
			return view, err
		}
		view.Document, err = json.Marshal(data)
		return view, err
	case ports.EvidenceSpec:
		return presentation.New().SpecEvidence(row.Summary.Task, row.Spec, row.Spec.Digest)
	case ports.EvidenceAttempts:
		var cursor int64
		limit := 20
		if req.Cursor != nil {
			cursor = *req.Cursor
		}
		if req.Limit != nil {
			limit = *req.Limit
		}
		list, err := q.Store.AttemptList(ctx, row.Summary.Task.ID, cursor, limit)
		if err != nil {
			return view, err
		}
		view.Document, err = json.Marshal(list)
		return view, err
	case ports.EvidenceDiff:
		if req.Attempt != nil {
			return q.attemptDiffEvidence(ctx, row.Summary.Task, row, run, req)
		}
		if row.Worktree == nil {
			return view, contract.Error(ports.ErrNotFound, &row.Summary.Task.ID)
		}
		diff, err := q.Git.Diff(ctx, *row.Worktree, !req.Stat)
		if err != nil {
			return view, err
		}
		view.Document, err = contract.Encode(presentation.New().Diff(diff, row.Summary.Task.ID))
		return view, err
	case ports.EvidenceReviews:
		reviews, err := q.Store.ReadReviews(ctx, row.Summary.Task.ID, ports.ReviewsRequest{
			Page: ports.InputPage{Cursor: req.Cursor, Limit: req.Limit}, GroupID: req.GroupID,
			ReviewID: req.ReviewID, MemberID: req.MemberID, Section: req.ReviewSection,
		})
		if err != nil {
			return view, err
		}
		view.Document, err = contract.Encode(presentation.New().Reviews(reviews))
		return view, err
	case ports.EvidenceRuntime, ports.EvidenceUsage, ports.EvidenceIncidents:
		cursor, limit := int64(0), 20
		if req.Cursor != nil {
			cursor = *req.Cursor
		}
		if req.Limit != nil {
			limit = *req.Limit
		}
		var err error
		view.Document, err = q.Store.RuntimeEvidence(ctx, row.Summary.Task.ID, section, cursor, limit)
		return view, err
	case ports.EvidenceExecution:
		if run == nil {
			return view, nil
		}
		inputs, handoff, environment, err := runtime.ReadExecutionView(ctx, q.Store, q.Store, row, *run)
		if err != nil {
			return view, err
		}
		view.Environment = environment
		view.Document, _ = contract.Encode(presentation.ExecutionEvidence(run.Binding.RunID, inputs, handoff))
	default:
		if section == ports.EvidenceTrace {
			var cursor *ports.EventID
			if req.Cursor != nil {
				id := ports.EventID(*req.Cursor)
				cursor = &id
			}
			trace, err := q.trace(ctx, ports.TraceRequest{Cursor: cursor, Limit: req.Limit}, row, run)
			if err != nil {
				return view, err
			}
			view.Document, err = contract.Encode(presentation.New().Trace(trace))
			return view, err
		}
		return view, contract.Error(ports.ErrUnsupportedCapability, &row.Summary.Task.ID)
	}
	return view, nil
}

func (q *LocalQueries) Artifact(ctx context.Context, c ports.Caller, id ports.TaskID) (ports.ArtifactManifest, error) {
	if err := q.authorize(ctx, c, ports.OpArtifact, &ports.TaskTarget{TaskID: id}, nil); err != nil {
		return ports.ArtifactManifest{}, err
	}
	row, err := q.Store.Task(ctx, id)
	if err != nil {
		return ports.ArtifactManifest{}, err
	}
	if !contract.IsWorkspace(q.App.WorkspaceDir, row.Summary.Task.Repository) || q.App.NodeStore {
		return ports.ArtifactManifest{}, contract.Error(ports.ErrUnsupportedCapability, &id)
	}
	return (&RuntimeHost{App: q.App, Queries: q}).exportArtifact(ctx, row.Summary.Task, id)
}

func (q *LocalQueries) ArtifactRead(ctx context.Context, c ports.Caller, req ports.ArtifactReadRequest) (ports.ArtifactChunk, error) {
	if err := q.authorize(ctx, c, ports.OpArtifactRead, &ports.TaskTarget{TaskID: req.TaskID}, nil); err != nil {
		return ports.ArtifactChunk{}, err
	}
	row, err := q.Store.Task(ctx, req.TaskID)
	if err != nil {
		return ports.ArtifactChunk{}, err
	}
	if !contract.IsWorkspace(q.App.WorkspaceDir, row.Summary.Task.Repository) || q.App.NodeStore {
		return ports.ArtifactChunk{}, contract.Error(ports.ErrUnsupportedCapability, &req.TaskID)
	}
	return q.Git.ReadArtifact(ctx, req)
}

func (q *LocalQueries) acceptanceDelta(ctx context.Context, binding ports.TaskBinding, final ports.ChildSnapshot) (ports.EvidenceView, error) {
	view := ports.EvidenceView{Target: binding, Section: ports.EvidenceVersionDiff}
	before, after, ok := presentation.AcceptanceDiffTrees(final)
	if !ok || q.Git == nil {
		return view, contract.Error(ports.ErrUnsupportedCapability, &binding.ID)
	}
	diff, err := q.Git.CompareTrees(ctx, binding.Repository, before, after)
	if err != nil {
		return view, contract.Error(ports.ErrInvalidEvidence, &binding.ID)
	}
	view.Document, err = contract.Encode(map[string]any{
		"before_tree": before, "after_tree": after, "run_id": final.RunID, "generation": final.Generation,
		"changes": presentation.New().Diff(diff, binding.ID),
	})
	return view, err
}

func (h *RuntimeHost) ReadAcceptanceDelta(ctx context.Context, final ports.ChildSnapshot) (ports.EvidenceView, error) {
	return h.Queries.acceptanceDelta(ctx, final.Task, final)
}

func (q *LocalQueries) DecisionReceipt(ctx context.Context, c ports.Caller, req ports.DecisionRequest) (ports.DecisionReceipt, error) {
	b, _, ch, err := q.readTarget(ctx, c, ports.OpDecisionReceipt, req.Target, "")
	if err != nil {
		return ports.DecisionReceipt{}, err
	}
	if ch != nil {
		if saved, ok := parent.ReadMemberDecision(*ch, req.OccurrenceID); ok {
			return saved, nil
		}
	} else {
		row, err := q.Store.Task(ctx, b.ID)
		if err != nil {
			return ports.DecisionReceipt{}, err
		}
		if q.App.NodeStore || row.Summary.Task.Node != nil || row.Origin.Kind == "cluster" || row.Origin.Kind == "cluster_host_git" {
			return ports.DecisionReceipt{}, contract.Error(ports.ErrClusterTaskConfigRequired, &b.ID)
		}
	}
	return q.Store.ReadDecision(ctx, b.ID, req.OccurrenceID)
}

func (q *LocalQueries) runEnvironment(ctx context.Context, req ports.EvidenceRequest, binding ports.TaskBinding,
	row ports.TaskRecord, active *ports.RunRecord, expected *ports.RunID) (ports.EvidenceView, error) {
	view := ports.EvidenceView{Target: binding, Section: ports.EvidenceExecution}
	selector := req.RunEnvironment
	if req.Section == nil || *req.Section != ports.EvidenceExecution || req.Timeline != nil ||
		req.Cursor != nil || req.Limit != nil || !contract.ValidID(string(selector.RunID), "run") ||
		selector.SourceInstance != nil && !contract.ValidSHA(ports.SHA256(*selector.SourceInstance)) {
		return view, contract.Error(ports.ErrUsage, nil)
	}
	sameSource := func() bool {
		return selector.SourceInstance == nil || q.Store.MatchesTimelineSource(binding.Node, *selector.SourceInstance)
	}
	if !sameSource() {
		return view, contract.Error(ports.ErrBindingChanged, nil)
	}
	run := active
	if run == nil || run.Binding.RunID != selector.RunID {
		selected, err := q.Store.RunForTask(ctx, binding.ID, selector.RunID)
		if err != nil {
			return view, err
		}
		run = &selected
	}
	if run.Binding.Task.ID != binding.ID || !repoMatches(run.Binding.Task.Repository, binding.Repository) {
		return view, contract.Error(ports.ErrNotFound, nil)
	}
	historical := run != active || binding.ParentID != nil &&
		(!record.Equal(expected, &selector.RunID) || !record.Equal(row.Summary.Task.Generation, binding.Generation))
	row.Summary.Task = binding
	env, err := runtime.ReadRunEnvironment(ctx, q.Store, row, *run, historical)
	if err != nil {
		return view, err
	}
	if !sameSource() {
		return view, contract.Error(ports.ErrBindingChanged, nil)
	}
	view.Environment = env
	view.Document, err = contract.Encode(map[string]any{"run_id": selector.RunID})
	return view, err
}
