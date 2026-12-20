// Package runtime drives one admitted execution. Storage owns the run and
// product fences. Adapters own their native protocols and process streams.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

const (
	shortCall     = 5 * time.Second
	cleanupWindow = 8 * time.Second
	poll          = 100 * time.Millisecond
)

func short(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, shortCall)
}

func withShort(ctx context.Context, run func(context.Context) error) error {
	call, cancel := short(ctx)
	defer cancel()
	return run(call)
}

func codeOf(err error, fallback ports.ErrorCode) ports.ErrorCode {
	var api *ports.APIError
	if errors.As(err, &api) && api.Code != "" {
		return api.Code
	}
	return fallback
}

func invalid(code ports.ErrorCode) error {
	api := contract.Error(code, nil)
	// Runtime states also use existing stage/failure codes outside the
	// transport error registry. Preserve those inside settlement evidence.
	api.Code = code
	return api
}

func wait(ctx context.Context, delay time.Duration) error {
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func sameRun(a, b ports.RunBinding) bool {
	return a.Attempt == b.Attempt && sameLedgerOwner(a, b) && record.Equal(a.OwnerEpoch, b.OwnerEpoch) &&
		record.Equal(a.Task.Generation, b.Task.Generation) && record.Equal(a.Task.ControlEpoch, b.Task.ControlEpoch) && record.Equal(a.Task.Node, b.Task.Node)
}

// The local ledger identifies the executor by its recorded process birth.
// Node and DAG authority metadata can be supplied separately by preparation.
func sameLedgerOwner(a, b ports.RunBinding) bool {
	return a.Task.ID == b.Task.ID && a.Task.Repository.Key == b.Task.Repository.Key &&
		a.RunID == b.RunID && a.Owner != "" && a.Owner == b.Owner
}

func terminalNotice(t ports.TaskRecord, run ports.RunID, attempt ports.Attempt, kind ports.NoticeKind, reason ports.ErrorCode) *ports.Notification {
	state := ports.NoticeUnsupported
	if t.Origin.Kind == "codex" && t.Origin.SessionID != nil && *t.Origin.SessionID != "" {
		state = ports.NoticePending
	}
	id := string(t.Summary.Task.ID)
	round := ""
	if attempt > 0 {
		round = fmt.Sprintf("第 %d 轮", attempt)
	}
	body := fmt.Sprintf("ATO 任务 %s 的运行 %s %s已完成。请用 ato status 查看产物和检查结果。", id, run, round)
	if kind == ports.NoticeCompletion && t.Summary.Task.Kind == ports.StandaloneTask {
		manual := 0
		hasChecks := false
		for _, criterion := range t.Spec.Contract.Acceptance {
			if criterion.Kind == ports.ManualCriterion {
				manual++
			}
			hasChecks = hasChecks || criterion.Kind == ports.CommandCriterion
		}
		if manual > 0 {
			checked := ""
			if hasChecks {
				checked = round + "宿主检查通过。"
			}
			body = fmt.Sprintf("ATO 任务 %s 的运行 %s 已结束。%s还有 %d 项待人工验收。请用 ato status 查看详情。", id, run, checked, manual)
		}
	}
	if kind == ports.NoticeFailure {
		body = fmt.Sprintf("ATO 任务 %s 的运行 %s %s已阻塞 (%s)。请用 ato status 查看详情及处置状态。", id, run, round, reason)
		workerReason, next := task.WorkerBlockGuidance(reason)
		body += task.WorkerBlockNotice(workerReason, next)
		if reason == ports.ErrHostCheckCapabilityMissing {
			body = fmt.Sprintf("ATO 任务 %s 的运行 %s 正在等待授权检查主机。缺少 TCP loopback 监听与连接成功的证据。请用 ato status 查看检查节点和下一步。", id, run)
		}
	}
	var deliveryReason *ports.ErrorCode
	if kind == ports.NoticeFailure && state == ports.NoticeUnsupported {
		deliveryReason = new(ports.ErrorCode("NO_ORIGIN_DESTINATION"))
	}
	return &ports.Notification{
		TaskID: t.Summary.Task.ID, Kind: kind, DedupeKey: string(kind) + ":" + id + ":" + string(run),
		Target: t.Origin.SessionID, Body: body, Origin: t.Origin, Repository: t.Summary.Task.Repository, State: state, Reason: deliveryReason,
	}
}

func readEvents(ctx context.Context, rows ports.TaskRows, task ports.TaskID, visit func(ports.Event)) error {
	return readEventsAfter(ctx, rows, task, 0, visit)
}

func readEventsAfter(ctx context.Context, rows ports.TaskRows, task ports.TaskID, cursor ports.EventID, visit func(ports.Event)) error {
	for {
		call, cancel := short(ctx)
		page, err := rows.Events(call, task, &cursor, 200)
		cancel()
		if err != nil {
			return err
		}
		for _, event := range page {
			if event.Ref.ID <= cursor || event.Ref.TaskID != task {
				return invalid(ports.ErrStateCorrupt)
			}
			cursor = event.Ref.ID
			visit(event)
		}
		if len(page) < 200 {
			return nil
		}
	}
}

func document(value any) (ports.JSONDocument, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return contract.Encode(json.RawMessage(raw))
}

// Worktree maps the storage ref form to the platform's branch name contract.
func Worktree(w ports.Worktree) ports.Worktree {
	w.Ref = strings.TrimPrefix(w.Ref, "refs/heads/")
	return w
}

// WorktreeLockPath returns the existing local worktree lease path.
func WorktreeLockPath(root string, id ports.TaskID) (string, error) {
	if !filepath.IsAbs(root) || !contract.ValidID(string(id), "task") {
		return "", invalid(ports.ErrInvalidID)
	}
	dir := filepath.Join(root, "worktree-locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return filepath.Join(dir, string(id)), nil
}
