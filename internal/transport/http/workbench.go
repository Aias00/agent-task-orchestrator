package http

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	atoruntime "github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

const workbenchPath = "/workbench"

func (s *Service) legacyWorkbenchAvailable() bool {
	return s.projectWorkbenchAvailable() ||
		s.Ops[ports.OpTaskSurface].Operation != ""
}

func (s *Service) projectWorkbenchAvailable() bool {
	return s.Gateway.Backend.Projects != nil || !s.Cluster && s.Ops[ports.OpSubmit].Operation != ""
}

func workbenchTaskOperation(op ports.Operation) bool {
	switch op {
	case ports.OpList, ports.OpSubmit, ports.OpArtifact, ports.OpArtifactRead, ports.OpTaskGoal, ports.OpTaskBrief, ports.OpTaskChanges, ports.OpTaskEvent:
		return true
	default:
		return false
	}
}

//go:embed workbench.html
var workbenchHTML string

var workbenchPage = template.Must(template.New("workbench").Parse(workbenchHTML))

func (b *taskBrowser) activeSession(ctx context.Context, p auth.Principal) bool {
	a := b.service.Gateway.Backend.Projects
	if a == nil {
		return true
	}
	identity := ports.VerifiedIdentity{Issuer: "ato-config", Subject: string(p.Name)}
	c, err := a.ResolvePrincipal(ctx, identity, ports.OriginREST)
	return err == nil && c.Principal == p.Name && c.Authority == p.Authority
}

func (b *taskBrowser) authenticate(ctx context.Context, credential string) (auth.Principal, error) {
	cfg := b.service.requestConfig(ctx)
	p, err := cfg.AuthenticateBearer("Bearer " + credential)
	if err == nil && (!p.Personal || !b.activeSession(ctx, p)) {
		err = &ports.APIError{Code: ports.ErrAuthRequired}
	}
	return p, err
}

func (b *taskBrowser) serveWorkbench(w http.ResponseWriter, r *http.Request) {
	cfg := b.service.requestConfig(r.Context())
	host := strings.ToLower(r.Host)
	secure := cfg.AllowedOrigins["https://"+host]
	plain := loopbackHost(host) && cfg.AllowedOrigins["http://"+host]
	if !cfg.AllowedHosts[host] || !secure && !plain || r.URL.RawPath != "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		origin := r.Header.Values("Origin")
		if len(origin) != 1 || !(secure && origin[0] == "https://"+host || plain && origin[0] == "http://"+host) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		secure = strings.HasPrefix(origin[0], "https://")
	}
	if r.URL.Path == boardPath || strings.HasPrefix(r.URL.Path, boardPath+"/") {
		b.serveBoard(w, r)
		return
	}
	if api, ok := strings.CutPrefix(r.URL.Path, workbenchAPIPath); ok {
		b.serveWorkbenchAPI(w, r, api)
		return
	}
	if r.URL.Path != workbenchPath {
		http.NotFound(w, r)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}
	if query.Has("task_id") || query.Has("root_task_id") || query.Has("occurrence_id") {
		if b.service.Ops[ports.OpTaskSurface].Operation == "" {
			http.NotFound(w, r)
			return
		}
		b.serveWorkbenchAcceptance(w, r, secure, query)
		return
	}
	if !b.service.projectWorkbenchAvailable() {
		http.NotFound(w, r)
		return
	}
	taskID := query.Get("task")
	if query.Has("task") && (len(query["task"]) != 1 || !contract.ValidID(taskID, "task")) {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}
	w.Header().Add("Vary", "Cookie")
	p, session := b.principal(r, catalog.ProjectList)
	page := struct {
		BasePath, BoardURL, Message, IssueID, ProjectID, TaskID string
		Principal                                               ports.PrincipalID
		Issue                                                   *ports.Issue
		BoardEnabled                                            bool
	}{
		BasePath: b.basePath, Principal: p.Name, TaskID: taskID,
		BoardEnabled: cfg.ExecutionBoardEnabled,
	}
	if id := query.Get("issue"); contract.ValidID(id, "issue") {
		page.IssueID = id
	}
	if id := query.Get("project"); contract.ValidID(id, "project") {
		page.ProjectID = id
	}
	status := http.StatusOK
	switch r.Method {
	case http.MethodPost:
		if !isFormURLEncoded(r) || r.URL.RawQuery != "" {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, min(cfg.MaxBodyBytes, 32<<10))
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		switch r.PostForm.Get("action") {
		case "login":
			if id := r.PostForm.Get("issue_id"); contract.ValidID(id, "issue") {
				page.IssueID = id
			}
			if id := r.PostForm.Get("project_id"); contract.ValidID(id, "project") {
				page.ProjectID = id
			}
			if id := r.PostForm.Get("task_id"); r.PostForm.Has("task_id") {
				if !contract.ValidID(id, "task") || len(r.PostForm["task_id"]) != 1 {
					http.Error(w, "Bad request", http.StatusBadRequest)
					return
				}
				page.TaskID = id
			}
			loggedIn, err := b.authenticate(r.Context(), r.PostForm.Get("credential"))
			if err != nil || !loggedIn.HasScope(catalog.ProjectList) {
				page.Principal = ""
				page.Message, status = "个人凭据无效。", http.StatusUnauthorized
				break
			}
			if !b.login(w, loggedIn, secure) {
				http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
				return
			}
			b.revoke(session)
		case "logout":
			b.logout(w, session, secure)
		default:
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		if status == http.StatusOK {
			target := url.URL{Path: b.basePath + workbenchPath}
			params := url.Values{}
			switch {
			case page.TaskID != "":
				params.Set("task", page.TaskID)
			case page.IssueID != "":
				params.Set("issue", page.IssueID)
			case page.ProjectID != "":
				params.Set("project", page.ProjectID)
			}
			target.RawQuery = params.Encode()
			http.Redirect(w, r, target.String(), http.StatusSeeOther)
			return
		}
	case http.MethodGet:
		if p.Name == "" {
			status = http.StatusUnauthorized
			break
		}
		ctx, cancel := context.WithTimeout(auth.WithPrincipal(r.Context(), p), 15*time.Second)
		defer cancel()
		caller := auth.NetworkCaller(p, ports.OriginREST, p.Authority)
		if page.TaskID != "" {
			if p.Authority != ports.LocalAuthority || b.service.Ops[ports.OpArtifact].Operation == "" ||
				b.service.Ops[ports.OpArtifactRead].Operation == "" {
				http.NotFound(w, r)
				return
			}
			b.writeWorkbenchArtifact(ctx, w, caller, page.TaskID)
			return
		}
		projectID := page.ProjectID
		if page.IssueID != "" {
			if b.service.Ops[catalog.IssueGet].Operation == "" {
				http.NotFound(w, r)
				return
			}
			result := b.service.Gateway.Call(ctx, caller, catalog.IssueGet, map[string]any{"issue_id": page.IssueID})
			if !result.OK {
				page.Message, status = result.Error.Message, envelope.HTTPStatus(result)
			} else {
				var issue ports.Issue
				if json.Unmarshal(result.Data, &issue) != nil || string(issue.ID) != page.IssueID {
					http.Error(w, "Invalid issue response", http.StatusInternalServerError)
					return
				}
				page.Issue = &issue
				projectID = string(issue.Project)
			}
		}
		if cfg.ExecutionBoardEnabled && b.service.ExecutionBoardAssets != nil {
			board := url.URL{Path: b.basePath + boardPath + "/"}
			if projectID != "" {
				board.RawQuery = url.Values{"project_id": {projectID}}.Encode()
			}
			page.BoardURL = board.String()
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Same-origin form posts must carry the Origin enforced by serveWorkbench.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = workbenchPage.Execute(w, page)
}

func (b *taskBrowser) writeWorkbenchArtifact(ctx context.Context, w http.ResponseWriter, caller ports.Caller, taskID string) {
	result := b.service.Gateway.Call(ctx, caller, ports.OpArtifact, map[string]any{"task_id": taskID})
	if !result.OK {
		http.Error(w, result.Error.Message, envelope.HTTPStatus(result))
		return
	}
	var manifest ports.ArtifactManifest
	if json.Unmarshal(result.Data, &manifest) != nil || string(manifest.Task) != taskID ||
		!contract.ValidSHA(manifest.ID) || !contract.ValidSHA(manifest.PatchSHA) || manifest.Bytes < 0 {
		http.Error(w, "Invalid artifact manifest", http.StatusInternalServerError)
		return
	}
	// Read the full patch before sending headers so a failed chunk cannot leave a partial download.
	var patch bytes.Buffer
	for offset := int64(0); ; {
		result := b.service.Gateway.Call(ctx, caller, ports.OpArtifactRead, map[string]any{
			"task_id": taskID, "artifact_id": string(manifest.ID), "offset": offset,
		})
		if !result.OK {
			http.Error(w, result.Error.Message, envelope.HTTPStatus(result))
			return
		}
		var chunk ports.ArtifactChunk
		if json.Unmarshal(result.Data, &chunk) != nil || chunk.Offset != offset || chunk.Manifest.ID != manifest.ID ||
			int64(len(chunk.Data)) > manifest.Bytes-offset {
			http.Error(w, "Invalid artifact chunk", http.StatusInternalServerError)
			return
		}
		patch.Write(chunk.Data)
		offset += int64(len(chunk.Data))
		if chunk.NextOffset == nil {
			break
		}
		if *chunk.NextOffset != offset || len(chunk.Data) == 0 || offset == manifest.Bytes {
			http.Error(w, "Invalid artifact offset", http.StatusInternalServerError)
			return
		}
	}
	if int64(patch.Len()) != manifest.Bytes || contract.SHA256(patch.Bytes()) != manifest.PatchSHA {
		http.Error(w, "Invalid artifact patch", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+taskID+`.patch"`)
	w.Header().Set("Content-Length", strconv.FormatInt(manifest.Bytes, 10))
	_, _ = w.Write(patch.Bytes())
}

var workbenchAcceptancePage = template.Must(template.New("workbench-acceptance").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>ATO 人工验收</title></head><body><main>
<h1>ATO 人工验收</h1>
{{if .Message}}<p role="status">{{.Message}}</p>{{end}}
{{if .Login}}
<form method="post">
<label>个人凭据 <input type="password" name="credential" required maxlength="4096" autocomplete="current-password"></label>
<button name="action" value="login">登录</button>
</form>
{{else if .TaskPath}}
<p>任务 <a href="{{.TaskPath}}">{{.Task}}</a></p>
<p>状态 <code>{{.State}}</code>{{if .Reason}} · <code>{{.Reason}}</code>{{end}}</p>
{{if .Product}}<p>产物 <code>{{.Product}}</code></p>{{end}}
{{if .Binding}}
<form method="post">
<input type="hidden" name="binding" value="{{.Binding}}">
<input type="hidden" name="request_id" value="{{.Key}}">
<label>验收依据 <textarea name="evidence" rows="3" maxlength="8192" {{if .Member}}required{{end}}></textarea></label>
<button name="action" value="accept">确认验收当前产物</button>
</form>
{{end}}
{{end}}
</main></body></html>`))

func (b *taskBrowser) serveWorkbenchAcceptance(w http.ResponseWriter, r *http.Request, secure bool, query url.Values) {
	id, root, occurrence := query.Get("task_id"), query.Get("root_task_id"), query.Get("occurrence_id")
	product, run := ports.ProductID(query.Get("product_id")), ports.RunID(query.Get("run_id"))
	if len(query["task_id"]) != 1 || !contract.ValidID(id, "task") ||
		query.Has("root_task_id") && (len(query["root_task_id"]) != 1 || !contract.ValidID(root, "task")) ||
		query.Has("occurrence_id") && (len(query["occurrence_id"]) != 1 || !task.ValidOccurrence(occurrence)) ||
		query.Has("product_id") && (len(query["product_id"]) != 1 || !contract.ValidProduct(product)) ||
		query.Has("run_id") && (len(query["run_id"]) != 1 || !contract.ValidID(string(run), "run")) {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}
	if root == "" {
		root = id
	}
	member := id != root
	var generation int64
	if query.Has("generation") {
		var err error
		generation, err = strconv.ParseInt(query.Get("generation"), 10, 64)
		if err != nil || generation < 0 || !member || len(query["generation"]) != 1 {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
	}
	target := ports.TaskTarget{TaskID: ports.TaskID(root)}
	if member {
		child := ports.TaskID(id)
		target.ChildTaskID = &child
	}
	cfg := b.service.requestConfig(r.Context())
	// Same-origin form posts must carry the Origin enforced by serveWorkbench.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Add("Vary", "Cookie")
	page := struct {
		Login, Member                         bool
		Message, TaskPath, Task, Binding, Key string
		State, Reason                         string
		Product                               ports.ProductID
	}{Member: member}
	render := func(status int, message string) {
		page.Message = message
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_ = workbenchAcceptancePage.Execute(w, page)
	}
	p, session := b.principal(r, ports.OpTaskSurface)
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost:
		if !isFormURLEncoded(r) {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, min(cfg.MaxBodyBytes, 32<<10))
		if r.ParseForm() != nil {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		switch r.PostForm.Get("action") {
		case "login":
			loggedIn, err := b.authenticate(r.Context(), r.PostForm.Get("credential"))
			if err != nil || !loggedIn.HasScope(ports.OpTaskSurface) {
				page.Login = true
				render(http.StatusUnauthorized, "个人凭据无效。")
				return
			}
			if !b.login(w, loggedIn, secure) {
				http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
				return
			}
			b.revoke(session)
			http.Redirect(w, r, b.basePath+workbenchPath+"?"+query.Encode(), http.StatusSeeOther)
			return
		case "accept":
		default:
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if p.Name == "" {
		page.Login = true
		render(http.StatusUnauthorized, "")
		return
	}

	gateway := b.service.Gateway
	if gateway.Backend.Authorizer == nil || gateway.Backend.Queries == nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(auth.WithPrincipal(r.Context(), p), 15*time.Second)
	defer cancel()
	caller := auth.NetworkCaller(p, ports.OriginREST, p.Authority)
	access := ports.AuthorityRequest{Caller: caller, Operation: ports.OpTaskSurface, Task: &target}
	if _, err := gateway.Backend.Authorizer.Authorize(ctx, access); err != nil {
		http.NotFound(w, r)
		return
	}
	view, err := gateway.Backend.Queries.Status(ctx, caller, ports.StatusRequest{Target: target, Surface: true})
	row := view.Task.Task
	if err != nil || row.ID != ports.TaskID(id) ||
		member && (row.ParentID == nil || *row.ParentID != target.TaskID || row.Kind != ports.ChildTask && row.Kind != ports.FinalTask) ||
		!member && (row.ParentID != nil || row.Kind != ports.StandaloneTask) {
		http.NotFound(w, r)
		return
	}
	page.Task, page.TaskPath = id, b.basePath+presentation.TaskWebPath(row.ID)
	page.State = "unknown"
	if contract.ValidToken(string(view.Task.State)) {
		page.State = string(view.Task.State)
	}
	if reason := view.Task.Blocker; reason != nil && contract.ValidToken(string(*reason)) {
		page.Reason = string(*reason)
	}
	access.Operation = ports.OpAccept
	if !p.HasScope(ports.OpAccept) || b.service.Ops[ports.OpAccept].Operation == "" || gateway.Backend.Commands == nil {
		render(http.StatusForbidden, "当前凭据无权验收此任务。")
		return
	}
	if _, err := gateway.Backend.Authorizer.Authorize(ctx, access); err != nil {
		render(http.StatusForbidden, "当前凭据无权验收此任务。")
		return
	}
	binding := pendingWorkbenchAcceptance(view, p.Authority)
	if !member && binding != nil {
		local, ok := gateway.Backend.Commands.(*application.Local)
		if !ok || !workbenchLocalProductMatches(ctx, local, target.TaskID, *binding) {
			binding = nil
		}
	}
	if binding == nil {
		status := http.StatusOK
		if r.Method == http.MethodPost {
			status = http.StatusConflict
		}
		render(status, "当前任务状态无法提交此验收。请查看任务详情。")
		return
	}
	if occurrence != "" && binding.Occurrence != occurrence || product != "" && binding.Product != product ||
		run != "" && binding.Run != run || query.Has("generation") && binding.Generation != ports.Generation(generation) {
		render(http.StatusConflict, "此链接对应的验收已处理或当前产物已变更。")
		return
	}
	page.Product = binding.Product
	digest, err := contract.Digest([]any{root, id, binding.Product, binding.Run, binding.Generation, binding.Input, binding.Occurrence})
	if err != nil {
		http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodGet {
		page.Binding = string(digest)
		if page.Key, err = contract.NewID("request"); err != nil {
			http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
			return
		}
		render(http.StatusOK, "")
		return
	}
	if r.PostForm.Get("binding") != string(digest) {
		render(http.StatusConflict, "当前产物已变更，请重新打开任务。")
		return
	}
	args := map[string]any{"task_id": root, "request_id": r.PostForm.Get("request_id")}
	if member {
		args["child_task_id"] = id
	}
	note := r.PostForm.Get("evidence")
	if member {
		pin := task.MemberAcceptance(*view.SurfaceMember)
		checkpoint := ports.ParentSnapshot{Task: ports.TaskBinding{ID: target.TaskID}, Stop: view.SurfaceStopped}
		if err := parent.CheckAcceptanceBinding(checkpoint, view.SurfaceMember, pin, []byte(note), binding.Occurrence); err != nil {
			render(http.StatusBadRequest, "请填写有效的验收依据。")
			return
		}
	}
	if strings.TrimSpace(note) != "" {
		args["evidence"] = note
	}
	if binding.Occurrence != "" {
		args["occurrence_id"] = binding.Occurrence
	} else {
		args["product_id"], args["run_id"] = string(binding.Product), string(binding.Run)
	}
	result := gateway.Call(ctx, caller, ports.OpAccept, args)
	if !result.OK {
		render(envelope.HTTPStatus(result), result.Error.Message)
		return
	}
	var receipt ports.ControlReceipt
	if json.Unmarshal(result.Data, &receipt) == nil && receipt.State == ports.EffectApplied {
		render(http.StatusOK, "操作已记录。")
		return
	}
	render(http.StatusOK, "请求已受理。请刷新任务查看执行结果。")
}

func workbenchLocalProductMatches(ctx context.Context, local *application.Local, id ports.TaskID, binding presentation.SurfaceAcceptance) bool {
	if local == nil || local.NodeStore || local.Rows == nil || local.Products == nil {
		return false
	}
	row, err := local.Rows.Task(ctx, id)
	if err != nil || row.Summary.Task.ID != id || row.Summary.Task.Kind != ports.StandaloneTask ||
		row.Summary.Task.Node != nil || row.Origin.Kind == "cluster_host_git" || row.Origin.Kind == "cluster" ||
		row.Worktree == nil || !task.ManualActionPending(row) ||
		row.Product.ID != binding.Product || row.Product.Run.RunID != binding.Run {
		return false
	}
	// Use the same checkout witness as local acceptance. The command repeats
	// this check under its worktree lease before recording the decision.
	current, err := local.Products.Snapshot(ctx, atoruntime.Worktree(*row.Worktree))
	return err == nil && task.ValidateAcceptance(row, &current.ID, nil, nil, nil) == nil
}

func pendingWorkbenchAcceptance(view ports.StatusView, authority ports.Authority) *presentation.SurfaceAcceptance {
	if view.Task.Task.Kind != ports.StandaloneTask {
		return pendingWorkbenchMemberAcceptance(view)
	}
	// Cluster status binds occurrences and criteria to the stored product.
	// It has no standalone checkout witness for the product and frozen base
	// checked by AcceptStandalone on the execution node.
	if authority == ports.ClusterAuthority {
		return nil
	}
	// Standalone Accept requires a completed product. The board can advertise
	// a pending manual gate earlier, while the task is still blocked.
	if view.Task.State != "completed" {
		return nil
	}
	status := record.Get[record.Object](record.Object{"status": view.Document}, "status")
	execution := record.Get[record.Object](status, "execution")
	if record.Get[bool](status, "legacy_advisory_completion") || record.Get[bool](status, "stop_requested") ||
		record.Get[bool](execution, "stop_requested") {
		return nil
	}
	product := record.Get[record.Object](status, "product")
	id, run := record.Get[ports.ProductID](product, "product_id"), record.Get[ports.RunID](product, "run_id")
	currentRun := view.SurfaceRun
	if view.Run != nil {
		if view.Run.Stop || view.Run.State != ports.RunSettled || view.Run.Binding.RunID != run {
			return nil
		}
		if currentRun == nil {
			currentRun = &view.Run.Binding.RunID
		}
	}
	if !contract.ValidProduct(id) || !contract.ValidID(string(run), "run") || !record.Equal(currentRun, &run) {
		return nil
	}
	binding := &presentation.SurfaceAcceptance{Product: id, Run: run}
	if o := view.AcceptanceOccurrence; o != nil && task.ValidOccurrence(o.ID) && o.Kind == ports.CommandAccept &&
		o.TaskID == view.Task.Task.ID && o.ProductID == id && record.Equal(o.RunID, &run) {
		binding.Occurrence = o.ID
	}
	receipt := record.Get[record.Object](status, "acceptance")
	if record.Get[ports.EffectState](receipt, "state") == ports.EffectApplied &&
		record.Get[ports.ProductID](receipt, "product_id") == id && record.Get[ports.RunID](receipt, "run_id") == run {
		return nil
	}
	// The status receipt may contain only a run ID. The criterion evidence
	// checks the current product and base, including when a run has multiple products.
	pending := slices.ContainsFunc(view.Criteria, func(c ports.CriterionEvidence) bool {
		return c.Criterion.Kind == ports.ManualCriterion && c.State != "passed"
	})
	if !pending {
		return nil
	}
	return binding
}

func pendingWorkbenchMemberAcceptance(view ports.StatusView) *presentation.SurfaceAcceptance {
	m := view.SurfaceMember
	if view.SurfaceStopped || m == nil || m.Task.ID != view.Task.Task.ID || m.Approval != nil ||
		(m.State != "awaiting_acceptance" && m.State != "passed") {
		return nil
	}
	binding := task.MemberAcceptance(*m)
	if binding == nil || !contract.ValidProduct(binding.ProductID) || !contract.ValidID(string(binding.RunID), "run") ||
		!contract.ValidSHA(binding.InputSHA256) {
		return nil
	}
	if m.State == "passed" {
		checkpoint := record.Get[record.Object](record.Object{"member": m.Document}, "member")
		if len(record.Get[[]string](checkpoint, "manual_criteria")) == 0 {
			return nil
		}
	}
	occurrence := task.MemberDecision(m.Task.ID, *binding)
	if _, recorded := parent.ReadMemberDecision(*m, occurrence.ID); recorded {
		return nil
	}
	return &presentation.SurfaceAcceptance{Product: binding.ProductID, Run: binding.RunID,
		Generation: binding.Generation, Input: binding.InputSHA256, Occurrence: occurrence.ID}
}

func (b *taskBrowser) serveWorkbenchAPI(w http.ResponseWriter, r *http.Request, api string) {
	cfg := b.service.requestConfig(r.Context())
	if api == "board/capabilities" && cfg.ExecutionBoardEnabled && r.Method == http.MethodGet {
		w.Header().Add("Vary", "Cookie")
		principal, _ := b.principal(r, "")
		if principal.Name == "" {
			write(w, envelope.Fail(ports.ErrAuthRequired, "", nil))
			return
		}
		if !principal.HasScope(ports.OpExecutionBoard) {
			write(w, envelope.Fail(ports.ErrForbidden, "", nil))
			return
		}
		write(w, envelope.OK(b.boardCapabilities(cfg, principal)))
		return
	}
	create := api == "board/tasks" && r.Method == http.MethodPost
	if create {
		api = "tasks"
	}
	apiPath := "/api/v1/" + api
	matched, ok := matchRoute(r.Method, apiPath, b.service.routes)
	if r.Method == executionBoardRoute.Method && strings.TrimSuffix(apiPath, "/") == executionBoardRoute.Path {
		matched, ok = matchedRoute{route: executionBoardRoute}, true
	}
	op := matched.route.Operation
	if create && !cfg.ExecutionBoardEnabled {
		http.NotFound(w, r)
		return
	}
	boardHistory := op == ports.OpList && r.URL.Query().Get("history_view") != ""
	board := cfg.ExecutionBoardEnabled && (create || boardHistory || boardTaskOperation(op, true))
	if board && !boardHistory && (create || !boardTaskOperation(op, false)) && !cfg.ExecutionBoardActions {
		write(w, envelope.Fail(ports.ErrForbidden, "", nil))
		return
	}
	legacyAvailable := b.service.projectWorkbenchAvailable()
	if !board && (op == ports.OpExecutionBoard || !legacyAvailable) {
		http.NotFound(w, r)
		return
	}
	required := catalog.ProjectList
	if board {
		required = ""
		w.Header().Add("Vary", "Cookie")
	}
	p, _ := b.principal(r, required)
	if p.Name == "" {
		if board {
			write(w, envelope.Fail(ports.ErrAuthRequired, "", nil))
		} else {
			http.Error(w, "Sign in required", http.StatusUnauthorized)
		}
		return
	}
	legacy := legacyAvailable && (catalog.WorkbenchOperation(op) || workbenchTaskOperation(op))
	if !ok || !board && !legacy || catalog.IsResourceOperation(op) && b.service.Gateway.ProjectResourceBackend() == nil {
		http.NotFound(w, r)
		return
	}
	r = r.Clone(auth.WithPrincipal(r.Context(), p))
	r.URL.Path = apiPath
	if board && op == ports.OpActivity && strings.HasSuffix(apiPath, "/stream") {
		r = r.WithContext(context.WithValue(r.Context(), activitySessionKey{}, func() bool { current, _ := b.principal(r, ports.OpActivity); return current.Name == p.Name }))
	}
	b.service.serveOperation(w, r, matched, board)
}
