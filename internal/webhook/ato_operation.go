package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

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
	if !catalog.RequiresRequestKey(rt.Operation) {
		key = ""
	}
	resp, err := s.doATO(ctx, rt.Method, path, key, body)
	if err != nil {
		return result, false
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if err != nil || len(raw) > 1<<20 || !DecodeObject(raw, &result) || result.SchemaVersion != ports.EnvelopeVersion || result.OK != (result.Error == nil) {
		return result, false
	}
	return result, resp.StatusCode == envelope.HTTPStatus(result) || resp.StatusCode == http.StatusAccepted && rt.Method == http.MethodPost && result.OK
}
func (s submitter) doATO(ctx context.Context, method, path, key string, body []byte) (*http.Response, error) {
	base := strings.TrimSuffix(s.endpoint, submitPath)
	req, err := s.requestURL(ctx, method, base+path, key, body)
	if err != nil {
		return nil, err
	}
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
		if key == "" {
			req.Header.Del("Idempotency-Key")
		} else {
			req.Header.Set("Idempotency-Key", key)
		}
	}
	return s.client.Do(req)
}

// ChatOperationCommand parses commands only from a signed user's current message. Model output,
// quoted history and ATO responses cannot supply operations or human decisions.
func ChatOperationCommand(s string) (ports.Operation, string, bool) {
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

var errChatScope = errors.New("operation outside the webhook conversation scope")

func (h chatHost) authorizedTurn(ctx context.Context, key string) (chatTurnRecord, projectGroup, error) {
	if key == "" {
		return chatTurnRecord{}, nil, nil
	}
	turn, err := h.store.chatTurn(ctx, key)
	if err != nil || turn.Key == "" {
		return turn, nil, err
	}
	m := turn.message
	routes := h.cfg.chatRoutes(m)
	if turn.Scope == "" || len(routes) == 0 {
		return turn, nil, nil
	}
	if scope, err := h.cfg.chat.scope(turn.message, routes); err != nil || scope != turn.Scope {
		return turn, nil, nil
	}
	return turn, routes, nil
}

func (h chatHost) CompletionStatus(ctx context.Context, key string) (TaskStatus, bool) {
	if key == "" || h.cfg.notificationOutbox {
		return TaskStatus{}, false
	}
	c, err := h.store.chatCompletion(ctx, key, time.Now())
	if err != nil || c.Key == "" || !h.cfg.chatPlacementAllowed(c.message, c.Scope, c.Repo, c.Project, c.node) {
		return TaskStatus{}, false
	}
	var resultKey string
	if c.Project == "" {
		resultKey = chatResultKey(c.Key)
	}
	return h.ato.taskStatusWithResult(ctx, c.TaskID, c.Repo, resultKey)
}

var chatOperationRoutes = func() map[ports.Operation]catalog.Route {
	routes := make(map[ports.Operation]catalog.Route)
	for _, r := range catalog.LocalRoutes {
		switch r.Operation {
		case ports.OpFeishuAccess, ports.OpBoardNotificationRead, ports.OpBoardNotificationRoute, ports.OpBoardNotificationSend:
			continue
		}
		if meta, ok := catalog.LocalOperations[r.Operation]; !ok || meta.Scope == ports.ScopeHuman {
			continue
		}
		if _, found := routes[r.Operation]; !found {
			routes[r.Operation] = r
		}
	}
	for _, r := range catalog.ClusterRoutes {
		if ports.CommandKind(r.Operation).StandaloneMaintenance() {
			routes[r.Operation] = r
		}
	}
	return routes
}()

func ChatOperationNames() []ports.Operation {
	return slices.Sorted(maps.Keys(chatOperationRoutes))
}

// RouterChatOperationAllowed reports whether an operation is permitted for a
// router-isolated conversational surface (read/inspect/validate/submit only,
// excluding destructive/maintenance/execution-altering actions).
func RouterChatOperationAllowed(op ports.Operation) bool {
	if _, ok := chatOperationRoutes[op]; !ok {
		return false
	}
	return auth.RouterAllowedOperation(op)
}

// CallOperation reconstructs the full request from the authenticated, ordered
// journal turn. The extension cannot supply arguments, paths, or write keys.
func (h chatHost) CallOperation(ctx context.Context, key string, op ports.Operation) (ATOResult, string, error) {
	var empty ATOResult
	turn, routes, err := h.authorizedTurn(ctx, key)
	if err != nil {
		return empty, "", err
	}
	requested, raw, explicit := ChatOperationCommand(turn.material)
	rt, known := chatOperationRoutes[op]
	if len(routes) == 0 || !known || !explicit || requested != op || !h.cfg.chat.operations || op == ports.OpSubmit || op == ports.OpRepositories {
		return empty, "operation_unknown", nil
	}
	meta := catalog.LocalOperations[op]
	if meta.Mutation && !h.cfg.chat.actions {
		return empty, "operation_disabled", nil
	}
	args := map[string]any{}
	if raw != "" {
		args, err = OperationArguments([]byte(raw))
		if err != nil {
			return empty, "operation_arguments", nil
		}
	}
	if forbiddenChatArguments(args) {
		return empty, "operation_arguments", nil
	}
	repo, _ := args["repo"].(string)
	if value, given := args["repo"]; given {
		if _, allowed := routes[repo]; !allowed || value != repo {
			return empty, "operation_repo", nil
		}
	}
	switch op {
	case catalog.PersonalInbox, catalog.InboxSnooze, catalog.DraftList, catalog.DraftSave, catalog.DraftPublish,
		catalog.ViewList, catalog.ViewSave, catalog.IssueTaskAct, catalog.TeamWorkflowGet, catalog.TeamWorkflowAction,
		catalog.IssueTimeline, catalog.IssueSubscriptionEvents, catalog.IssueInsights, catalog.ProjectInsights,
		catalog.IssueLinks, catalog.IssueDispatchGet, catalog.IssueAttachment, catalog.TemplateList,
		catalog.ProjectMember, catalog.TeamResources, catalog.TeamResourceSave, catalog.TeamAgentPreview,
		ports.OpRuntimeStatus, ports.OpRuntimeDrain,
		ports.OpProjectResourceNodes, ports.OpProjectResourceList, ports.OpProjectResourceRevoke:
		return empty, "operation_personal", nil
	case ports.OpWorktreeFacts:
		if len(args) != 1 || !h.cfg.chat.worktrees[repo] {
			return empty, "operation_repo", nil
		}
	case ports.OpCleanup:
		if len(args) != 2 || args["confirm"] != true {
			return empty, "operation_cleanup_arguments", nil
		}
	}

	if op == ports.OpValidate || op == catalog.IssueDispatch || op == catalog.TemplateSave {
		if code, err := freezeOperationTask(turn, routes, op, args, repo); code != "" || err != nil {
			return empty, code, err
		}
	}
	if code, err := h.authorizeNativeOperation(ctx, turn.message, routes, rt, args, repo); code != "" || err != nil {
		return empty, code, err
	}
	if meta.Mutation {
		if turn.OperationStarted || len(turn.CleanupProgress) > 0 {
			return empty, "operation_unconfirmed", nil
		}
		if err := h.reserveOperation(ctx, turn.Key); err != nil {
			return empty, "", err
		}
	}
	if res, ok := h.ato.callOperation(ctx, rt, args, turn.Key); ok {
		return res, "", nil
	}
	return empty, "operation_unconfirmed", nil
}

func (h chatHost) authorizeNativeOperation(ctx context.Context, m message, routes projectGroup, rt catalog.Route, args map[string]any, repo string) (string, error) {
	op := rt.Operation
	switch {
	case op == ports.OpList || op == ports.OpActionItems:
		followup := len(h.cfg.followupRoutes(m)) > 0
		for alias, r := range routes {
			if (repo == "" || alias == repo) && requiresTaskBinding(r, followup) {
				return "operation_personal", nil
			}
		}
		if repo == "" && !h.coversServiceRepos(ctx, routes) {
			return "operation_repo", ctx.Err()
		}
	case strings.HasPrefix(rt.Path, "/api/v1/tasks/{task_id}"):
		for _, field := range []string{"task_id", "child_task_id"} {
			value, present := args[field]
			if field == "child_task_id" && !present {
				continue
			}
			id, _ := value.(string)
			if ok, err := h.operationTaskAllowed(ctx, m, routes, repo, id, op); !ok || err != nil {
				return "operation_task", err
			}
		}
	case catalog.WorkbenchOperation(op):
		return h.authorizeWorkbenchOperation(ctx, m, routes, rt, args, repo)
	case op == ports.OpValidate || op == ports.OpWorktreeFacts && repo != "":
		// The request already names a permitted repository or frozen template.
	default:
		if !h.coversServiceRepos(ctx, routes) {
			return "operation_repo", ctx.Err()
		}
	}
	return "", nil
}

func (h chatHost) authorizeWorkbenchOperation(ctx context.Context, m message, routes projectGroup, rt catalog.Route, args map[string]any, repo string) (string, error) {
	project, _ := args["project_id"].(string)
	switch {
	case strings.HasPrefix(rt.Path, "/api/v1/issues/{issue_id}"):
		if !slices.ContainsFunc(slices.Collect(maps.Values(routes)), func(r route) bool { return r.project != "" }) {
			return "operation_repo", nil
		}
		id, _ := args["issue_id"].(string)
		issueProject := h.issueProject(ctx, id)
		if issueProject == "" || project != "" && project != issueProject || !routes.allowsProject(issueProject, repo) {
			return "operation_repo", ctx.Err()
		}
		switch rt.Operation {
		case catalog.IssueComment:
			raw, err := json.Marshal(args["attachments"])
			var attachments []ports.Attachment
			if err != nil || json.Unmarshal(raw, &attachments) != nil {
				return "operation_arguments", nil
			}
			for _, attachment := range attachments {
				if git := attachment.Git; git != nil && (!contract.ValidAlias(string(git.Repository)) ||
					!routes.allowsProject(issueProject, string(git.Repository))) {
					return "operation_repo", nil
				}
			}
		case catalog.IssueRelate:
			relatedID, _ := args["related_issue_id"].(string)
			if !routes.allowsProject(h.issueProject(ctx, relatedID), "") {
				return "operation_repo", ctx.Err()
			}
		case catalog.IssueDispatch:
			if continuation := args["continuation"]; continuation != nil {
				request, _ := continuation.(map[string]any)
				// ATO decodes the nested struct with case-insensitive field matching.
				for field := range request {
					if field != "target" && strings.EqualFold(field, "target") {
						return "operation_arguments", nil
					}
				}
				target, _ := request["target"].(map[string]any)
				return h.authorizeOperationTarget(ctx, m, routes, repo, target, rt.Operation)
			}
		case catalog.IssueLink:
			taskID, _ := args["task_id"].(string)
			if root, given := args["root_task_id"]; given && root != "" {
				if _, duplicate := args["task_id"]; duplicate {
					return "operation_arguments", nil
				}
				taskID, _ = root.(string)
			}
			if ok, err := h.operationTaskAllowed(ctx, m, routes, repo, taskID, rt.Operation); !ok || err != nil {
				return "operation_task", err
			}
		case catalog.IssueDelivery:
			taskID, _ := args["task_id"].(string)
			if ok, err := h.operationTaskAllowed(ctx, m, routes, repo, taskID, rt.Operation); !ok || err != nil {
				return "operation_task", err
			}
		case catalog.TeamTaskFacts:
			if len(args) != 2 {
				return "operation_arguments", nil
			}
			target, _ := args["target"].(map[string]any)
			return h.authorizeOperationTarget(ctx, m, routes, repo, target, rt.Operation)
		case catalog.IssueTaskRead:
			for _, field := range []string{"root_task_id", "child_task_id"} {
				value, present := args[field]
				if field == "child_task_id" && !present {
					continue
				}
				taskID, _ := value.(string)
				if ok, err := h.operationTaskAllowed(ctx, m, routes, repo, taskID, rt.Operation); !ok || err != nil {
					return "operation_task", err
				}
			}
		}
		return "", nil
	case rt.Operation == ports.OpProjectResourceCapture:
		r, allowed := routes[repo]
		if !allowed || repo == "" || project == "" || string(r.project) != project {
			return "operation_repo", nil
		}
		if r.node == "" {
			return "operation_personal", nil
		}
		nodes, ok := args["nodes"].([]any)
		if !ok || len(nodes) == 0 {
			return "operation_arguments", nil
		}
		for _, node := range nodes {
			if id, ok := node.(string); !ok || id != r.node {
				return "operation_personal", nil
			}
		}
		return "", nil
	case strings.HasPrefix(rt.Path, "/api/v1/projects/{project_id}"), rt.Operation == catalog.IssueFind:
	default:
		// Workspace-wide and multi-project workbench requests require a
		// personal session because a conversation cannot grant that visibility.
		return "operation_personal", nil
	}
	if routes.allowsProject(project, repo) {
		return "", nil
	}
	return "operation_repo", nil
}

func (h chatHost) authorizeOperationTarget(ctx context.Context, m message, routes projectGroup, repo string, target map[string]any, op ports.Operation) (string, error) {
	if target == nil {
		return "operation_arguments", nil
	}
	for field := range target {
		if field != "task_id" && field != "child_task_id" {
			return "operation_arguments", nil
		}
	}
	for _, field := range []string{"task_id", "child_task_id"} {
		if field == "child_task_id" && target[field] == nil {
			continue
		}
		id, _ := target[field].(string)
		if ok, err := h.operationTaskAllowed(ctx, m, routes, repo, id, op); !ok || err != nil {
			return "operation_task", err
		}
	}
	return "", nil
}

func (h chatHost) issueProject(ctx context.Context, id string) string {
	if !contract.ValidID(id, "issue") {
		return ""
	}
	result, ok := h.ato.callOperation(ctx, chatOperationRoutes[catalog.IssueGet], map[string]any{"issue_id": id}, "")
	var issue ports.Issue
	if !ok || !result.OK || !DecodeObject(result.Data, &issue) || string(issue.ID) != id {
		return ""
	}
	return string(issue.Project)
}

func (g projectGroup) allowsProject(project, repo string) bool {
	for _, r := range g {
		if r.project != "" && string(r.project) == project && (repo == "" || r.repo == repo) {
			return true
		}
	}
	return false
}

func freezeOperationTask(turn chatTurnRecord, routes projectGroup, op ports.Operation, args map[string]any, repo string) (string, error) {
	r, allowed := routes[repo]
	material, _ := args["request"].(string)
	if !allowed || !ValidMaterial(material, maxTaskBytes) {
		return "operation_task_arguments", nil
	}
	delete(args, "request")
	if op == ports.OpValidate && (len(args) > 1 || len(args) == 1 && args["repo"] == nil) {
		return "operation_arguments", nil
	}
	if repo == "" {
		delete(args, "repo")
	}
	m := turn.message
	m.kind, m.material = "", material
	frozen, err := r.freeze(m)
	if err != nil {
		return "", err
	}
	var body map[string]json.RawMessage
	if !DecodeObject(frozen.request, &body) {
		return "operation_arguments", nil
	}
	if op == catalog.TemplateSave {
		tpl, ok := args["template"].(map[string]any)
		if !ok {
			return "operation_arguments", nil
		}
		for k := range tpl {
			switch k {
			case "id", "version", "name", "objective":
			default:
				return "operation_arguments", nil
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
	return "", nil
}

func (h chatHost) operationTaskAllowed(ctx context.Context, m message, routes projectGroup, repo, id string, op ports.Operation) (bool, error) {
	if !contract.ValidID(id, "task") {
		return false, nil
	}
	followup := len(h.cfg.followupRoutes(m)) > 0
	for alias, r := range routes {
		if repo != "" && repo != alias {
			continue
		}
		explicitStatus := r.project == "" && r.node == "" && r.taskIDs[id] && op == ports.OpStatus
		if requiresTaskBinding(r, followup) && !explicitStatus {
			controls := controlWorker{store: h.store, ato: h.ato}
			bound, err := controls.authorizedTask(ctx, control{message: m, repo: r.repo, project: r.project, node: r.node}, id)
			if err != nil {
				return false, err
			}
			if !bound {
				continue
			}
		}
		if _, ok := h.ato.taskStatus(ctx, id, alias); ok {
			return true, nil
		}
	}
	return false, ctx.Err()
}

func requiresTaskBinding(r route, followup bool) bool {
	return r.project != "" || r.node != "" || r.repo == "" || followup
}

func (h chatHost) coversServiceRepos(ctx context.Context, routes projectGroup) bool {
	res, ok := h.ato.callOperation(ctx, chatOperationRoutes[ports.OpRepositories], nil, "")
	var data struct {
		Repositories []struct {
			Alias string `json:"alias"`
		} `json:"repositories"`
		TaskWorkspaces bool `json:"task_workspaces"`
	}
	if !ok || !res.OK || !DecodeObject(res.Data, &data) || data.TaskWorkspaces || len(data.Repositories) == 0 {
		return false
	}
	for _, r := range data.Repositories {
		if _, found := routes[r.Alias]; !found {
			return false
		}
	}
	return true
}

func (h chatHost) WorktreeFacts(ctx context.Context, key, alias string) (WorktreeFacts, bool) {
	_, routes, err := h.authorizedTurn(ctx, key)
	if _, allowed := routes[alias]; err != nil || !allowed || !h.cfg.chat.worktrees[alias] {
		return WorktreeFacts{}, false
	}
	return h.worktreeFacts(ctx, alias)
}

func (h chatHost) worktreeFacts(ctx context.Context, alias string) (WorktreeFacts, bool) {
	var facts WorktreeFacts
	if !contract.ValidAlias(alias) {
		return facts, false
	}
	resp, err := h.ato.doATO(ctx, http.MethodGet, "/api/v1/repositories/"+alias+"/worktrees", "", nil)
	if err != nil {
		return facts, false
	}
	defer resp.Body.Close()
	var result envelope.Result
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReceiptBytes+1))
	ok := err == nil && len(raw) <= maxReceiptBytes && resp.StatusCode == http.StatusOK &&
		DecodeObject(raw, &result) && result.OK && result.Error == nil && result.SchemaVersion == ports.EnvelopeVersion &&
		DecodeObject(result.Data, &facts) && string(facts.Repo) == alias && len(facts.Worktrees) <= 32
	return facts, ok
}

// These aliases describe the ATO HTTP API data used by the extension.
type (
	ATOResult     = envelope.Result
	WorktreeFacts = gitops.WorktreeFacts
	WorktreeFact  = gitops.WorktreeFact
)

func OperationArguments(raw []byte) (map[string]any, error) {
	return validate.StrictObject(raw)
}

// Recognize an explicit selection in the sender's message, independently of
// model availability. An inspection, a quotation or a negation is not a command.
var cleanupFirst = regexp.MustCompile(`^(?:请)?(?:(?:帮我)?清理(?:掉)?(?:清单中|清单里)?前([0-9]+)个(?:工作树)?|(?:将|把)前([0-9]+)个(?:可以安全清理的|可安全清理的|工作树)?清理掉?)[。！!]?$`)

func CleanupSelectionCount(text string) (int, bool) {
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

// EligibleCleanupWorktree reports whether a recently observed worktree can be
// included in a cleanup list. ATO independently verifies the actual mutation.
func EligibleCleanupWorktree(f WorktreeFact) bool {
	return !f.Main && (!f.Locked || f.StorageLock) && !f.Prunable && !f.Detached && !f.Bare && f.Managed &&
		f.GitStatus == "clean" && f.Ancestry == "reachable" && f.ATOLedger == "eligible" &&
		contract.ValidOID(ports.GitOID(f.Head)) && contract.ValidID(f.Name, "task") && f.Branch == "ato/"+f.Name
}

func (h chatHost) CleanupWorktree(ctx context.Context, key, repo, id, head string) (ATOResult, string) {
	turn, routes, err := h.authorizedTurn(ctx, key)
	r, allowed := routes[repo]
	count, confirmed := CleanupSelectionCount(turn.material)
	if err != nil || !allowed || !confirmed || !h.cfg.chat.actions || len(turn.CleanupProgress) == 0 ||
		!h.cfg.chat.worktrees[repo] || !contract.ValidID(id, "task") {
		return ATOResult{}, "unavailable"
	}
	raw, err := h.CleanupList(ctx, turn)
	var list struct {
		Repo       string
		Candidates []struct{ ID, Head string }
	}
	if err != nil || !DecodeObject(raw, &list) || list.Repo != repo || count < 1 || count > len(list.Candidates) ||
		!slices.ContainsFunc(list.Candidates[:count], func(item struct{ ID, Head string }) bool {
			return id == item.ID && head == item.Head
		}) {
		return ATOResult{}, "unavailable"
	}
	m := turn.message
	if requiresTaskBinding(r, len(h.cfg.followupRoutes(m)) > 0) {
		if ok, err := h.operationTaskAllowed(ctx, m, routes, repo, id, ports.OpCleanup); err != nil || !ok {
			return ATOResult{}, "unavailable"
		}
	}
	facts, ok := h.worktreeFacts(ctx, repo)
	if !ok {
		return ATOResult{}, "unavailable"
	}
	if !slices.ContainsFunc(facts.Worktrees, func(f WorktreeFact) bool {
		return f.Name == id && f.Head == head && EligibleCleanupWorktree(f)
	}) {
		return ATOResult{}, "changed"
	}
	digest, err := contract.Digest([]string{"feishu-cleanup", key, id})
	if err != nil {
		return ATOResult{}, "unavailable"
	}
	res, ok := h.ato.taskRequest(ctx, http.MethodPost, id, "/cleanup", webhookKeyPrefix+string(digest), []byte(`{"confirm":true}`), maxReceiptBytes)
	if !ok {
		return ATOResult{}, "unconfirmed"
	}
	return res, ""
}
