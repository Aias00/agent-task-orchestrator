package http

import (
	"context"
	_ "embed"
	"html/template"
	"net/http"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation/web"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

const workbenchPath = "/workbench"

func (s *Service) legacyWorkbenchAvailable() bool {
	return s.Gateway.Backend.Projects != nil || !s.Cluster && s.Ops[ports.OpSubmit].Operation != ""
}

func workbenchTaskOperation(op ports.Operation) bool {
	switch op {
	case ports.OpList, ports.OpSubmit, ports.OpArtifact, ports.OpArtifactRead:
		return true
	default:
		return false
	}
}

//go:embed workbench.html
var workbenchHTML string

//go:embed workbench.js
var workbenchJS string

//go:embed workbench_delivery.js
var workbenchDeliveryJS string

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
	p, session := b.principal(r, catalog.ProjectList)
	if r.Method == http.MethodGet {
		var script string
		switch r.URL.Path {
		case workbenchPath + "/ui.js":
			script = workbenchJS
		case workbenchPath + "/delivery.js":
			script = workbenchDeliveryJS
		case workbenchPath + "/team.js":
			script = web.TeamWorkflow
		}
		if script != "" {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write([]byte(script))
			return
		}
	}
	if r.URL.Path != workbenchPath {
		http.NotFound(w, r)
		return
	}
	message := ""
	issueID := r.URL.Query().Get("issue")
	if !contract.ValidID(issueID, "issue") {
		issueID = ""
	}
	projectID := r.URL.Query().Get("project")
	if !contract.ValidID(projectID, "project") {
		projectID = ""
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
				issueID = id
			}
			if id := r.PostForm.Get("project_id"); contract.ValidID(id, "project") {
				projectID = id
			}
			loggedIn, err := b.authenticate(r.Context(), r.PostForm.Get("credential"))
			if err != nil || !loggedIn.HasScope(catalog.ProjectList) {
				message, status = "个人凭据无效。", http.StatusUnauthorized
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
			target := b.basePath + workbenchPath
			if issueID != "" {
				target += "?issue=" + issueID
			} else if projectID != "" {
				target += "?project=" + projectID
			}
			http.Redirect(w, r, target, http.StatusSeeOther)
			return
		}
	case http.MethodGet:
		if p.Name == "" {
			status = http.StatusUnauthorized
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = workbenchPage.Execute(w, struct {
		BasePath   string
		Principal  ports.PrincipalID
		Message    string
		Issue      string
		Project    string
		Write      bool
		Resources  bool
		Automation bool
		Projects   bool
		LocalTasks bool
		Submit     bool
	}{
		BasePath: b.basePath, Principal: p.Name, Message: message, Issue: issueID, Project: projectID,
		Write: p.HasScope(catalog.IssueCreate), Resources: b.service.Gateway.ProjectResourceBackend() != nil &&
			b.service.Ops[ports.OpProjectResourceList].Operation != "",
		Automation: b.service.Ops[catalog.OpTriggerList].Operation != "",
		Projects:   b.service.Gateway.Backend.Projects != nil,
		LocalTasks: p.Authority == ports.LocalAuthority && p.HasScope(ports.OpList),
		Submit:     p.Authority == ports.LocalAuthority && p.TaskWorkspaces && p.HasScope(ports.OpSubmit),
	})
}

func (b *taskBrowser) serveWorkbenchAPI(w http.ResponseWriter, r *http.Request, api string) {
	cfg := b.service.requestConfig(r.Context())
	apiPath := "/api/v1/" + api
	matched, ok := matchRoute(r.Method, apiPath, b.service.routes)
	if r.Method == executionBoardRoute.Method && strings.TrimSuffix(apiPath, "/") == executionBoardRoute.Path {
		matched, ok = matchedRoute{route: executionBoardRoute}, true
	}
	op := matched.route.Operation
	board := cfg.ExecutionBoardEnabled && boardTaskOperation(op, cfg.ExecutionBoardActions)
	legacyAvailable := b.service.legacyWorkbenchAvailable()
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
	b.service.serveOperation(w, r, matched, board)
}
