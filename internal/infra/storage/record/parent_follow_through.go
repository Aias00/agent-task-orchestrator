package record

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const parentFollowThroughField = "go_parent_follow_through"

// ParentFollowThroughReader reads from the authority after task access is
// authorized. Store implementations also verify the current owner.
type ParentFollowThroughReader interface {
	ReadParentFollowThrough(ctx context.Context, id ports.TaskID, actor ports.PrincipalID) ([]ports.NoticeFollowThrough, error)
}

type ParentFollowThroughSampler interface {
	FollowThroughParents(context.Context, *ports.TaskID) ([]ports.TaskID, error)
	SampleParentFollowThrough(context.Context, ports.TaskID, time.Duration) error
}

type parentFollowThrough struct {
	ports.NoticeFollowThrough
	member     string
	kind       ports.NoticeKind
	deliveryID ports.NoticeID
}

// FollowThroughFacts overlays the member ledger on its scheduler checkpoint.
// These reads are transaction-local and are not written into the checkpoint.
type FollowThroughFacts struct {
	Decision     *FollowThroughDecision
	HostCheck    *ports.HostCheckGuidance
	Delivery     *ports.InterventionDelivery
	OpenQuestion bool
}

type FollowThroughDecision struct {
	Topic      string
	Questions  []ports.RequestID
	Answer     ports.RequestID
	AnsweredAt *time.Time
	answered   []ports.RequestID
}

func (p Parent) followThrough(now time.Time) []parentFollowThrough {
	if p.Stop || p.Mirror || p.Status == "completed" || p.Status == "stopped" {
		return nil
	}
	var rows []parentFollowThrough
	add := func(c ports.ChildSnapshot, kind ports.NoticeKind, observation bool, recovery *ports.NoticeRecovery) {
		if p.FollowThroughExcluded[c.Task.ID] {
			return
		}
		e := p.exceptionEvidence(kind, c, observation, now)
		if recovery != nil && parentNoticeCode.MatchString(string(recovery.Reason)) {
			e.code = recovery.Reason
		}
		facts, authoritative := p.FollowThroughFacts[c.Task.ID]
		if authoritative && p.Backend == "local" && c.State == "blocked" {
			e.guidance = facts.HostCheck
		}
		decision := facts.Decision
		if decision == nil {
			decision = &FollowThroughDecision{Questions: e.questions}
		} else if p.Backend == "cluster" && decision.Answer == "" &&
			p.decisionObservation(c.Task.ChildName, c.RunID, c.Generation, now).ObservedAt == nil {
			decision = &FollowThroughDecision{}
		}
		e.questions = decision.Questions
		if facts.Decision != nil {
			e.facts.Decision, e.facts.ReviewBudget = decision.Topic, false
			if len(e.questions) > 0 && e.facts.Decision == "" {
				e.facts.Decision = "input"
			}
		}
		if len(e.questions) > 0 && e.code == "REVIEW_CHANGES_REQUESTED" {
			e.facts.ReviewBudget, e.facts.Decision = true, "budget"
		}
		f := parentFollowThrough{member: c.Task.ChildName, kind: kind, NoticeFollowThrough: ports.NoticeFollowThrough{
			ExecutionBinding: ports.ExecutionBinding{TaskID: c.Task.ID, RunID: c.RunID}, Epoch: &p.Epoch, ParentID: &p.Task.ID,
			State: ports.FollowPending, Responsible: ports.ResponsibleController,
			Current: true, Since: e.opened, Reason: e.code, Recovery: recovery,
		}}
		if f.member == "" {
			f.TaskID = p.Task.ID
		} else {
			f.Generation = &c.Generation
		}
		if facts.Decision != nil {
			f.AnsweredQuestions = facts.Decision.answered
		}
		var repairSignal []any
		switch {
		case len(e.questions) > 0 || c.State == "awaiting_acceptance" && e.product != "":
			f.State, f.Responsible = ports.FollowWaiting, ports.ResponsibleHuman
		case decision.Answer != "":
			f.Reason, f.Since = "ANSWER_RECORDED", decision.AnsweredAt
		case kind == ports.NoticeParentInput || e.code == "REVIEW_CHANGES_REQUESTED" && (p.Backend == "cluster" || !authoritative):
			// A missing or stale observation cannot transfer a human decision
			// to the controller. Keep the row visible for verification.
			f.Responsible = ports.ResponsibleNone
		case recovery != nil && (recovery.Next != nil || recovery.State == "continuing" || recovery.State == "retrying"):
			f.State, f.Responsible = ports.FollowRecovering, ports.ResponsibleParentScheduler
			if recovery.Event > 0 {
				f.Responsible = ports.ResponsibleExecutionHost
			}
		case HostCheckFollowThrough(e.guidance, c.RunID, now) != nil:
			g := e.guidance.At(now)
			f.State, f.Responsible, f.ProgressAt = ports.FollowRecovering, ports.ResponsibleExecutionHost, g.ProgressAt
		case c.State == "integration_conflict" && p.Backend == "local":
			repair := CurrentConflictRepair(p.Task.ID, c, p.Nodes[c.Task.ChildName])
			repairSignal = []any{repair.Key, repair.Manifest, repair.Authorization, repair.State, repair.Reason, repair.Commit, repair.Checks}
			switch {
			case p.conflictNoticeEligible(c, repair):
				if parentNoticeCode.MatchString(string(repair.Reason)) {
					f.Reason = repair.Reason
				}
			case p.conflictRepairBound(c, repair) && repair.State == "running" && repair.Authorization != "":
				f.State, f.Responsible = ports.FollowRecovering, ports.ResponsibleWorker
			case p.conflictRepairBound(c, repair) && (repair.CanReopen(p.Task.ID) ||
				repair.State == "ready" && repair.Authorization != "" && RepairAllowed(p.Task.ID)):
				f.State, f.Responsible = ports.FollowRecovering, ports.ResponsibleParentScheduler
			default:
				f.Responsible = ports.ResponsibleNone
			}
		}
		raw, _ := json.Marshal([]any{p.Task.ID, f.TaskID, f.RunID, f.Generation, p.Epoch, kind, e.signal(p, c),
			decision.Answer, f.Responsible, repairSignal})
		f.ID = string(Digest(raw))
		ApplyFollowThroughReceipt(&f.NoticeFollowThrough, p.FollowThrough[f.ID])
		f.Delivery = facts.Delivery
		for _, n := range p.Notifications {
			if n.FollowThrough == f.ID && n.FollowPhase == FollowThroughPhase(f.NoticeFollowThrough) && FollowThroughReminderCovers(n.Notice, f.NoticeFollowThrough) {
				d := NoticeDelivery(n.Notice, p.followThroughDestination(n.Notice.Origin.Kind))
				f.Reminder = &d
			} else if decision.Answer == "" && (p.Backend != "cluster" || facts.Decision == nil) &&
				n.Notice.Kind == kind && n.Member == f.member &&
				(p.noticeCurrent(n, now) || p.retainsDecisionDelivery(n, c, now)) &&
				(f.Delivery == nil || f.Delivery.At == nil || n.Notice.UpdatedAt.After(*f.Delivery.At)) {
				d := NoticeDelivery(n.Notice, p.followThroughDestination(n.Notice.Origin.Kind))
				f.Delivery, f.deliveryID = &d, n.Notice.ID
			}
		}
		rows = append(rows, f)
	}
	for _, c := range append(slices.Clone(p.Children), p.Final) {
		if c.Task.ID == "" {
			continue
		}
		class := parentactivity.Classify(c)
		var recovery *ports.NoticeRecovery
		if class.Revalidating {
			recovery = p.readRevalidation(c, "revalidation")
		} else {
			recovery = p.memberTransportRecovery(c)
		}
		kind, key := p.memberNotice(c)
		if c.RunID != nil && Equal(c.RunID, Get[*ports.RunID](p.Nodes[c.Task.ChildName], "resume_from")) &&
			(c.State == "retry_pending" || c.State == "resuming") {
			recovery = &ports.NoticeRecovery{State: "continuing"}
			kind = ports.NoticeParentBlocked
		} else if recovery != nil && (recovery.Next != nil || recovery.State == "retrying") {
			kind, key = ports.NoticeParentBlocked, "revalidation"
		} else if failures := p.ResumeLaunchFailures(c.Task.ChildName, c.RunID); failures > 0 {
			recovery = &ports.NoticeRecovery{State: "exhausted", Reason: ports.ErrLaunchFailed, Failures: failures, Limit: failures}
		}
		if kind != "" {
			add(c, kind, key != "" && c.State != "integration_conflict", recovery)
		}
	}
	if kind := p.aggregateNoticeKind(); kind != "" && len(rows) == 0 {
		add(ports.ChildSnapshot{}, kind, false, nil)
	}
	return rows
}

// Expiry limits authority to act on a question. The exact sent receipt is
// still evidence of delivery if its member, decision and destination match.
func (p Parent) retainsDecisionDelivery(n ParentNotification, c ports.ChildSnapshot, now time.Time) bool {
	if n.Decision == "" || n.Decision == "unconfirmed" || n.Decision == "invalid" || n.answered ||
		n.Notice.State != ports.NoticeSent && n.Notice.State != ports.NoticeUnknown ||
		!p.noticeRouteCurrent(n) || n.MemberID != c.Task.ID || n.Generation != c.Generation || !Equal(n.RunID, c.RunID) {
		return false
	}
	o := p.boundDecisionObservation(n.Member, c.RunID, c.Generation)
	return o.ObservedAt != nil && !now.Before(*o.ObservedAt) &&
		p.currentDecision(n.Member, c.RunID, c.Generation, *o.ObservedAt) == n.Decision &&
		n.Signal == p.exceptionEvidence(n.Notice.Kind, c, false, *o.ObservedAt).signal(p, c)
}

// Consult the controller's acknowledged answer command independently of
// channel and notification state, including after a question notice was sent.
func (p *Parent) CheckFollowThroughAnswers(closed func(ParentNotification, ports.RequestID) (bool, *time.Time, error)) error {
	for _, c := range append(slices.Clone(p.Children), p.Final) {
		if c.State != "waiting_input" && !(c.State == "blocked" && Get[ports.ErrorCode](p.Nodes[c.Task.ChildName], "error") == "REVIEW_CHANGES_REQUESTED") {
			continue
		}
		o := p.boundDecisionObservation(c.Task.ChildName, c.RunID, c.Generation)
		if len(o.Questions) == 0 {
			continue
		}
		d := &FollowThroughDecision{}
		n := ParentNotification{Member: c.Task.ChildName, MemberID: c.Task.ID, Generation: c.Generation, RunID: c.RunID, Epoch: p.Epoch}
		for _, q := range o.Questions {
			if c.State == "blocked" && q != o.ReviewBudgetID {
				continue
			}
			resolved, at, err := closed(n, q)
			if err != nil {
				return err
			}
			if resolved {
				d.answered = append(d.answered, q)
				if d.Answer == "" || at != nil && (d.AnsweredAt == nil || at.After(*d.AnsweredAt)) {
					d.Answer, d.AnsweredAt = q, at
				}
			} else {
				d.Questions = append(d.Questions, q)
			}
		}
		if d.Answer != "" {
			if len(d.Questions) > 0 {
				d.Answer = ""
			}
			if p.FollowThroughFacts == nil {
				p.FollowThroughFacts = make(map[ports.TaskID]FollowThroughFacts)
			}
			p.FollowThroughFacts[c.Task.ID] = FollowThroughFacts{Decision: d}
		}
	}
	return nil
}

func (p Parent) memberTransportRecovery(c ports.ChildSnapshot) *ports.NoticeRecovery {
	proof := Get[ports.MemberNoticeRecovery](p.Nodes[c.Task.ChildName], "notice_transport_recovery")
	if proof.Run == "" || !Equal(c.RunID, &proof.Run) || proof.Generation != c.Generation || proof.Receipt.Event <= 0 {
		return nil
	}
	switch proof.Receipt.State {
	case "scheduled", "retrying":
		if c.State == "running" {
			return &proof.Receipt
		}
	case "exhausted":
		if c.State == "blocked" && proof.Receipt.Reason == Get[ports.ErrorCode](p.Nodes[c.Task.ChildName], "error") {
			return &proof.Receipt
		}
	}
	return nil
}

func (p Parent) onlyRecoveringMembers() bool {
	running := false
	for _, c := range append(slices.Clone(p.Children), p.Final) {
		if c.State == "running" {
			running = true
			if p.memberTransportRecovery(c) == nil {
				return false
			}
		}
	}
	return running
}

// NoticeHandlingReference tells an originating controller which run to match
// before it uses the current occurrence from status.
func (p Parent) NoticeHandlingReference(c ports.ChildSnapshot) string {
	if c.RunID == nil {
		return fmt.Sprintf(" 控制代次 %d。请先核对当前处置实例。", p.Epoch)
	}
	return fmt.Sprintf(" 运行 %s，成员代次 %d，控制代次 %d。请先核对当前处置实例。", *c.RunID, c.Generation, p.Epoch)
}

func (p Parent) readRevalidation(c ports.ChildSnapshot, key string) *ports.NoticeRecovery {
	var reading struct {
		Next       *time.Time        `json:"next"`
		Failures   int               `json:"failures"`
		Last       ports.ErrorCode   `json:"last_error"`
		Run        *ports.RunID      `json:"run_id"`
		Generation *ports.Generation `json:"generation"`
		Product    ports.ProductID   `json:"product_id"`
	}
	if json.Unmarshal(p.Nodes[c.Task.ChildName][key], &reading) != nil || reading.Failures <= 0 {
		return nil
	}
	limit := p.Definition.Spec.Contract.MaxAttempts
	for _, def := range p.Definition.Children {
		if def.Name == c.Task.ChildName {
			limit = def.Spec.Contract.MaxAttempts
			break
		}
	}
	state := "blocked"
	if key == "last_revalidation" {
		if c.Artifact == nil || c.RunID == nil || !Equal(reading.Run, c.RunID) ||
			!Equal(reading.Generation, &c.Generation) || reading.Product != c.Artifact.ProductID {
			return nil
		}
		state, reading.Next = "resolved", nil
	} else if reading.Next != nil {
		state = "scheduled"
	} else if limit > 0 && reading.Failures >= limit {
		state = "exhausted"
	}
	if !parentNoticeCode.MatchString(string(reading.Last)) {
		reading.Last = ""
	}
	return &ports.NoticeRecovery{State: state, Reason: reading.Last, Failures: reading.Failures, Limit: limit,
		Remaining: max(0, limit-reading.Failures), Next: reading.Next}
}

func (p Parent) followThroughDestination(origin string) string {
	if origin == "dsh" {
		return "origin_dsh_inbox"
	}
	return "origin_codex"
}

func (p Parent) currentFollowThroughNotice(n ParentNotification, now time.Time) *ports.NoticeFollowThrough {
	for _, row := range p.followThrough(now) {
		f := row.NoticeFollowThrough
		phase := FollowThroughPhase(f)
		if phase != "" && phase == n.FollowPhase && f.ID == n.FollowThrough && row.member == n.Member &&
			Equal(f.RunID, n.RunID) && (n.Member == "" && n.MemberID == "" ||
			n.MemberID == f.TaskID && Equal(f.Generation, &n.Generation)) &&
			(n.Notice.DedupeKey == FollowThroughKey("parent-follow-through:", f, phase)) {
			return &f
		}
	}
	return nil
}

func (p Parent) FollowThroughStatus(now time.Time) []ports.NoticeFollowThrough {
	var out []ports.NoticeFollowThrough
	current := make(map[string]bool)
	for _, f := range p.followThrough(now) {
		out = append(out, f.NoticeFollowThrough)
		current[f.ID] = true
	}
	for _, retained := range p.FollowThrough {
		if current[retained.ID] {
			continue
		}
		retained.Current, retained.State, retained.Responsible = false, ports.FollowSuperseded, ports.ResponsibleNone
		retained = p.resolveFollowThrough(retained)
		out = append(out, retained)
	}
	for _, c := range append(slices.Clone(p.Children), p.Final) {
		if c.State != "passed" || c.RunID == nil || p.FollowThroughExcluded[c.Task.ID] {
			continue
		}
		if recovery := p.readRevalidation(c, "last_revalidation"); recovery != nil {
			f := ports.NoticeFollowThrough{ExecutionBinding: ports.ExecutionBinding{TaskID: c.Task.ID, RunID: c.RunID, Generation: &c.Generation},
				ParentID: &p.Task.ID, Epoch: &p.Epoch, Recovery: recovery, Reason: recovery.Reason}
			raw, _ := json.Marshal([]any{p.Task.ID, c.Task.ID, c.RunID, c.Generation, p.Epoch, c.Artifact.ProductID, "revalidation"})
			f.ID = string(Digest(raw))
			f = p.resolveFollowThrough(f)
			if f.State == ports.FollowResolved {
				out = append(out, f)
			}
		}
	}
	slices.SortFunc(out, func(a, b ports.NoticeFollowThrough) int {
		if a.Current != b.Current {
			if a.Current {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func (p Parent) resolveFollowThrough(f ports.NoticeFollowThrough) ports.NoticeFollowThrough {
	if f.Resolution != nil {
		f.State, f.Responsible = ports.FollowResolved, ports.ResponsibleNone
		return f
	}
	if p.Stop || !Equal(f.Epoch, &p.Epoch) || p.FollowThroughExcluded[f.TaskID] {
		return f
	}
	for _, c := range append(slices.Clone(p.Children), p.Final) {
		member := c.Task.ID == f.TaskID && Equal(f.Generation, &c.Generation)
		root := f.TaskID == p.Task.ID && p.Status == "completed" && c.Task.ID == p.Final.Task.ID
		if (member || root) && c.State == "passed" && c.Artifact != nil &&
			Equal(&c.Artifact.RunID, c.RunID) && c.Artifact.TaskID == c.Task.ID && c.Artifact.Generation == c.Generation {
			f.State, f.Current, f.Responsible = ports.FollowResolved, false, ports.ResponsibleNone
			f.Resolution = &ports.ExecutionProductBinding{
				ExecutionBinding: ports.ExecutionBinding{TaskID: c.Task.ID, RunID: c.RunID, Generation: &c.Generation},
				ProductID:        c.Artifact.ProductID,
			}
			break
		}
	}
	return f
}

func (p *Parent) AcknowledgeFollowThrough(actor ports.PrincipalID, req ports.ReceiptAckRequest, now time.Time) (ports.ConsumerPosition, bool, error) {
	out := ports.ConsumerPosition{ParentID: p.Task.ID, Principal: actor}
	if p.Mirror || p.Task.Owner != actor || req.ParentID != p.Task.ID {
		return out, false, Error(ports.ErrForbidden)
	}
	for _, row := range p.followThrough(now) {
		if row.ID != req.FollowThrough.Occurrence {
			continue
		}
		f := row.NoticeFollowThrough
		changed, err := AdvanceFollowThrough(&f, *req.FollowThrough, now)
		if err != nil {
			return out, false, err
		}
		out.FollowThrough = &f
		if changed {
			if p.FollowThrough == nil {
				p.FollowThrough = make(map[string]ports.NoticeFollowThrough)
			}
			p.FollowThrough[f.ID] = f
		}
		return out, changed, nil
	}
	return out, false, Error(ports.ErrStaleRequest)
}

func (p *Parent) CaptureFollowThrough(now time.Time, interval time.Duration) bool {
	origin := p.noticeOrigin()
	if origin.SessionID == nil {
		return false
	}
	changed := false
	for _, f := range p.followThrough(now) {
		phase := FollowThroughReminder(f.NoticeFollowThrough, now, interval)
		if phase == "" || f.Reminder != nil {
			continue
		}
		key := FollowThroughKey("parent-follow-through:", f.NoticeFollowThrough, phase)
		id := ports.NoticeID("notice-" + string(Digest([]byte(key)))[:32])
		if _, exists := p.Notifications[id]; exists {
			continue
		}
		n := ParentNotification{Member: f.member, Owner: p.Task.Owner, Epoch: p.Epoch,
			RunID: f.RunID, FollowThrough: f.ID, FollowPhase: phase, FollowInterval: interval}
		if f.member != "" {
			n.MemberID, n.Generation = f.TaskID, *f.Generation
		}
		n.Notice = ports.Notification{ID: id, TaskID: p.Task.ID, Kind: ports.NoticeParentFollowUp, RelatedKind: f.kind, DedupeKey: key,
			Origin: origin, Target: origin.SessionID, Repository: p.noticeRepository(f.member),
			Body: FollowThroughMessage(f.NoticeFollowThrough, phase), State: ports.NoticePending, CreatedAt: now, UpdatedAt: now}
		if origin.Kind == "dsh" {
			n.Notice.State = ports.NoticeAvailable
		}
		if p.Notifications == nil {
			p.Notifications = make(map[ports.NoticeID]ParentNotification)
		}
		p.Notifications[id], changed = n, true
	}
	return changed
}
