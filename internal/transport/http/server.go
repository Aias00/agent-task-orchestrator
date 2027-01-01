// Package http serves authenticated REST and colocated MCP Streamable HTTP.
package http

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"math"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/telemetry"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/mcpbridge"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

// Service binds gateway dispatch to REST routes from catalog.
type Service struct {
	Config                auth.Config
	ConfigSource          func() auth.Config
	Gateway               *gateway.Gateway
	Ops                   map[ports.Operation]catalog.OperationMeta
	MCPPath               string
	Cluster               bool
	BasePath              string              // Optional single URL path segment under which the service is mounted.
	Role                  string              // Optional service role for telemetry ("standalone", "cluster").
	Telemetry             *telemetry.Registry // Optional Prometheus registry; auto-initialized in NewHandler if nil.
	ExecutionBoardAssets  *ExecutionBoardAssets
	LoginRateLimit        LoginRateLimit // Optional browser login failure rate limit; zero uses safe defaults.
	TrustedProxyCIDRs     []netip.Prefix // Optional trusted proxy CIDRs for client IP extraction.
	TrustUnixSocketProxy  bool           // Trust forwarded client headers when serving behind a local Unix socket proxy.
	BrowserRevocationPath string         // Optional durable path for persisted browser session revocations.
	routes                []catalog.Route
	boardSequence         atomic.Int64
}

func (s *Service) currentConfig() auth.Config {
	if s.ConfigSource != nil {
		return s.ConfigSource()
	}
	return s.Config
}

func (s *Service) requestConfig(ctx context.Context) auth.Config {
	if cfg, ok := auth.ConfigFromContext(ctx); ok {
		return cfg
	}
	return s.currentConfig()
}

func (s *Service) telemetryRole() string {
	if s.Role != "" {
		return s.Role
	}
	return "standalone"
}

func (s *Service) recordTelemetry(op string, status int, dur time.Duration, errCode ports.ErrorCode) {
	role := s.telemetryRole()
	if s.Telemetry != nil {
		s.Telemetry.RecordRequest(role, op, status, dur)
		if errCode == ports.ErrAuthRequired || errCode == ports.ErrForbidden {
			s.Telemetry.RecordAuthRejection(role, string(errCode))
		}
	}
}

// NormalizeBasePath validates the service mount path.
func NormalizeBasePath(path string) (string, error) { return contract.NormalizeBasePath(path) }

// NewHandler returns the authenticated HTTP handler including MCP when configured.
func (s *Service) NewHandler() http.Handler {
	basePath, err := NormalizeBasePath(s.BasePath)
	if err != nil {
		return http.NotFoundHandler()
	}
	if s.Telemetry == nil {
		s.Telemetry = telemetry.NewRegistry()
	}
	if !s.Gateway.Backend.WorkbenchConfigured() {
		without := catalog.WithoutWorkbench(s.Ops)
		if s.Gateway.Backend.Resources != nil {
			for op, meta := range s.Ops {
				if catalog.IsResourceOperation(op) {
					without[op] = meta
				}
			}
		}
		s.Ops = without
	}
	for _, p := range s.currentConfig().Principals {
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
		inner = s.wrapMCP(inner, mcpbridge.NewHTTP)
	}
	api := &auth.Boundary{ConfigSource: s.currentConfig, Handler: inner, Reject: s.reject}
	browser := newTaskBrowser(s, basePath)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == workbenchPath || strings.HasPrefix(p, workbenchPath+"/") {
			board := p == boardPath || strings.HasPrefix(p, boardPath+"/") ||
				strings.TrimSuffix(p, "/") == workbenchAPIPath+"execution-board"
			workbenchAPI := strings.HasPrefix(p, workbenchAPIPath)
			if p != workbenchPath && !board && !workbenchAPI {
				http.NotFound(w, r)
				return
			}
			cfg := s.currentConfig()
			if board || s.legacyWorkbenchAvailable() || cfg.ExecutionBoardEnabled && workbenchAPI {
				ctx := auth.WithLiveConfig(auth.WithConfig(r.Context(), cfg), s.currentConfig)
				browser.serveWorkbench(w, r.WithContext(ctx))
				return
			}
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

func (s *Service) wrapMCP(next http.Handler, build func(*gateway.Gateway, auth.Config, bool) (http.Handler, error)) http.Handler {
	type cachedMCPHandler struct {
		gen     uint64
		handler http.Handler
	}
	var cached atomic.Pointer[cachedMCPHandler]
	var mu sync.Mutex
	var cfg auth.Config
	var active http.Handler
	handlerFor := func(pinned auth.Config) (http.Handler, error) {
		gen := pinned.Generation()
		if gen > 0 {
			if entry := cached.Load(); entry != nil && entry.gen == gen {
				return entry.handler, nil
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if active != nil && (gen > 0 && cfg.Generation() == gen || gen == 0 && cfg.Generation() == 0 && reflect.DeepEqual(cfg, pinned)) {
			return active, nil
		}
		handler, err := build(s.Gateway, pinned, s.Cluster)
		if err != nil {
			return nil, err
		}
		cfg, active = pinned, handler
		if gen > 0 {
			cached.Store(&cachedMCPHandler{gen: gen, handler: handler})
		}
		return handler, nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isMCP(r) {
			next.ServeHTTP(w, r)
			return
		}
		handler, err := handlerFor(s.requestConfig(r.Context()))
		if err != nil {
			http.Error(w, "MCP service unavailable", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r.WithContext(auth.WithLiveConfig(r.Context(), s.currentConfig)))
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
		ctx := ingress.WithEvidenceSection(r.Context(), op, r.URL.Query().Get("section"))
		ctx, attempt := ingress.Start(ctx, s.Gateway.Backend.Ingress, caller, transport, op)
		res = ingress.Finish(ctx, s.Gateway.Backend.Ingress, attempt, res)
	}
	var errCode ports.ErrorCode
	if res.Error != nil {
		errCode = res.Error.Code
	}
	s.recordTelemetry(opLabel, envelope.HTTPStatus(res), 0, errCode)
	return res
}

func (s *Service) dispatch(w http.ResponseWriter, r *http.Request, basePath string, metricsHandler http.Handler) {
	r = r.WithContext(auth.WithLiveConfig(r.Context(), s.currentConfig))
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
	if r.Method == http.MethodGet && r.URL.Path == executionBoardRoute.Path && s.requestConfig(r.Context()).ExecutionBoardEnabled {
		matched, ok = matchedRoute{route: executionBoardRoute}, true
	}
	if !ok {
		res := envelope.Fail(ports.ErrNotFound, "", nil)
		s.writeAndRecord(w, res, 0, "other", 0)
		return
	}
	asBoard := r.Header.Get("ATO-Board-Read") == "v1"
	if asBoard && (!s.requestConfig(r.Context()).ExecutionBoardEnabled || r.Header.Get("ATO-Task-Principal") == "" || !boardTaskOperation(matched.route.Operation, false) || !catalog.SourceRead(matched.route.Operation)) {
		write(w, envelope.Fail(ports.ErrForbidden, "", nil))
		return
	}
	s.serveOperation(w, r, matched, asBoard, false)
}

func (s *Service) serveOperation(w http.ResponseWriter, r *http.Request, matched matchedRoute, board, workbench bool) {
	start := time.Now()
	rt := matched.route
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		res := envelope.Fail(ports.ErrAuthRequired, "", nil)
		s.writeAndRecord(w, res, 0, string(rt.Operation), time.Since(start))
		return
	}
	forwarded := r.Header.Get(sources.ControlSourceHeader)
	boardControl := r.Header.Get(sources.BoardControlHeader)
	if forwarded != "" || boardControl != "" {
		route, supported := catalog.SourceControlRoute(rt.Operation)
		if !supported || route.Method != rt.Method || principal.Authority != ports.ClusterAuthority ||
			!contract.ValidAlias(forwarded) || len(r.Header.Values(sources.ControlSourceHeader)) != 1 {
			write(w, envelope.Fail(ports.ErrForbidden, "", nil))
			return
		}
		if boardControl != "" {
			cfg := s.requestConfig(r.Context())
			if boardControl != "v1" || len(r.Header.Values(sources.BoardControlHeader)) != 1 ||
				r.Header.Get("ATO-Task-Principal") == "" || !cfg.ExecutionBoardEnabled ||
				rt.Operation != ports.OpNodes && (!cfg.ExecutionBoardActions ||
					rt.Operation != ports.OpSubmit && !boardTaskOperation(rt.Operation, true)) {
				write(w, envelope.Fail(ports.ErrForbidden, "", nil))
				return
			}
			board = true
		}
		if !principal.HasScope(rt.Operation) {
			write(w, envelope.Fail(ports.ErrForbidden, "", nil))
			return
		}
		if s.Gateway.Backend.Health == nil {
			write(w, envelope.Fail(ports.ErrUnsupportedCapability, "", nil))
			return
		}
		health, err := s.Gateway.Backend.Health.Health(r.Context(), auth.NetworkCaller(principal, ports.OriginREST, principal.Authority))
		if err != nil {
			write(w, envelope.FromError(err))
			return
		}
		if health.Authority != ports.ClusterAuthority || health.Cluster == nil || string(*health.Cluster) != forwarded || health.Status != "ready" {
			write(w, envelope.Fail(ports.ErrBindingChanged, "", nil))
			return
		}
		if !auth.PolicyCurrent(r.Context()) {
			write(w, envelope.Fail(ports.ErrStaleRequest, "", nil))
			return
		}
		w.Header().Set(sources.ControlSourceHeader, forwarded)
	}
	if expected := r.Header.Get("ATO-Task-Principal"); expected != "" {
		if principal.Authority != ports.ClusterAuthority || len(r.Header.Values("ATO-Task-Principal")) != 1 || expected != string(principal.Name) ||
			forwarded == "" && (!catalog.SourceRead(rt.Operation) || rt.Method != http.MethodGet) {
			write(w, envelope.Fail(ports.ErrForbidden, "", nil))
			return
		}
		if raw := r.Header.Get(auth.BoardAccessHeader); raw != "" {
			ceiling, valid := auth.ParseBoardAccess(raw)
			if !board || !valid || len(r.Header.Values(auth.BoardAccessHeader)) != 1 {
				write(w, envelope.Fail(ports.ErrForbidden, "", nil))
				return
			}
			r = r.WithContext(auth.WithBoardAccess(r.Context(), ceiling))
			w.Header().Set(auth.BoardAccessHeader, raw)
		}
		w.Header().Set("ATO-Task-Principal", expected)
		if rt.Operation == ports.OpExecutionBoard {
			generation := s.requestConfig(r.Context()).Generation()
			raw, _ := json.Marshal([]any{principal.Name, principal.Token, principal.Scopes, principal.Repos, generation})
			w.Header().Set("ATO-Board-View", string(contract.SHA256(raw)))
		}
	}
	caller := auth.NetworkCaller(principal, ports.OriginREST, principal.Authority)
	// Only the authenticated controller read may request the narrower MCP
	// status projection. The transport itself remains REST for ingress.
	if rt.Operation == ports.OpStatus && r.Header.Get("ATO-Task-Principal") != "" && r.Header.Get("ATO-Status-Format") == "mcp-v1" {
		caller.Origin = ports.OriginMCP
		w.Header().Set("ATO-Status-Format", "mcp-v1")
	}
	if r.Header.Get("ATO-Task-Principal") != "" && (caller.Origin == ports.OriginMCP ||
		forwarded != "" && (rt.Operation == ports.OpSubmit || rt.Operation == ports.OpValidate)) {
		reg := auth.NetworkCaller(principal, ports.OriginMCP, principal.Authority)
		headers := r.Header.Values(sources.DSHRegistrationHeader)
		if len(headers) == 1 && reg.DSHSession.Valid() && headers[0] == sources.DSHRegistration(reg.DSHSession) {
			caller = reg
		}
	}
	traceCtx := ingress.WithEvidenceSection(r.Context(), rt.Operation, r.URL.Query().Get("section"))
	traceCtx, attempt := ingress.Start(traceCtx, s.Gateway.Backend.Ingress, caller, ingress.REST, rt.Operation)
	var args map[string]any
	var err error
	if board && catalog.RequiresRequestKey(rt.Operation) && !principal.HasScope(rt.Operation) {
		err = &ports.APIError{Code: ports.ErrForbidden}
	} else {
		args, err = s.parseRequest(r, rt, matched.vars)
	}
	// Remote placement from the collaboration URL also requires both
	// controllers' workbench permissions. Native collaboration keeps its scope.
	_, explicitNode := args["node"]
	source, explicitSource := args["source"]
	localSource := principal.TaskSources != nil && source == principal.TaskSources.Local
	if err == nil && workbench && rt.Operation == ports.OpSubmit &&
		(explicitNode || explicitSource && !localSource || principal.Authority == ports.ClusterAuthority) {
		cfg := s.requestConfig(r.Context())
		if !cfg.ExecutionBoardEnabled || !cfg.ExecutionBoardActions || !principal.HasScope(rt.Operation) {
			err = &ports.APIError{Code: ports.ErrForbidden}
		}
		board = true
	}
	if err == nil && forwarded != "" {
		err = sources.CheckControlBinding(rt.Operation, args)
	}
	if err == nil && board && rt.Operation == ports.OpSubmit {
		if repo, _ := args["repo"].(string); repo == "" {
			err = &ports.APIError{Code: ports.ErrUsage}
		}
	}
	if err == nil && board && (catalog.RequiresRequestKey(rt.Operation) && (len(r.Header.Values("Idempotency-Key")) != 1 || r.Header.Get("Idempotency-Key") == "") ||
		rt.Operation == ports.OpAnswer && args["occurrence_id"] == nil) {
		err = &ports.APIError{Code: ports.ErrUsage}
	}
	if err != nil {
		res := ingress.Finish(traceCtx, s.Gateway.Backend.Ingress, attempt, envelope.FromError(err))
		s.writeAndRecord(w, res, 0, string(rt.Operation), time.Since(start))
		return
	}
	stream := rt.Operation == ports.OpActivity && strings.HasSuffix(rt.Path, "/stream")
	if stream && r.Header.Get("Last-Event-ID") != "" {
		args["after_cursor"] = r.Header.Get("Last-Event-ID")
	}
	timeout := 15 * time.Second
	if workerTimeout := catalog.WorkerVersionTimeout(rt.Operation, args["refresh"] == true); workerTimeout > 0 {
		timeout = workerTimeout + 5*time.Second
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + 5*time.Second))
	}
	if rt.Operation == ports.OpGithubSync || rt.Operation == ports.OpGithubPRRefresh {
		timeout = 90 * time.Second
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + 5*time.Second))
	}
	ctx, cancel := context.WithTimeout(traceCtx, timeout)
	defer cancel()
	if forwarded != "" {
		ctx = auth.WithSourceControl(ctx)
	}
	if board && rt.Operation == ports.OpActionItems {
		args["questions_only"] = true
	}
	if rt.Operation == ports.OpExecutionBoard && r.Header.Get("ATO-Task-Principal") != "" ||
		rt.Operation == ports.OpActionItems && r.Header.Get("ATO-Action-View") == "v1" ||
		rt.Operation == ports.OpList && r.Header.Get("ATO-List-View") == "v1" {
		ctx = gateway.WithSourceView(ctx)
	}
	var sequence ports.Revision
	if rt.Operation == ports.OpExecutionBoard {
		sequence = s.nextBoardSequence()
	}
	call := s.Gateway.Call
	if board {
		call = s.Gateway.CallBoard
	}
	res := call(ctx, caller, rt.Operation, args)
	sourceRead := catalog.SourceRead(rt.Operation) && (principal.TaskSources != nil || r.Header.Get("ATO-Task-Principal") != "")
	if sourceRead {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	res = s.Gateway.FinishResponse(traceCtx, attempt, rt.Operation, res)
	if !s.Gateway.ResponseCurrent(traceCtx) {
		res = gateway.RevokedResponse(rt.Operation, args)
	}
	if stream && res.OK {
		s.streamActivity(w, r.WithContext(traceCtx), caller, args, board, res)
		return
	}
	if rt.Operation == ports.OpExecutionBoard && res.OK {
		status := s.writeExecutionBoard(w, r, caller, args, res, sequence)
		s.recordTelemetry(string(rt.Operation), status, time.Since(start), "")
		return
	}
	status := envelope.HTTPStatus(res)
	if rt.Operation == ports.OpSubmit || rt.Operation == ports.OpResume || ports.CommandKind(rt.Operation).StandaloneMaintenance() {
		if res.OK {
			status = 202
		}
	}
	s.writeAndRecord(w, res, status, string(rt.Operation), time.Since(start))
}

func (s *Service) parseRequest(r *http.Request, rt catalog.Route, vars map[string]string) (map[string]any, error) {
	args := map[string]any{}
	for k, v := range vars {
		args[k] = v
	}
	if r.Method == "GET" {
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return nil, &ports.APIError{Code: ports.ErrUsage}
		}
		if rt.Operation == ports.OpTaskSurface && query.Has("task_id") {
			return nil, &ports.APIError{Code: ports.ErrUsage}
		}
		for key, vals := range query {
			if _, bound := vars[key]; bound {
				return nil, &ports.APIError{Code: ports.ErrUsage}
			}
			if key == "event_kinds" && (rt.Operation == ports.OpTrace || rt.Operation == ports.OpEvidence) {
				args[key] = vals
				continue
			}
			if len(vals) != 1 {
				return nil, &ports.APIError{Code: ports.ErrUsage}
			}
			value := vals[0]
			args[key] = value
			switch {
			case rt.Operation == ports.OpStatus && (s.Cluster || s.Gateway.Backend.OpenTasks != nil || r.Header.Get("ATO-Status-Format") == "mcp-v1" && r.Header.Get("ATO-Task-Principal") != "") &&
				(key == "command_limit" || key == "command_cursor"):
				args[key] = json.Number(value)
			case (rt.Operation == ports.OpTrace || rt.Operation == ports.OpEvidence) && (key == "cursor" || key == "limit"):
				args[key] = json.Number(value)
			case value == "true" || value == "false":
				if contract.BooleanOperationField(rt.Operation, key) {
					args[key] = value == "true"
				}
			}
		}
		return args, nil
	}
	if r.URL.RawQuery != "" || len(r.Header.Values("Idempotency-Key")) > 1 {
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
	limit := s.requestConfig(r.Context()).MaxBodyBytes
	var reader io.Reader = r.Body
	if limit > 0 && limit < math.MaxInt64 {
		reader = io.LimitReader(reader, limit+1)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, &ports.APIError{Code: ports.ErrInvalidJSON}
	}
	if limit > 0 && int64(len(body)) > limit {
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
		s.recordTelemetry("health", envelope.HTTPStatus(res), time.Since(start), ports.ErrAuthRequired)
		return
	}
	if s.Gateway.Backend.Health == nil {
		res := envelope.Fail(ports.ErrInternal, "Health backend is not wired.", nil)
		write(w, res)
		s.recordTelemetry("health", envelope.HTTPStatus(res), time.Since(start), ports.ErrInternal)
		return
	}
	view, err := s.Gateway.Backend.Health.Health(r.Context(), auth.NetworkCaller(principal, ports.OriginREST, principal.Authority))
	if err != nil {
		res := envelope.FromError(err)
		write(w, res)
		var errCode ports.ErrorCode
		if res.Error != nil {
			errCode = res.Error.Code
		}
		s.recordTelemetry("health", envelope.HTTPStatus(res), time.Since(start), errCode)
		return
	}
	if expected := r.Header.Get(sources.ControlSourceHeader); expected != "" {
		name := r.Header.Get("ATO-Task-Principal")
		if principal.Authority != ports.ClusterAuthority || !contract.ValidAlias(expected) ||
			len(r.Header.Values(sources.ControlSourceHeader)) != 1 ||
			name != "" && (name != string(principal.Name) || len(r.Header.Values("ATO-Task-Principal")) != 1) {
			write(w, envelope.Fail(ports.ErrForbidden, "", nil))
			return
		}
		if view.Authority != ports.ClusterAuthority || view.Cluster == nil || string(*view.Cluster) != expected || view.Status != "ready" {
			write(w, envelope.Fail(ports.ErrBindingChanged, "", nil))
			return
		}
		if !auth.PolicyCurrent(r.Context()) {
			write(w, envelope.Fail(ports.ErrStaleRequest, "", nil))
			return
		}
		w.Header().Set(sources.ControlSourceHeader, expected)
		if name != "" {
			w.Header().Set("ATO-Task-Principal", name)
		}
	}
	res := envelope.OK(view)
	write(w, res)
	s.recordTelemetry("health", envelope.HTTPStatus(res), time.Since(start), "")
}

func (s *Service) metrics(w http.ResponseWriter, r *http.Request, metricsHandler http.Handler) {
	start := time.Now()
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		res := envelope.Fail(ports.ErrAuthRequired, "", nil)
		write(w, res)
		s.recordTelemetry("metrics", envelope.HTTPStatus(res), time.Since(start), ports.ErrAuthRequired)
		return
	}
	if !principal.HasScope(ports.OpRuntimeStatus) {
		res := envelope.Fail(ports.ErrForbidden, "", nil)
		write(w, res)
		s.recordTelemetry("metrics", envelope.HTTPStatus(res), time.Since(start), ports.ErrForbidden)
		return
	}
	metricsHandler.ServeHTTP(w, r)
	s.recordTelemetry("metrics", http.StatusOK, time.Since(start), "")
}

func (s *Service) openapi(w http.ResponseWriter, r *http.Request, basePath string) {
	start := time.Now()
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		res := envelope.Fail(ports.ErrAuthRequired, "", nil)
		write(w, res)
		s.recordTelemetry("openapi", envelope.HTTPStatus(res), time.Since(start), ports.ErrAuthRequired)
		return
	}
	doc, err := listenerDocument(s.Ops, s.Cluster || principal.Authority == ports.ClusterAuthority, principal.TaskSources != nil, s.requestConfig(r.Context()).ExecutionBoardEnabled, s.Gateway.Backend.OpenTasks != nil)
	if err != nil {
		res := envelope.FromError(err)
		write(w, res)
		s.recordTelemetry("openapi", envelope.HTTPStatus(res), time.Since(start), res.Error.Code)
		return
	}
	if basePath != "" {
		doc["servers"] = []map[string]string{{"url": basePath}}
	}
	res := envelope.OK(doc)
	write(w, res)
	s.recordTelemetry("openapi", envelope.HTTPStatus(res), time.Since(start), "")
}

func write(w http.ResponseWriter, res envelope.Result) {
	envelope.WriteHTTP(w, res, 0)
}

func (s *Service) writeAndRecord(w http.ResponseWriter, res envelope.Result, status int, op string, elapsed time.Duration) {
	if status == 0 {
		status = envelope.HTTPStatus(res)
	}
	envelope.WriteHTTP(w, res, status)
	var code ports.ErrorCode
	if res.Error != nil {
		code = res.Error.Code
	}
	s.recordTelemetry(op, status, elapsed, code)
}

func surfaceDocument(ops map[ports.Operation]catalog.OperationMeta, cluster, unified, board bool) (map[string]any, error) {
	return listenerDocument(ops, cluster, unified, board, false)
}

func listenerDocument(ops map[ports.Operation]catalog.OperationMeta, cluster, unified, board, enrolled bool) (map[string]any, error) {
	var operations []contract.OperationDescription
	var err error
	if enrolled {
		operations, err = contract.DeploymentOperations(false)
	} else {
		operations, err = contract.Operations(cluster, false)
	}
	if err != nil {
		return nil, err
	}
	schemas := make(map[ports.Operation]json.RawMessage)
	for _, operation := range operations {
		schemas[operation.Operation] = operation.Schema
		if unified {
			schemas[operation.Operation] = catalog.SourceSchema(operation.Operation, operation.Schema)
		}
	}
	paths := map[string]any{}
	routes := catalog.RoutesFor(ops)
	if board {
		routes = append(routes, executionBoardRoute)
		schemas[ports.OpExecutionBoard] = catalog.ExecutionBoardSchema(unified)
	}
	for _, rt := range routes {
		if catalog.IsWorkerVersionOperation(rt.Operation) && !cluster {
			continue
		}
		entry := map[string]any{
			"operationId": string(rt.Operation),
			"description": ops[rt.Operation].Description,
			"responses":   map[string]any{"default": map[string]any{"description": "ATO result envelope"}},
		}
		var parameters []map[string]any
		for _, part := range strings.Split(rt.Path, "/") {
			if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
				parameters = append(parameters, openAPIParameter(part[1:len(part)-1], "path"))
			}
		}
		if catalog.RequiresRequestKey(rt.Operation) {
			parameters = append(parameters, openAPIParameter("Idempotency-Key", "header"))
		}
		if len(parameters) > 0 {
			entry["parameters"] = parameters
		}
		if wireSchema := schemas[rt.Operation]; wireSchema != nil && rt.Method == http.MethodPost {
			var body map[string]json.RawMessage
			if err := json.Unmarshal(wireSchema, &body); err != nil {
				return nil, err
			}
			var props map[string]json.RawMessage
			if err := json.Unmarshal(body["properties"], &props); err != nil {
				return nil, err
			}
			var required []string
			if err := json.Unmarshal(body["required"], &required); err != nil {
				return nil, err
			}
			for _, param := range parameters {
				name := param["name"].(string)
				if param["in"] == "header" {
					name = "request_id"
				}
				if prop, ok := props[name]; ok {
					param["schema"] = prop
					delete(props, name)
				}
			}
			required = slices.DeleteFunc(required, func(k string) bool { return props[k] == nil })
			body["required"], _ = json.Marshal(required)
			body["properties"], _ = json.Marshal(props)
			if len(props) > 0 {
				entry["requestBody"] = map[string]any{"required": len(required) > 0, "content": map[string]any{"application/json": map[string]any{"schema": body}}}
			}
		}
		switch rt.Operation {
		case ports.OpBoardNotificationRead:
			switch {
			case strings.HasSuffix(rt.Path, "/{delivery_id}"):
				entry["operationId"] = "get_board_notification"
			case strings.HasSuffix(rt.Path, "/outbox"):
				entry["operationId"] = "list_board_notification_outbox"
			default:
				entry["operationId"] = "list_board_notification_routes"
			}
		case ports.OpBoardNotificationRoute:
			if strings.HasSuffix(rt.Path, "/{action}") {
				entry["operationId"] = "revoke_board_notification_route"
			} else {
				entry["operationId"] = "create_board_notification_route"
				entry["parameters"] = append(parameters, openAPIParameter("Idempotency-Key", "header"))
			}
		case ports.OpActivity:
			name := "activity"
			if strings.HasSuffix(rt.Path, "/stream") {
				name += "_stream"
				entry["responses"] = map[string]any{"200": map[string]any{"description": "Incremental activity pages", "content": map[string]any{"text/event-stream": map[string]any{"schema": map[string]string{"type": "string"}}}}}
			}
			if strings.HasPrefix(rt.Path, "/v1/") {
				name += "_v1"
			}
			entry["operationId"] = name
		}
		if wireSchema := schemas[rt.Operation]; wireSchema != nil && rt.Method == http.MethodGet {
			var schema struct {
				Properties map[string]json.RawMessage
				Required   []string
			}
			if err := json.Unmarshal(wireSchema, &schema); err != nil {
				return nil, err
			}
			names := make([]string, 0, len(schema.Properties))
			for name := range schema.Properties {
				names = append(names, name)
			}
			slices.Sort(names)
			params := make([]map[string]any, 0, len(names))
			for _, name := range names {
				location := "query"
				if strings.Contains(rt.Path, "{"+name+"}") {
					location = "path"
				}
				params = append(params, map[string]any{"name": name, "in": location, "required": location == "path" || slices.Contains(schema.Required, name), "schema": schema.Properties[name]})
			}
			if len(params) > 0 {
				entry["parameters"] = params
			}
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
	}, nil
}

func openAPIParameter(name, location string) map[string]any {
	return map[string]any{"name": name, "in": location, "required": true, "schema": map[string]any{"type": "string"}}
}
