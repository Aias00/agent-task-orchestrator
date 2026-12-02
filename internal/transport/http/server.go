// Package http serves authenticated REST and colocated MCP Streamable HTTP.
package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/telemetry"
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
	Config    auth.Config
	Gateway   *gateway.Gateway
	Ops       map[ports.Operation]catalog.OperationMeta
	MCPPath   string
	BasePath  string              // Optional single URL path segment under which the service is mounted.
	Role      string              // Optional service role for telemetry ("standalone", "cluster").
	Telemetry *telemetry.Registry // Optional Prometheus registry; auto-initialized in NewHandler if nil.
	AccessLog *telemetry.Logger   // Optional structured access logger.
	routes    []catalog.Route
}

// NewAccessLogger returns a telemetry.Logger constrained to this service's
// configured principal names and protected against emitting principal tokens.
func (s *Service) NewAccessLogger(w io.Writer) *telemetry.Logger {
	allowed := make(map[string]bool, len(s.Config.Principals))
	protected := make([]string, 0, len(s.Config.Principals))
	for name, p := range s.Config.Principals {
		allowed[string(name)] = true
		if p.Token != "" {
			protected = append(protected, p.Token)
		}
	}
	return telemetry.NewLoggerWithConfig(w, telemetry.LoggerConfig{
		AllowedPrincipals: allowed,
		ProtectedValues:   protected,
	})
}

func (s *Service) telemetryRole() string {
	if s.Role != "" {
		return s.Role
	}
	return "standalone"
}

func (s *Service) recordTelemetry(r *http.Request, op string, status int, dur time.Duration, principal ports.PrincipalID, ingressID string, errCode ports.ErrorCode) {
	role := s.telemetryRole()
	if s.Telemetry != nil {
		s.Telemetry.RecordRequest(role, op, status, dur)
		if errCode == ports.ErrAuthRequired || errCode == ports.ErrForbidden {
			s.Telemetry.RecordAuthRejection(role, string(errCode))
		}
	}
	if s.AccessLog != nil {
		_ = s.AccessLog.Log(telemetry.AccessEvent{
			Role:      role,
			Method:    r.Method,
			Operation: op,
			Status:    status,
			LatencyMS: float64(dur) / float64(time.Millisecond),
			Principal: string(principal),
			IngressID: ingressID,
			ErrorCode: string(errCode),
		})
	}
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
	if s.Telemetry == nil {
		s.Telemetry = telemetry.NewRegistry()
	}
	if s.Gateway.Backend.Projects == nil {
		s.Ops = catalog.WithoutWorkbench(s.Ops)
	}
	for _, p := range s.Config.Principals {
		if p.Authority == ports.LocalAuthority && p.LocalMaintenance {
			ops := maps.Clone(s.Ops)
			for op, meta := range catalog.LocalOperations {
				if ports.CommandKind(op).StandaloneMaintenance() {
					ops[op] = meta
				}
			}
			s.Ops = ops
			break
		}
	}
	s.routes = catalog.RoutesFor(s.Ops)
	metricsHandler := s.Telemetry.Handler()
	var inner http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.dispatch(w, r, basePath, metricsHandler)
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

func (s *Service) classifyEndpoint(r *http.Request) (ports.Operation, string, string, bool) {
	if s.isMCP(r) {
		return "", "mcp", ingress.MCPHTTP, true
	}
	if rt, ok := matchRoute(r.Method, r.URL.Path, s.routes); ok {
		return rt.route.Operation, string(rt.route.Operation), ingress.REST, true
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/health":
		return "", "health", ingress.REST, false
	case r.Method == http.MethodGet && r.URL.Path == "/metrics":
		return "", "metrics", ingress.REST, false
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/openapi.json":
		return "", "openapi", ingress.REST, false
	default:
		return "", "other", ingress.REST, false
	}
}

func (s *Service) reject(r *http.Request, p auth.Principal, res envelope.Result) envelope.Result {
	op, opLabel, transport, trackIngress := s.classifyEndpoint(r)
	if trackIngress {
		caller := auth.NetworkCaller(p, ports.OriginREST, p.Authority)
		ctx, attempt := ingress.Start(r.Context(), s.Gateway.Backend.Ingress, caller, transport, op)
		res = ingress.Finish(ctx, s.Gateway.Backend.Ingress, attempt, res)
	}
	var errCode ports.ErrorCode
	if res.Error != nil {
		errCode = res.Error.Code
	}
	s.recordTelemetry(r, opLabel, envelope.HTTPStatus(res), 0, p.Name, res.IngressID, errCode)
	return res
}

func (s *Service) dispatch(w http.ResponseWriter, r *http.Request, basePath string, metricsHandler http.Handler) {
	switch {
	case r.Method == "GET" && r.URL.Path == "/health":
		s.health(w, r)
		return
	case r.Method == "GET" && r.URL.Path == "/metrics":
		s.metrics(w, r, metricsHandler)
		return
	case r.Method == "GET" && r.URL.Path == "/api/v1/openapi.json":
		s.openapi(w, r, basePath)
		return
	}
	matched, ok := matchRoute(r.Method, r.URL.Path, s.routes)
	if !ok {
		res := envelope.Fail(ports.ErrNotFound, "", nil)
		write(w, res)
		p, _ := auth.PrincipalFromContext(r.Context())
		s.recordTelemetry(r, "other", envelope.HTTPStatus(res), 0, p.Name, res.IngressID, ports.ErrNotFound)
		return
	}
	s.serveOperation(w, r, matched)
}

func (s *Service) serveOperation(w http.ResponseWriter, r *http.Request, matched matchedRoute) {
	start := time.Now()
	rt := matched.route
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		res := envelope.Fail(ports.ErrAuthRequired, "", nil)
		write(w, res)
		s.recordTelemetry(r, string(rt.Operation), envelope.HTTPStatus(res), time.Since(start), "", res.IngressID, ports.ErrAuthRequired)
		return
	}
	caller := auth.NetworkCaller(principal, ports.OriginREST, principal.Authority)
	traceCtx, attempt := ingress.Start(r.Context(), s.Gateway.Backend.Ingress, caller, ingress.REST, rt.Operation)
	args, err := s.parseRequest(r, rt, matched.vars)
	if err != nil {
		res := ingress.Finish(traceCtx, s.Gateway.Backend.Ingress, attempt, envelope.FromError(err))
		status := envelope.HTTPStatus(res)
		writeStatus(w, res, status)
		var errCode ports.ErrorCode
		if res.Error != nil {
			errCode = res.Error.Code
		}
		s.recordTelemetry(r, string(rt.Operation), status, time.Since(start), principal.Name, res.IngressID, errCode)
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
	var errCode ports.ErrorCode
	if !res.OK && res.Error != nil {
		errCode = res.Error.Code
	}
	s.recordTelemetry(r, string(rt.Operation), status, time.Since(start), principal.Name, res.IngressID, errCode)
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
	start := time.Now()
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		res := envelope.Fail(ports.ErrAuthRequired, "", nil)
		write(w, res)
		s.recordTelemetry(r, "health", envelope.HTTPStatus(res), time.Since(start), "", res.IngressID, ports.ErrAuthRequired)
		return
	}
	if s.Gateway.Backend.Health == nil {
		res := envelope.Fail(ports.ErrInternal, "Health backend is not wired.", nil)
		write(w, res)
		s.recordTelemetry(r, "health", envelope.HTTPStatus(res), time.Since(start), principal.Name, res.IngressID, ports.ErrInternal)
		return
	}
	view, err := s.Gateway.Backend.Health.Health(r.Context(), ports.Caller{Origin: ports.OriginREST})
	if err != nil {
		res := envelope.FromError(err)
		write(w, res)
		var errCode ports.ErrorCode
		if res.Error != nil {
			errCode = res.Error.Code
		}
		s.recordTelemetry(r, "health", envelope.HTTPStatus(res), time.Since(start), principal.Name, res.IngressID, errCode)
		return
	}
	res := envelope.OK(view)
	write(w, res)
	s.recordTelemetry(r, "health", envelope.HTTPStatus(res), time.Since(start), principal.Name, res.IngressID, "")
}

func (s *Service) metrics(w http.ResponseWriter, r *http.Request, metricsHandler http.Handler) {
	start := time.Now()
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		res := envelope.Fail(ports.ErrAuthRequired, "", nil)
		w.Header().Set("WWW-Authenticate", "Bearer")
		write(w, res)
		s.recordTelemetry(r, "metrics", envelope.HTTPStatus(res), time.Since(start), "", res.IngressID, ports.ErrAuthRequired)
		return
	}
	if !principal.HasScope(ports.OpRuntimeStatus) {
		res := envelope.Fail(ports.ErrForbidden, "", nil)
		write(w, res)
		s.recordTelemetry(r, "metrics", envelope.HTTPStatus(res), time.Since(start), principal.Name, res.IngressID, ports.ErrForbidden)
		return
	}
	metricsHandler.ServeHTTP(w, r)
	s.recordTelemetry(r, "metrics", http.StatusOK, time.Since(start), principal.Name, "", "")
}

func (s *Service) openapi(w http.ResponseWriter, r *http.Request, basePath string) {
	start := time.Now()
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		res := envelope.Fail(ports.ErrAuthRequired, "", nil)
		write(w, res)
		s.recordTelemetry(r, "openapi", envelope.HTTPStatus(res), time.Since(start), "", res.IngressID, ports.ErrAuthRequired)
		return
	}
	doc := minimalOpenAPI(s.Ops)
	if basePath != "" {
		doc["servers"] = []map[string]string{{"url": basePath}}
	}
	res := envelope.OK(doc)
	write(w, res)
	s.recordTelemetry(r, "openapi", envelope.HTTPStatus(res), time.Since(start), principal.Name, res.IngressID, "")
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
