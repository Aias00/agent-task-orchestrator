// Package node implements cluster execution-node RPC wire v1 over HTTP.
package node

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"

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
	Identity Identity
	Node     ports.NodeRPC
}

// ServeHTTP validates wire shape then delegates to NodeRPC.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		write(w, h.reply(envelope.Fail(ports.ErrMethodNotAllowed, "", nil)))
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8*1024*1024))
	if err != nil {
		write(w, h.reply(envelope.Fail(ports.ErrInvalidJSON, "", nil)))
		return
	}
	parsed, err := validate.StrictObject(body)
	if err != nil {
		write(w, h.reply(envelope.FromError(err)))
		return
	}
	req := RPCRequest{}
	raw, _ := json.Marshal(parsed)
	if err := json.Unmarshal(raw, &req); err != nil {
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
			data = map[string]any{"ready": obs.Ready, "capabilities": obs.Capabilities}
		}
	case "validate":
		if len(req.Arguments) != 2 {
			return h.reply(envelope.Fail(ports.ErrUsage, "", nil))
		}
		repo, _ := req.Arguments["repo"].(string)
		spec, _ := json.Marshal(req.Arguments["spec"])
		var out ports.NodeValidation
		out, err = h.Node.Validate(ctx, binding, ports.SpecSource{RepoAlias: ports.RepoAlias(repo), RawSpec: spec})
		data = out
	case "apply", "reconcile", "evidence":
		return h.reply(envelope.Fail(ports.ErrUnsupportedCapability, "Operation pending NodeRPC wiring.", nil))
	default:
		return h.reply(envelope.Fail(ports.ErrNotFound, "", nil))
	}
	if err != nil {
		return h.reply(envelope.FromError(err))
	}
	return h.reply(envelope.OK(data))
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
