package task

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const ActionObservationTTL = ports.ActionObservationTTL

// TerminalState reports states that no longer admit automatic recovery or
// action-item generation. Their failure and execution records remain audit
// history, but they must not be treated as live work.
func TerminalState(state string) bool {
	return state == "completed" || state == "stopped"
}

func UnknownActionState(state string, reason *ports.ErrorCode) bool {
	if TerminalState(state) {
		return false
	}
	return state == "unknown" || state == "dispatch_unknown" || reason != nil &&
		(*reason == ports.ErrExecutionUnknown || *reason == ports.ErrInputDeliveryUnknown || *reason == "DISPATCH_UNKNOWN")
}

func NeedsManualAcceptance(state string, reason *ports.ErrorCode) bool {
	return state == "awaiting_acceptance" || state == "blocked" && reason != nil && *reason == "MANUAL_REQUIRED"
}

func HasManualCriteria(spec ports.FrozenSpec) bool {
	return slices.ContainsFunc(spec.Contract.Acceptance, func(c ports.Criterion) bool { return c.Kind == ports.ManualCriterion })
}

type manualApproval struct {
	Disposition string          `json:"disposition"`
	Product     ports.ProductID `json:"product_id"`
	Run         ports.RunID     `json:"run_id"`
	Base        ports.GitOID    `json:"base_commit"`
	Receipt     string          `json:"receipt_id"`
	Criteria    []string        `json:"criteria"`
}

// ManualActionPending is the conservative retention fence. A damaged receipt
// keeps the worktree and unsent outcome available for evidence inspection.
func ManualActionPending(t ports.TaskRecord) bool {
	p := t.Product
	if t.Stop || p == nil || p.Base != t.Spec.Base {
		return false
	}
	if !NeedsManualAcceptance(string(t.Summary.State), t.Summary.Blocker) && !(t.Summary.State == "completed" && HasManualCriteria(t.Spec)) {
		return false
	}
	if t.Acceptance == nil {
		return true
	}
	run := p.Run.RunID
	if t.Acceptance.RunID != nil && StandaloneDecisionRunMatches(t, *t.Acceptance.RunID) {
		run = *t.Acceptance.RunID
	}
	var approval manualApproval
	return json.Unmarshal(t.Acceptance.Detail, &approval) != nil || approval.Disposition != "accepted" ||
		approval.Product != p.ID || approval.Run != run || approval.Base != p.Base || approval.Receipt == "" ||
		slices.ContainsFunc(t.Spec.Contract.Acceptance, func(c ports.Criterion) bool {
			return c.Kind == ports.ManualCriterion && !slices.Contains(approval.Criteria, c.ID)
		})
}

// ManualDecisionPending distinguishes a fresh decision from a damaged receipt.
// Both still block cleanup. An earlier run or a replaced product has a
// different decision binding, including a recheck of identical bytes.
func ManualDecisionPending(t ports.TaskRecord, run ports.RunID) bool {
	if t.Summary.Task.Kind != ports.StandaloneTask || t.Summary.State != "completed" {
		return ManualActionPending(t)
	}
	if t.Summary.Blocker != nil || !StandaloneDecisionRunMatches(t, run) {
		return false
	}
	if t.Acceptance == nil {
		return ManualActionPending(t)
	}
	var saved manualApproval
	return !t.Stop && t.Product.Base == t.Spec.Base && HasManualCriteria(t.Spec) &&
		json.Unmarshal(t.Acceptance.Detail, &saved) == nil && saved.Disposition == "accepted" &&
		contract.ValidID(string(saved.Run), "run") && contract.ValidProduct(saved.Product) &&
		(saved.Run != run || saved.Product != t.Product.ID) && saved.Base == t.Spec.Base
}

func ActionItemBase(b ports.TaskBinding, repo ports.RepoAlias, node *ports.NodeBinding, o ports.ActionObservation, freshness string) ports.ActionItem {
	item := ports.ActionItem{TaskID: b.ID, ParentID: b.ParentID, Repo: repo, RunID: o.RunID, Generation: b.Generation,
		Source: "local", SourceSeq: o.SourceSeq, ObservedAt: o.ObservedAt, Freshness: freshness, AllowedActions: []string{"inspect"}}
	if node != nil {
		item.Source, item.SourceInstance = string(node.Node), node.Instance
	}
	return item
}

func AppendActionItems(rows []ports.ActionItem, base ports.ActionItem, obs ports.ActionObservation, manual, unknown bool, unknownID string) []ports.ActionItem {
	questions := slices.Clone(obs.Questions)
	slices.Sort(questions)
	for _, id := range slices.Compact(questions) {
		if contract.ValidID(string(id), "request") {
			item := base
			item.Type, item.ID = ports.ActionQuestion, string(id)
			if obs.ReviewBudgetID == id {
				item.QuestionKind = ports.ReviewBudgetQuestion
			}
			if o, ok := obs.QuestionOccurrences[id]; ok {
				item.Occurrence = actionOccurrence(&o, item, ports.CommandAnswer)
				if item.Occurrence == nil {
					continue
				}
			}
			rows = append(rows, item)
		}
	}
	if manual && obs.RunID != nil && contract.ValidProduct(obs.ProductID) {
		item := base
		item.Type, item.ID = ports.ActionAcceptance, string(obs.ProductID)
		if obs.InputSHA != nil && contract.ValidSHA(*obs.InputSHA) {
			item.InputSHA = obs.InputSHA
		}
		item.Occurrence = actionOccurrence(obs.Acceptance, item, ports.CommandAccept)
		rows = append(rows, item)
	}
	if unknown {
		item := base
		item.RecoveryEvent = obs.RecoveryEvent
		if unknownID == "" {
			unknownID = string(base.TaskID)
			if obs.RunID != nil {
				unknownID = string(*obs.RunID)
			}
		} else {
			// An uncertain dispatch can follow a different, already observed run.
			item.RunID, item.RecoveryEvent = nil, nil
		}
		item.Type, item.ID = ports.ActionReconciliation, unknownID
		rows = append(rows, item)
	}
	return rows
}

func AppendFollowThroughItem(rows []ports.ActionItem, base ports.ActionItem, f ports.NoticeFollowThrough) []ports.ActionItem {
	if !f.Current || base.TaskID != f.TaskID || !ports.Equal(base.RunID, f.RunID) || !ports.Equal(base.Generation, f.Generation) {
		return rows
	}
	switch f.State {
	case ports.FollowPending, ports.FollowClaimed, ports.FollowDiagnosing:
		base.Type, base.ID, base.FollowThrough = ports.ActionNoticeFollowThrough, f.ID, &f
		return append(rows, base)
	default:
		return rows
	}
}

// The observation comes from the mutation authority. Keep its opaque ID
// when translating from the authority's local task ID to the public task ID.
func PublicActionOccurrence(o *ports.DecisionOccurrence, local, public ports.TaskID) *ports.DecisionOccurrence {
	if o == nil || o.TaskID != local || o.Version != 1 || BindDecision(*o).ID != o.ID {
		return nil
	}
	copy := *o
	copy.TaskID = public
	return &copy
}

func ObserveActionQuestion(obs *ports.ActionObservation, id ports.RequestID, occurrence *ports.DecisionOccurrence, local, public ports.TaskID) {
	if !contract.ValidID(string(id), "request") {
		return
	}
	obs.Questions = append(obs.Questions, id)
	if o := PublicActionOccurrence(occurrence, local, public); o != nil {
		if obs.QuestionOccurrences == nil {
			obs.QuestionOccurrences = make(map[ports.RequestID]ports.DecisionOccurrence)
		}
		obs.QuestionOccurrences[id] = *o
	}
}

func actionOccurrence(o *ports.DecisionOccurrence, item ports.ActionItem, kind ports.CommandKind) *ports.DecisionOccurrence {
	if o == nil || o.Version != 1 || !ValidOccurrence(o.ID) || o.Kind != kind || o.TaskID != item.TaskID ||
		!ports.Equal(o.RunID, item.RunID) || !ports.Equal(o.Generation, item.Generation) {
		return nil
	}
	if kind == ports.CommandAnswer && string(o.QuestionID) != item.ID ||
		kind == ports.CommandAccept && (string(o.ProductID) != item.ID || item.InputSHA != nil && *item.InputSHA != o.InputSHA256) {
		return nil
	}
	return o
}

// ParentProductChanged identifies an inspectable checkpoint, not an open
// execution or a request for manual acceptance. Never-run descendants wait.
func ParentProductChanged(p ports.ParentSnapshot, ch ports.ChildSnapshot) bool {
	if p.Stop || TerminalState(string(p.Status)) || ch.State != "invalidated" || ch.RunID == nil ||
		ch.Task.ParentID == nil || *ch.Task.ParentID != p.Task.ID {
		return false
	}
	var node struct {
		Error ports.ErrorCode `json:"error"`
		Root  string          `json:"invalidated_by"`
	}
	if json.Unmarshal(ch.Document, &node) != nil || node.Error != ports.ErrProductChanged {
		return false
	}
	if node.Root != "" && node.Root != ch.Task.ChildName {
		return slices.ContainsFunc(p.Children, func(root ports.ChildSnapshot) bool {
			return root.Task.ChildName == node.Root && root.State == "passed"
		})
	}
	return true
}

func ProductChangedItem(base ports.ActionItem, run ports.RunID) ports.ActionItem {
	base.Type, base.ID, base.RunID = ports.ActionProductChanged, string(run), &run
	return base
}

// ParentActionObservation trusts only references for the current run and
// generation. A manual approval always follows the DAG's exact artifact pin.
func ParentActionObservation(ch ports.ChildSnapshot) ports.ActionObservation {
	o := record.Get[ports.ActionObservation](record.Get[record.Object](record.Object{"child": ch.Document}, "child"), "action_items")
	if !ports.Equal(o.RunID, ch.RunID) || o.Generation == nil || *o.Generation != ch.Generation {
		o = ports.ActionObservation{RunID: ch.RunID}
	}
	o.ProductID, o.InputSHA = "", nil
	o.Acceptance = nil
	a := ch.Artifact
	if ParentAwaitingAcceptance(ch) && a != nil && ch.Manifest != nil &&
		a.TaskID == ch.Task.ID && a.Generation == ch.Generation && ch.RunID != nil && a.RunID == *ch.RunID {
		o.ProductID, o.InputSHA = a.ProductID, &ch.Manifest.Digest
		o.Acceptance = PendingMemberDecision(false, ch)
	}
	switch ch.State {
	case "waiting_input", "unknown", "running", "blocked":
	default:
		o.Questions = nil
	}
	return o
}

func ParentAwaitingAcceptance(ch ports.ChildSnapshot) bool {
	if ch.State != "awaiting_acceptance" {
		return false
	}
	if ch.Approval == nil || ch.Artifact == nil || ch.Manifest == nil {
		return true
	}
	pin := ports.AcceptanceBinding{ProductID: ch.Artifact.ProductID, RunID: ch.Artifact.RunID, Generation: ch.Generation, InputSHA256: ch.Manifest.Digest}
	return *ch.Approval != pin
}

func ActionRecoveryEvent(doc ports.JSONDocument, run *ports.RunID) *ports.EventID {
	if run == nil {
		return nil
	}
	fields := record.Get[record.Object](record.Object{"status": doc}, "status")
	for _, section := range []string{"execution_uncertainty", "recovery"} {
		witness := record.Get[record.Object](fields, section)
		if record.Get[ports.RunID](witness, "run_id") != *run {
			continue
		}
		for _, key := range []string{"event_id", "worker_event_id"} {
			if event := record.Get[*ports.EventID](witness, key); event != nil && *event > 0 {
				return event
			}
		}
	}
	return nil
}

// AnswerableActionItems applies current question binding and answer authority
// before the caller computes counts or cursors.
func AnswerableActionItems(rows []ports.ActionItem, authorize func(ports.TaskID) (bool, error)) ([]ports.ActionItem, error) {
	out := rows[:0]
	for _, row := range rows {
		if row.Type != ports.ActionQuestion || row.Freshness != "current" ||
			actionOccurrence(row.Occurrence, row, ports.CommandAnswer) == nil {
			continue
		}
		ok, err := authorize(row.TaskID)
		if err != nil {
			return nil, err
		}
		if ok {
			row.AllowedActions = []string{"inspect", "answer"}
			out = append(out, row)
		}
	}
	return out, nil
}

// PageActionItems binds a continuation to the authorized view and selectors.
// Each label represents one boundary in that view. A refresh of the same
// observation may advance its timestamp without changing the boundary.
func PageActionItems(c ports.Caller, key string, req ports.ActionItemsRequest, rows []ports.ActionItem, gaps []ports.ActionItemGap) (ports.ActionItemsPage, error) {
	out := ports.ActionItemsPage{Items: []ports.ActionItem{}, MissingSources: []ports.ActionItemGap{}}
	limit := req.Limit
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 100 {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if req.QuestionsOnly {
		key += "\x00questions"
		gaps = slices.DeleteFunc(gaps, func(gap ports.ActionItemGap) bool {
			return gap.Code == "product_binding_unavailable"
		})
	}
	slices.SortFunc(rows, func(a, b ports.ActionItem) int {
		return cmp.Or(cmp.Compare(a.TaskID, b.TaskID), cmp.Compare(a.Type, b.Type), cmp.Compare(a.ID, b.ID))
	})
	slices.SortFunc(gaps, func(a, b ports.ActionItemGap) int {
		return cmp.Or(cmp.Compare(a.Source, b.Source), cmp.Compare(a.TaskID, b.TaskID))
	})
	out.Count = len(rows)
	out.MissingSources = append(out.MissingSources, gaps...)

	digest := hmac.New(sha256.New, []byte(key))
	enc := json.NewEncoder(digest)
	_ = enc.Encode([]any{"ato-action-items-v1", c.Authority, c.Principal, req.Repo, req.Node, req.ParentID})
	for _, row := range rows {
		row.ObservedAt, row.SourceSeq = nil, nil
		_ = enc.Encode(row)
	}
	for _, gap := range gaps {
		gap.ObservedAt = nil
		_ = enc.Encode(gap)
	}
	scope := digest.Sum(nil)
	if req.IncludeViewDigest {
		// Bind even empty and single-page contributions to this caller and
		// grant set. Never export the key used to mint native continuations.
		view := hmac.New(sha256.New, scope)
		_, _ = view.Write([]byte("ato-action-items-view-v1"))
		out.ViewDigest = ports.SHA256(hex.EncodeToString(view.Sum(nil)))
	}
	cursorAt := func(i int) string {
		d := hmac.New(sha256.New, scope)
		row := rows[i]
		_ = json.NewEncoder(d).Encode([]any{row.TaskID, row.Type, row.ID})
		return hex.EncodeToString(d.Sum(nil))
	}
	start := 0
	if req.Cursor != "" {
		for start < len(rows) && !hmac.Equal([]byte(req.Cursor), []byte(cursorAt(start))) {
			start++
		}
		if start == len(rows) {
			return out, contract.Error(ports.ErrStaleRequest, nil)
		}
		start++
	}
	end := min(start+limit, len(rows))
	out.Items = append(out.Items, rows[start:end]...)
	out.HasMore = end < len(rows)
	if out.HasMore {
		next := cursorAt(end - 1)
		out.NextCursor = &next
	}
	return out, nil
}
