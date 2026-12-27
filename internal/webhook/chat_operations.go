package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func isOperationCommand(s string) bool { _, _, ok := ChatOperationCommand(s); return ok }

const operationUsage = `格式为「ATO 操作 操作名 {JSON 参数}」。例如 ATO 操作 list {"repo":"tetherd","limit":5}。发送「ATO 操作」查看目录。`

func (w chatWorker) runChatOperation(ctx context.Context, c chatTurnRecord, routes projectGroup, op ports.Operation, input string) error {
	finish := func(msg, code string) error {
		return w.host.RecordReply(ctx, c.Key, w.host.cfg.redactChat(msg), "done", code, w.now())
	}
	switch op {
	case "", "help":
		var names []string
		for _, name := range ChatOperationNames() {
			names = append(names, string(name))
		}
		return finish(operationUsage+"\n"+strings.Join(names, "、")+"、cleanup_list", "operations_help")
	case ports.OpSubmit, ports.OpRepositories, "cleanup_list":
		args := map[string]any{}
		if input != "" {
			var err error
			args, err = OperationArguments([]byte(input))
			if err != nil {
				return finish(operationUsage, "operation_arguments")
			}
		}
		if forbiddenChatArguments(args) {
			return finish("该参数由接收器或 ATO 配置提供。", "operation_arguments")
		}
		repo, _ := args["repo"].(string)
		route, allowed := routes[repo]
		if value, given := args["repo"]; given && (!allowed || value != repo) {
			return finish("仓库不在当前会话范围。", "operation_repo")
		}
		switch op {
		case ports.OpRepositories:
			return finish("当前会话可用仓库："+strings.Join(slices.Sorted(maps.Keys(routes)), "、"), "operations_repos")
		case "cleanup_list":
			return w.cleanupList(ctx, c, routes, repo)
		case ports.OpSubmit:
			if !w.host.cfg.chat.actions {
				return finish("当前会话已关闭写操作。", "operation_disabled")
			}
			material, _ := args["request"].(string)
			if !allowed || !ValidMaterial(material, maxTaskBytes) {
				return finish("请提供任务材料；有仓库的模板还需要 repo。", "operation_arguments")
			}
			if len(args) > 2 || len(args) == 2 && args["repo"] == nil {
				return finish(operationUsage, "operation_arguments")
			}
			return w.dispatchChat(ctx, c, route, material, "")
		}
	}
	result, code, err := w.host.CallOperation(ctx, c.Key, op)
	if err != nil {
		return err
	}
	switch code {
	case "operation_unknown", "operation_arguments":
		return finish(operationUsage, code)
	case "operation_disabled":
		return finish("当前会话已关闭写操作。", code)
	case "operation_repo":
		return finish("操作的仓库不在当前会话范围，或无法核对服务仓库清单。", code)
	case "operation_task_arguments":
		return finish("请提供任务材料；有仓库的模板还需要 repo。", "operation_arguments")
	case "operation_cleanup_arguments":
		return finish("清理指定任务需要完整 task_id 和 confirm=true；批量清理可引用编号清单。", "operation_arguments")
	case "operation_task":
		return finish(taskUnavailable, code)
	case "operation_personal":
		msg := "请使用个人 ATO 身份在工作台执行 " + string(op) + "。"
		if w.host.cfg.taskWebURL != "" {
			msg += "\n" + w.host.cfg.taskWebURL + "/workbench"
		}
		return finish(msg, code)
	case "operation_unconfirmed":
		return finish("未取得可核对的 ATO 回执，请检查操作参数和 ATO 状态。", code)
	}
	if result.Error != nil {
		return finish(string(op)+" · ATO 返回 "+string(result.Error.Code), "operation_rejected")
	}
	return finish(operationReply(op, result), "operation_receipt")
}

// Feishu receives bounded public identifiers and state. Never post raw task
// materials, diffs, commands, provider responses or absolute paths to a group.
func operationReply(op ports.Operation, r ATOResult) string {
	var data any
	if json.Unmarshal(r.Data, &data) != nil {
		return "ATO 回执缺少可读数据。"
	}
	lines := []string{string(op) + " · ATO 已返回回执"}
	var walk func(any, int)
	walk = func(v any, depth int) {
		if len(lines) >= 30 || depth > 5 {
			return
		}
		switch v := v.(type) {
		case []any:
			if depth == 0 {
				lines = append(lines, fmt.Sprintf("%d 条记录", len(v)))
			}
			for _, item := range v {
				walk(item, depth+1)
			}
		case map[string]any:
			var fields []string
			for _, k := range slices.Sorted(maps.Keys(v)) {
				value := v[k]
				switch strings.ToLower(k) {
				case "git_status", "ancestry", "ato_ledger", "head", "branch", "clean", "managed", "truncated", "files_added", "files_modified", "files_deleted", "count", "kind", "attempt", "command_id", "taskid", "revision", "id", "task_id", "run_id", "question_id", "request_id", "project_id", "issue_id", "repo", "alias", "state", "status", "reason", "code", "phase", "stage", "operation", "next_cursor", "generation", "has_more", "draining", "command", "runid", "passed", "ok":
					switch x := value.(type) {
					case string:
						if contract.ValidRequestKey(x) {
							fields = append(fields, k+"="+x)
						}
					case bool, float64:
						fields = append(fields, fmt.Sprintf("%s=%v", k, x))
					}
				}
			}
			if len(fields) > 0 {
				lines = append(lines, strings.Join(fields, " "))
			}
			for _, k := range slices.Sorted(maps.Keys(v)) {
				switch strings.ToLower(k) {
				case "worktrees", "workspaces", "issues", "projects", "summary", "diff_summary", "input", "task", "children", "final_acceptance", "items", "tasks", "results", "entries", "records", "questions", "events", "reviews", "checks", "data", "error":
					walk(v[k], depth+1)
				}
			}
		}
	}
	walk(data, 0)
	if r.IngressID != "" && contract.ValidToken(r.IngressID) {
		lines = append(lines, "回执 "+r.IngressID)
	}
	reply := strings.Join(lines, "\n")
	if len(reply) > maxChatReplyBytes {
		cut := strings.LastIndex(reply[:maxChatReplyBytes], "\n")
		if cut <= 0 {
			cut = maxChatReplyBytes
			for cut > 0 && !utf8.RuneStart(reply[cut]) {
				cut--
			}
		}
		reply = reply[:cut] + "\n…"
	}
	return reply
}

func forbiddenChatArguments(args map[string]any) bool {
	for _, key := range []string{"request_id", "local_repo_path", "result_key", "foreground", "spec", "node"} {
		if _, found := args[key]; found {
			return true
		}
	}
	return false
}
