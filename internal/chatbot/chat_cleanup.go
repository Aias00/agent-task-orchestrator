package chatbot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

func cleanupCount(text string) (int, bool) { return webhook.CleanupSelectionCount(text) }

type cleanupCandidate struct {
	ID   string
	Head string
}

type cleanupList struct {
	Repo       string
	Candidates []cleanupCandidate
}

func cleanupCandidates(facts webhook.WorktreeFacts) []cleanupCandidate {
	var result []cleanupCandidate
	for _, f := range facts.Worktrees {
		if !webhook.EligibleCleanupWorktree(f) {
			continue
		}
		result = append(result, cleanupCandidate{f.Name, f.Head})
	}
	return result
}

func (w chatWorker) cleanupList(ctx context.Context, c webhook.ChatTurnRecord, routes webhook.ChatRoutes, repo string) error {
	finish := func(text string) error {
		return w.host.RecordReply(ctx, c.Key, text, "done", "cleanup_list_unavailable", w.now())
	}
	if _, ok := routes[repo]; !ok || !w.runtime.chat.worktrees[repo] {
		return finish("当前会话无法查询该仓库的工作树。")
	}
	facts, ok := w.inspect(ctx, c.Key, repo)
	if !ok || string(facts.Repo) != repo {
		return finish("读取工作树清单失败。")
	}
	list := cleanupList{repo, cleanupCandidates(facts)}
	var msg strings.Builder
	fmt.Fprintf(&msg, "%s 本次检查到 %d 个清理候选。", repo, len(list.Candidates))
	if facts.Truncated {
		msg.WriteString("本次清单已截断。")
	}
	for i, f := range list.Candidates {
		fmt.Fprintf(&msg, "\n%d. %s", i+1, f.ID)
	}
	if len(list.Candidates) > 0 {
		msg.WriteString("\n可回复“清理前 N 个”，按此顺序执行。")
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return w.host.RecordCleanupList(ctx, c.Key, raw, msg.String(), w.now())
}

func (w chatWorker) cleanupSelection(ctx context.Context, c webhook.ChatTurnRecord, routes webhook.ChatRoutes, count int) error {
	finish := func(text, code string) error { return w.host.RecordReply(ctx, c.Key, text, "done", code, w.now()) }
	raw, err := w.host.CleanupList(ctx, c)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return finish("请先查询或直接引用机器人发出的编号清理清单，以确定要处理的工作树。", "cleanup_list_missing")
	}
	var list cleanupList
	if !webhook.DecodeObject(raw, &list) {
		return errors.New("invalid stored cleanup list")
	}
	if _, ok := routes[list.Repo]; !ok || !w.runtime.chat.actions || !w.runtime.chat.worktrees[list.Repo] {
		return finish("当前仓库的操作配置已变更。", "cleanup_route_changed")
	}
	if count < 1 || count > len(list.Candidates) {
		return finish(fmt.Sprintf("该清单包含 %d 项，请指定清单内的数量。", len(list.Candidates)), "cleanup_selection_invalid")
	}
	batch := cleanupBatch{Repo: list.Repo, Items: list.Candidates[:count]}
	raw, err = json.Marshal(batch)
	if err != nil {
		return err
	}
	if err = w.host.SaveCleanupProgress(ctx, c.Key, raw); err != nil {
		return err
	}
	c.CleanupProgress = raw
	return w.continueCleanup(ctx, c, routes)
}

type cleanupBatch struct {
	Repo    string
	Items   []cleanupCandidate
	Results []string
}

func (w chatWorker) continueCleanup(ctx context.Context, c webhook.ChatTurnRecord, routes webhook.ChatRoutes) error {
	var batch cleanupBatch
	if !webhook.DecodeObject(c.CleanupProgress, &batch) || len(batch.Items) == 0 || len(batch.Results) > len(batch.Items) {
		return errors.New("invalid cleanup progress")
	}
	if _, ok := routes[batch.Repo]; !ok || !w.runtime.chat.actions || !w.runtime.chat.worktrees[batch.Repo] {
		return w.host.RecordReply(ctx, c.Key, "该仓库的操作配置已变更。", "done", "cleanup_route_changed", w.now())
	}
	save := func() error {
		raw, err := json.Marshal(batch)
		if err != nil {
			return err
		}
		return w.host.SaveCleanupProgress(ctx, c.Key, raw)
	}
	for i := len(batch.Results); i < len(batch.Items); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		item := batch.Items[i]
		// Reserve the selected entry before checking and potentially removing it.
		// An interrupted attempt never selects a replacement on restart.
		batch.Results = append(batch.Results, "未取得有效回执")
		if err := save(); err != nil {
			return err
		}
		batch.Results[i] = w.removeCandidate(ctx, c.Key, batch.Repo, item)
		if err := save(); err != nil {
			return err
		}
	}
	var report strings.Builder
	fmt.Fprintf(&report, "%s 工作树清理结果", batch.Repo)
	for i, item := range batch.Items {
		fmt.Fprintf(&report, "\n%s  %s", item.ID, batch.Results[i])
	}
	return w.host.RecordReply(ctx, c.Key, report.String(), "done", "cleanup_result", w.now())
}

func (w chatWorker) removeCandidate(ctx context.Context, key, repo string, item cleanupCandidate) string {
	res, state := w.host.CleanupWorktree(ctx, key, repo, item.ID, item.Head)
	switch state {
	case "unavailable":
		return "清单复核失败"
	case "changed":
		return "不再符合原清单条件，或已移除"
	}
	ok := state == ""
	id := item.ID
	if ok && res.Error != nil {
		return "ATO 返回 " + string(res.Error.Code)
	}
	var receipt ports.ControlReceipt
	if ok && res.OK && webhook.DecodeObject(res.Data, &receipt) && string(receipt.Task.ID) == id && receipt.State == ports.EffectApplied {
		if receipt.Command != nil {
			return "ATO 已受理，请查询命令状态"
		}
		return "已清理"
	}
	return "未取得有效回执"
}
