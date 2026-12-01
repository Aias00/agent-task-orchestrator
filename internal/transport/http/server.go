// Package http serves authenticated REST and colocated MCP Streamable HTTP.
package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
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
	Cluster bool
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
	mcpHandler := mcpbridge.NewHTTP(s.Gateway, s.Config, s.Cluster)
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
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return nil, &ports.APIError{Code: ports.ErrUsage}
		}
		for key, vals := range query {
			if _, bound := vars[key]; len(vals) != 1 || bound {
				return nil, &ports.APIError{Code: ports.ErrUsage}
			}
			if (rt.Operation == ports.OpTrace || rt.Operation == ports.OpEvidence) && (key == "cursor" || key == "limit") {
				args[key] = json.Number(vals[0])
			} else if rt.Operation != ports.OpReviews && (vals[0] == "true" || vals[0] == "false") {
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
	doc, err := openAPIDocument(s.Ops, s.Cluster || principal.Authority == ports.ClusterAuthority)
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
		switch rt.Operation {
		case ports.OpSubmit, ports.OpValidate, ports.OpResume:
			var body map[string]json.RawMessage
			if err := json.Unmarshal(schemas[rt.Operation], &body); err != nil {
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
			entry["requestBody"] = map[string]any{"required": len(required) > 0, "content": map[string]any{"application/json": map[string]any{"schema": body}}}
		case ports.OpReviews:
			var schema struct{ Properties map[string]json.RawMessage }
			if err := json.Unmarshal(schemas[rt.Operation], &schema); err != nil {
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
				if name == "task_id" {
					location = "path"
				}
				params = append(params, map[string]any{"name": name, "in": location, "required": location == "path", "schema": schema.Properties[name]})
			}
			entry["parameters"] = params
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
