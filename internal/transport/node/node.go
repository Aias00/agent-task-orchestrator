// Package node implements cluster execution-node RPC wire v1 over HTTP.
package node

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

const ProtocolVersion = 1

// Identity is echoed on every RPC reply.
type Identity struct {
	ClusterID ports.ClusterID
	NodeID    ports.NodeID
}

// RPCRequest is the wire body for POST /node/v1/rpc.
type RPCRequest struct {
	Protocol  int             `json:"protocol"`
	ClusterID ports.ClusterID `json:"cluster_id"`
	NodeID    ports.NodeID    `json:"node_id"`
	Operation string          `json:"operation"`
	Arguments map[string]any  `json:"arguments"`
}

// RPCResponse extends the shared envelope with node identity fields.
type RPCResponse struct {
	envelope.Result
	Protocol  int             `json:"protocol"`
	ClusterID ports.ClusterID `json:"cluster_id"`
	NodeID    ports.NodeID    `json:"node_id"`
}

// Handler serves authenticated node protocol v1.
type Handler struct {
	Identity        Identity
	MaxBodyBytes    int64
	Node            ports.NodeRPC
	Binding         ports.NodeBinding
	VerifyBinding   func(context.Context, ports.NodeBinding) error
	LookupCommand   commandLookup
	LegacyParent    func(context.Context, ports.NodeBinding, ports.TaskID, string, *ports.ParentFence, string, map[string]any) (any, error)
	ReconcileLegacy func(context.Context, ports.NodeBinding, ports.TaskLease) (ports.StatusView, error)
	LegacyDSH       func(context.Context) (ports.DSHCapabilityFacts, error)
}

// ServeHTTP validates wire shape then delegates to NodeRPC.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		write(w, h.reply(envelope.Fail(ports.ErrUsage, "", nil)))
		return
	}
	if r.Method != http.MethodPost {
		write(w, h.reply(envelope.Fail(ports.ErrMethodNotAllowed, "", nil)))
		return
	}
	limit := int64(1 << 20)
	if h.MaxBodyBytes > 0 {
		limit = min(limit, h.MaxBodyBytes)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if int64(len(body)) > limit {
		write(w, h.reply(envelope.Fail(ports.ErrBodyTooLarge, "", nil)))
		return
	}
	if err != nil {
		write(w, h.reply(envelope.Fail(ports.ErrInvalidJSON, "", nil)))
		return
	}
	parsed, err := validate.StrictObject(body)
	if err != nil {
		write(w, h.reply(envelope.FromError(err)))
		return
	}
	if len(parsed) != 5 {
		write(w, h.reply(envelope.Fail(ports.ErrUsage, "", nil)))
		return
	}
	for _, k := range []string{"protocol", "cluster_id", "node_id", "operation", "arguments"} {
		if parsed[k] == nil {
			write(w, h.reply(envelope.Fail(ports.ErrUsage, "", nil)))
			return
		}
	}
	req := RPCRequest{}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&req); err != nil {
		write(w, h.reply(envelope.Fail(ports.ErrUsage, "", nil)))
		return
	}
	res := h.dispatch(r.Context(), req)
	write(w, res)
}

func (h *Handler) dispatch(ctx context.Context, req RPCRequest) RPCResponse {
	if req.Protocol != ProtocolVersion {
		return h.reply(envelope.Fail(ports.ErrUnsupportedVersion, "", nil))
	}
	if req.ClusterID != h.Identity.ClusterID || req.NodeID != h.Identity.NodeID {
		return h.reply(envelope.Fail(ports.ErrNodeIdentityMismatch, "", nil))
	}
	if h.Node == nil {
		return h.reply(envelope.Fail(ports.ErrInternal, "NodeRPC is not wired.", nil))
	}
	if h.VerifyBinding != nil {
		if err := h.VerifyBinding(ctx, h.Binding); err != nil {
			return h.reply(envelope.FromError(err))
		}
	}
	binding := ports.NodeBinding{Cluster: req.ClusterID, Node: req.NodeID}
	var data any
	var err error
	switch req.Operation {
	case "health":
		if len(req.Arguments) != 0 {
			return h.reply(envelope.Fail(ports.ErrUsage, "", nil))
		}
		var obs ports.NodeObservation
		obs, err = h.Node.Health(ctx, binding)
		if err == nil {
			var capabilities map[string]any
			capabilities, err = h.legacyCapabilities(ctx, obs.Capabilities, obs.Runtime)
			data = map[string]any{"ready": obs.Ready, "capabilities": capabilities}
		}
	case "validate":
		repo, repoOK := req.Arguments["repo"].(string)
		raw, specOK := req.Arguments["spec"].(map[string]any)
		if len(req.Arguments) != 2 || !repoOK || !specOK {
			return h.reply(envelope.Fail(ports.ErrUsage, "", nil))
		}
		base, _ := raw["base_ref"].(string)
		spec, _ := json.Marshal(raw)
		var out ports.NodeValidation
		out, err = h.Node.Validate(ctx, binding, ports.SpecSource{RepoAlias: ports.RepoAlias(repo), Node: &binding.Node, RawSpec: spec})
		if err == nil && !contract.ValidOID(ports.GitOID(base)) {
			return h.reply(envelope.Fail(ports.ErrInvalidSpec, "", nil))
		}
		if err == nil && out.Spec.Base != ports.GitOID(base) {
			return h.reply(envelope.Fail(ports.ErrBaseCommitUnavailable, "", nil))
		}
		if err == nil {
			preview := map[string]any{}
			if json.Unmarshal(out.Preview, &preview) != nil || preview == nil {
				return h.reply(envelope.Fail(ports.ErrNodeProtocolError, "", nil))
			}
			preview["repo"] = repo
			preview["worker_kind"] = out.Spec.Contract.Agent.Kind
			preview["sandbox"] = out.Spec.Contract.Sandbox.Mode
			data = map[string]any{"document": out.Spec.Document, "spec_sha256": out.Spec.Digest, "preview": preview}
		}
	case "apply", "reconcile":
		data, err = h.legacyApply(ctx, req.Arguments, req.Operation == "apply")
	case "workflow_validate":
		data, err = h.legacyValidateParent(ctx, binding, req.Arguments)
	case "workflow_query", "workflow_submit", "workflow_resume", "workflow_stop", "workflow_integrate",
		"workflow_bundle_read", "workflow_bundle_receive", "workflow_bundle_publish", "workflow_bundle_status",
		"workflow_artifact", "workflow_sync_input", "workflow_evidence", "workflow_resolve", "workflow_answer", "workflow_recover":
		data, err = h.legacyParent(ctx, req.Arguments, req.Operation)
	case "evidence":
		data, err = h.legacyEvidence(ctx, req.Arguments)
	default:
		if strings.HasPrefix(req.Operation, "workflow_") {
			return h.reply(envelope.Fail(ports.ErrUnsupportedCapability, "", nil))
		}
		return h.reply(envelope.Fail(ports.ErrNotFound, "", nil))
	}
	if err != nil {
		return h.reply(envelope.FromError(err))
	}
	raw, encodeErr := json.Marshal(data)
	if encodeErr != nil {
		return h.reply(envelope.Fail(ports.ErrNodeProtocolError, "", nil))
	}
	if len(raw) > 7<<20 {
		return h.reply(envelope.Fail(ports.ErrBodyTooLarge, "", nil))
	}
	return h.reply(envelope.OK(json.RawMessage(raw)))
}

func (h *Handler) reply(res envelope.Result) RPCResponse {
	return RPCResponse{Result: res, Protocol: ProtocolVersion, ClusterID: h.Identity.ClusterID, NodeID: h.Identity.NodeID}
}

func write(w http.ResponseWriter, res RPCResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(envelope.HTTPStatus(res.Result))
	_ = json.NewEncoder(w).Encode(res)
}

// Client posts one RPC to a remote node.
type Client struct {
	URL       string
	ClusterID ports.ClusterID
	NodeID    ports.NodeID
	HTTP      *http.Client
}

// Call issues an RPC and decodes the node envelope.
func (c *Client) Call(ctx context.Context, operation string, arguments map[string]any) (RPCResponse, error) {
	req := RPCRequest{
		Protocol:  ProtocolVersion,
		ClusterID: c.ClusterID,
		NodeID:    c.NodeID,
		Operation: operation,
		Arguments: arguments,
	}
	body, err := json.Marshal(req)
	if err != nil {
		return RPCResponse{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/node/v1/rpc", bytes.NewReader(body))
	if err != nil {
		return RPCResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return RPCResponse{}, &ports.APIError{Code: ports.ErrNodeUnavailable, Message: envelope.DefaultMessage(ports.ErrNodeUnavailable)}
	}
	defer resp.Body.Close()
	var out RPCResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return RPCResponse{}, &ports.APIError{Code: ports.ErrNodeProtocolError}
	}
	if out.Protocol != ProtocolVersion || out.ClusterID != c.ClusterID || out.NodeID != c.NodeID {
		return RPCResponse{}, &ports.APIError{Code: ports.ErrNodeIdentityMismatch}
	}
	return out, nil
}
