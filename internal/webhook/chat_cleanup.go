package webhook

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// Recognize an explicit selection in the sender's message, independently of
// model availability. An inspection, a quotation or a negation is not a command.
var cleanupFirst = regexp.MustCompile(`^(?:请)?(?:(?:帮我)?清理(?:掉)?(?:清单中|清单里)?前([0-9]+)个(?:工作树)?|(?:将|把)前([0-9]+)个(?:可以安全清理的|可安全清理的|工作树)?清理掉?)[。！!]?$`)

func cleanupCount(text string) (int, bool) {
	matches := cleanupFirst.FindStringSubmatch(strings.Join(strings.Fields(text), ""))
	if matches == nil {
		return 0, false
	}
	count, err := strconv.Atoi(matches[1] + matches[2])
	if err != nil {
		return 0, true
	}
	return count, true
}

type cleanupCandidate struct {
	ID   string
	Head string
}

type cleanupList struct {
	Repo       string
	Candidates []cleanupCandidate
}

func cleanupCandidates(facts gitops.WorktreeFacts) []cleanupCandidate {
	var result []cleanupCandidate
	for _, f := range facts.Worktrees {
		if f.Main || f.Locked && !f.StorageLock || f.Prunable || f.Detached || f.Bare || !f.Managed || f.GitStatus != "clean" ||
			f.Ancestry != "reachable" || f.ATOLedger != "eligible" || !contract.ValidOID(ports.GitOID(f.Head)) ||
			!contract.ValidID(f.Name, "task") || f.Branch != "ato/"+f.Name {
			continue
		}
		result = append(result, cleanupCandidate{f.Name, f.Head})
	}
	return result
}

func (w chatWorker) cleanupList(ctx context.Context, c queuedChat, routes projectGroup, repo string) error {
	finish := func(text string) error {
		return w.store.finishChat(ctx, c, text, "done", "cleanup_list_unavailable", w.now())
	}
	if _, ok := routes[repo]; !ok || !w.cfg.chat.worktrees[repo] {
		return finish("当前会话无法查询该仓库的工作树。")
	}
	facts, ok := w.inspect(ctx, repo)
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
	// Store the exact selection together with the visible reply in one transaction.
	return expectOne(w.store.db.ExecContext(ctx, `UPDATE jobs SET request=?,state='done',outcome='cleanup_list',chat_answer=?,reply_text=?,reply_state='pending',updated_at=? WHERE key=? AND kind='chat' AND state='pending'`, raw, msg.String(), msg.String(), w.now().UnixMilli(), c.key))
}

func (w chatWorker) cleanupSelection(ctx context.Context, c queuedChat, routes projectGroup, count int) error {
	finish := func(text, code string) error { return w.store.finishChat(ctx, c, text, "done", code, w.now()) }
	var raw []byte
	err := w.store.db.QueryRowContext(ctx, `SELECT request FROM jobs WHERE key=? AND provider=? AND tenant=? AND app=? AND chat_id=? AND direct=? AND (chat_scope=? OR direct=0) AND kind='chat' AND outcome='cleanup_list' AND reply_state='sent'`, c.previous, c.provider, c.tenant, c.app, c.chat, c.direct, c.scope).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return finish("请先查询或直接引用机器人发出的编号清理清单，以确定要处理的工作树。", "cleanup_list_missing")
	}
	if err != nil {
		return err
	}
	var list cleanupList
	if !decodeObject(raw, &list) {
		return errors.New("invalid stored cleanup list")
	}
	if _, ok := routes[list.Repo]; !ok || !w.cfg.chat.actions || !w.cfg.chat.worktrees[list.Repo] {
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
	if err = w.saveCleanup(ctx, c.key, raw); err != nil {
		return err
	}
	c.cleanupProgress = raw
	return w.continueCleanup(ctx, c, routes)
}

type cleanupBatch struct {
	Repo    string
	Items   []cleanupCandidate
	Results []string
}

func (w chatWorker) saveCleanup(ctx context.Context, key string, raw []byte) error {
	return expectOne(w.store.db.ExecContext(ctx, `UPDATE jobs SET request=? WHERE key=? AND kind='chat' AND state='pending'`, raw, key))
}

func (w chatWorker) continueCleanup(ctx context.Context, c queuedChat, routes projectGroup) error {
	var batch cleanupBatch
	if !decodeObject(c.cleanupProgress, &batch) || len(batch.Items) == 0 || len(batch.Results) > len(batch.Items) {
		return errors.New("invalid cleanup progress")
	}
	if _, ok := routes[batch.Repo]; !ok || !w.cfg.chat.actions || !w.cfg.chat.worktrees[batch.Repo] {
		return w.store.finishChat(ctx, c, "该仓库的操作配置已变更。", "done", "cleanup_route_changed", w.now())
	}
	save := func() error {
		raw, err := json.Marshal(batch)
		if err != nil {
			return err
		}
		return w.saveCleanup(ctx, c.key, raw)
	}
	for i := len(batch.Results); i < len(batch.Items); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		item := batch.Items[i]
		facts, ok := w.inspect(ctx, batch.Repo)
		result := "清单复核失败"
		if ok && string(facts.Repo) == batch.Repo {
			result = "不再符合原清单条件，或已移除"
			if slices.Contains(cleanupCandidates(facts), item) {
				// A lost reply must never select a replacement or repeat a
				// possibly applied operation after process restart.
				batch.Results = append(batch.Results, "未取得有效回执")
				if err := save(); err != nil {
					return err
				}
				result = w.removeCandidate(ctx, c.key, item.ID)
			}
		}
		if len(batch.Results) == i {
			batch.Results = append(batch.Results, result)
		} else {
			batch.Results[i] = result
		}
		if err := save(); err != nil {
			return err
		}
	}
	var report strings.Builder
	fmt.Fprintf(&report, "%s 工作树清理结果", batch.Repo)
	for i, item := range batch.Items {
		fmt.Fprintf(&report, "\n%s  %s", item.ID, batch.Results[i])
	}
	return w.store.finishChat(ctx, c, report.String(), "done", "cleanup_result", w.now())
}

func (w chatWorker) removeCandidate(ctx context.Context, key, id string) string {
	digest, err := contract.Digest([]string{"feishu-cleanup", key, id})
	if err != nil {
		return "请求标识无效"
	}
	res, ok := w.ato.taskRequest(ctx, http.MethodPost, id, "/cleanup", webhookKeyPrefix+string(digest), []byte(`{"confirm":true}`), maxReceiptBytes)
	if ok && res.Error != nil {
		return "ATO 返回 " + string(res.Error.Code)
	}
	var receipt ports.ControlReceipt
	if ok && res.OK && decodeObject(res.Data, &receipt) && string(receipt.Task.ID) == id && receipt.State == ports.EffectApplied {
		if receipt.Command != nil {
			return "ATO 已受理，请查询命令状态"
		}
		return "已清理"
	}
	return "未取得有效回执"
}
