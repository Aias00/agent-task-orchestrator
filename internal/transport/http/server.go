// Package http serves authenticated REST and colocated MCP Streamable HTTP.
package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/mcpbridge"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

// Service binds gateway dispatch to REST routes from catalog.
type Service struct {
	Config  auth.Config
	Gateway *gateway.Gateway
	Ops     map[ports.Operation]catalog.OperationMeta
	MCPPath string
	Node    http.Handler
	routes  []catalog.Route
}

// NewHandler returns the authenticated HTTP handler including MCP when configured.
func (s *Service) NewHandler() http.Handler {
	s.routes = catalog.RoutesFor(s.Ops)
	var inner http.Handler = http.HandlerFunc(s.dispatch)
	if s.MCPPath != "" {
		inner = wrapMCP(inner, s)
	}
	return &auth.Boundary{Config: s.Config, Handler: inner}
}

func wrapMCP(next http.Handler, s *Service) http.Handler {
	mcpHandler := mcpbridge.NewHTTP(s.Gateway, s.Config)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == s.MCPPath || strings.HasPrefix(r.URL.Path, s.MCPPath+"/") {
			mcpHandler.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Service) dispatch(w http.ResponseWriter, r *http.Request) {
	if s.Node != nil && r.URL.Path == "/node/v2/rpc" {
		s.Node.ServeHTTP(w, r)
		return
	}
	switch {
	case r.Method == "GET" && r.URL.Path == "/health":
		s.health(w, r)
		return
	case r.Method == "GET" && r.URL.Path == "/api/v1/openapi.json":
		s.openapi(w, r)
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
	args, err := s.parseRequest(r, rt, matched.vars)
	if err != nil {
		write(w, envelope.FromError(err))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	res := s.Gateway.Call(ctx, caller, rt.Operation, args)
	status := envelope.HTTPStatus(res)
	if !res.OK && res.Error != nil && res.Error.Code == ports.ErrAuthRequired {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	if rt.Operation == ports.OpSubmit || rt.Operation == ports.OpResume {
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
		for key, vals := range r.URL.Query() {
			if len(vals) != 1 || seen[key] {
				return nil, &ports.APIError{Code: ports.ErrUsage}
			}
			seen[key] = true
			if vals[0] == "true" || vals[0] == "false" {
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
	ct := r.Header.Get("Content-Type")
	if ct != "" && strings.Split(ct, ";")[0] != "application/json" {
		return nil, &ports.APIError{Code: ports.ErrUsage}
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

func (s *Service) openapi(w http.ResponseWriter, r *http.Request) {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		write(w, envelope.Fail(ports.ErrAuthRequired, "", nil))
		return
	}
	doc, err := openAPIDocument(s.Ops, principal.Authority == ports.ClusterAuthority)
	if err != nil {
		write(w, envelope.FromError(err))
		return
	}
	write(w, envelope.OK(doc))
}

func write(w http.ResponseWriter, res envelope.Result) {
	writeStatus(w, res, envelope.HTTPStatus(res))
}

func writeStatus(w http.ResponseWriter, res envelope.Result, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(res)
}

func openAPIDocument(ops map[ports.Operation]catalog.OperationMeta, cluster bool) (map[string]any, error) {
	spec, err := contract.SubmissionSchema(cluster)
	if err != nil {
		return nil, err
	}
	paths := map[string]any{}
	for _, rt := range catalog.RoutesFor(ops) {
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
		if catalog.Mutations[rt.Operation] {
			parameters = append(parameters, openAPIParameter("Idempotency-Key", "header"))
		}
		if len(parameters) > 0 {
			entry["parameters"] = parameters
		}
		if rt.Operation == ports.OpSubmit || rt.Operation == ports.OpValidate {
			props := map[string]any{"repo": map[string]any{"type": "string"}, "spec": json.RawMessage(spec)}
			body := map[string]any{"type": "object", "properties": props, "required": []string{"repo", "spec"}}
			if cluster {
				props["node"] = map[string]any{"type": "string"}
				var variants struct {
					OneOf []json.RawMessage `json:"oneOf"`
				}
				if err := json.Unmarshal(spec, &variants); err != nil {
					return nil, err
				}
				body["oneOf"] = []map[string]any{
					{"required": []string{"node"}, "properties": map[string]any{"spec": variants.OneOf[0]}},
					{"not": map[string]any{"required": []string{"node"}}, "properties": map[string]any{"spec": variants.OneOf[1]}},
				}
			}
			entry["requestBody"] = map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": body}}}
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
