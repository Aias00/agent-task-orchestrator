package presentation

import (
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// ParentOverview is the compact status projection of an authorized checkpoint.
type ParentOverview struct {
	DisplayPhase        ports.DisplayPhase           `json:"display_phase,omitempty"`
	TaskID              ports.TaskID                 `json:"task_id"`
	ControlEpoch        ports.Epoch                  `json:"control_epoch"`
	Status              string                       `json:"status"`
	Reason              string                       `json:"reason,omitempty"`
	StopRequested       bool                         `json:"stop_requested"`
	Source              string                       `json:"source"`
	UpdatedAt           any                          `json:"updated_at"`
	ChildCount          int                          `json:"child_count"`
	Counts              map[string]int               `json:"counts"`
	Children            []MemberOverview             `json:"children"`
	FinalAcceptance     *MemberOverview              `json:"final_acceptance"`
	FinalRepair         *FinalRepairGuidance         `json:"final_repair,omitempty"`
	Summary             *ParentSummary               `json:"summary,omitempty"`
	Personal            *ParentPersonalActions       `json:"personal_actions,omitempty"`
	Activity            *ports.ParentActivitySummary `json:"activity,omitempty"`
	RequirementCoverage []ports.RequirementCoverage  `json:"requirement_coverage,omitempty"`
	DependencyIndex     *ParentDependencyIndex       `json:"dependency_index,omitempty"`
	Capacity            *GraphCapacity               `json:"graph_capacity,omitempty"`
}

type OverviewMemberStatus struct {
	TaskID   ports.TaskID `json:"task_id,omitempty"`
	ChildKey string       `json:"child_key,omitempty"`
	Status   string       `json:"status"`
}

type MemberOverview struct {
	RecheckAt    *time.Time         `json:"recheck_at,omitempty"`
	ProductState string             `json:"product_state,omitempty"`
	DisplayPhase ports.DisplayPhase `json:"display_phase,omitempty"`
	OverviewMemberStatus
	DescendantCleanup *ports.DescendantCleanup `json:"descendant_cleanup,omitempty"`
	Category          string                   `json:"category"`
	Reason            string                   `json:"reason,omitempty"`
	WaitingFor        []OverviewMemberStatus   `json:"waiting_for"`
	Responsible       string                   `json:"responsible,omitempty"`
	NextStep          string                   `json:"next_step,omitempty"`
	NextActions       []OverviewAction         `json:"next_actions"`
	Generation        ports.Generation         `json:"generation"`
	RunID             *ports.RunID             `json:"run_id,omitempty"`
	ProductID         *ports.ProductID         `json:"product_id,omitempty"`
	Commit            ports.GitOID             `json:"commit,omitempty"`
	RegistrationGap   string                   `json:"registration_gap,omitempty"`
	DependsOn         []DependencyEdge         `json:"depends_on,omitempty"`
	DependedBy        []DependencyEdge         `json:"depended_by,omitempty"`
	Handoff           *MemberHandoff           `json:"handoff,omitempty"`
}

type OverviewAction struct {
	Operation string       `json:"operation"`
	TaskID    ports.TaskID `json:"task_id"`
}

// Overview uses the DAG checkpoint for both local and cluster parents.
func Overview(parent ports.ParentSnapshot, allowed func(ports.ActionHint) bool) ParentOverview {
	return OverviewAt(parent, allowed, parent.Updated)
}

func OverviewAt(parent ports.ParentSnapshot, allowed func(ports.ActionHint) bool, now time.Time) ParentOverview {
	out, _ := OverviewWithSourcesAt(parent, nil, allowed, now)
	return out
}

// OverviewWithSourcesAt returns the overview and the member states to display
// for the same authorized checkpoint. A missing action source can make a row
// unknown, but only the checkpoint determines reservations and dependency gates.
func OverviewWithSourcesAt(checkpoint ports.ParentSnapshot, page *ports.ActionItemsPage, allowed func(ports.ActionHint) bool, now time.Time) (ParentOverview, ports.ParentSnapshot) {
	parent := ParentSourceStatus(checkpoint, page)
	out := ParentOverview{
		TaskID: parent.Task.ID, ControlEpoch: parent.Epoch, Status: coalesce(string(parent.Status), "unknown"),
		Reason: checkpointCode(stringField(parent.Document, "reason")), StopRequested: parent.Stop,
		Source: "parent_checkpoint", UpdatedAt: publicTime(&parent.Updated),
		Children: make([]MemberOverview, 0, len(parent.Children)), Counts: make(map[string]int),
		Activity: parent.Activity,
	}
	definitions := make(map[string]ports.ChildDefinition, len(parent.Definition.Children))
	for _, def := range parent.Definition.Children {
		definitions[def.Name] = def
	}
	members := make(map[string]OverviewMemberStatus, len(parent.Children))
	for _, child := range parent.Children {
		if child.Task.Kind != ports.FinalTask && child.Task.ID != parent.Final.Task.ID {
			members[child.Task.ChildName] = overviewIdentity(child)
		}
	}
	index := parentDependencyIndex(parent)
	if len(index) > 0 {
		out.DependencyIndex = &index
	}
	for _, child := range parent.Children {
		if child.Task.Kind == ports.FinalTask || child.Task.ID == parent.Final.Task.ID {
			continue
		}
		row := memberOverview(parent, child, definitions[child.Task.ChildName], members, allowed)
		edges := index[child.Task.ID]
		row.DependsOn, row.DependedBy = edges.DependsOn, edges.DependedBy
		out.Children = append(out.Children, row)
		out.Counts[row.Category]++
	}
	out.ChildCount = len(out.Children)
	if parent.Final.Task.ID != "" {
		final := memberOverview(parent, parent.Final, task.FinalDefinition(parent.Definition), members, allowed)
		out.FinalAcceptance = &final
	}
	out.Summary = parentSummary(parent, out, allowed, now)
	out.Summary.Parallelism = parentParallelism(checkpoint, allowed, now)
	return out, parent
}

func overviewIdentity(child ports.ChildSnapshot) OverviewMemberStatus {
	return OverviewMemberStatus{TaskID: child.Task.ID, ChildKey: child.Task.ChildName, Status: coalesce(child.State, "unknown")}
}

func memberOverview(parent ports.ParentSnapshot, child ports.ChildSnapshot, def ports.ChildDefinition,
	members map[string]OverviewMemberStatus, allowed func(ports.ActionHint) bool) MemberOverview {
	row := MemberOverview{
		OverviewMemberStatus: overviewIdentity(child), WaitingFor: []OverviewMemberStatus{}, NextActions: []OverviewAction{},
		Reason:            checkpointCode(stringField(child.Document, "error")),
		DescendantCleanup: descendantCleanup(child),
		Generation:        child.Generation,
		RunID:             child.RunID,
	}
	if product := checkpointProduct(child); product != nil {
		row.ProductID, row.Commit = &product.ProductID, product.Commit
	} else if waitingForRegistration(child) {
		row.RegistrationGap = waitingParentRegistration
	}
	class := parentactivity.Classify(child)
	row.RecheckAt = class.RetryAt
	switch {
	case child.State == "invalidated" || child.State == "invalidating":
		fields := publicObject(child.Document)
		if class.Category != "waiting_dependencies" && (len(fields["snapshot_difference"]) > 0 || len(fields["changed_artifact"]) > 0) {
			row.ProductState = "changed"
		} else if child.Artifact != nil {
			row.ProductState = "pending_verification"
		}
	case child.Artifact != nil && child.State == "passed":
		row.ProductState = "verified"
	case child.Artifact != nil || class.Revalidating:
		row.ProductState = "pending_verification"
	}
	if !parent.Stop && (class.Category == "waiting_dependencies" || slices.Contains([]string{"pending", "queued", "retry_pending", "reserved", "preparing"}, child.State)) {
		// Older checkpoints may not carry blocked_by. Frozen dependencies
		// with a non-passing state are still known to be outstanding.
		blockedBy := blockedByFromDocument(child.Document)
		var unavailable bool
		for _, name := range def.DependsOn {
			dep, known := members[name]
			if !known {
				unavailable = true
				continue
			}
			if dep.Status != "passed" || slices.Contains(blockedBy, name) || slices.Contains(blockedBy, string(dep.TaskID)) {
				row.WaitingFor = append(row.WaitingFor, dep)
			}
		}
		if unavailable {
			row.WaitingFor = append(row.WaitingFor, OverviewMemberStatus{Status: "unknown"})
		}
	}

	var blocker *ports.ErrorCode
	if row.Reason != "" {
		code := ports.ErrorCode(row.Reason)
		blocker = &code
	}
	explanation := task.Explain(task.StatusFacts{
		Task:  ports.TaskSummary{Task: child.Task, State: ports.TaskState(child.State), Blocker: blocker, Updated: parent.Updated},
		RunID: child.RunID, ReportedState: child.State,
		Source: "parent_checkpoint",
	})
	switch {
	case class.Category == "completed":
		row.Category = "completed"
	case class.Category == "running":
		row.Category, row.Responsible, row.NextStep = "running", "unknown", "Monitor status"
	case class.Category == "blocked":
		row.Category, row.Reason = "blocked", coalesce(row.Reason, "unknown")
		row.Responsible = "unknown"
		if explanation.Phase != "blocked" && explanation.Phase != "unknown" || explanation.ReasonCategory != "" {
			row.Responsible = explanation.Responsible
		}
	case class.Category == "waiting_human":
		row.Category, row.Responsible = "waiting_human", "human"
		row.Reason = coalesce(row.Reason, explanation.Reason)
	case class.Category == "stopped":
		row.Category = "stopped"
	case len(row.WaitingFor) > 0 || class.Category == "waiting_dependencies":
		row.Category, row.Responsible, row.NextStep = "waiting_dependencies", "scheduler", "Wait for dependencies"
		row.Reason = coalesce(row.Reason, "DEPENDENCIES_PENDING")
	case class.Category == "queued":
		row.Category, row.Responsible, row.NextStep = "queued", "scheduler", "Wait for scheduler"
	case class.Category == "transitioning":
		row.Category, row.Responsible, row.NextStep = "transitioning", "scheduler", "Monitor status"
	default:
		row.Category, row.Reason, row.Responsible = "unknown", coalesce(row.Reason, "unknown"), "unknown"
	}
	if row.Reason == "AUTH_BLOCKED" && explanation.Reason == "AUTH_EVIDENCE_UNKNOWN" {
		row.Reason = explanation.Reason
	}
	if parent.Stop && (row.Category == "queued" || row.Category == "transitioning" || row.Category == "running") {
		row.NextStep, row.Responsible = "Monitor STOP", "scheduler"
	}
	if row.Category == "blocked" || row.Category == "waiting_human" || row.Category == "unknown" {
		addOverviewActions(&row, explanation, parent.Stop, allowed)
	}
	switch {
	case class.NeedsRecovery:
		row.DisplayPhase = ports.PhaseBlocked
		row.Responsible, row.NextStep = "operator", "Inspect the stopped run and reconcile its execution through the parent"
	case class.RetryAt != nil:
		row.NextStep = "Wait for read-only verification of the retained product"
	case class.Revalidating:
		row.Responsible, row.NextStep = "operator", "Inspect verification evidence before resuming the pinned member"
	}
	return row
}

func addOverviewActions(row *MemberOverview, explanation task.StatusExplanation, stopped bool, allowed func(ports.ActionHint) bool) {
	for i, action := range explanation.NextActions {
		// The inbox owns current question evidence. STOP retains its fence
		// and the summary only offers reads while it is in place.
		switch action.Operation {
		case ports.OpAnswer, ports.OpStop:
			continue
		case ports.OpEvidence, ports.OpInbox, ports.OpNodes:
		default:
			if stopped || row.Category == "unknown" {
				continue
			}
		}
		if allowed != nil && allowed(action) {
			row.NextActions = append(row.NextActions, OverviewAction{Operation: explanation.ActionNames[i], TaskID: action.Target.TaskID})
		}
	}
	if len(row.NextActions) == 0 {
		row.NextStep = "unknown"
	}
}

func checkpointCode(code string) string {
	if contract.ValidToken(code) {
		return code
	}
	return ""
}

// VisibleParent applies member status visibility to additional projections.
func VisibleParent(p ports.ParentSnapshot, allowed func(ports.ActionHint) bool) ports.ParentSnapshot {
	visible := func(id ports.TaskID) bool {
		return id != "" && allowed(ports.ActionHint{Operation: ports.OpStatus, Target: ports.TaskTarget{TaskID: id}})
	}
	p.Children = slices.DeleteFunc(slices.Clone(p.Children), func(m ports.ChildSnapshot) bool {
		return !visible(m.Task.ID)
	})
	if !visible(p.Final.Task.ID) {
		p.Final = ports.ChildSnapshot{}
	}
	return p
}

// ApplyExecutionPhases annotates the existing overview with persisted phases for
// the matching authority binding. The status read and board read can race.
func (o *ParentOverview) ApplyExecutionPhases(group ports.ExecutionBoardGroup, parent ports.ParentSnapshot) {
	if group.Root.RawStatus == parent.Status {
		o.DisplayPhase = group.Root.DisplayPhase
	}
	cards := make(map[ports.TaskID]ports.ExecutionCard, len(group.Members)+1)
	for _, card := range group.Members {
		cards[card.TaskID] = card
	}
	if group.FinalAcceptance != nil {
		cards[group.FinalAcceptance.TaskID] = *group.FinalAcceptance
	}
	matches := func(member ports.ChildSnapshot) ports.DisplayPhase {
		card, ok := cards[member.Task.ID]
		if ok && card.RawStatus == ports.TaskState(member.State) &&
			record.Equal(card.RunID, member.RunID) && record.Equal(card.Generation, &member.Generation) {
			return card.DisplayPhase
		}
		return ""
	}
	phases := make(map[ports.TaskID]ports.DisplayPhase, len(parent.Children))
	for _, member := range parent.Children {
		phases[member.Task.ID] = matches(member)
	}
	for i := range o.Children {
		o.Children[i].DisplayPhase = phases[o.Children[i].TaskID]
	}
	if o.FinalAcceptance != nil {
		o.FinalAcceptance.DisplayPhase = matches(parent.Final)
	}
}
