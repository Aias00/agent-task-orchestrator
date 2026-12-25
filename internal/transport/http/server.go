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
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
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
	Config               auth.Config
	ConfigSource         func() auth.Config
	Gateway              *gateway.Gateway
	Ops                  map[ports.Operation]catalog.OperationMeta
	MCPPath              string
	Cluster              bool
	BasePath             string              // Optional single URL path segment under which the service is mounted.
	Role                 string              // Optional service role for telemetry ("standalone", "cluster").
	Telemetry            *telemetry.Registry // Optional Prometheus registry; auto-initialized in NewHandler if nil.
	AccessLog            AccessLogger        // Optional structured access logger.
	ExecutionBoardAssets *ExecutionBoardAssets
	routes               []catalog.Route
	boardSequence        atomic.Int64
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

// AccessLogger writes classified request events.
type AccessLogger interface {
	Log(telemetry.AccessEvent) error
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
	browser := taskBrowser{service: s, basePath: basePath}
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
				browser.serveWorkbench(w, r.WithContext(auth.WithConfig(r.Context(), cfg)))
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
	var mu sync.Mutex
	var cfg auth.Config
	var active http.Handler
	handlerFor := func(pinned auth.Config) (http.Handler, error) {
		mu.Lock()
		defer mu.Unlock()
		if active != nil && reflect.DeepEqual(cfg, pinned) {
			return active, nil
		}
		handler, err := build(s.Gateway, pinned, s.Cluster)
		if err != nil {
			return nil, err
		}
		cfg, active = pinned, handler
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
		handler.ServeHTTP(w, r)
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
		p, _ := auth.PrincipalFromContext(r.Context())
		s.writeAndRecord(w, r, res, 0, "other", 0, p.Name)
		return
	}
	s.serveOperation(w, r, matched, false)
}

func (s *Service) serveOperation(w http.ResponseWriter, r *http.Request, matched matchedRoute, board bool) {
	start := time.Now()
	rt := matched.route
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		res := envelope.Fail(ports.ErrAuthRequired, "", nil)
		s.writeAndRecord(w, r, res, 0, string(rt.Operation), time.Since(start), "")
		return
	}
	caller := auth.NetworkCaller(principal, ports.OriginREST, principal.Authority)
	traceCtx, attempt := ingress.Start(r.Context(), s.Gateway.Backend.Ingress, caller, ingress.REST, rt.Operation)
	var args map[string]any
	var err error
	if board && catalog.RequiresRequestKey(rt.Operation) && !principal.HasScope(rt.Operation) {
		err = &ports.APIError{Code: ports.ErrForbidden}
	} else {
		args, err = s.parseRequest(r, rt, matched.vars)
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
		s.writeAndRecord(w, r, res, 0, string(rt.Operation), time.Since(start), principal.Name)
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
	if rt.Operation == ports.OpGithubSync {
		timeout = 90 * time.Second
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + 5*time.Second))
	}
	ctx, cancel := context.WithTimeout(traceCtx, timeout)
	defer cancel()
	if board && rt.Operation == ports.OpActionItems {
		args["questions_only"] = true
	}
	var sequence ports.Revision
	if rt.Operation == ports.OpExecutionBoard {
		sequence = s.nextBoardSequence()
	}
	switch rt.Operation {
	case ports.OpStatus, ports.OpFeishuAccess, ports.OpBoardNotificationRead, ports.OpBoardNotificationRoute, ports.OpBoardNotificationSend:
		ctx = auth.WithNotificationConfig(ctx, s.currentConfig)
	}
	call := s.Gateway.Call
	if board {
		call = s.Gateway.CallBoard
	}
	res := call(ctx, caller, rt.Operation, args)
	if res.OK && board && !catalog.RequiresRequestKey(rt.Operation) &&
		s.currentConfig().Generation() != s.requestConfig(r.Context()).Generation() {
		res = envelope.Fail(ports.ErrStaleRequest, "", nil)
	}
	res = s.Gateway.FinishResponse(traceCtx, attempt, rt.Operation, res)
	if stream && res.OK {
		s.streamActivity(w, r.WithContext(traceCtx), caller, args, board, res)
		return
	}
	if rt.Operation == ports.OpExecutionBoard && res.OK {
		status := s.writeExecutionBoard(w, r, caller, args, res, sequence)
		s.recordTelemetry(r, string(rt.Operation), status, time.Since(start), principal.Name, res.IngressID, "")
		return
	}
	status := envelope.HTTPStatus(res)
	if rt.Operation == ports.OpSubmit || rt.Operation == ports.OpResume || ports.CommandKind(rt.Operation).StandaloneMaintenance() {
		if res.OK {
			status = 202
		}
	}
	s.writeAndRecord(w, r, res, status, string(rt.Operation), time.Since(start), principal.Name)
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
	doc, err := openAPIDocument(s.Ops, s.Cluster || principal.Authority == ports.ClusterAuthority)
	if err != nil {
		res := envelope.FromError(err)
		write(w, res)
		s.recordTelemetry(r, "openapi", envelope.HTTPStatus(res), time.Since(start), principal.Name, res.IngressID, res.Error.Code)
		return
	}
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
	envelope.WriteHTTP(w, res, status)
}

func (s *Service) writeAndRecord(w http.ResponseWriter, r *http.Request, res envelope.Result, status int, op string, elapsed time.Duration, principal ports.PrincipalID) {
	if status == 0 {
		status = envelope.HTTPStatus(res)
	}
	envelope.WriteHTTP(w, res, status)
	var code ports.ErrorCode
	if res.Error != nil {
		code = res.Error.Code
	}
	s.recordTelemetry(r, op, status, elapsed, principal, res.IngressID, code)
}

func openAPIDocument(ops map[ports.Operation]catalog.OperationMeta, cluster bool) (map[string]any, error) {
	operations, err := contract.Operations(cluster, false)
	if err != nil {
		return nil, err
	}
	schemas := make(map[ports.Operation]json.RawMessage)
	for _, operation := range operations {
		schemas[operation.Operation] = operation.Schema
	}
	paths := map[string]any{}
	for _, rt := range catalog.RoutesFor(ops) {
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
