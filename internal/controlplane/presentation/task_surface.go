package presentation

import (
	"encoding/json"
	"regexp"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

const TaskWebPrefix = "/tasks/"

func TaskWebPath(id ports.TaskID) string {
	return TaskWebPrefix + string(id)
}

func TaskQuestionWebPath(id ports.TaskID, question ports.RequestID) string {
	path := TaskWebPath(id)
	if !contract.ValidID(string(question), "request") {
		return path
	}
	return path + "?question=" + string(question) + "#" + string(question)
}

type TaskSurface struct {
	Version            int                     `json:"version"`
	Task               TaskSurfaceRow          `json:"task"`
	Members            []TaskSurfaceRow        `json:"members,omitempty"`
	Details            *TaskDetails            `json:"details,omitempty"`
	Summary            *ParentSummary          `json:"summary,omitempty"`
	Personal           *ParentPersonalActions  `json:"personal_actions,omitempty"`
	AcceptanceDetail   *ParentAcceptanceDetail `json:"acceptance_detail,omitempty"`
	Edges              []TaskEdge              `json:"edges,omitempty"`
	RetryLineage       *ports.RetryLineage     `json:"retry_lineage,omitempty"`
	AcceptanceProgress *TaskAcceptanceProgress `json:"acceptance_progress,omitempty"`
}

type TaskEdge struct {
	From ports.TaskID `json:"from"`
	To   ports.TaskID `json:"to"`
}

type SurfaceAcceptance struct {
	Occurrence string           `json:"occurrence_id,omitempty"`
	Product    ports.ProductID  `json:"product_id"`
	Run        ports.RunID      `json:"run_id"`
	Generation ports.Generation `json:"generation"`
	Input      ports.SHA256     `json:"input_sha256,omitempty"`
}

type TaskSurfaceRow struct {
	HostCheck          *ports.HostCheckGuidance    `json:"host_check_handoff,omitempty"`
	HostCheckExecution *ports.HostCheckProgress    `json:"host_check_execution,omitempty"`
	Quota              *ports.QuotaStatus          `json:"quota,omitempty"`
	Criteria           []map[string]any            `json:"criterion_evidence,omitempty"`
	Acceptance         *SurfaceAcceptance          `json:"acceptance,omitempty"`
	ID                 ports.TaskID                `json:"task_id"`
	Parent             *ports.TaskID               `json:"parent_task_id"`
	Kind               ports.TaskKind              `json:"kind"`
	Name               string                      `json:"name,omitempty"`
	Repo               ports.RepoAlias             `json:"repo,omitempty"`
	Node               *ports.NodeID               `json:"node,omitempty"`
	Owner              ports.PrincipalID           `json:"owner,omitempty"`
	Status             string                      `json:"status"`
	Phase              string                      `json:"phase"`
	Reason             string                      `json:"reason"`
	Responsible        string                      `json:"responsible,omitempty"`
	Run                *ports.RunID                `json:"run_id"`
	Generation         *ports.Generation           `json:"generation"`
	Epoch              *ports.Epoch                `json:"control_epoch"`
	EvidenceAt         *time.Time                  `json:"evidence_at"`
	Source             string                      `json:"evidence_source"`
	NextStep           string                      `json:"next_step,omitempty"`
	Stopped            bool                        `json:"stop_requested"`
	Actions            []TaskSurfaceAction         `json:"next_actions"`
	Questions          []TaskQuestion              `json:"questions,omitempty"`
	Inputs             *TaskInputSummary           `json:"inputs,omitempty"`
	Product            *TaskSurfaceProduct         `json:"product,omitempty"`
	InboxIssue         ports.ErrorCode             `json:"inbox_unavailable,omitempty"`
	DependsOn          []TaskDependency            `json:"blocked_by,omitempty"`
	Progress           *TaskProgress               `json:"activity_progress,omitempty"`
	TimelineRun        *ports.RunID                `json:"timeline_run_id,omitempty"`
	WorkerBlocker      *ports.WorkerBlockerReceipt `json:"worker_blocker,omitempty"`

	Takeover *TaskTakeoverReceipt `json:"foreground_closure,omitempty"`
}

type TaskTakeoverReceipt struct {
	ID            string         `json:"receipt_id"`
	Run           ports.RunID    `json:"run_id"`
	Source        string         `json:"source"`
	Commit        ports.GitOID   `json:"delivery_commit"`
	InputRevision ports.Revision `json:"input_revision"`
}

type TaskSurfaceAction struct {
	Name string       `json:"operation"`
	Task ports.TaskID `json:"task_id"`
}

type TaskSurfaceProduct struct {
	ID                ports.ProductID `json:"product_id"`
	Commit            ports.GitOID    `json:"commit,omitempty"`
	ContinuationReady bool            `json:"continuation_ready,omitempty"`
}

type TaskDependency struct {
	Task   ports.TaskID `json:"task_id"`
	State  string       `json:"state"`
	Reason string       `json:"reason"`
}

type TaskQuestion struct {
	ID            ports.RequestID            `json:"question_id"`
	Occurrence    string                     `json:"occurrence_id,omitempty"`
	Text          string                     `json:"text,omitempty"`
	At            time.Time                  `json:"opened_at"`
	Clarification *ports.ClarificationPrompt `json:"clarification,omitempty"`
}

type TaskInputSummary struct {
	Stored         ports.Revision       `json:"stored_revision"`
	Selected       *ports.Revision      `json:"selected_revision,omitempty"`
	Prepared       *ports.Revision      `json:"prepared_revision,omitempty"`
	DeliveryMode   string               `json:"delivery_mode,omitempty"`
	NativeDelivery string               `json:"native_delivery_state,omitempty"`
	Offered        *ports.Revision      `json:"native_offered_revision,omitempty"`
	Acknowledged   *ports.Revision      `json:"native_ack_revision,omitempty"`
	Covered        *ports.InputCoverage `json:"coverage"`
	Pending        bool                 `json:"pending"`
}

type TaskDetails struct {
	Inputs       []StoredInput      `json:"stored_inputs"`
	Receipts     []TaskInputReceipt `json:"input_receipts"`
	NextCursor   *ports.EventID     `json:"next_cursor,omitempty"`
	HistoryIssue ports.ErrorCode    `json:"history_unavailable,omitempty"`
}

type StoredInput struct {
	Withdraws  string            `json:"withdraw_input_id,omitempty"`
	Supersedes string            `json:"supersedes_input_id,omitempty"`
	ID         string            `json:"input_id"`
	Revision   ports.Revision    `json:"revision"`
	Actor      ports.PrincipalID `json:"actor"`
	At         time.Time         `json:"stored_at"`
	Digest     ports.SHA256      `json:"sha256"`
}

type TaskInputReceipt struct {
	Stage      string            `json:"stage"`
	Event      ports.EventID     `json:"event_id"`
	Run        ports.RunID       `json:"run_id"`
	Generation *ports.Generation `json:"generation"`
	At         time.Time         `json:"at"`
	Revision   ports.Revision    `json:"revision"`
	Input      string            `json:"input_id,omitempty"`
	Product    ports.ProductID   `json:"product_id,omitempty"`
	Attempt    *ports.Attempt    `json:"attempt,omitempty"`
	Dispatch   *ports.EventID    `json:"dispatch_event_id,omitempty"`
	Recipient  string            `json:"recipient,omitempty"`
	Rejection  string            `json:"rejection,omitempty"`
	CurrentRun bool              `json:"current_run"`
}

// BoardInputReceiptFields publishes run bindings and receipt evidence for the
// input history panel. The stored input list and task questions have their own
// authorized board reads.
func BoardInputReceiptFields(surface TaskSurface) map[string]any {
	row := surface.Task
	binding := map[string]any{"task_id": row.ID, "run_id": row.Run, "generation": row.Generation}
	if inputs := row.Inputs; inputs != nil {
		values := map[string]any{"stored_revision": inputs.Stored}
		if coverage := inputs.Covered; coverage != nil && contract.ValidProduct(coverage.Product) &&
			contract.ValidID(string(coverage.Run), "run") {
			values["coverage"] = coverage
		}
		binding["inputs"] = values
	}
	out := map[string]any{"task": binding}
	if details := surface.Details; details != nil {
		receipts := make([]TaskInputReceipt, 0, len(details.Receipts))
		for _, receipt := range details.Receipts {
			if !contract.ValidID(string(receipt.Run), "run") || receipt.Stage == "covered" && !contract.ValidProduct(receipt.Product) {
				continue
			}
			receipt.Input = ""
			if receipt.Stage != "covered" {
				receipt.Product = ""
			}
			if receipt.Recipient != string(ports.ProcessWorker) && receipt.Recipient != string(ports.ProcessReviewer) {
				receipt.Recipient = ""
			}
			receipts = append(receipts, receipt)
		}
		out["details"] = map[string]any{
			"input_receipts": receipts, "next_cursor": details.NextCursor, "history_unavailable": details.HistoryIssue,
		}
	}
	return out
}

func MemberSurfaceView(p ports.ParentSnapshot, member ports.ChildSnapshot) ports.StatusView {
	b := member.Task
	b.ParentID, b.Generation, b.ControlEpoch = &p.Task.ID, &member.Generation, &p.Epoch
	node := record.Get[record.Object](record.Object{"node": member.Document}, "node")
	view := ports.StatusView{
		Task: ports.TaskSummary{Task: b, State: ports.TaskState(member.State), Updated: p.Updated,
			Blocker: record.Get[*ports.ErrorCode](node, "error")},
		Execution: ports.ExecutionView{Source: "parent_checkpoint", Inputs: member.Input,
			Explanation: ports.Explanation{Dependencies: parent.DependencyEvidence(p, member)}},
		SurfaceMember: &member, SurfaceStopped: p.Stop,
		AcceptanceOccurrence: task.PendingMemberDecision(p.Stop, member),
	}
	if b.Kind == ports.FinalTask {
		view.SurfaceNode = p.Definition.FinalExecution
	} else {
		for _, child := range p.Definition.Children {
			if child.Name == b.ChildName {
				view.SurfaceNode = child.Execution
				break
			}
		}
	}
	if historical := member.Observation; historical != nil && historical.Run != nil &&
		member.RunID != nil && historical.Run.Binding.RunID == *member.RunID &&
		historical.Task.Task.ID == b.ID && record.Equal(historical.Task.Task.Generation, b.Generation) {
		view.Run, view.Document = historical.Run, historical.Document
		view.Checks, view.Criteria, view.Review = historical.Checks, historical.Criteria, historical.Review
		view.Execution = historical.Execution
		view.Execution.Explanation.Dependencies = parent.DependencyEvidence(p, member)
		if historical.Task.Updated.After(view.Task.Updated) {
			view.Task.Updated = historical.Task.Updated
		}
		if view.Task.Blocker == nil {
			view.Task.Blocker = historical.Task.Blocker
		}
		view.Execution.Inputs.Stored = max(member.Input.Stored, historical.Execution.Inputs.Stored)
	}
	// For DAG members, only the checkpoint can bind a product to the current
	// generation. Node receipts remain visible as run history.
	view.Execution.InputCoverage = nil
	if p := member.Artifact; p != nil && member.Input.Covered != nil &&
		member.RunID != nil && p.RunID == *member.RunID && p.Generation == member.Generation &&
		p.TaskID == b.ID && member.State != "invalidated" && member.State != "invalidating" && member.State != "resetting" {
		view.Execution.InputCoverage = &ports.InputCoverage{
			Product: p.ProductID, Run: p.RunID, Generation: &member.Generation, Revision: *member.Input.Covered,
		}
	}
	if p.Stop {
		if view.Run != nil {
			run := *view.Run
			run.Stop = true
			view.Run = &run
		}
	}
	return view
}

var surfaceLabel = regexp.MustCompile(`^[A-Za-z0-9_@.:-]{1,128}$`)

func TaskSurfaceProjection(view ports.StatusView, inbox *ports.Page[ports.Question], includeText bool) TaskSurface {
	out := TaskSurface{Version: 1, Task: surfaceRow(view, inbox, includeText), RetryLineage: view.RetryLineage}
	now := time.Now()
	if member := view.SurfaceMember; member != nil {
		applyMemberProgress(&out.Task, *member, ports.MemberActivitySummary{}, now)
	}
	if p := view.Parent; p != nil {
		out.AcceptanceProgress = &TaskAcceptanceProgress{}
		samples := make(map[ports.TaskID]ports.MemberActivitySummary)
		if p.Activity != nil {
			for _, sample := range p.Activity.Members {
				samples[sample.TaskID] = sample
			}
		}
		for _, member := range p.Children {
			out.AcceptanceProgress.Total++
			if member.State == "passed" {
				out.AcceptanceProgress.Passed++
			}
			row := surfaceRow(MemberSurfaceView(*p, member), inbox, false)
			applyMemberProgress(&row, member, samples[member.Task.ID], now)
			out.Members = append(out.Members, row)
		}
		if p.Final.Task.ID != "" {
			row := surfaceRow(MemberSurfaceView(*p, p.Final), inbox, false)
			applyMemberProgress(&row, p.Final, samples[p.Final.Task.ID], now)
			out.Members = append(out.Members, row)
		}
		members := make(map[string]ports.TaskID, len(p.Children))
		for _, child := range p.Children {
			members[child.Task.ChildName] = child.Task.ID
			if p.Final.Task.ID != "" {
				out.Edges = append(out.Edges, TaskEdge{From: child.Task.ID, To: p.Final.Task.ID})
			}
		}
		for _, child := range p.Definition.Children {
			for _, dependency := range child.DependsOn {
				if source, target := members[dependency], members[child.Name]; source != "" && target != "" {
					out.Edges = append(out.Edges, TaskEdge{From: source, To: target})
				}
			}
		}
	}
	return out
}

func surfaceRow(view ports.StatusView, inbox *ports.Page[ports.Question], includeText bool) TaskSurfaceRow {
	b := view.Task.Task
	out := TaskSurfaceRow{Quota: view.Quota, ID: b.ID, Parent: b.ParentID, Kind: b.Kind, Name: b.ChildName, Owner: b.Owner,
		Repo: b.Repository.Alias, Generation: b.Generation, Epoch: b.ControlEpoch, Actions: []TaskSurfaceAction{}}
	if b.Kind == ports.StandaloneTask && len(view.Criteria) != 0 {
		out.Criteria = New().VerificationRows(view.Criteria)
	}
	if b.Node != nil {
		out.Node = &b.Node.Node
	} else if view.SurfaceMember != nil {
		out.Node = view.SurfaceNode
	}
	if view.Parent != nil {
		out.Epoch = &view.Parent.Epoch
	}
	fields := publicObject(view.Document)
	f := factsFromView(view, fields, publicStage(view, fields))
	if f.RunID == nil {
		f.RunID = view.SurfaceRun
	}
	f.Task.State = ports.TaskState(displayStatus(view))
	if !surfaceLabel.MatchString(string(f.Task.State)) {
		f.Task.State = "unknown"
	}
	if f.Task.Blocker != nil && !surfaceLabel.MatchString(string(*f.Task.Blocker)) {
		f.Task.Blocker = nil
	}
	if b.Kind == ports.StandaloneTask && view.Run != nil && view.Run.State == ports.RunSettled {
		fields := record.Get[record.Object](record.Object{"status": view.Document}, "status")
		product := record.Get[record.Object](fields, "product")
		id := record.Get[ports.ProductID](product, "product_id")
		run := record.Get[ports.RunID](product, "run_id")
		if contract.ValidProduct(id) && run == view.Run.Binding.RunID {
			commit := record.Get[ports.GitOID](product, "commit")
			out.Product = &TaskSurfaceProduct{ID: id, Commit: commit,
				ContinuationReady: contract.ValidOID(commit) && task.StandaloneProductGate(view, run, id) == "passed"}
			out.Acceptance = &SurfaceAcceptance{Product: id, Run: run}
		}
	}
	if m := view.SurfaceMember; m != nil {
		f.RunID, f.Stop = m.RunID, view.SurfaceStopped || f.Stop
		if view.Run == nil && m.RunID == nil {
			f.AuthorityIdle, f.ReportedState = true, "idle"
		}
		if p := m.Artifact; p != nil && m.RunID != nil && p.RunID == *m.RunID && p.Generation == m.Generation &&
			p.TaskID == b.ID && m.State != "unknown" && m.State != "invalidated" && m.State != "invalidating" && m.State != "resetting" {
			out.Product = &TaskSurfaceProduct{ID: p.ProductID, Commit: p.Commit,
				ContinuationReady: m.State == "passed" && !f.Stop && m.Manifest != nil &&
					contract.ValidSHA(m.Manifest.Digest) && contract.ValidOID(p.Commit)}
			if m.Manifest != nil && contract.ValidSHA(m.Manifest.Digest) {
				out.Acceptance = &SurfaceAcceptance{Product: p.ProductID, Run: p.RunID, Generation: m.Generation, Input: m.Manifest.Digest}
			}
		}
	}
	if o := view.AcceptanceOccurrence; o != nil && task.ValidOccurrence(o.ID) && o.RunID != nil && o.TaskID == b.ID &&
		o.Kind == ports.CommandAccept && out.Product != nil && out.Product.ID == o.ProductID && record.Equal(o.RunID, f.RunID) {
		if out.Acceptance == nil && b.Kind == ports.StandaloneTask {
			out.Acceptance = &SurfaceAcceptance{Product: o.ProductID, Run: *o.RunID}
		}
		if out.Acceptance != nil {
			out.Acceptance.Occurrence = o.ID
		}
	}
	if inbox != nil && b.Kind != ports.ParentTask {
		f.QuestionsKnown, f.OpenQuestions = !inbox.HasMore, 0
		for _, issue := range inbox.Unavailable {
			if issue.Task == b.ID {
				out.InboxIssue = issue.Code
				f.QuestionsKnown = false
				if issue.Code == ports.ErrNodeUnavailable && (f.Task.State == "waiting_input" || f.Task.State == "running") {
					f.Task.Blocker = &issue.Code
				}
			}
		}
		for _, q := range inbox.Items {
			if q.TaskID != b.ID || q.State != "open" || !record.Equal(q.RunID, f.RunID) {
				continue
			}
			row := TaskQuestion{ID: q.ID, At: q.OpenedAt}
			if q.Occurrence != nil && task.ValidOccurrence(q.Occurrence.ID) {
				row.Occurrence = q.Occurrence.ID
			}
			if includeText {
				row.Text = q.Text
				row.Clarification = q.Clarification
			}
			out.Questions = append(out.Questions, row)
		}
		f.OpenQuestions = len(out.Questions)
	}
	// A settled, current DAG member with a checked inbox can resume after
	// its last question. A checkpoint alone supplies no idle witness.
	if view.Run != nil && view.Run.State == ports.RunSettled && f.ReportedState == "idle" && out.InboxIssue == "" {
		f.AuthorityIdle = true
	}
	out.Run, out.Status, out.Stopped = f.RunID, string(f.Task.State), f.Stop
	out.Progress = currentRunProgress(out, view)
	if out.Progress != nil && (out.Progress.State == string(ports.RunSettled) ||
		out.Progress.State == "unknown" && out.Progress.Source == "run_ledger") {
		// A settled or unbound stage cannot explain the current task phase.
		f.StageID, f.NoProgressStreak = "", 0
	}
	e := task.Explain(f)
	out.Phase, out.Responsible, out.Reason = e.Phase, e.Responsible, e.Reason
	out.EvidenceAt, out.Source, out.Stopped = e.At, coalesce(e.Source, "task_record"), e.Stop
	out.WorkerBlocker = WorkerBlocker(view)
	if len(e.ActionNames) != 0 {
		out.NextStep = e.ActionNames[0]
		if len(out.Questions) != 0 && e.Responsible == "human" {
			out.NextStep = "answer"
		}
	} else {
		switch e.Phase {
		case "dependency_wait":
			out.NextStep = "wait_for_dependencies"
		case "queued", "orchestrating", "integration":
			out.NextStep = "wait_for_scheduler"
		case "worker_running", "review", "host_checks", "finalization":
			out.NextStep = "wait_for_evidence"
		}
	}
	if out.Reason == string(ports.ErrHostCheckHandoffPending) {
		out.HostCheckExecution = view.Execution.HostCheck
		if out.HostCheckExecution != nil && out.HostCheckExecution.NextStep != "" {
			out.NextStep = "host_check_handoff"
		}
	}
	for i, action := range e.NextActions {
		if (view.HostCheckHandoff != nil || out.HostCheckExecution != nil) && out.Reason == string(ports.ErrHostCheckHandoffPending) && e.ActionNames[i] == "resume" {
			continue
		}
		out.Actions = append(out.Actions, TaskSurfaceAction{Name: e.ActionNames[i], Task: action.Target.TaskID})
	}
	if g := view.HostCheckHandoff; g != nil {
		out.HostCheck = g
		if g.Phase != "" && !out.Stopped && out.Status != "waiting_input" && out.Status != "awaiting_acceptance" && len(out.Questions) == 0 {
			out.Phase, out.Responsible, out.NextStep = g.Phase, string(g.Owner), "host_check_handoff"
			out.EvidenceAt = g.ProgressAt
		}
	}
	// A recorded question can be answered even if the host's idleness is
	// unknown. The resume action still requires an independent idle witness.
	if len(out.Questions) > 0 && f.Task.State == "waiting_input" && out.InboxIssue == "" &&
		out.Phase == "unknown" && out.Reason == "EXECUTION_UNKNOWN" {
		out.Responsible, out.NextStep = "human", "answer"
		out.Actions = append(out.Actions, TaskSurfaceAction{Name: "answer", Task: b.ID})
	}
	if out.Phase == "dependency_wait" {
		for _, d := range f.Dependencies {
			if d.Reason != "" && contract.ValidID(string(d.TaskID), "task") {
				out.DependsOn = append(out.DependsOn, TaskDependency{Task: d.TaskID, State: d.State, Reason: d.Reason})
			}
		}
	}
	if closure := view.Task.ForegroundClosure; closure != nil {
		out.Takeover = &TaskTakeoverReceipt{ID: closure.ReceiptID, Run: closure.RunID, Source: closure.Source,
			Commit: closure.DeliveryCommit, InputRevision: closure.InputRevision}
	}
	if c := view.Execution.InputCoverage; f.Inputs.Stored > 0 || c != nil {
		out.Inputs = &TaskInputSummary{Stored: f.Inputs.Stored, Selected: f.Inputs.Selected, Prepared: f.Inputs.Prepared,
			DeliveryMode: f.Inputs.DeliveryMode, Offered: f.Inputs.NativeOffered, NativeDelivery: f.Inputs.NativeDelivery,
			Acknowledged: f.Inputs.NativeAck, Covered: c, Pending: f.Inputs.Stored > 0 && (c == nil || f.Inputs.Stored > c.Revision)}
		if c != nil && out.Product == nil {
			out.Product = &TaskSurfaceProduct{ID: c.Product}
		}
	}
	return out
}

type inputReceiptFields struct {
	Version    int               `json:"version,omitempty"`
	Revision   *ports.Revision   `json:"revision,omitempty"`
	Attempt    *ports.Attempt    `json:"attempt,omitempty"`
	Input      string            `json:"input_id,omitempty"`
	Product    ports.ProductID   `json:"product_id,omitempty"`
	Generation *ports.Generation `json:"generation,omitempty"`
	Dispatch   *ports.EventID    `json:"dispatch_id,omitempty"`
	Recipient  string            `json:"recipient,omitempty"`
	Rejection  string            `json:"rejection,omitempty"`
}

// InputReceiptDetail only exposes the fields needed to bind an input receipt
// to its event. Private handoff, provider metadata and material stay redacted.
func InputReceiptDetail(event ports.Event) ports.JSONDocument {
	var d inputReceiptFields
	if json.Unmarshal(event.Detail, &d) != nil {
		return nil
	}
	if d.Input != "" && !contract.ValidID(d.Input, "input") {
		d.Input = ""
	}
	if !surfaceLabel.MatchString(d.Recipient) {
		d.Recipient = ""
	}
	d.Rejection = inputReceiptRejection(event.Kind, d.Rejection)
	raw, _ := json.Marshal(d)
	return raw
}

func inputReceiptRejection(kind, value string) string {
	if kind == "native_input_rejected" && (value == "live_unsupported" || value == "turn_not_steerable") {
		return value
	}
	return ""
}

func InputReceipts(row TaskSurfaceRow, events []ports.Event, stored ports.Revision) []TaskInputReceipt {
	out := make([]TaskInputReceipt, 0)
	for _, event := range events {
		if event.Ref.TaskID != row.ID || event.Ref.RunID == nil || event.Ref.ID <= 0 {
			continue
		}
		var d inputReceiptFields
		if json.Unmarshal(event.Detail, &d) != nil || d.Revision == nil ||
			*d.Revision < 1 || *d.Revision > stored {
			continue
		}
		kind := ""
		switch event.Kind {
		case "task_input_snapshot":
			kind = "selected"
		case "task_input_offer":
			kind = "prepared"
		case "native_input_offered":
			kind = "offered"
		case "native_input_ack":
			kind = "acknowledged"
		case "native_input_rejected":
			kind = "native_rejected"
		case "native_input_reconciled":
			kind = "operator_reconciled"
		case "worker_input_provided":
			if d.Version == 1 && d.Dispatch != nil && *d.Dispatch > 0 {
				kind = "provided"
			}
		case "task_input_covered":
			if d.Version == 1 && contract.ValidProduct(d.Product) {
				kind = "covered"
			}
		}
		if kind == "" {
			continue
		}
		current := record.Equal(event.Ref.RunID, row.Run)
		if current && d.Generation == nil {
			d.Generation = row.Generation
		}
		out = append(out, TaskInputReceipt{Stage: kind, Event: event.Ref.ID, Run: *event.Ref.RunID,
			Generation: d.Generation, At: event.OccurredAt, Revision: *d.Revision, Input: d.Input,
			Product: d.Product, Attempt: d.Attempt, Dispatch: d.Dispatch, Recipient: d.Recipient,
			Rejection: inputReceiptRejection(event.Kind, d.Rejection), CurrentRun: current})
	}
	return out
}
