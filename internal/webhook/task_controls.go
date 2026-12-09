package webhook

import (
	"context"
	"fmt"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const (
	conversationHelp = "无法唯一关联任务。请发送「状态 <完整任务 ID>」或「补充 <完整任务 ID> <文本>」。"
	commandHelp      = "请回复任务原消息、已关联的查询或补充消息，或对应的机器人回执，或使用「状态 <完整任务 ID>」「补充 <完整任务 ID> <文本>」。补充文本最多 8192 字节。"
	taskUnavailable  = "当前无法查询此任务。"
	inputUncertain   = "无法确认补充材料是否已保存。请在 ATO 核对补充记录。"
)

type controlResult struct {
	state, code, text string
}

func usesFollowup(kind, association string) bool {
	return kind == followupCommand || kind == inputCommand && association != "" && association != "none"
}

type controlWorker struct {
	store *store
	cfg   settings
	ato   submitter
	send  func(context.Context, replyIntent) (id, state string)
	now   func() time.Time
}

func (w *controlWorker) step(ctx context.Context) (bool, error) {
	// Resolve callbacks only after any send in this worker has finished saving
	// its receipt. The HTTP listener can queue them while the send is underway.
	sent, err := w.stepReply(ctx)
	if err != nil {
		return false, err
	}
	c, err := w.store.dueControl(ctx, w.now())
	if err != nil || c.key == "" {
		return sent, err
	}
	return true, w.handle(ctx, c)
}

func (w *controlWorker) stepReply(ctx context.Context) (bool, error) {
	r, err := w.store.dueReply(ctx)
	if err != nil || r.key == "" {
		return false, err
	}
	route, _ := w.cfg.messageRoute(r.message)
	allowed := w.cfg.allows(r.message, r.repo) && route.project == r.project &&
		(r.project == "" && route.node == "" || route.node == r.node)
	associated := usesFollowup(r.kind, r.association)
	statusSurface := r.kind == statusCommand && r.outcome == "status_surface"
	if associated || r.kind == newTopicCommand {
		allowed = len(w.cfg.followupRoutes(r.message)) > 0
	}
	if r.kind == ChatCompletion || r.kind == "" && r.chatScope != "" {
		allowed = w.cfg.chatPlacementAllowed(r.message, r.chatScope, r.repo, r.project, r.node)
	} else if r.chatScope != "" {
		allowed = w.cfg.chatScope(r.message) == r.chatScope && (r.repo == "" || allowed)
	}
	if allowed && r.kind == ChatCompletion {
		var issued bool
		if !w.cfg.notificationOutbox {
			issued, err = w.store.terminalNoticeIssued(ctx, r.taskID, feishuTarget(r.message))
			if err != nil {
				return false, err
			}
		}
		allowed = !w.cfg.notificationOutbox && !issued
	}
	if allowed && !associated && r.taskID != "" && (r.project != "" || statusSurface && !route.taskIDs[r.taskID]) {
		scope := control{message: r.message, repo: r.repo, project: r.project, node: r.node}
		allowed, err = w.authorizedTask(ctx, scope, r.taskID)
		if err != nil {
			return false, err
		}
	}
	if !allowed {
		return true, w.store.finishReply(ctx, r, pending, "skipped", "")
	}
	if associated {
		r.text, err = w.followupReply(ctx, r)
		if err != nil {
			return false, err
		}
	} else if statusSurface {
		if w.cfg.taskWebURL == "" {
			return true, w.store.finishReply(ctx, r, pending, "skipped", "")
		}
		text, ok := w.ato.taskSurface(ctx, r.taskID, r.repo, w.cfg.taskWebURL)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if !ok {
			text = taskUnavailable
		}
		r.text = text
	}
	if err := w.store.reserveReply(ctx, r); err != nil {
		return false, err
	}
	r.text = w.cfg.redactHost(r.text)
	id, state := w.send(ctx, r)
	return true, w.store.finishReply(ctx, r, inFlight, state, id)
}

func (w *controlWorker) followupReply(ctx context.Context, r replyIntent) (string, error) {
	if r.outcome == "followup_denied" {
		return followupDenied, nil
	}
	host := chatHost{store: w.store, cfg: w.cfg, ato: w.ato, reply: &r}
	if _, allowed, err := host.Association(ctx); err != nil || !allowed {
		return followupDenied, err
	}
	if w.cfg.chat == nil {
		if r.outcome == "followup_input_unconfirmed" {
			return inputUncertain, nil
		}
		return followupDenied, nil
	}
	text, err := w.cfg.chat.FollowupReply(ctx, host, ChatReply{
		ChatMessage: r.message.forChat(), Outcome: r.outcome, Association: r.association,
		TaskID: r.taskID, Text: r.text, InputRevision: r.inputRevision,
	})
	if err != nil {
		return "", err
	}
	// The association can be revoked while the extension formats the reply.
	if _, allowed, err := host.Association(ctx); err != nil || !allowed {
		return followupDenied, err
	}
	return text, nil
}

func (w *controlWorker) handle(ctx context.Context, c control) error {
	finish := func(result controlResult) error { return w.store.finishControl(ctx, c, result, w.now()) }
	if usesFollowup(c.kind, c.association) {
		if w.cfg.chat == nil {
			if c.state == inFlight {
				// The previous process may have committed the append at ATO.
				return finish(controlResult{uncertain, "followup_input_unconfirmed", inputUncertain})
			}
			return finish(controlResult{rejected, "followup_denied", followupDenied})
		}
		bound := c
		updated, result, err := w.cfg.chat.Followup(ctx, chatHost{store: w.store, cfg: w.cfg, ato: w.ato, control: &bound}, ChatControl{
			ChatMessage: c.message.forChat(), Key: c.key, State: c.state, TaskID: c.taskID,
			Association: c.association,
		}, w.now())
		if err != nil {
			return err
		}
		c.state, c.taskID = updated.State, updated.TaskID
		c.inputID, c.inputRevision = bound.inputID, bound.inputRevision
		return finish(controlResult{result.State, result.Code, result.Text})
	}
	route, _ := w.cfg.messageRoute(c.message)
	if !w.cfg.allows(c.message, c.repo) || route.project != c.project ||
		(c.project != "" || route.node != "") && route.node != c.node {
		if c.state == inFlight {
			return finish(controlResult{uncertain, "route_changed_after_attempt", ""})
		}
		return finish(controlResult{rejected, "route_changed", ""})
	}
	var parent []binding
	if c.parent != "" {
		var err error
		parent, err = w.store.bindings(ctx, c, c.parent, false)
		if err != nil {
			return err
		}
	}
	if c.target != "" || c.state == inFlight {
		// A restarted POST uses its frozen task ID and still needs an authorized
		// local binding. An explicit ID cannot contradict a known direct reply.
		id := c.target
		if c.state == inFlight {
			id = c.taskID
		}
		matches, err := w.store.bindings(ctx, c, id, true)
		if err != nil {
			return err
		}
		grantedStatus := c.project == "" && c.kind == statusCommand && w.cfg.taskWebURL != "" && route.taskIDs[id]
		if len(matches) > 1 || (!grantedStatus && (len(matches) != 1 || !matches[0].accepted())) || len(parent) > 1 ||
			(len(parent) == 1 && (!parent[0].accepted() || parent[0].taskID != id)) {
			if c.association == "none" && len(parent) == 0 && len(matches) == 0 {
				return finish(controlResult{rejected, "followup_denied", followupDenied})
			}
			return finish(unresolved(c))
		}
		c.taskID = id
	} else {
		switch len(parent) {
		case 1:
			if parent[0].waiting() {
				// A callback can arrive while its parent is still resolving. Bound
				// the wait even if malformed provider references form a cycle.
				deadline := time.UnixMilli(c.admittedAt).Add(5 * time.Minute)
				if !w.now().Before(deadline) {
					return finish(unresolved(c))
				}
				next := min(deadline.UnixMilli(), max(w.now().Add(time.Second).UnixMilli(), parent[0].nextAt))
				return w.store.deferControl(ctx, c, time.UnixMilli(next))
			}
			if !parent[0].accepted() {
				return finish(controlResult{rejected, "no_receipt", "这条消息尚无可用的 ATO 任务回执。"})
			}
			c.taskID = parent[0].taskID
		case 0:
			if !c.direct && c.kind != statusCommand {
				hint, err := w.rootHint(ctx, c)
				if err != nil {
					return err
				}
				if !hint {
					return finish(controlResult{"ignored", "unrelated_reply", ""})
				}
			}
			return finish(unresolved(c))
		default:
			return finish(unresolved(c))
		}
	}
	// A root alone cannot select a task. A verified root for another task
	// is contradictory evidence even when the direct parent was recognized.
	if c.root != "" && c.root != c.parent {
		roots, err := w.store.bindings(ctx, c, c.root, false)
		if err != nil {
			return err
		}
		if len(roots) > 1 || (len(roots) == 1 && roots[0].accepted() && roots[0].taskID != c.taskID) {
			return finish(unresolved(c))
		}
	}
	if c.kind == invalidCommand {
		return finish(controlResult{rejected, "invalid_command", commandHelp})
	}
	statusSurface := c.kind == statusCommand && w.cfg.taskWebURL != ""
	if c.project != "" || c.kind == inputCommand || statusSurface && !route.taskIDs[c.taskID] {
		allowed, err := w.authorizedTask(ctx, c, c.taskID)
		if err != nil {
			return err
		}
		if !allowed {
			return finish(unresolved(c))
		}
	}
	if statusSurface {
		return finish(controlResult{"done", "status_surface", ""})
	}
	status, ok := w.ato.taskStatus(ctx, c.taskID, c.repo)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !ok {
		if c.state == inFlight {
			return finish(controlResult{uncertain, "input_unconfirmed", inputUncertain})
		}
		return finish(controlResult{rejected, "task_unavailable", taskUnavailable})
	}
	if c.kind == statusCommand {
		return finish(controlResult{"done", "status_read", fmt.Sprintf("任务 %s 当前状态为 %s。", c.taskID, status.State)})
	}
	if !status.AcceptsInput() {
		if c.state == inFlight {
			return finish(controlResult{uncertain, "input_unconfirmed", inputUncertain})
		}
		text := fmt.Sprintf("任务 %s 当前状态为 %s，未保存补充材料。", c.taskID, status.State)
		return finish(controlResult{rejected, "input_unavailable", text})
	}
	if err := w.store.reserveInput(ctx, c, w.now()); err != nil {
		return err
	}
	recovering := c.state == inFlight
	c.state = inFlight
	result := w.ato.appendInput(ctx, c)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if recovering && result.state != "done" {
		result = controlResult{uncertain, "input_unconfirmed", inputUncertain}
	}
	return finish(result)
}

func (w *controlWorker) authorizedTask(ctx context.Context, c control, id string) (bool, error) {
	matches, err := w.store.bindings(ctx, c, id, true)
	if err != nil || len(matches) != 1 || !matches[0].accepted() {
		return false, err
	}
	if c.project == "" {
		return true, nil
	}
	binding := matches[0]
	dispatch, result := w.ato.projectDispatch(ctx, binding.issue, binding.dispatch)
	return result.state == "" && dispatch.State == ports.DispatchAccepted && string(dispatch.Root) == id, ctx.Err()
}

func unresolved(c control) controlResult {
	if c.state == inFlight {
		return controlResult{uncertain, "input_unconfirmed", inputUncertain}
	}
	return controlResult{rejected, "unresolved_binding", conversationHelp}
}

// Feishu's root can identify a relevant thread, but cannot say which message
// the user directly replied to. It never supplies an ATO mutation target.
func (w *controlWorker) rootHint(ctx context.Context, c control) (bool, error) {
	if c.root == "" || c.root == c.parent {
		return false, nil
	}
	matches, err := w.store.bindings(ctx, c, c.root, false)
	for _, b := range matches {
		if c.parent == "" || b.replyState == uncertain {
			return true, err
		}
	}
	return false, err
}
