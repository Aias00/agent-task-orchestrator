package sources

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

const ControlSourceHeader = "ATO-Control-Source"
const BoardControlHeader = "ATO-Board-Control"
const DSHRegistrationHeader = "ATO-DSH-Registration"

// DSHRegistration binds two authenticated principal registrations without
// forwarding the session ID. The controller checks its own registration.
func DSHRegistration(id ports.DSHSessionID) string {
	return string(contract.SHA256([]byte("ato-dsh-registration-v1\x00" + string(id))))
}

func (c *ClusterReader) attachDSH(req *http.Request) {
	if c.MCP && c.Principal != "" && c.DSH.Valid() {
		req.Header.Set(DSHRegistrationHeader, DSHRegistration(c.DSH))
	}
}

type ControlSelection struct {
	ID      string
	Args    map[string]any
	Cluster *auth.TaskCluster
}

func SelectControl(registry *auth.TaskSources, op ports.Operation, args map[string]any) (ControlSelection, error) {
	bad := contract.Error(ports.ErrUsage, nil)
	params := maps.Clone(args)
	out := ControlSelection{Args: params}
	if value, exists := params["source"]; exists {
		id, ok := value.(string)
		if !ok || id == "all" || !contract.ValidAlias(id) {
			return out, bad
		}
		out.ID = id
		delete(params, "source")
	}
	for _, key := range []string{"task_id", "child_task_id", "parent_task_id"} {
		value, _ := params[key].(string)
		if !strings.Contains(value, ":") {
			continue
		}
		ref, err := ParseRef(value)
		if err != nil || out.ID != "" && out.ID != ref.Source {
			return out, bad
		}
		out.ID, params[key] = ref.Source, string(ref.Task)
	}
	if op == ports.OpSubmit || op == ports.OpValidate {
		if raw, exists := params["node"]; exists {
			node, ok := raw.(string)
			if !ok {
				return out, bad
			}
			if id, name, qualified := strings.Cut(node, ":"); qualified {
				if !contract.ValidAlias(id) || id == "all" || out.ID != "" && id != out.ID {
					return out, bad
				}
				out.ID, node = id, name
			}
			if !contract.ValidAlias(node) {
				return out, bad
			}
			params["node"] = node
			if out.ID == "" && registry != nil && len(registry.Clusters) == 1 {
				out.ID = registry.Clusters[0].ID
			}
			if out.ID == "" {
				return out, contract.ErrorDetail(ports.ErrUsage, nil, "Select a configured controller with source:node.")
			}
		}
	}
	if registry == nil || out.ID == "all" {
		return out, bad
	}
	if (out.ID == "" && len(registry.Clusters) > 0) || (out.ID == registry.Local && params["node"] != nil) {
		return out, contract.ErrorDetail(ports.ErrUsage, nil, "Select one task authority explicitly.")
	}
	if out.ID == "" || out.ID == registry.Local {
		return out, nil
	}
	for _, peer := range registry.Clusters {
		if peer.ID == out.ID {
			out.Cluster = &peer
			return out, nil
		}
	}
	return out, contract.Error(ports.ErrNotFound, nil)
}

// CheckControlBinding applies the unified surface's explicit decision rules.
// The original authority checks the occurrence or product against its ledger.
func CheckControlBinding(op ports.Operation, args map[string]any) error {
	switch op {
	case ports.OpAnswer:
		if args["occurrence_id"] == nil {
			return contract.ErrorDetail(ports.ErrUsage, nil, "Select the current question occurrence.")
		}
	case ports.OpAccept:
		occurrence := args["occurrence_id"] != nil
		complete := args["product_id"] != nil && args["run_id"] != nil && args["generation"] != nil && args["input_sha256"] != nil
		anyBinding := args["product_id"] != nil || args["run_id"] != nil || args["generation"] != nil || args["input_sha256"] != nil
		if occurrence && anyBinding || !occurrence && !complete {
			return contract.ErrorDetail(ports.ErrUsage, nil, "Select a decision occurrence or a complete product binding.")
		}
	}
	return nil
}

func fixedPlacement(spec map[string]any, authority, node string) (map[string]any, bool, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, false, contract.Error(ports.ErrInvalidSpec, nil)
	}
	parent, err := contract.IsParentSpec(raw)
	if err != nil || !parent {
		return spec, false, err
	}
	spec = maps.Clone(spec)
	// An explicit controller may receive a fully placed graph. A node
	// override fills missing placements and must agree with every given one.
	bind := func(doc map[string]any, key string) error {
		value, exists := doc[key]
		if !exists && node != "" {
			doc[key] = node
			return nil
		}
		name, ok := value.(string)
		if !ok {
			return contract.Error(ports.ErrUsage, nil)
		}
		if source, selected, qualified := strings.Cut(name, ":"); qualified {
			if source != authority {
				return contract.Error(ports.ErrBindingChanged, nil)
			}
			name = selected
		}
		if !contract.ValidAlias(name) {
			return contract.Error(ports.ErrUsage, nil)
		}
		if node != "" && name != node {
			return contract.Error(ports.ErrBindingChanged, nil)
		}
		doc[key] = name
		return nil
	}
	if err := bind(spec, "integration_node_id"); err != nil {
		return nil, true, err
	}
	if err := bind(spec, "final_node_id"); err != nil {
		return nil, true, err
	}
	children, ok := spec["children"].([]any)
	if !ok {
		return nil, true, contract.Error(ports.ErrInvalidSpec, nil)
	}
	placed := make([]any, 0, len(children))
	for _, value := range children {
		child, ok := value.(map[string]any)
		if !ok {
			return nil, true, contract.Error(ports.ErrInvalidSpec, nil)
		}
		child = maps.Clone(child)
		if err := bind(child, "execution_node_id"); err != nil {
			return nil, true, err
		}
		placed = append(placed, child)
	}
	spec["children"] = placed
	return spec, true, nil
}

func (c *ClusterReader) Control(ctx context.Context, op ports.Operation, args map[string]any) envelope.Result {
	route, ok := catalog.SourceControlRoute(op)
	if !ok {
		return failure(ports.ErrUsage)
	}
	check := validate.ClusterArguments
	if c.MCP {
		check = func(op ports.Operation, args map[string]any) (map[string]any, error) {
			return validate.MCPArguments(op, args, true)
		}
	}
	args, err := check(op, args)
	if err != nil {
		return envelope.FromError(err)
	}
	if err := CheckControlBinding(op, args); err != nil {
		return envelope.FromError(err)
	}
	var nodeRef string
	var parentSubmission bool
	if op == ports.OpSubmit || op == ports.OpValidate {
		node, _ := args["node"].(string)
		spec, parent, err := fixedPlacement(args["spec"].(map[string]any), string(c.ID), node)
		if err != nil {
			return envelope.FromError(err)
		}
		if node != "" {
			nodeRef = string(c.ID) + ":" + node
		} else if !parent {
			return failure(ports.ErrUsage)
		}
		args["spec"] = spec
		if parent {
			parentSubmission = true
			delete(args, "node")
		}
	}

	path := route.Path
	for _, field := range []string{"task_id", "question_id"} {
		if v, ok := args[field].(string); ok {
			path = strings.Replace(path, "{"+field+"}", url.PathEscape(v), 1)
			delete(args, field)
		}
	}
	key, _ := args["request_id"].(string)
	delete(args, "request_id")
	body, err := json.Marshal(args)
	if err != nil {
		return failure(ports.ErrUsage)
	}
	if rejected := c.verifyAuthority(ctx, true); rejected != "" {
		return failure(rejected)
	}
	if !auth.PolicyCurrent(ctx) {
		return failure(ports.ErrStaleRequest)
	}

	var payload io.Reader
	if route.Method == http.MethodPost {
		payload = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, route.Method, c.Origin+path, payload)
	if err != nil {
		return failure(ports.ErrInvalidServerConfig)
	}
	// Disable net/http retries of a POST after the request has been sent.
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set(ControlSourceHeader, string(c.ID))
	if c.Principal != "" {
		req.Header.Set("ATO-Task-Principal", string(c.Principal))
	}
	if op == ports.OpSubmit || op == ports.OpValidate {
		c.attachDSH(req)
	}
	if c.Board {
		req.Header.Set(BoardControlHeader, "v1")
	}
	if route.Method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
	}
	unknown := func() envelope.Result {
		if !catalog.RequiresRequestKey(op) {
			return failure(ports.ErrNodeUnavailable)
		}
		result := failure(ports.ErrRequestUnresolved)
		binding := map[string]string{"task_source": string(c.ID), "request_id": key}
		if nodeRef != "" {
			binding["node_ref"] = nodeRef
		}
		result.Data, _ = json.Marshal(binding)
		return result
	}
	resp, err := c.do(req)
	if err != nil {
		return unknown()
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return failure(ports.ErrAuthRequired)
	}
	if resp.StatusCode == http.StatusForbidden {
		return failure(ports.ErrForbidden)
	}
	result, valid := decodeResponse(resp, op == ports.OpSubmit || op == ports.OpResume)
	if !valid {
		return unknown()
	}
	if resp.Header.Get(ControlSourceHeader) != string(c.ID) ||
		c.Principal != "" && resp.Header.Get("ATO-Task-Principal") != string(c.Principal) {
		if !result.OK && code(result) == ports.ErrBindingChanged {
			return failure(ports.ErrBindingChanged)
		}
		return unknown()
	}
	if !auth.PolicyCurrent(ctx) {
		if catalog.RequiresRequestKey(op) {
			return unknown()
		}
		return failure(ports.ErrStaleRequest)
	}
	if !result.OK {
		switch code(result) {
		case ports.ErrRequestUnresolved, ports.ErrExecutionUnknown, ports.ErrInternal:
			return unknown()
		default:
			return failure(code(result))
		}
	}
	var doc document
	if decode(result.Data, &doc) != nil || doc == nil {
		return unknown()
	}
	if source, exists := doc["task_source"]; exists && source != string(c.ID) {
		return unknown()
	}
	if receivedKey, exists := doc["request_id"]; exists && receivedKey != key {
		return unknown()
	}
	if parentSubmission && c.DSH.Valid() {
		if delivery, ok := doc["intervention_destination"].(map[string]any); ok && delivery["reason"] == "NO_ORIGIN_DESTINATION" {
			delivery["reason"] = "ORIGIN_SESSION_UNVERIFIED"
		} else if ok && delivery["route_id"] != nil && doc["intervention_origin_warning"] == nil {
			doc["intervention_origin_warning"] = "ORIGIN_SESSION_UNVERIFIED"
		}
	}
	bindRef(doc, string(c.ID))
	if op == ports.OpSubmit && nodeRef != "" {
		doc["node_ref"] = nodeRef
	}
	if key != "" {
		doc["request_id"] = key
	}
	result.Data, _ = json.Marshal(doc)
	return result
}

// Inventory only queries configured controllers and labels each node with
// its authority so duplicate node IDs cannot become ambiguous selectors.
func Inventory(ctx context.Context, registry *auth.TaskSources, selected string, principal ports.PrincipalID, board bool) envelope.Result {
	if registry == nil || selected != "" && selected != "all" && !contract.ValidAlias(selected) {
		return failure(ports.ErrUsage)
	}
	rows := []document{}
	gaps := []document{}
	found := selected == "" || selected == "all"
	for _, remote := range registry.Clusters {
		if selected != "" && selected != "all" && remote.ID != selected {
			continue
		}
		found = true
		client := ClusterReader{ID: ports.ClusterID(remote.ID), Origin: remote.Origin, Token: remote.Token, Client: remote.Client, Principal: principal, Board: board}
		result := client.Control(ctx, ports.OpNodes, nil)
		if !result.OK {
			if selected == remote.ID {
				return result
			}
			gaps = append(gaps, document{"task_source": remote.ID, "code": code(result)})
			continue
		}
		var page struct{ Nodes []document }
		if decode(result.Data, &page) != nil {
			return failure(ports.ErrStateCorrupt)
		}
		for _, row := range page.Nodes {
			node, _ := row["node_id"].(string)
			if !contract.ValidAlias(node) {
				return failure(ports.ErrStateCorrupt)
			}
			row["task_source"], row["node_ref"] = remote.ID, remote.ID+":"+node
			rows = append(rows, row)
		}
	}
	if !found {
		return failure(ports.ErrNotFound)
	}
	if !auth.PolicyCurrent(ctx) {
		return failure(ports.ErrStaleRequest)
	}
	return envelope.OK(document{"nodes": rows, "missing_sources": gaps})
}

func (c *ClusterReader) do(req *http.Request) (*http.Response, error) {
	client := *c.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("redirect denied") }
	return client.Do(req)
}
