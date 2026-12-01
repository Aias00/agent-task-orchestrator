// Package http serves authenticated REST and colocated MCP Streamable HTTP.
package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/mcpbridge"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

// Service binds gateway dispatch to REST routes from catalog.
type Service struct {
	Config   auth.Config
	Gateway  *gateway.Gateway
	Ops      map[ports.Operation]catalog.OperationMeta
	MCPPath  string
	BasePath string // Optional single URL path segment under which the service is mounted.
	routes   []catalog.Route
}

const maxBasePathSegmentLen = 64

var basePathSegment = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

// NormalizeBasePath validates a mount path and removes its optional trailing slash.
func NormalizeBasePath(path string) (string, error) {
	if path == "" || path == "/" {
		return "", nil
	}
	segment, ok := strings.CutPrefix(strings.TrimSuffix(path, "/"), "/")
	if !ok || len(segment) > maxBasePathSegmentLen || segment == "." || segment == ".." || !basePathSegment.MatchString(segment) {
		return "", errors.New("base path must be / or a single URL path segment (<=64 chars) using letters, digits, '.', '_', '~', or '-'")
	}
	return "/" + segment, nil
}

// NewHandler returns the authenticated HTTP handler including MCP when configured.
func (s *Service) NewHandler() http.Handler {
	basePath, err := NormalizeBasePath(s.BasePath)
	if err != nil {
		return http.NotFoundHandler()
	}
	if s.Gateway.Backend.Projects == nil {
		s.Ops = catalog.WithoutWorkbench(s.Ops)
	}
	s.routes = catalog.RoutesFor(s.Ops)
	var inner http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.dispatch(w, r, basePath)
	})
	if s.MCPPath != "" {
		inner = wrapMCP(inner, s)
	}
	api := &auth.Boundary{Config: s.Config, Handler: inner, Reject: s.reject}
	browser := taskBrowser{service: s, basePath: basePath}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Gateway.Backend.Projects != nil && (r.URL.Path == workbenchPath || strings.HasPrefix(r.URL.Path, workbenchPath+"/")) {
			browser.serveWorkbench(w, r)
			return
		}
		if s.Ops[ports.OpTaskSurface].Operation == ports.OpTaskSurface && strings.HasPrefix(r.URL.Path, presentation.TaskWebPrefix) {
			browser.serve(w, r)
			return
		}
		api.ServeHTTP(w, r)
	})
	if basePath == "" {
		return handler
	}
	mounted := http.StripPrefix(basePath, handler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != basePath && !strings.HasPrefix(r.URL.Path, basePath+"/") {
			http.NotFound(w, r)
			return
		}
		mounted.ServeHTTP(w, r)
	})
}

func wrapMCP(next http.Handler, s *Service) http.Handler {
	mcpHandler := mcpbridge.NewHTTP(s.Gateway, s.Config)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.isMCP(r) {
			mcpHandler.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Service) isMCP(r *http.Request) bool {
	return s.MCPPath != "" && (r.URL.Path == s.MCPPath || strings.HasPrefix(r.URL.Path, s.MCPPath+"/"))
}

func (s *Service) reject(r *http.Request, p auth.Principal, res envelope.Result) envelope.Result {
	op, transport := ports.Operation(""), ingress.REST
	if s.isMCP(r) {
		transport = ingress.MCPHTTP
	} else if rt, ok := matchRoute(r.Method, r.URL.Path, s.routes); ok {
		op = rt.route.Operation
	} else {
		return res
	}
	caller := auth.NetworkCaller(p, ports.OriginREST, p.Authority)
	ctx, attempt := ingress.Start(r.Context(), s.Gateway.Backend.Ingress, caller, transport, op)
	return ingress.Finish(ctx, s.Gateway.Backend.Ingress, attempt, res)
}

func (s *Service) dispatch(w http.ResponseWriter, r *http.Request, basePath string) {
	switch {
	case r.Method == "GET" && r.URL.Path == "/health":
		s.health(w, r)
		return
	case r.Method == "GET" && r.URL.Path == "/api/v1/openapi.json":
		s.openapi(w, r, basePath)
		return
	}
	matched, ok := matchRoute(r.Method, r.URL.Path, s.routes)
	if !ok {
		write(w, envelope.Fail(ports.ErrNotFound, "", nil))
		return
	}
	s.serveOperation(w, r, matched)
}

func (s *Service) serveOperation(w http.ResponseWriter, r *http.Request, matched matchedRoute) {
	rt := matched.route
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		write(w, envelope.Fail(ports.ErrAuthRequired, "", nil))
		return
	}
	caller := auth.NetworkCaller(principal, ports.OriginREST, principal.Authority)
	traceCtx, attempt := ingress.Start(r.Context(), s.Gateway.Backend.Ingress, caller, ingress.REST, rt.Operation)
	args, err := s.parseRequest(r, rt, matched.vars)
	if err != nil {
		write(w, ingress.Finish(traceCtx, s.Gateway.Backend.Ingress, attempt, envelope.FromError(err)))
		return
	}
	ctx, cancel := context.WithTimeout(traceCtx, 15*time.Second)
	defer cancel()
	res := ingress.Finish(traceCtx, s.Gateway.Backend.Ingress, attempt, s.Gateway.Call(ctx, caller, rt.Operation, args))
	status := envelope.HTTPStatus(res)
	if !res.OK && res.Error != nil && res.Error.Code == ports.ErrAuthRequired {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	if rt.Operation == ports.OpSubmit || rt.Operation == ports.OpResume || rt.Operation == catalog.OpTriggerFire || ports.CommandKind(rt.Operation).StandaloneMaintenance() {
		if res.OK {
			status = 202
		}
	}
	writeStatus(w, res, status)
}

func (s *Service) parseRequest(r *http.Request, rt catalog.Route, vars map[string]string) (map[string]any, error) {
	args := map[string]any{}
	for k, v := range vars {
		args[k] = v
	}
	if r.Method == "GET" {
		seen := map[string]bool{}
		query := r.URL.Query()
		_, workbench := catalog.WorkbenchFields[rt.Operation]
		collaboration := workbench || catalog.Collaboration(rt.Operation)
		if rt.Operation == ports.OpTaskSurface || collaboration {
			var err error
			query, err = url.ParseQuery(r.URL.RawQuery)
			if _, overridesTask := query["task_id"]; err != nil || overridesTask {
				return nil, &ports.APIError{Code: ports.ErrUsage}
			}
		}
		for key, vals := range query {
			if _, positional := vars[key]; len(vals) != 1 || seen[key] || (collaboration || rt.Operation == ports.OpDecisionReceipt) && positional {
				return nil, &ports.APIError{Code: ports.ErrUsage}
			}
			seen[key] = true
			if !collaboration && rt.Operation != ports.OpActionItems && key != "path" && (vals[0] == "true" || vals[0] == "false") {
				args[key] = vals[0] == "true"
			} else {
				args[key] = vals[0]
			}
		}
		return args, nil
	}
	if len(r.URL.Query()) > 0 {
		return nil, &ports.APIError{Code: ports.ErrUsage}
	}
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		args["request_id"] = key
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		media, _, err := mime.ParseMediaType(ct)
		if err != nil || media != "application/json" {
			return nil, &ports.APIError{Code: ports.ErrUsage}
		}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, s.Config.MaxBodyBytes+1))
	if err != nil {
		return nil, &ports.APIError{Code: ports.ErrInvalidJSON}
	}
	if int64(len(body)) > s.Config.MaxBodyBytes {
		return nil, &ports.APIError{Code: ports.ErrBodyTooLarge}
	}
	if len(body) == 0 {
		return args, nil
	}
	parsed, err := validate.StrictObject(body)
	if err != nil {
		return nil, err
	}
	for k, v := range parsed {
		if _, exists := args[k]; exists {
			return nil, &ports.APIError{Code: ports.ErrUsage}
		}
		args[k] = v
	}
	return args, nil
}

func (s *Service) health(w http.ResponseWriter, r *http.Request) {
	if _, ok := auth.PrincipalFromContext(r.Context()); !ok {
		write(w, envelope.Fail(ports.ErrAuthRequired, "", nil))
		return
	}
	if s.Gateway.Backend.Health == nil {
		write(w, envelope.Fail(ports.ErrInternal, "Health backend is not wired.", nil))
		return
	}
	view, err := s.Gateway.Backend.Health.Health(r.Context(), ports.Caller{Origin: ports.OriginREST})
	if err != nil {
		write(w, envelope.FromError(err))
		return
	}
	write(w, envelope.OK(view))
}

func (s *Service) openapi(w http.ResponseWriter, r *http.Request, basePath string) {
	if _, ok := auth.PrincipalFromContext(r.Context()); !ok {
		write(w, envelope.Fail(ports.ErrAuthRequired, "", nil))
		return
	}
	doc := minimalOpenAPI(s.Ops)
	if basePath != "" {
		doc["servers"] = []map[string]string{{"url": basePath}}
	}
	write(w, envelope.OK(doc))
}

func write(w http.ResponseWriter, res envelope.Result) {
	writeStatus(w, res, envelope.HTTPStatus(res))
}

func writeStatus(w http.ResponseWriter, res envelope.Result, status int) {
	if res.IngressID != "" {
		w.Header().Set(ingress.Header, res.IngressID)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(res)
}

func minimalOpenAPI(ops map[ports.Operation]catalog.OperationMeta) map[string]any {
	paths := map[string]any{}
	for _, rt := range catalog.RoutesFor(ops) {
		entry := map[string]any{
			"operationId": string(rt.Operation),
			"description": ops[rt.Operation].Description,
		}
		method := strings.ToLower(rt.Method)
		if block, ok := paths[rt.Path].(map[string]any); ok {
			block[method] = entry
		} else {
			paths[rt.Path] = map[string]any{method: entry}
		}
	}
	return map[string]any{
		"openapi":    "3.1.0",
		"info":       map[string]any{"title": "ATO REST API", "version": "1"},
		"paths":      paths,
		"components": map[string]any{"securitySchemes": map[string]any{"bearerAuth": map[string]any{"type": "http", "scheme": "bearer"}}},
	}
}
