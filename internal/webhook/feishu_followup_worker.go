package webhook

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
)

func (w *conversationWorker) handleAssociation(ctx context.Context, c control) error {
	finish := func(result controlResult) error { return w.store.finishControl(ctx, c, result, w.now()) }
	op := "query"
	if c.kind == inputCommand {
		op = "append"
	}
	a, allowed, err := w.currentAssociation(ctx, c.message, c.association, op)
	if err != nil {
		return err
	}
	if !allowed || a.Task != c.target {
		return finish(associationDenied(c.state))
	}
	c.taskID = a.Task
	if op == "query" {
		return finish(controlResult{"done", "followup_status", ""})
	}
	status, ok := w.ato.taskStatus(ctx, a.Task, a.Repo)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !ok {
		return finish(associationDenied(c.state))
	}
	// Replay an interrupted append with its original mutation key even if the
	// task subsequently settled. ATO returns its original durable receipt.
	if c.state != inFlight && !status.acceptsInput() {
		return finish(controlResult{rejected, "followup_input_closed", "任务当前不接收补充材料。"})
	}
	if err := w.store.reserveInput(ctx, c, w.now()); err != nil {
		return err
	}
	c.state = inFlight
	_, allowed, err = w.currentAssociation(ctx, c.message, c.association, op)
	if err != nil {
		return err
	}
	if !allowed {
		return finish(associationDenied(c.state))
	}
	result, receipt := w.ato.appendInputReceipt(ctx, c)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	c.inputID, c.inputRevision = receipt.ID, receipt.Revision
	result.code = "followup_" + result.code
	return finish(result)
}

func associationDenied(state string) controlResult {
	if state == inFlight {
		return controlResult{uncertain, "followup_denied", followupDenied}
	}
	return controlResult{rejected, "followup_denied", followupDenied}
}

func (w *conversationWorker) associatedReply(ctx context.Context, r replyIntent) (string, error) {
	if r.outcome == "followup_denied" {
		return followupDenied, nil
	}
	op := "append"
	if r.outcome == "followup_status" {
		op = "query"
	}
	a, allowed, err := w.currentAssociation(ctx, r.message, r.association, op)
	if !allowed || err != nil || a.Task != r.taskID {
		return followupDenied, err
	}
	text := r.text
	switch r.outcome {
	case "followup_status":
		status, ok := w.ato.taskStatus(ctx, a.Task, a.Repo)
		if !ok {
			return followupDenied, ctx.Err()
		}
		text = fmt.Sprintf("任务 %s 当前状态为 %s。", a.Task, status.State)
		if w.cfg.taskWebURL != "" {
			args := url.Values{"task_id": {a.Task}}
			if contract.ValidID(status.Parent, "task") {
				args.Set("root_task_id", status.Parent)
			}
			text += "\n" + w.cfg.taskWebURL + "/workbench/board?" + args.Encode()
		}
		var input string
		var revision ports.Revision
		err := w.store.db.QueryRowContext(ctx, `SELECT input_receipt_id,input_receipt_revision FROM jobs
			WHERE association_id=? AND outcome='followup_input_stored' AND input_receipt_revision>0
			ORDER BY input_receipt_revision DESC LIMIT 1`, a.ID).Scan(&input, &revision)
		if err == nil {
			fallback := fmt.Sprintf("最近一次补充已保存（修订 %d）。执行端是否采用尚未确认。", revision)
			text += "\n" + w.ato.inputDeliveryText(ctx, a.Task, a.Repo, input, revision, fallback)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	case "followup_input_stored":
		text = w.ato.inputDeliveryText(ctx, a.Task, a.Repo, r.inputID, r.inputRevision, text)
	}
	_, allowed, err = w.currentAssociation(ctx, r.message, r.association, op)
	if !allowed {
		return followupDenied, err
	}
	return text, err
}

func (s submitter) appendInputReceipt(ctx context.Context, c control) (controlResult, ports.InputRecord) {
	body, _ := json.Marshal(map[string]string{"text": c.material})
	res, ok := s.taskRequest(ctx, http.MethodPost, c.taskID, "/inputs", c.key, body, maxReceiptBytes)
	var row ports.InputRecord
	if ok && res.OK && decodeObject(res.Data, &row) && string(row.TaskID) == c.taskID && row.Revision > 0 {
		text := fmt.Sprintf("任务 %s 已保存补充材料，修订 %d。执行端是否采用尚未确认。", c.taskID, row.Revision)
		return controlResult{"done", "input_stored", text}, row
	}
	if ok && res.Error != nil {
		switch res.Error.Code {
		case ports.ErrNotFound, ports.ErrForbidden, ports.ErrAuthRequired, ports.ErrBindingChanged, ports.ErrInvalidRepo:
			return controlResult{rejected, "denied", followupDenied}, ports.InputRecord{}
		case ports.ErrInputTaskCompleted, ports.ErrStopped:
			return controlResult{rejected, "input_closed", "任务已结束或停止，未保存补充材料。"}, ports.InputRecord{}
		case ports.ErrInputLimit, ports.ErrUsage, ports.ErrBodyTooLarge, ports.ErrInvalidEvidence:
			return controlResult{rejected, "input_rejected", "ATO 拒绝了这次补充材料。"}, ports.InputRecord{}
		}
	}
	return controlResult{uncertain, "input_unconfirmed", inputUncertain}, ports.InputRecord{}
}

func (s submitter) inputDeliveryText(ctx context.Context, id, repo, inputID string, revision ports.Revision, fallback string) string {
	if inputID == "" || revision == 0 {
		return fallback
	}
	res, ok := s.taskRequest(ctx, http.MethodGet, id, "/surface?details=true", "", nil, 256<<10)
	var view presentation.TaskSurface
	if !ok || !res.OK || !decodeObject(res.Data, &view) || view.Version != 1 ||
		view.Task.ID != ports.TaskID(id) || view.Task.Repo != ports.RepoAlias(repo) || view.Details == nil {
		return fallback
	}
	prefix := fmt.Sprintf("任务 %s 已保存补充材料，修订 %d。", id, revision)
	for _, input := range view.Details.Inputs {
		if input.Withdraws == inputID || input.Supersedes == inputID {
			return prefix + "该材料已被撤回或替代。"
		}
	}
	for _, receipt := range view.Details.Receipts {
		if receipt.Revision >= revision && (receipt.Stage == "covered" || receipt.Stage == "acknowledged") && contract.ValidID(string(receipt.Run), "run") {
			return prefix + fmt.Sprintf("运行 %s 已采用。", receipt.Run)
		}
	}
	if view.Task.Inputs != nil && view.Task.Inputs.Covered != nil {
		coverage := view.Task.Inputs.Covered
		if coverage.Revision >= revision && contract.ValidID(string(coverage.Run), "run") {
			return prefix + fmt.Sprintf("运行 %s 已采用。", coverage.Run)
		}
	}
	return fallback
}
