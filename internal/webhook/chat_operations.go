package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

// Commands are parsed only from a signed user's current message. Model output,
// quoted history and ATO responses cannot supply operations or human decisions.
func parseOperationCommand(s string) (ports.Operation, string, bool) {
	first, rest := splitWord(strings.TrimSpace(s))
	if contract.ValidID(rest, "task") {
		natural := map[string]ports.Operation{"查询任务": ports.OpStatus, "检查任务状态": ports.OpStatus, "停止任务": ports.OpStop, "恢复任务": ports.OpResume, "复核任务": ports.OpRecheck}
		if op, ok := natural[first]; ok {
			return op, `{"task_id":"` + rest + `"}`, true
		}
	}
	second, rest := splitWord(rest)
	if !(first == "/ato" && second == "op" || strings.EqualFold(first, "ATO") && second == "操作") {
		return "", "", false
	}
	op, args := splitWord(rest)
	return ports.Operation(op), args, true
}

func isOperationCommand(s string) bool { _, _, ok := parseOperationCommand(s); return ok }

func chatOperationRoutes() map[ports.Operation]catalog.Route {
	out := map[ports.Operation]catalog.Route{}
	for _, r := range catalog.LocalRoutes {
		switch r.Operation {
		case ports.OpFeishuAccess, ports.OpBoardNotificationRead, ports.OpBoardNotificationRoute, ports.OpBoardNotificationSend:
			continue
		}
		if catalog.LocalOperations[r.Operation].Scope == ports.ScopeHuman {
			continue
		}
		if _, found := out[r.Operation]; !found {
			out[r.Operation] = r
		}
	}
	for _, r := range catalog.ClusterRoutes {
		if ports.CommandKind(r.Operation).StandaloneMaintenance() {
			out[r.Operation] = r
		}
	}
	return out
}

const operationUsage = "格式为「ATO 操作 操作名 {JSON 参数}」。例如 ATO 操作 list {\"repo\":\"tetherd\",\"limit\":5}。发送「ATO 操作」查看目录。"

func (w chatWorker) runChatOperation(ctx context.Context, c queuedChat, routes projectGroup, op ports.Operation, input string) error {
	finish := func(msg, code string) error {
		return w.store.finishChat(ctx, c, w.cfg.redactChat(msg), "done", code, w.now())
	}
	if !w.cfg.chat.operations {
		return finish("当前会话未配置 ATO 操作入口。", "operations_disabled")
	}
	registry := chatOperationRoutes()
	if op == "" || op == "help" {
		return finish(operationUsage+"\n"+strings.Join(operationNames(registry), "、")+"、cleanup_list", "operations_help")
	}
	rt, found := registry[op]
	if !found && op != "cleanup_list" {
		return finish(operationUsage, "operation_unknown")
	}
	args := map[string]any{}
	if input != "" {
		var err error
		args, err = validate.StrictObject([]byte(input))
		if err != nil {
			return finish(operationUsage, "operation_arguments")
		}
	}
	meta := catalog.LocalOperations[op]
	if meta.Mutation && !w.cfg.chat.actions {
		return finish("当前会话已关闭写操作。", "operation_disabled")
	}
	for _, key := range []string{"request_id", "local_repo_path", "result_key", "foreground", "spec", "node"} {
		if _, ok := args[key]; ok {
			return finish("该参数由接收器或 ATO 配置提供。", "operation_arguments")
		}
	}
	repo, _ := args["repo"].(string)
	if _, given := args["repo"]; given {
		if _, ok := routes[repo]; !ok {
			return finish("仓库不在当前会话范围。", "operation_repo")
		}
	}
	if op == ports.OpWorktreeFacts && (!w.cfg.chat.worktrees[repo] || len(args) != 1) {
		return finish("请指定会话已配置工作树读取权限的 repo。", "operation_repo")
	}
	if op == "cleanup_list" {
		return w.cleanupList(ctx, c, routes, repo)
	}
	if op == ports.OpSubmit || op == ports.OpValidate || op == catalog.IssueDispatch || op == catalog.TemplateSave {
		r, ok := routes[repo]
		material, _ := args["request"].(string)
		if !ok || !validMaterial(material, maxTaskBytes) {
			return finish("请提供任务材料；有仓库的模板还需要 repo。", "operation_arguments")
		}
		delete(args, "request")
		if (op == ports.OpSubmit || op == ports.OpValidate) && (len(args) > 1 || len(args) == 1 && args["repo"] == nil) {
			return finish(operationUsage, "operation_arguments")
		}
		if repo == "" {
			delete(args, "repo")
		}
		if op == ports.OpSubmit {
			return w.store.dispatchChat(ctx, c, r, material, w.now())
		}
		m := c.message
		m.kind, m.material = "", material
		frozen, err := r.freeze(m)
		if err != nil {
			return err
		}
		var body map[string]json.RawMessage
		if !decodeObject(frozen.request, &body) {
			return finish(operationUsage, "operation_arguments")
		}
		if op == catalog.TemplateSave {
			tpl, ok := args["template"].(map[string]any)
			if !ok {
				return finish(operationUsage, "operation_arguments")
			}
			for k := range tpl {
				switch k {
				case "id", "version", "name", "objective":
				default:
					return finish(operationUsage, "operation_arguments")
				}
			}
			tpl["spec"], tpl["repo"] = body["spec"], repo
			if r.node != "" {
				tpl["node"] = r.node
			}
			delete(args, "repo")
		} else {
			args["spec"] = body["spec"]
			if r.node != "" {
				args["node"] = r.node
			}
		}
	}
	if op == ports.OpCleanup {
		if len(args) != 2 || args["confirm"] != true {
			return finish("清理指定任务需要完整 task_id 和 confirm=true；批量清理可引用编号清单。", "operation_arguments")
		}
	}
	if op == ports.OpRepositories {
		return finish("当前会话可用仓库："+strings.Join(slices.Sorted(maps.Keys(routes)), "、"), "operations_repos")
	}
	// A narrow conversation must never inherit the service credential's wider
	// visibility. Task-specific requests are checked against their live binding.
	id, _ := args["task_id"].(string)
	if strings.HasPrefix(rt.Path, "/api/v1/tasks/{task_id}") {
		bound := false
		for alias, route := range routes {
			if (alias == "" || len(w.cfg.followupRoutes(c.message)) > 0) && !(route.taskIDs[id] && op == ports.OpStatus) {
				matches, err := w.store.bindings(ctx, control{message: c.message, repo: alias, project: route.project, node: route.node}, id, true)
				if err != nil {
					return err
				}
				if len(matches) != 1 || !matches[0].accepted() {
					continue
				}
			}
			if _, ok := w.ato.taskStatus(ctx, id, alias); ok {
				bound = true
				break
			}
		}
		if !bound {
			return finish(taskUnavailable, "operation_task")
		}
	} else if !(op == ports.OpValidate || (op == ports.OpWorktreeFacts || op == ports.OpList || op == ports.OpActionItems) && repo != "") && !w.ato.coversServiceRepos(ctx, routes) {
		return finish("此操作覆盖的仓库超出了当前会话范围，或无法核对服务仓库清单。", "operation_repo")
	}
	// Personal workbench data and saved executable templates use the user's own
	// ATO session. The webhook identity never impersonates a project member.
	switch op {
	case catalog.PersonalInbox, catalog.InboxSnooze, catalog.DraftList, catalog.DraftSave, catalog.DraftPublish, catalog.ViewList, catalog.ViewSave:
		msg := "请使用个人 ATO 身份在工作台执行 " + string(op) + "。"
		if w.cfg.taskWebURL != "" {
			msg += "\n" + w.cfg.taskWebURL + "/workbench"
		}
		return finish(msg, "operation_personal")
	}
	if meta.Mutation {
		if err := w.store.reserveChatOperation(ctx, c.key); err != nil {
			return err
		}
	}
	result, ok := w.ato.callOperation(ctx, rt, args, c.key)
	if !ok {
		return finish("未取得可核对的 ATO 回执，请检查操作参数和 ATO 状态。", "operation_unconfirmed")
	}
	if result.Error != nil {
		msg := string(op) + " · ATO 返回 " + string(result.Error.Code)
		if result.Error.Code == ports.ErrForbidden && meta.Scope == ports.ScopeHuman {
			msg += "。此操作需要 ATO 人工决定权限。"
			if w.cfg.taskWebURL != "" && contract.ValidID(id, "task") {
				msg += "\n" + w.cfg.taskWebURL + presentation.TaskWebPath(ports.TaskID(id))
			}
		}
		return finish(msg, "operation_rejected")
	}
	return finish(operationReply(op, result), "operation_receipt")
}

func operationNames(registry map[ports.Operation]catalog.Route) []string {
	var names []string
	for _, op := range slices.Sorted(maps.Keys(registry)) {
		names = append(names, string(op))
	}
	return names
}

func (s submitter) coversServiceRepos(ctx context.Context, routes projectGroup) bool {
	rt := catalog.Route{Method: http.MethodGet, Path: "/api/v1/repositories", Operation: ports.OpRepositories}
	result, ok := s.callOperation(ctx, rt, nil, "")
	var data struct {
		Repositories []struct {
			Alias string `json:"alias"`
		} `json:"repositories"`
		TaskWorkspaces bool `json:"task_workspaces"`
	}
	if !ok || !result.OK || !decodeObject(result.Data, &data) || data.TaskWorkspaces || len(data.Repositories) == 0 {
		return false
	}
	for _, r := range data.Repositories {
		if _, found := routes[r.Alias]; !found {
			return false
		}
	}
	return true
}

// The catalog owns the method and URL. Only single, validated identifier
// segments may be substituted. All other inputs use JSON or URL encoding.
func (s submitter) callOperation(ctx context.Context, rt catalog.Route, args map[string]any, key string) (envelope.Result, bool) {
	var result envelope.Result
	args = maps.Clone(args)
	parts := strings.Split(rt.Path, "/")
	for i, p := range parts {
		if strings.HasPrefix(p, "{") {
			k := strings.Trim(p, "{}")
			v, _ := args[k].(string)
			if !contract.ValidToken(v) {
				return result, false
			}
			parts[i] = v
			delete(args, k)
		}
	}
	path := strings.Join(parts, "/")
	var body []byte
	if rt.Method == http.MethodGet {
		q := url.Values{}
		for k, v := range args {
			switch v.(type) {
			case string, bool, json.Number:
				q.Set(k, fmt.Sprint(v))
			default:
				return result, false
			}
		}
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
	} else {
		var err error
		body, err = json.Marshal(args)
		if err != nil {
			return result, false
		}
	}
	s.endpoint = strings.TrimSuffix(s.endpoint, submitPath)
	req, err := s.request(ctx, rt.Method, path, key, body)
	if err != nil {
		return result, false
	}
	if rt.Method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
		if catalog.Mutations[rt.Operation] {
			req.Header.Set("Idempotency-Key", key)
		} else {
			req.Header.Del("Idempotency-Key")
		}
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return result, false
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if err != nil || len(raw) > 1<<20 || !decodeObject(raw, &result) || result.SchemaVersion != ports.EnvelopeVersion || result.OK != (result.Error == nil) {
		return result, false
	}
	return result, resp.StatusCode == envelope.HTTPStatus(result) || resp.StatusCode == http.StatusAccepted && rt.Method == http.MethodPost && result.OK
}

// Feishu receives bounded public identifiers and state. Never post raw task
// materials, diffs, commands, provider responses or absolute paths to a group.
func operationReply(op ports.Operation, r envelope.Result) string {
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
