package record

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
)

const ParentNoticeField = "go_parent_exception_outbox"

var (
	noticeUUID       = regexp.MustCompile(`(?i)^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	parentNoticeCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,79}$`)
)

type ParentNotification struct {
	Notice         ports.Notification
	Owner          ports.PrincipalID
	Member         string
	MemberID       ports.TaskID
	Generation     ports.Generation
	RunID          *ports.RunID `json:",omitempty"`
	Epoch          ports.Epoch
	Token          string
	Expires        time.Time
	Attempt        string
	Started        time.Time
	Wakeup         string          `json:",omitempty"`
	Decision       string          `json:",omitempty"`
	Signal         ports.SHA256    `json:",omitempty"`
	answered       bool            // Transaction-local overlay. Never rewrite the scheduler observation.
	RepairReason   ports.ErrorCode `json:",omitempty"`
	Progress       *ParentProgress `json:",omitempty"`
	FollowThrough  string          `json:",omitempty"`
	FollowPhase    string          `json:",omitempty"`
	FollowInterval time.Duration   `json:",omitempty"`
	// Bound once when an old aggregate receipt matches the current member facts.
	ProgressBaseline ports.SHA256 `json:",omitempty"`
}

// A malformed decision cannot justify a new prompt. Keep the original body
// and delivery binding readable so an existing attempt can still settle.
func (n *ParentNotification) UnmarshalJSON(raw []byte) error {
	type wire ParentNotification
	var row struct {
		wire
		Decision json.RawMessage
		Signal   json.RawMessage
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		return err
	}
	*n = ParentNotification(row.wire)
	if len(row.Decision) > 0 && (row.Decision[0] != '"' || json.Unmarshal(row.Decision, &n.Decision) != nil) {
		n.Decision = "invalid"
	}
	if len(row.Signal) > 0 && (row.Signal[0] != '"' || json.Unmarshal(row.Signal, &n.Signal) != nil) {
		n.Signal = "invalid"
	}
	return nil
}

type ParentProgress struct {
	Created time.Time
	Samples []ports.MemberActivity `json:",omitempty"`
}

func parentNotificationKind(state string) ports.NoticeKind {
	switch state {
	case "blocked", "integration_conflict":
		return ports.NoticeParentBlocked
	case "waiting_input", "awaiting_acceptance":
		return ports.NoticeParentInput
	case "unknown":
		return ports.NoticeParentUnknown
	default:
		return ""
	}
}

func acceptedMember(c ports.ChildSnapshot) bool {
	return c.State == "awaiting_acceptance" && c.Approval != nil && c.Artifact != nil &&
		c.Manifest != nil && c.RunID != nil && c.Approval.ProductID == c.Artifact.ProductID &&
		c.Approval.RunID == *c.RunID && c.Approval.Generation == c.Generation && c.Approval.InputSHA256 == c.Manifest.Digest
}

// ResumeLaunchFailures identifies a scheduler failure on the prior run's
// checkpoint. The scheduler retains that run when no new dispatch was issued.
func (p Parent) ResumeLaunchFailures(member string, run *ports.RunID) int {
	node := p.Nodes[member]
	if run == nil || !Equal(run, Get[*ports.RunID](node, "run_id")) || !Equal(run, Get[*ports.RunID](node, "resume_from")) ||
		Get[string](node, "state") != "blocked" || Get[ports.ErrorCode](node, "error") != ports.ErrLaunchFailed {
		return 0
	}
	return Get[int](node, "launch_attempts")
}

// Parent-owned blockers have no corresponding worker notification. Key them
// by the checkpoint occurrence, including repeated failures on the same run.
func (p Parent) memberNotice(c ports.ChildSnapshot) (ports.NoticeKind, string) {
	if acceptedMember(c) {
		return "", ""
	}
	class := parentactivity.Classify(c)
	if class.Category == "waiting_dependencies" || class.RetryAt != nil {
		return "", ""
	}
	if class.Revalidating || (class.Category == "blocked" && (c.State == "invalidating" || c.State == "resetting" || c.State == "invalidated")) {
		node := p.Nodes[c.Task.ChildName]
		key := fmt.Sprintf("parent-observation:%s:%s:%d:%d:%s", p.Task.ID, c.Task.ID, c.Generation, p.Epoch,
			Digest(node["state_at"]))
		if c.RunID != nil {
			key += ":" + string(*c.RunID)
		}
		return ports.NoticeParentBlocked, key
	}
	if p.Backend == "cluster" && c.State == "running" && c.RunID != nil {
		observed := Get[ports.ActionObservation](p.Nodes[c.Task.ChildName], "action_items")
		if Equal(observed.RunID, c.RunID) && Equal(observed.Generation, &c.Generation) && len(observed.Questions) != 0 {
			return ports.NoticeParentInput, ""
		}
	}
	return parentNotificationKind(c.State), ""
}

func (p Parent) noticeOrigin() ports.SubmissionOrigin {
	origin := Get[[]*string](p.State, "origin")
	if p.Mirror || p.Task.Owner == "" || (p.Backend != "local" && p.Backend != "cluster") ||
		len(origin) != 2 || origin[0] == nil || origin[1] == nil {
		return ports.SubmissionOrigin{}
	}
	kind, id := *origin[0], *origin[1]
	if kind == "codex" && noticeUUID.MatchString(id) || kind == "dsh" && ports.DSHSessionID(id).Valid() {
		return ports.SubmissionOrigin{Kind: kind, SessionID: origin[1]}
	}
	return ports.SubmissionOrigin{}
}

// ParentSubmissionOrigin reads the admission binding, including a Codex origin
// with no verified session. Callers must keep this value private.
func ParentSubmissionOrigin(p ports.ParentSnapshot) ports.SubmissionOrigin {
	state := Get[Object](Object{"checkpoint": p.Document}, "checkpoint")
	origin := Get[[]*string](state, "origin")
	if p.Mirror || len(origin) != 2 || origin[0] == nil {
		return ports.SubmissionOrigin{}
	}
	return ports.SubmissionOrigin{Kind: *origin[0], SessionID: origin[1]}
}

func (p Parent) takeoverKey(child ports.ChildSnapshot, now time.Time) string {
	if child.State != "running" || child.RunID == nil || p.Status != "running" {
		return ""
	}
	a := Get[ports.WorkerActivity](p.Nodes[child.Task.ChildName], "worker_activity")
	if a.TakeoverAlert == "" || !a.Binds(child.Task.ID, *child.RunID, child.Generation, now) {
		return ""
	}
	return fmt.Sprintf("parent-stall:%s:%s:%d:%d:%s:%s", p.Task.ID, child.Task.ID, child.Generation, p.Epoch, *child.RunID, a.TakeoverAlert)
}

func (p Parent) noticeRouteCurrent(n ParentNotification) bool {
	origin := p.noticeOrigin()
	return !p.Stop && p.Status != "completed" && p.Status != "stopped" && origin.SessionID != nil &&
		Equal(origin.SessionID, n.Notice.Target) && Equal(origin.SessionID, n.Notice.Origin.SessionID) &&
		n.Notice.Origin.Kind == origin.Kind && n.Notice.TaskID == p.Task.ID && n.Owner == p.Task.Owner &&
		n.Epoch == p.Epoch && n.Notice.Repository == p.noticeRepository(n.Member)
}

func (p Parent) noticeCurrent(n ParentNotification, now time.Time) bool {
	if !p.noticeRouteCurrent(n) {
		return false
	}
	if n.Notice.Kind == ports.NoticeProgress {
		origin := p.noticeOrigin()
		subject, _ := ports.ProgressSubject(n.Notice.DedupeKey, now)
		return n.Member == "" && p.Status == "running" && origin.Kind == "codex" && subject == string(p.Task.ID) && !p.onlyRecoveringMembers()
	}
	if n.Notice.Kind == ports.NoticeParentFollowUp {
		return p.currentFollowThroughNotice(n, now) != nil
	}
	if n.Member == "" {
		// An aggregate notice is used only for a parent-level exception.
		return n.MemberID == "" && n.Generation == 0 && n.RunID == nil && p.aggregateNoticeKind() == n.Notice.Kind &&
			p.exceptionCurrent(n, ports.ChildSnapshot{}, now)
	}
	child := p.Final
	if n.Member != Final {
		index := slices.IndexFunc(p.Children, func(c ports.ChildSnapshot) bool { return c.Task.ChildName == n.Member })
		if index < 0 {
			return false
		}
		child = p.Children[index]
	}
	if n.Notice.Kind == ports.NoticeWatchdog {
		return n.Notice.DedupeKey != "" && p.noticeOrigin().Kind == "codex" && child.Task.ID == n.MemberID &&
			child.Generation == n.Generation && Equal(child.RunID, n.RunID) && p.takeoverKey(child, now) == n.Notice.DedupeKey
	}
	kind, key := p.memberNotice(child)
	if child.Task.ID != n.MemberID || child.Generation != n.Generation ||
		!Equal(child.RunID, n.RunID) || kind != n.Notice.Kind {
		return false
	}
	if p.FollowThroughExcluded[child.Task.ID] && p.ResumeLaunchFailures(child.Task.ChildName, child.RunID) > 0 {
		return false
	}
	if key != "" || strings.HasPrefix(n.Notice.DedupeKey, "parent-observation:") {
		return (key == n.Notice.DedupeKey || key != "" && strings.HasPrefix(n.Notice.DedupeKey, key+":signal:")) &&
			p.exceptionCurrent(n, child, now)
	}
	if p.Backend == "local" && (child.State == "integration_conflict" || strings.HasPrefix(n.Notice.DedupeKey, "parent-conflict:")) {
		repair := CurrentConflictRepair(p.Task.ID, child, p.Nodes[n.Member])
		return p.conflictNoticeEligible(child, repair) && repair.Key == n.Notice.DedupeKey && repair.Reason == n.RepairReason
	}
	if !p.exceptionCurrent(n, child, now) {
		return false
	}
	if child.State == "waiting_input" || n.Decision != "" {
		return !n.answered && n.Decision != "invalid" && p.currentDecision(n.Member, child.RunID, child.Generation, now) == n.Decision
	}
	return true
}

func (p Parent) exceptionCurrent(n ParentNotification, child ports.ChildSnapshot, now time.Time) bool {
	if n.Signal == "" {
		return true // Historical row retains its original fences.
	}
	return n.Signal == p.exceptionEvidence(n.Notice.Kind, child, strings.HasPrefix(n.Notice.DedupeKey, "parent-observation:"), now).signal(p, child)
}

// CheckNoticeAnswers closes the interval between an authoritative answer and
// the next scheduler observation. Use the outbox transaction at Claim and
// Begin, or the authorized inbox read snapshot. A started intent belongs to
// Finish even if its question has since closed.
func (p *Parent) CheckNoticeAnswers(only ports.NoticeID, closed func(ParentNotification, ports.RequestID) (bool, error)) error {
	for id, n := range p.Notifications {
		if only != "" && only != id || n.Attempt != "" || n.RunID == nil || n.Decision == "" || n.Decision == "unconfirmed" {
			continue
		}
		switch n.Notice.State {
		case ports.NoticePending, ports.NoticeClaimed, ports.NoticeAvailable:
		default:
			continue
		}
		var o ports.ActionObservation
		if json.Unmarshal(p.Nodes[n.Member]["action_items"], &o) != nil || !Equal(o.RunID, n.RunID) || !Equal(o.Generation, &n.Generation) {
			continue // noticeCurrent also rejects a missing or replaced observation.
		}
		for _, q := range o.Questions {
			if n.Decision == "budget" && q != o.ReviewBudgetID {
				continue
			}
			resolved, err := closed(n, q)
			if err != nil {
				return err
			}
			if resolved {
				n.answered = true
				p.Notifications[id] = n
				break
			}
		}
	}
	return nil
}

func (p Parent) boundDecisionObservation(name string, run *ports.RunID, generation ports.Generation) ports.ActionObservation {
	node := p.Nodes[name]
	var o ports.ActionObservation
	if run == nil || *run == "" || json.Unmarshal(node["action_items"], &o) != nil ||
		!Equal(o.RunID, run) || !Equal(o.Generation, &generation) || o.ObservedAt == nil {
		return ports.ActionObservation{}
	}
	return o
}

func (p Parent) decisionObservation(name string, run *ports.RunID, generation ports.Generation, now time.Time) ports.ActionObservation {
	o := p.boundDecisionObservation(name, run, generation)
	if o.ObservedAt == nil || now.Before(*o.ObservedAt) || now.Sub(*o.ObservedAt) > ports.ActionObservationTTL {
		return ports.ActionObservation{}
	}
	return o
}

func (p Parent) currentDecision(name string, run *ports.RunID, generation ports.Generation, now time.Time) string {
	o := p.decisionObservation(name, run, generation, now)
	if Get[string](p.Nodes[name], "state") == "waiting_input" && len(o.Questions) > 0 {
		if topic := Get[string](p.Nodes[name], "notice_topic"); len(o.Questions) == 1 && notice.ValidDecisionTopic(topic) {
			return topic
		}
		return "input"
	}
	if o.ReviewBudgetID != "" && slices.Contains(o.Questions, o.ReviewBudgetID) {
		return "budget"
	}
	return "unconfirmed"
}

type parentExceptionEvidence struct {
	phase     string
	code      ports.ErrorCode
	facts     ports.NoticeEvidence
	opened    *time.Time
	product   ports.ProductID
	questions []ports.RequestID
	guidance  *ports.HostCheckGuidance
}

func (e parentExceptionEvidence) signal(p Parent, child ports.ChildSnapshot) ports.SHA256 {
	origin := p.noticeOrigin()
	input := []any{p.Task.Owner, origin.Kind, origin.SessionID, p.noticeRepository(child.Task.ChildName),
		e.phase, e.code, e.opened, e.product, notice.BlockerSignal(e.code, e.facts), e.facts.Decision, e.questions}
	if g := e.guidance; g != nil {
		input = append(input, notice.HostCheckSignal(*g)...)
	}
	raw, _ := json.Marshal(input)
	return Digest(raw)
}

func (p Parent) exceptionEvidence(kind ports.NoticeKind, child ports.ChildSnapshot, observation bool, now time.Time) parentExceptionEvidence {
	name, run, gen := child.Task.ChildName, child.RunID, child.Generation
	node := p.Nodes[name]
	phase, reason := Get[string](node, "state"), Get[string](node, "error")
	if phase == "" {
		phase = child.State
	}
	if name == "" {
		node = p.State
		phase, reason = string(p.Status), Get[string](p.State, "reason")
	}
	if !parentNoticeCode.MatchString(reason) {
		switch kind {
		case ports.NoticeParentBlocked:
			reason = "BLOCKED"
		case ports.NoticeParentUnknown:
			reason = string(ports.ErrExecutionUnknown)
		default:
			reason = "HUMAN_REQUIRED"
		}
	}
	code := ports.ErrorCode(reason)
	launchExhausted := p.ResumeLaunchFailures(name, run) > 0
	e := parentExceptionEvidence{phase: phase, code: code, opened: Get[*time.Time](node, "state_at"),
		facts: MemberNoticeEvidence(node, run, gen, code)}
	if observation || launchExhausted {
		e.facts = CheckpointFacts(node, phase, code)
	}
	if kind == ports.NoticeParentBlocked && !launchExhausted {
		if g := Get[*ports.HostCheckGuidance](node, "host_check_guidance"); g.BindsRun(run) && g.Phase != "" {
			e.guidance = new(g.At(now))
		}
	}
	if name != "" && (phase == "waiting_input" || e.facts.ReviewBudget) {
		o := p.decisionObservation(name, run, gen, now)
		e.facts.Decision = p.currentDecision(name, run, gen, now)
		e.facts.ReviewBudget = e.facts.ReviewBudget && e.facts.Decision == "budget"
		switch e.facts.Decision {
		case "budget":
			e.questions = []ports.RequestID{o.ReviewBudgetID}
		case "unconfirmed":
		default:
			e.questions = slices.Clone(o.Questions)
			slices.Sort(e.questions)
			e.questions = slices.Compact(e.questions)
		}
	}
	if phase == "awaiting_acceptance" && child.Artifact != nil && run != nil && child.Artifact.RunID == *run {
		e.product = child.Artifact.ProductID
	}
	return e
}

func (p Parent) conflictNoticeEligible(c ports.ChildSnapshot, repair ConflictRepair) bool {
	return (repair.Terminal() || repair.Reason == RepairCleanupUnknown) && !repair.CanReopen(p.Task.ID) && p.conflictRepairBound(c, repair)
}

func (p Parent) conflictRepairBound(c ports.ChildSnapshot, repair ConflictRepair) bool {
	if c.Manifest == nil || c.Manifest.Digest == "" || repair.Key == "" || repair.Epoch != p.Epoch ||
		repair.Manifest != c.Manifest.Digest || repair.Owner != p.Task.Owner || repair.Spec != p.SpecDigest {
		return false
	}
	for _, pin := range c.Manifest.Dependencies {
		source, err := p.Child(pin.ChildName)
		if err != nil || source.State != "passed" || source.Artifact == nil ||
			pin.TaskID != source.Artifact.TaskID || pin.RunID != source.Artifact.RunID || pin.ProductID != source.Artifact.ProductID ||
			pin.Commit != source.Artifact.Commit || pin.Tree != source.Artifact.Tree || pin.Generation != source.Generation {
			return false
		}
	}
	return true
}

func (p Parent) aggregateNoticeKind() ports.NoticeKind {
	for _, c := range append(append([]ports.ChildSnapshot{}, p.Children...), p.Final) {
		if kind, _ := p.memberNotice(c); kind != "" {
			return ""
		}
	}
	if p.Status == "waiting_input" {
		// A decision can commit before the scheduler advances the stage.
		// Never replace a resolved member prompt with an aggregate prompt.
		for _, c := range append(slices.Clone(p.Children), p.Final) {
			if acceptedMember(c) {
				return ""
			}
		}
	}
	return parentNotificationKind(string(p.Status))
}

func (p Parent) noticeRepository(member string) ports.Repository {
	if bound := p.Definition.NotificationRepository(member); bound.Root != "" {
		return bound
	}
	return p.Task.Repository
}

// MemberNoticeEvidence rejects a checkpoint from a previous run, generation
// or parent-side state change, including recovery and invalidation.
func MemberNoticeEvidence(node Object, run *ports.RunID, generation ports.Generation, reason ports.ErrorCode) ports.NoticeEvidence {
	var state, outcome string
	var pinned ports.RunID
	var version *ports.Generation
	var settled, current ports.ErrorCode
	if run == nil || json.Unmarshal(node["state"], &state) != nil || state != "blocked" ||
		json.Unmarshal(node["run_outcome"], &outcome) != nil || outcome != "blocked" ||
		json.Unmarshal(node["run_error"], &settled) != nil || settled != reason ||
		json.Unmarshal(node["error"], &current) != nil || current != reason ||
		json.Unmarshal(node["run_id"], &pinned) != nil || pinned != *run ||
		json.Unmarshal(node["generation"], &version) != nil || version == nil || *version != generation {
		return ports.NoticeEvidence{}
	}
	return notice.ReadObservation(node["notice_evidence"], run, generation, reason)
}

// CheckpointFacts describes parent-side product revalidation or cleanup. It does not
// change the last worker outcome or establish a new execution failure.
func CheckpointFacts(node Object, phase string, code ports.ErrorCode) ports.NoticeEvidence {
	f := ports.NoticeEvidence{Reason: code}
	switch phase {
	case "blocked":
		var check struct {
			Failures int    `json:"failures"`
			LastStep string `json:"last_step"`
		}
		if json.Unmarshal(node["revalidation"], &check) == nil && check.Failures > 0 {
			f.Checkpoint = "revalidation"
			if check.LastStep == "binding" || check.LastStep == "product_binding" || check.LastStep == "export_binding" || check.LastStep == "attempt" || code == ports.ErrBindingChanged {
				f.Checkpoint = "binding"
			}
		}
	case "invalidating", "resetting":
		f.Checkpoint = phase
		if phase == "invalidating" && Get[bool](node, "stop_recovery_pending") {
			f.Checkpoint = "recovery"
		}
	}
	return f
}

// CaptureParentNotifications is called only by a parent authority in the same
// transaction as the checkpoint change. There is no execution-ledger insert.
func (p *Parent) CaptureParentNotifications(codec ports.ContractCodec, now time.Time) {
	origin := p.noticeOrigin()
	if origin.SessionID == nil || p.Stop || p.Status == "completed" || p.Status == "stopped" {
		return
	}
	state := ports.NoticePending
	if origin.Kind == "dsh" {
		state = ports.NoticeAvailable
	}
	add := func(kind ports.NoticeKind, child ports.ChildSnapshot, reason, key string) {
		name, member, generation, run := child.Task.ChildName, child.Task.ID, child.Generation, child.RunID
		var repairReason ports.ErrorCode
		conflict := strings.HasPrefix(key, "parent-conflict:")
		if conflict {
			repairReason = ports.ErrorCode(reason)
		} else if key == "" {
			key = fmt.Sprintf("%s:%s:%s:%d:%d", kind, p.Task.ID, member, generation, p.Epoch)
			if run != nil {
				key += ":" + string(*run)
			}
		}
		id := ports.NoticeID("notice-" + string(Digest([]byte(key)))[:32])
		e := p.exceptionEvidence(kind, child, strings.HasPrefix(key, "parent-observation:"), now)
		var signal ports.SHA256
		if conflict {
			e.code = repairReason
		} else if kind != ports.NoticeWatchdog {
			signal = e.signal(*p, child)
			if e.facts.Decision == "unconfirmed" {
				for _, prior := range p.Notifications {
					if (prior.Notice.DedupeKey == key || strings.HasPrefix(prior.Notice.DedupeKey, key+":signal:")) &&
						prior.Decision != "" && prior.Decision != "unconfirmed" &&
						Equal(prior.Notice.Target, origin.SessionID) && prior.Owner == p.Task.Owner {
						return // A closed or stale observation does not open a new question.
					}
				}
			}
			old, legacy := p.Notifications[id]
			if legacy && (old.Signal == "" || old.Signal == signal) && old.Decision == e.facts.Decision &&
				old.Owner == p.Task.Owner && old.Notice.Repository == p.noticeRepository(name) &&
				old.Notice.Origin.Kind == origin.Kind && Equal(old.Notice.Target, origin.SessionID) {
				old.Signal = signal
				p.Notifications[id] = old
				return
			}
			key += ":signal:" + string(signal)
			id = ports.NoticeID("notice-" + string(Digest([]byte(key)))[:32])
		}
		if old, exists := p.Notifications[id]; exists {
			if old.Attempt != "" || old.Epoch != p.Epoch {
				return
			}
			refresh := old.Decision != e.facts.Decision &&
				old.Member == name && old.MemberID == member && old.Generation == generation && Equal(old.RunID, run) &&
				old.Owner == p.Task.Owner && old.Notice.Kind == kind && old.Notice.Repository == p.noticeRepository(name) &&
				Equal(old.Notice.Target, origin.SessionID) && old.Notice.Origin.Kind == origin.Kind && Equal(old.Notice.Origin.SessionID, origin.SessionID)
			if repairReason == "" && !refresh {
				return
			}
			switch old.Notice.State {
			case ports.NoticeCancelled:
			case ports.NoticePending, ports.NoticeClaimed, ports.NoticeAvailable:
				if !refresh && old.RepairReason == repairReason {
					return
				}
			default:
				return
			}
		}
		body := notice.Parent(e.code, e.phase, name, p.Task.ID, member, e.facts)
		if e.guidance != nil {
			body += " " + e.guidance.Description()
		}
		if kind == ports.NoticeWatchdog {
			body = fmt.Sprintf("ATO 父任务 %s 的阶段 %s（子任务 %s）的 Worker 仍在运行，至少 30 分钟没有可确认的进展。已请求收尾，请查看父任务 status 并决定是否接管。", p.Task.ID, name, member)
		}
		body += p.NoticeHandlingReference(child)
		if p.Notifications == nil {
			p.Notifications = make(map[ports.NoticeID]ParentNotification)
		}
		p.Notifications[id] = ParentNotification{Owner: p.Task.Owner, Member: name, MemberID: member, Generation: generation, RunID: run, Epoch: p.Epoch, RepairReason: repairReason, Decision: e.facts.Decision, Signal: signal,
			Notice: ports.Notification{ID: id, TaskID: p.Task.ID, Kind: kind, DedupeKey: key, Body: body, Target: origin.SessionID,
				Origin: origin, Repository: p.noticeRepository(name), State: state, UpdatedAt: now}}
	}
	for _, c := range append(append([]ports.ChildSnapshot{}, p.Children...), p.Final) {
		if key := p.takeoverKey(c, now); key != "" && origin.Kind == "codex" {
			add(ports.NoticeWatchdog, c, ports.WatchdogStalled, key)
		}
		// Local Codex notices for observed member runs retain the execution-ledger path.
		if kind, key := p.memberNotice(c); kind != "" &&
			(key != "" || c.RunID == nil || p.Backend == "cluster" || origin.Kind == "dsh" || kind == ports.NoticeParentUnknown) {
			if p.Backend == "local" && c.State == "integration_conflict" {
				node := p.Nodes[c.Task.ChildName]
				repair := CurrentConflictRepair(p.Task.ID, c, node)
				if !repair.Terminal() && repair.Reason != RepairCleanupUnknown || c.Manifest == nil {
					continue
				}
				raw, err := codec.CanonicalJSON(c.Manifest.Document)
				if err != nil {
					continue
				}
				c.Manifest.Digest = Digest(raw)
				if p.conflictNoticeEligible(c, repair) && !p.retainedLegacyConflictNotice(c) {
					add(kind, c, string(repair.Reason), repair.Key)
				}
				continue
			}
			add(kind, c, "", key)
		}
	}
	if kind := p.aggregateNoticeKind(); kind != "" {
		add(kind, ports.ChildSnapshot{}, "", "")
	}
}

func (p Parent) retainedLegacyConflictNotice(child ports.ChildSnapshot) bool {
	for _, n := range p.Notifications {
		if n.Epoch == p.Epoch && n.MemberID == child.Task.ID && n.Generation == child.Generation &&
			n.Notice.Kind == ports.NoticeParentBlocked && !strings.HasPrefix(n.Notice.DedupeKey, "parent-conflict:") {
			switch n.Notice.State {
			case ports.NoticeUnknown, ports.NoticeSent, ports.NoticeMuted:
				return true
			}
		}
	}
	return false
}

func (p Parent) EncodeState() (string, error) {
	if len(p.Notifications) == 0 && len(p.BoardPhases) == 0 && len(p.TaskTimes) == 0 && len(p.FollowThrough) == 0 {
		return JSON(p.State)
	}
	state := make(Object, len(p.State))
	for key, value := range p.State {
		state[key] = value
	}
	outbox := Get[Object](state, "receipt_outbox")
	if _, exists := state["receipt_outbox"]; !exists {
		outbox = Object{}
		if len(p.Notifications) != 0 || len(p.FollowThrough) != 0 {
			// A progress notice may be due before the first child receipt.
			outbox = Object{"events": Document("[]"), "keys": Document("{}"), "consumers": Document("{}")}
		}
	}
	if outbox == nil {
		return "", Error(ports.ErrStateCorrupt)
	}
	if len(p.Notifications) != 0 {
		if err := outbox.Set(ParentNoticeField, p.Notifications); err != nil {
			return "", err
		}
	}
	if len(p.FollowThrough) != 0 {
		if err := outbox.Set(parentFollowThroughField, p.FollowThrough); err != nil {
			return "", err
		}
	}
	if len(p.BoardPhases) != 0 {
		if err := outbox.Set(BoardPhaseField, p.BoardPhases); err != nil {
			return "", err
		}
	}
	if len(p.TaskTimes) != 0 {
		if err := outbox.Set(dagTaskTimesField, p.TaskTimes); err != nil {
			return "", err
		}
	}
	if err := state.Set("receipt_outbox", outbox); err != nil {
		return "", err
	}
	return JSON(state)
}

func (n ParentNotification) binding() ports.SHA256 {
	fields := []any{n.Notice.ID, n.Notice.TaskID, n.Notice.Kind, n.Notice.DedupeKey, n.Notice.Target,
		n.Notice.Body, n.Owner, n.Member, n.MemberID, n.Generation, n.Epoch, n.Notice.Repository}
	if n.RunID != nil {
		fields = append(fields, n.RunID)
	}
	if n.Notice.RelatedKind != "" {
		fields = append(fields, n.Notice.RelatedKind)
	}
	if n.Wakeup != "" {
		fields = append(fields, n.Wakeup)
	}
	raw, _ := json.Marshal(fields)
	return Digest(raw)
}

type parentProgressWindow struct {
	key           string
	legacyReceipt ports.NoticeID
	checkpoint    ports.SHA256
}

func (p *Parent) progressWindow(created, now time.Time, interval time.Duration, mode ports.NotificationMode) (plan parentProgressWindow) {
	origin := p.noticeOrigin()
	if mode == ports.NotificationQuiet || origin.Kind != "codex" || p.Status != "running" || p.Stop || p.onlyRecoveringMembers() {
		return plan
	}
	window := ports.ProgressKey(string(p.Task.ID), created, now, interval)
	if window == "" {
		return plan
	}
	var legacy ports.SHA256
	if mode == ports.NotificationNormal {
		plan.checkpoint = p.progressCheckpoint()
		legacy = Digest([]byte(p.progressMilestone()))
	}
	plan.key, plan.legacyReceipt = ports.PlanProgressNotice(window, plan.checkpoint, func(yield func(ports.Notification) bool) {
		for _, n := range p.Notifications {
			if n.Owner != p.Task.Owner || n.Epoch != p.Epoch || n.Notice.Repository != p.noticeRepository("") {
				continue
			}
			// Old rows recorded when the attempt started without a capture time.
			if n.Notice.CreatedAt.IsZero() {
				n.Notice.CreatedAt = n.Started
			}
			if n.ProgressBaseline != "" {
				n.Notice.DedupeKey = ports.ProgressWindow(n.Notice.DedupeKey) + ":" + string(n.ProgressBaseline)
			}
			if !yield(n.Notice) {
				return
			}
		}
	}, origin.SessionID, legacy)
	return plan
}

func (p *Parent) ProgressDue(created, now time.Time, interval time.Duration, mode ports.NotificationMode) bool {
	plan := p.progressWindow(created, now, interval, mode)
	return plan.key != "" || plan.legacyReceipt != ""
}

type memberMilestone struct {
	Task       ports.TaskID
	Run        *ports.RunID
	Generation ports.Generation
	State      string
	Product    ports.ProductID
	Review     bool
}

func (p *Parent) progressCheckpoint() ports.SHA256 {
	member := func(c ports.ChildSnapshot) memberMilestone {
		m := memberMilestone{Task: c.Task.ID, State: parentactivity.Classify(c).Category}
		switch m.State {
		case "running", "completed", "waiting_human", "blocked", "stopped", "unknown":
			m.Run, m.Generation = c.RunID, c.Generation
			if c.Artifact != nil && c.RunID != nil && c.Artifact.RunID == *c.RunID &&
				c.Artifact.TaskID == c.Task.ID && c.Artifact.Generation == c.Generation {
				m.Product = c.Artifact.ProductID
			}
		default:
			m.State = "queued"
		}
		if m.State == "running" {
			if check := p.memberReview(c); check != nil {
				m.Review, m.Product = true, check.Product
			}
		}
		return m
	}
	children := make([]memberMilestone, 0, len(p.Children))
	for _, c := range p.Children {
		children = append(children, member(c))
	}
	slices.SortFunc(children, func(a, b memberMilestone) int { return cmp.Compare(a.Task, b.Task) })
	raw, _ := json.Marshal([]any{p.Epoch, children, member(p.Final)})
	return Digest(raw)
}

func (p *Parent) memberReview(child ports.ChildSnapshot) *ports.MemberNoticeCheck {
	check := Get[ports.MemberNoticeCheck](p.Nodes[child.Task.ChildName], "notice_check")
	if child.State != "running" || !check.Binds(child) {
		return nil
	}
	return &check
}

func (p *Parent) progressMilestone() string {
	summary := parentactivity.Summary(p.ParentSnapshot, nil, time.Time{})
	unknown := 0
	for _, child := range p.Children {
		if child.State == "unknown" {
			unknown++
		}
	}
	final := p.Final.State
	switch final {
	case "pending", "queued", "running", "awaiting_acceptance", "passed", "blocked", "stopped":
	default:
		final = "unknown"
	}
	body := fmt.Sprintf("ATO 父任务 %s。子任务已通过 %d/%d，运行 %d，排队 %d，受阻或待处理 %d，未知 %d。最终验收 %s。",
		p.Task.ID, summary.Passed, summary.ChildCount, summary.Running, summary.Queued, summary.Blocked-unknown, unknown, final)
	reviewing := 0
	for _, c := range p.Children {
		if p.memberReview(c) != nil {
			reviewing++
		}
	}
	if reviewing > 0 {
		body += fmt.Sprintf("%d 个子任务的本轮宿主检查通过，独立审阅结论待定。", reviewing)
	}
	if p.memberReview(p.Final) != nil {
		body += "最终验收的本轮宿主检查通过，独立审阅结论待定。"
	}
	return body
}

func (p *Parent) progressBody(progress ParentProgress, now time.Time, render ParentProgressRenderer) string {
	var checkpoint string
	if render != nil {
		checkpoint = render(p.ParentSnapshot, now)
		if checkpoint == "" {
			return ""
		}
	}
	summary := parentactivity.Summary(p.ParentSnapshot, progress.Samples, now)
	body := fmt.Sprintf("ATO 父任务 %s 已创建 %d 分钟。子任务 %d/%d 已通过，%d 项处于运行状态，%d 项排队，%d 项受阻。",
		p.Task.ID, int(now.Sub(progress.Created).Minutes()), summary.Passed, summary.ChildCount, summary.Running, summary.Queued, summary.Blocked)
	if summary.Stopped > 0 {
		body += fmt.Sprintf("%d 项已停止。", summary.Stopped)
	}
	if summary.FinalRunning {
		body += "当前正在最终验收。"
	}
	stageCounts := make(map[string]int)
	for _, member := range summary.Members {
		stageCounts[member.Stage]++
	}
	var stages []string
	for _, stage := range []struct{ key, label string }{
		{"implement", "执行"}, {"verify", "检查"}, {"review", "评审"}, {"host_finalization", "宿主收尾"},
	} {
		if count := stageCounts[stage.key]; count > 0 {
			stages = append(stages, fmt.Sprintf("%d 项%s", count, stage.label))
		}
	}
	if len(stages) > 0 {
		body += "已观察到的阶段为" + strings.Join(stages, "、") + "。"
	}
	if summary.FullRace+summary.Focused > 0 {
		body += fmt.Sprintf("观察到 %d 轮全量 race，%d 轮局部 Go 测试。", summary.FullRace, summary.Focused)
		if latest := parentactivity.LatestTest(summary); latest != nil {
			body += fmt.Sprintf("最近有事件的一轮已有 %d 个包通过。", *latest.PackagesPassed)
		}
	}
	if len(summary.Duplicate) > 0 {
		body += "同一工作树存在并行全量 race，请查看父任务 status。"
	}
	if receipts, err := p.outbox(); err == nil && len(receipts.Events) > 0 {
		var last ReceiptEvent
		if json.Unmarshal(receipts.Events[len(receipts.Events)-1], &last) == nil && last.At > 0 {
			body += fmt.Sprintf("最近父任务阶段回执时间 %s。", Time(last.At).UTC().Format(time.RFC3339))
		}
	}
	if checkpoint != "" {
		body += " " + checkpoint
	}
	return body
}

// CaptureProgress records one aggregate snapshot per due window on the owning authority.
func (p *Parent) CaptureProgress(created, now time.Time, interval time.Duration, mode ports.NotificationMode, render ParentProgressRenderer, samples ...ports.MemberActivity) bool {
	return p.captureProgress(p.progressWindow(created, now, interval, mode), created, now, render, samples)
}

func (p *Parent) captureProgress(plan parentProgressWindow, created, now time.Time, render ParentProgressRenderer, samples []ports.MemberActivity) bool {
	if plan.legacyReceipt != "" {
		row := p.Notifications[plan.legacyReceipt]
		row.ProgressBaseline = plan.checkpoint
		p.Notifications[plan.legacyReceipt] = row
	}
	if plan.key == "" {
		return false
	}
	key := plan.key
	id := ports.NoticeID("notice-" + string(Digest([]byte(key)))[:32])
	origin := p.noticeOrigin()
	progress := &ParentProgress{Created: created, Samples: samples[:min(len(samples), ports.ActivityMaxMembers)]}
	body := p.renderProgress(*progress, now, key, render)
	if body == "" {
		return false
	}
	if p.Notifications == nil {
		p.Notifications = make(map[ports.NoticeID]ParentNotification)
	}
	p.Notifications[id] = ParentNotification{Owner: p.Task.Owner, Epoch: p.Epoch, Progress: progress, Notice: ports.Notification{
		ID: id, Kind: ports.NoticeProgress, TaskID: p.Task.ID, DedupeKey: key, Target: origin.SessionID, Origin: origin,
		Repository: p.noticeRepository(""), Body: body, State: ports.NoticePending, CreatedAt: now, UpdatedAt: now,
	}}
	return true
}

func (p *Parent) renderProgress(progress ParentProgress, now time.Time, key string, render ParentProgressRenderer) string {
	checkpoint := ports.ProgressMilestone(key)
	if checkpoint == "" {
		return p.progressBody(progress, now, render)
	}
	body := p.progressMilestone()
	if p.progressCheckpoint() != checkpoint && Digest([]byte(body)) != checkpoint ||
		render != nil && render(p.ParentSnapshot, now) == "" {
		return ""
	}
	return body
}

type ParentProgressRenderer func(ports.ParentSnapshot, time.Time) string

type ParentProgressStore interface {
	ActiveParents(context.Context, *ports.TaskID, int) ([]ports.TaskID, error)
	SampleParentProgress(context.Context, ports.TaskID, time.Duration, ports.NotificationMode, ParentProgressRenderer, ...ports.ParentActivityReader) error
}

type ParentNoticeStore interface {
	PendingParentNotices(context.Context) ([]ports.Notification, error)
	WithParentNotice(context.Context, ports.TaskID, ports.NoticeID, bool, func(*Parent, bool, time.Time) (bool, error)) error
}

type ParentOutbox struct {
	Store  ParentNoticeStore
	Render ParentProgressRenderer
}

func (o ParentOutbox) Pending(ctx context.Context) ([]ports.Notification, error) {
	return o.Store.PendingParentNotices(ctx)
}

func (o ParentOutbox) Claim(ctx context.Context, n ports.Notification) (out *ports.NoticeClaim, err error) {
	err = o.Store.WithParentNotice(ctx, n.TaskID, n.ID, false, func(p *Parent, _ bool, now time.Time) (bool, error) {
		row, ok := p.Notifications[n.ID]
		if !ok || (row.Notice.State != ports.NoticePending && !(row.Notice.State == ports.NoticeClaimed && !now.Before(row.Expires))) {
			return false, nil
		}
		if row.Notice.Origin.Kind != "codex" || !p.noticeCurrent(row, now) {
			row.setState(ports.NoticeCancelled, now)
			p.Notifications[n.ID] = row
			return true, nil
		}
		token, err := ID("claim")
		if err != nil {
			return false, err
		}
		row.setState(ports.NoticeClaimed, now)
		row.Token, row.Expires = token, now.Add(5*time.Minute)
		p.Notifications[n.ID] = row
		out = &ports.NoticeClaim{Notice: row.Notice, Token: token, Binding: row.binding(), ExpiresAt: row.Expires}
		return true, nil
	})
	return
}

// CancelRevokedClaims consumes only pre-send claims. A receipt for an
// already issued attempt continues to bind to its original destination.
func (p *Parent) CancelRevokedClaims(policy ports.JSONDocument, now time.Time) (changed bool) {
	owner := PolicyPrincipal(policy, p.Task.Owner)
	for id, n := range p.Notifications {
		if n.Notice.Origin.Kind == "codex" && n.Notice.State == ports.NoticeClaimed &&
			!owner.OriginRegistered(n.Notice.Target, n.Notice.Kind) {
			n.setState(ports.NoticeCancelled, now)
			p.Notifications[id] = n
			changed = true
		}
	}
	return
}

func (n *ParentNotification) setState(state ports.NoticeState, now time.Time) {
	if n.Notice.Reason != nil && *n.Notice.Reason == ports.QueueOccupied {
		n.Notice.Reason = nil
	}
	n.Notice.State, n.Notice.UpdatedAt = state, now
	n.Token, n.Expires = "", time.Time{}
	if state != ports.NoticePending && state != ports.NoticeClaimed {
		n.Progress = nil
	}
}

func (n ParentNotification) claimed(c ports.NoticeClaim, now time.Time) bool {
	return n.Notice.State == ports.NoticeClaimed && n.Token != "" && n.Token == c.Token &&
		n.binding() == c.Binding && n.Expires.Equal(c.ExpiresAt) && now.Before(n.Expires)
}

func (o ParentOutbox) Begin(ctx context.Context, c ports.NoticeClaim, _ *ports.ParentNoticeWitness) (out *ports.NoticeAttempt, err error) {
	n := c.Notice
	if c.ControllerWakeup {
		ctx = context.WithValue(ctx, wakeupFenceKey{}, n.ID)
	}
	err = o.Store.WithParentNotice(ctx, n.TaskID, n.ID, true, func(p *Parent, allowed bool, now time.Time) (bool, error) {
		row, ok := p.Notifications[n.ID]
		if !ok || !row.claimed(c, now) {
			return false, nil
		}
		if !allowed || row.Notice.Origin.Kind != "codex" || !p.noticeCurrent(row, now) {
			row.setState(ports.NoticeCancelled, now)
			p.Notifications[n.ID] = row
			return true, nil
		}
		var wakeup string
		canWake := c.ControllerWakeup && !p.FollowThroughFacts[row.MemberID].OpenQuestion
		if row.Notice.Kind == ports.NoticeParentFollowUp {
			interval := c.StallInterval
			if interval == 0 && c.Mode == "" {
				interval = row.FollowInterval
			}
			current := p.currentFollowThroughNotice(row, now)
			if current == nil || FollowThroughReminder(*current, now, interval) != row.FollowPhase {
				// Delivery can start a later clock while the reminder is queued.
				// Release the claim without consuming the occurrence's key.
				row.setState(ports.NoticePending, now)
				p.Notifications[n.ID] = row
				return true, nil
			}
			if canWake {
				wakeup = ControllerWakeup(*current, row.Notice.Kind)
			}
		} else if canWake && (row.Signal != "" || row.RepairReason != "") {
			// Historical exceptions without incident evidence retain their text.
			wakeup = p.MemberWakeup(row.Notice.Kind, row.MemberID, row.RunID, row.Generation, row.Notice.ID, now)
		}
		attempt, err := ID("delivery")
		if err != nil {
			return false, err
		}
		if row.Progress != nil && row.Notice.Kind == ports.NoticeProgress {
			// Generation, run and freshness can change between capture and the
			// durable delivery fence. Use the current checkpoint at that fence.
			body := p.renderProgress(*row.Progress, now, row.Notice.DedupeKey, o.Render)
			if body == "" {
				row.setState(ports.NoticeCancelled, now)
				p.Notifications[n.ID] = row
				return true, nil
			}
			row.Notice.Body = body
			row.Progress = nil
		}
		row.setState(ports.NoticeUnknown, now)
		row.Attempt, row.Started, row.Wakeup = attempt, now, wakeup
		p.Notifications[n.ID] = row
		out = &ports.NoticeAttempt{Notice: DispatchNotice(row.Notice, wakeup), AttemptID: attempt, Binding: row.binding(), StartedAt: now}
		return true, nil
	})
	return
}

func (o ParentOutbox) Finish(ctx context.Context, a ports.NoticeAttempt, r ports.QueueReceipt) (out bool, err error) {
	n := a.Notice
	if n.Target == nil || r.AttemptID != a.AttemptID || r.Binding != a.Binding ||
		r.Target != *n.Target || !noticeUUID.MatchString(r.MessageID) || strings.EqualFold(r.MessageID, r.Target) {
		return false, Error(ports.ErrInvalidEvidence)
	}
	err = o.Store.WithParentNotice(ctx, n.TaskID, n.ID, false, func(p *Parent, _ bool, now time.Time) (bool, error) {
		row, ok := p.Notifications[n.ID]
		if !ok || row.Attempt == "" || row.Attempt != a.AttemptID ||
			row.Notice.Origin.Kind != "codex" || row.Notice.Target == nil || *row.Notice.Target != r.Target ||
			row.binding() != a.Binding || !row.Started.Equal(a.StartedAt) || (row.Wakeup != "" && row.Wakeup != n.Body) {
			return false, nil
		}
		message := strings.ToLower(r.MessageID)
		if row.Notice.State == ports.NoticeSent {
			out = row.Notice.ReceiptID != nil && *row.Notice.ReceiptID == message
			return false, nil
		}
		if row.Notice.State != ports.NoticeUnknown {
			return false, nil
		}
		row.setState(ports.NoticeSent, now)
		row.Notice.ReceiptID = &message
		row.Notice.Reason = nil
		p.Notifications[n.ID] = row
		out = true
		return true, nil
	})
	return
}

func (o ParentOutbox) DisposeBeforeSend(ctx context.Context, c ports.NoticeClaim, state ports.NoticeState, code *ports.ErrorCode) (out bool, err error) {
	switch state {
	case ports.NoticePending, ports.NoticeCancelled, ports.NoticeMuted, ports.NoticeUnsupported:
	default:
		return false, Error(ports.ErrUsage)
	}
	n := c.Notice
	err = o.Store.WithParentNotice(ctx, n.TaskID, n.ID, false, func(p *Parent, _ bool, now time.Time) (bool, error) {
		row, ok := p.Notifications[n.ID]
		if !ok || !row.claimed(c, now) {
			return false, nil
		}
		row.setState(state, now)
		row.Notice.Reason = code
		p.Notifications[n.ID] = row
		out = true
		return true, nil
	})
	return
}

func (o ParentOutbox) Enqueue(context.Context, ports.Notification) error {
	return Error(ports.ErrForbidden)
}

type ParentNoticeHistory interface {
	ParentNoticeHistory(context.Context, ports.TaskID) ([]map[string]any, error)
}

// ControllerNoticeHistory is the caller-filtered status projection. The
// private outbox retains its full receipts for authority reconciliation.
type ControllerNoticeHistory interface {
	ParentNoticeHistory(context.Context, ports.TaskID, ports.Caller) ([]map[string]any, error)
}

type ParentNoticeInbox interface {
	ReadParentNoticeInbox(context.Context, ports.TaskID, ports.Caller) ([]ports.ParentExceptionNotice, error)
}

func (p Parent) ReadNoticeInbox(c ports.Caller) []ports.ParentExceptionNotice {
	origin := p.noticeOrigin()
	if c.Origin != ports.OriginMCP || c.Principal != p.Task.Owner || !c.DSHSession.Valid() ||
		origin.Kind != "dsh" || *origin.SessionID != string(c.DSHSession) {
		return nil
	}
	var out []ports.ParentExceptionNotice
	for _, n := range p.sortedParentNotices() {
		if n.Notice.State != ports.NoticeAvailable || n.Notice.TaskID != p.Task.ID || n.Owner != c.Principal ||
			n.Notice.Origin.Kind != origin.Kind || !Equal(n.Notice.Target, origin.SessionID) ||
			!Equal(n.Notice.Origin.SessionID, origin.SessionID) {
			continue
		}
		row := ports.ParentExceptionNotice{ID: n.Notice.ID, Kind: n.Notice.Kind, State: n.Notice.State, Epoch: n.Epoch,
			Member: n.Member, MemberID: n.MemberID, RunID: n.RunID, Current: p.noticeCurrent(n, time.Now()),
			Body: n.Notice.Body, Repository: n.Notice.Repository}
		if !row.Current && (n.Notice.Kind == ports.NoticeParentInput || n.Notice.Kind == ports.NoticeParentFollowUp || n.Decision == "budget" || n.Decision == "invalid") {
			row.Body = "该待办已过期或缺少当前状态证明。请核对父任务的最新待办和处理回执。"
		}
		if n.Member != "" {
			row.Generation = &n.Generation
		}
		out = append(out, row)
	}
	return out
}

func (p Parent) sortedParentNotices() []ParentNotification {
	rows := make([]ParentNotification, 0, len(p.Notifications))
	for _, n := range p.Notifications {
		rows = append(rows, n)
	}
	slices.SortFunc(rows, func(a, b ParentNotification) int {
		if order := a.Notice.UpdatedAt.Compare(b.Notice.UpdatedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.Notice.ID, b.Notice.ID)
	})
	return rows
}

func (p Parent) PublicParentNotices() []map[string]any {
	return p.publicNotices(nil)
}

// VisibleNotices evaluates each distinct event permission once under the
// same policy snapshot as the outbox. An old or mismatched target is private.
func (p Parent) VisibleNotices(c ports.Caller, allow func(*string, ports.NoticeKind) (bool, error)) ([]map[string]any, error) {
	origin := ParentSubmissionOrigin(p.ParentSnapshot)
	if c.Principal != p.Task.Owner || origin.Kind != "codex" || origin.SessionID == nil {
		return nil, nil
	}
	grants := make(map[ports.NoticeKind]bool)
	for _, row := range p.Notifications {
		kind := row.Notice.Kind
		if _, known := grants[kind]; !known {
			ok, err := allow(origin.SessionID, kind)
			if err != nil {
				return nil, err
			}
			grants[kind] = ok
		}
	}
	return p.publicNotices(func(n ParentNotification) bool {
		return grants[n.Notice.Kind] && n.Owner == c.Principal && n.Notice.Origin.Kind == origin.Kind &&
			Equal(n.Notice.Target, origin.SessionID) && Equal(n.Notice.Origin.SessionID, origin.SessionID)
	}), nil
}

func (p Parent) publicNotices(visible func(ParentNotification) bool) []map[string]any {
	rows := p.sortedParentNotices()
	out := make([]map[string]any, 0, len(rows))
	for _, n := range rows {
		if n.Notice.Origin.Kind == "dsh" || visible != nil && !visible(n) {
			continue
		}
		var reason any
		if n.Notice.State == ports.NoticeUnknown {
			reason = "DELIVERY_UNCONFIRMED"
		} else if n.Notice.Reason != nil {
			switch *n.Notice.Reason {
			case ports.NotificationModeSuppressed, "REPOSITORY_MUTED", "NOTIFICATIONS_DISABLED", "INVALID_NOTICE_TARGET":
				reason = *n.Notice.Reason
			}
		}
		row := map[string]any{"id": n.Notice.ID, "kind": n.Notice.Kind, "state": n.Notice.State, "control_epoch": n.Epoch,
			"updated_at": Unix(n.Notice.UpdatedAt), "error": reason}
		if n.Member != "" {
			row["child_key"], row["child_task_id"], row["generation"] = n.Member, n.MemberID, n.Generation
		}
		if n.RunID != nil {
			row["run_id"] = *n.RunID
		}
		out = append(out, row)
	}
	return out
}

func SameParentOrigin(a, b Parent) bool {
	left, right := Get[[]*string](a.State, "origin"), Get[[]*string](b.State, "origin")
	return slices.EqualFunc(left, right, func(x, y *string) bool { return Equal(x, y) })
}

// ParentNoticeRetained prevents the local member outbox from duplicating an
// earlier effect for the same authority incident after a run becomes visible.
func (p Parent) ParentNoticeRetained(child ports.ChildSnapshot, kind ports.NoticeKind) bool {
	origin := p.noticeOrigin()
	now := time.Now()
	for _, n := range p.Notifications {
		if n.Epoch == p.Epoch && n.MemberID == child.Task.ID && n.Generation == child.Generation && n.Notice.Kind == kind &&
			n.Owner == p.Task.Owner && n.Notice.Origin.Kind == origin.Kind && Equal(n.Notice.Target, origin.SessionID) {
			current := p.noticeCurrent(n, now)
			if n.RunID == nil {
				previous := child
				previous.RunID = nil
				current = p.exceptionCurrent(n, previous, now)
			}
			if !current {
				continue
			}
			switch n.Notice.State {
			case ports.NoticePending, ports.NoticeClaimed, ports.NoticeUnknown, ports.NoticeSent, ports.NoticeMuted:
				return true
			}
		}
	}
	return false
}

// BlockerDelivery consults the private authority outbox, whose attempt fields
// are deliberately omitted from the public checkpoint. A competing route can
// also detect a member question that still needs a parent checkpoint.
func (p Parent) BlockerDelivery(binding ports.ExecutionBinding, target string, actor ports.PrincipalID) (ports.InterventionDelivery, *ports.ChildSnapshot, ports.NoticeKind) {
	origin := p.noticeOrigin()
	if origin.Kind != "codex" || origin.SessionID == nil || p.Stop || (target == "" && p.Task.Owner != actor) || (target != "" && !strings.EqualFold(*origin.SessionID, target)) {
		return ports.InterventionDelivery{}, nil, ""
	}
	kind := ports.NoticeParentBlocked
	var child *ports.ChildSnapshot
	if binding.TaskID != p.Task.ID {
		for _, c := range append(slices.Clone(p.Children), p.Final) {
			if c.Task.ID == binding.TaskID && Equal(binding.Generation, &c.Generation) && Equal(binding.RunID, c.RunID) {
				kind, _ = p.memberNotice(c)
				if kind != ports.NoticeParentInput && kind != ports.NoticeParentBlocked {
					if target != "" && p.Backend == "cluster" && c.State == "running" && c.RunID != nil {
						// A heartbeat can expose the question before the graph
						// captures its notice. Give the exact original destination
						// first claim while the scheduler confirms that observation.
						return ports.InterventionDelivery{Destination: "origin_codex", State: ports.NoticePending}, &c, ports.NoticeParentInput
					}
					break
				}
				child = &c
				break
			}
		}
		if child == nil {
			return ports.InterventionDelivery{}, nil, ""
		}
	}
	var member ports.TaskID
	if child != nil {
		member = child.Task.ID
	}
	for _, n := range p.Notifications {
		if n.Notice.Kind != kind || n.MemberID != member || !p.noticeCurrent(n, time.Now()) {
			continue
		}
		d := ports.InterventionDelivery{Destination: "origin_codex", State: n.Notice.State, At: &n.Notice.UpdatedAt}
		switch d.State {
		case ports.NoticeUnsupported:
			d.Reason = "INVALID_NOTICE_TARGET"
		case ports.NoticeUnknown:
			d.Reason = "DELIVERY_UNCONFIRMED"
		case ports.NoticeMuted:
			if n.Notice.Reason != nil {
				d.Reason = *n.Notice.Reason
			}
		}
		return d, nil, kind
	}
	if child != nil && child.RunID != nil && p.Backend == "local" {
		return ports.InterventionDelivery{Destination: "origin_codex", State: ports.NoticeUnqueued, Reason: "NOTICE_NOT_QUEUED"}, child, kind
	}
	return ports.InterventionDelivery{}, nil, ""
}

// ExecutionParent removes private delivery state from a node's checkpoint.
func ExecutionParent(p ports.ParentSnapshot) ports.ParentSnapshot {
	var state Object
	if json.Unmarshal(p.Document, &state) != nil || state == nil {
		p.Document = nil
		return p
	}
	// Only the controller needs the immutable return address and receipts.
	delete(state, "origin")
	delete(state, "notification")
	delete(state, "receipt_outbox")
	p.Document, _ = json.Marshal(state)
	return p
}
