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
)

const ParentNoticeField = "go_parent_exception_outbox"

var (
	noticeUUID       = regexp.MustCompile(`(?i)^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	parentNoticeCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,79}$`)
)

type ParentNotification struct {
	Notice       ports.Notification
	Owner        ports.PrincipalID
	Member       string
	MemberID     ports.TaskID
	Generation   ports.Generation
	RunID        *ports.RunID `json:",omitempty"`
	Epoch        ports.Epoch
	Token        string
	Expires      time.Time
	Attempt      string
	Started      time.Time
	RepairReason ports.ErrorCode `json:",omitempty"`
	Progress     *ParentProgress `json:",omitempty"`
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

// Parent-owned blockers have no corresponding worker notification. Key them
// by the checkpoint occurrence, including repeated failures on the same run.
func (p Parent) memberNotice(c ports.ChildSnapshot) (ports.NoticeKind, string) {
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

func (p Parent) noticeCurrent(n ParentNotification, now time.Time) bool {
	origin := p.noticeOrigin()
	if p.Stop || p.Status == "completed" || p.Status == "stopped" || origin.SessionID == nil ||
		!Equal(origin.SessionID, n.Notice.Target) || !Equal(origin.SessionID, n.Notice.Origin.SessionID) ||
		n.Notice.Origin.Kind != origin.Kind || n.Notice.TaskID != p.Task.ID || n.Owner != p.Task.Owner ||
		n.Epoch != p.Epoch || n.Notice.Repository != p.noticeRepository(n.Member) {
		return false
	}
	if n.Notice.Kind == ports.NoticeProgress {
		subject, _ := ports.ProgressSubject(n.Notice.DedupeKey, now)
		return n.Member == "" && p.Status == "running" && origin.Kind == "codex" && subject == string(p.Task.ID)
	}
	if n.Member == "" {
		// An aggregate notice is used only for a parent-level exception.
		return n.MemberID == "" && n.Generation == 0 && n.RunID == nil && p.aggregateNoticeKind() == n.Notice.Kind
	}
	child := p.Final
	if n.Member != Final {
		index := slices.IndexFunc(p.Children, func(c ports.ChildSnapshot) bool { return c.Task.ChildName == n.Member })
		if index < 0 {
			return false
		}
		child = p.Children[index]
	}
	kind, key := p.memberNotice(child)
	if child.Task.ID != n.MemberID || child.Generation != n.Generation ||
		!Equal(child.RunID, n.RunID) || kind != n.Notice.Kind {
		return false
	}
	if key != "" || strings.HasPrefix(n.Notice.DedupeKey, "parent-observation:") {
		return key == n.Notice.DedupeKey
	}
	if p.Backend == "local" && (child.State == "integration_conflict" || strings.HasPrefix(n.Notice.DedupeKey, "parent-conflict:")) {
		repair := CurrentConflictRepair(p.Task.ID, child, p.Nodes[n.Member])
		return p.conflictNoticeEligible(child, repair) && repair.Key == n.Notice.DedupeKey && repair.Reason == n.RepairReason
	}
	return true
}

func (p Parent) conflictNoticeEligible(c ports.ChildSnapshot, repair ConflictRepair) bool {
	if c.Manifest == nil || !repair.Terminal() && repair.Reason != RepairCleanupUnknown || repair.Epoch != p.Epoch || repair.Manifest != c.Manifest.Digest || repair.Owner != p.Task.Owner || repair.Spec != p.SpecDigest ||
		repair.CanReopen(p.Task.ID) {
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
	return parentNotificationKind(string(p.Status))
}

func (p Parent) noticeRepository(member string) ports.Repository {
	if bound := p.Definition.NotificationRepository(member); bound.Root != "" {
		return bound
	}
	return p.Task.Repository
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
	add := func(kind ports.NoticeKind, name string, member ports.TaskID, generation ports.Generation, run *ports.RunID, reason, key string) {
		var repairReason ports.ErrorCode
		if strings.HasPrefix(key, "parent-conflict:") {
			repairReason = ports.ErrorCode(reason)
		} else if key == "" {
			key = fmt.Sprintf("%s:%s:%s:%d:%d", kind, p.Task.ID, member, generation, p.Epoch)
			if run != nil {
				key += ":" + string(*run)
			}
		}
		id := ports.NoticeID("notice-" + string(Digest([]byte(key)))[:32])
		if old, exists := p.Notifications[id]; exists {
			if repairReason == "" || old.Attempt != "" || old.Epoch != p.Epoch {
				return
			}
			switch old.Notice.State {
			case ports.NoticeCancelled:
			case ports.NoticePending, ports.NoticeClaimed, ports.NoticeAvailable:
				if old.RepairReason == repairReason {
					return
				}
			default:
				return
			}
		}
		if !parentNoticeCode.MatchString(reason) {
			reason = "HUMAN_REQUIRED"
			switch kind {
			case ports.NoticeParentBlocked:
				reason = "BLOCKED"
			case ports.NoticeParentUnknown:
				reason = string(ports.ErrExecutionUnknown)
			}
		}
		subject := fmt.Sprintf("ATO 父任务 %s", p.Task.ID)
		if name != "" {
			subject += fmt.Sprintf(" 的阶段 %s（子任务 %s）", name, member)
		}
		body := fmt.Sprintf("%s 需要处理，原因 %s。请查看父任务 status 和 inbox，通过父任务执行处理。", subject, reason)
		if strings.HasPrefix(key, "parent-observation:") {
			body = fmt.Sprintf("%s 需要处理，原因 %s。请通过父任务查看 status 和聚合待办，核实执行与产物证据。", subject, reason)
		}
		if kind == ports.NoticeParentBlocked {
			if g := Get[*ports.HostCheckGuidance](p.Nodes[name], "host_check_guidance"); g.BindsRun(run) && g.Phase != "" {
				body += " " + g.Description()
			}
		}
		if p.Notifications == nil {
			p.Notifications = make(map[ports.NoticeID]ParentNotification)
		}
		p.Notifications[id] = ParentNotification{Owner: p.Task.Owner, Member: name, MemberID: member, Generation: generation, RunID: run, Epoch: p.Epoch, RepairReason: repairReason,
			Notice: ports.Notification{ID: id, TaskID: p.Task.ID, Kind: kind, DedupeKey: key, Body: body, Target: origin.SessionID,
				Origin: origin, Repository: p.noticeRepository(name), State: state, UpdatedAt: now}}
	}
	for _, c := range append(append([]ports.ChildSnapshot{}, p.Children...), p.Final) {
		// Local Codex notices for observed member runs retain the execution-ledger path.
		if kind, key := p.memberNotice(c); kind != "" &&
			(key != "" || c.RunID == nil || p.Backend == "cluster" || origin.Kind == "dsh" || kind == ports.NoticeParentUnknown) {
			node := p.Nodes[c.Task.ChildName]
			if p.Backend == "local" && c.State == "integration_conflict" {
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
					add(kind, c.Task.ChildName, c.Task.ID, c.Generation, c.RunID, string(repair.Reason), repair.Key)
				}
				continue
			}
			add(kind, c.Task.ChildName, c.Task.ID, c.Generation, c.RunID, Get[string](node, "error"), key)
		}
	}
	if kind := p.aggregateNoticeKind(); kind != "" {
		add(kind, "", "", 0, nil, Get[string](p.State, "reason"), "")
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
	if len(p.Notifications) == 0 && len(p.BoardPhases) == 0 && len(p.TaskTimes) == 0 {
		return JSON(p.State)
	}
	state := make(Object, len(p.State))
	for key, value := range p.State {
		state[key] = value
	}
	outbox := Get[Object](state, "receipt_outbox")
	if _, exists := state["receipt_outbox"]; !exists {
		outbox = Object{}
		if len(p.Notifications) != 0 {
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
	raw, _ := json.Marshal(fields)
	return Digest(raw)
}

func (p *Parent) progressWindow(created, now time.Time, interval time.Duration, mode ports.NotificationMode) (ports.NoticeID, string) {
	origin := p.noticeOrigin()
	if mode == ports.NotificationQuiet || origin.Kind != "codex" || p.Status != "running" || p.Stop {
		return "", ""
	}
	window := ports.ProgressKey(string(p.Task.ID), created, now, interval)
	if window == "" {
		return "", ""
	}
	var milestone ports.SHA256
	if mode == ports.NotificationNormal {
		milestone = Digest([]byte(p.progressMilestone()))
	}
	key := ports.NextProgressKey(window, milestone, func(yield func(ports.Notification) bool) {
		for _, n := range p.Notifications {
			if !yield(n.Notice) {
				return
			}
		}
	})
	if key == "" {
		return "", ""
	}
	id := ports.NoticeID("notice-" + string(Digest([]byte(key)))[:32])
	return id, key
}

func (p *Parent) ProgressDue(created, now time.Time, interval time.Duration, mode ports.NotificationMode) bool {
	id, _ := p.progressWindow(created, now, interval, mode)
	return id != ""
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
	return fmt.Sprintf("ATO 父任务 %s。子任务已通过 %d/%d，运行 %d，排队 %d，受阻或待处理 %d，未知 %d。最终验收 %s。",
		p.Task.ID, summary.Passed, summary.ChildCount, summary.Running, summary.Queued, summary.Blocked-unknown, unknown, final)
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
			body += fmt.Sprintf("最近阶段回执时间 %s。", Time(last.At).UTC().Format(time.RFC3339))
		}
	}
	if checkpoint != "" {
		body += " " + checkpoint
	}
	return body
}

// CaptureProgress records one aggregate snapshot per due window on the owning authority.
func (p *Parent) CaptureProgress(created, now time.Time, interval time.Duration, mode ports.NotificationMode, render ParentProgressRenderer, samples ...ports.MemberActivity) bool {
	id, key := p.progressWindow(created, now, interval, mode)
	if id == "" {
		return false
	}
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
		Repository: p.noticeRepository(""), Body: body, State: ports.NoticePending, UpdatedAt: now,
	}}
	return true
}

func (p *Parent) renderProgress(progress ParentProgress, now time.Time, key string, render ParentProgressRenderer) string {
	checkpoint := ports.ProgressMilestone(key)
	if checkpoint == "" {
		return p.progressBody(progress, now, render)
	}
	body := p.progressMilestone()
	if Digest([]byte(body)) != checkpoint || render != nil && render(p.ParentSnapshot, now) == "" {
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
		row.Attempt, row.Started = attempt, now
		p.Notifications[n.ID] = row
		out = &ports.NoticeAttempt{Notice: row.Notice, AttemptID: attempt, Binding: row.binding(), StartedAt: now}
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
			row.binding() != a.Binding || !row.Started.Equal(a.StartedAt) {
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
	for _, n := range p.Notifications {
		if n.Epoch == p.Epoch && n.MemberID == child.Task.ID && n.Generation == child.Generation && n.Notice.Kind == kind {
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
