package cluster

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

// RPCVersion is separate from the Python wire v1. Typed requests carry node
// incarnation and complete fences, and old nodes fail closed on this route.
const RPCVersion = 2
const NodeRPCPath = "/node/v2/rpc"
const maxRPCBytes = 8 << 20

const rpcFencedHostCheck = "host_check_fenced"

func requiresFencedHostCheck(operation string) bool {
	switch operation {
	case "prepare", "receive", "continue", "fail":
		return true
	default:
		return isDestinationCheck(operation)
	}
}

type rpcRequest struct {
	Version   int              `json:"protocol"`
	Cluster   ports.ClusterID  `json:"cluster_id"`
	Node      ports.NodeID     `json:"node_id"`
	Instance  ports.InstanceID `json:"instance_id"`
	Operation string           `json:"operation"`
	Arguments json.RawMessage  `json:"arguments"`
}

type rpcResponse struct {
	envelope.Result
	Version  int              `json:"protocol"`
	Cluster  ports.ClusterID  `json:"cluster_id"`
	Node     ports.NodeID     `json:"node_id"`
	Instance ports.InstanceID `json:"instance_id"`
}

type RPCHandler struct {
	ProjectNode       ports.LocalProjectResourceNode
	ResolveRepository func(context.Context, string) (ports.Repository, error)
	Node              *Node
	ControllerToken   string
	AllowedHosts      map[string]bool
	AllowedOrigins    map[string]bool
	MaxBodyBytes      int64
}

func (h RPCHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.Node == nil {
		http.Error(w, "node service unavailable", http.StatusServiceUnavailable)
		return
	}
	b := h.Node.Binding
	reply := func(out envelope.Result) {
		setNodeHTTPHeaders(w)
		w.WriteHeader(envelope.HTTPStatus(out))
		_ = json.NewEncoder(w).Encode(rpcResponse{out, RPCVersion, b.Cluster, b.Node, b.Instance})
	}
	if code := nodeHTTPRoute(r, NodeRPCPath); code != "" {
		reply(envelope.Fail(code, "", nil))
		return
	}
	if len(r.Header.Values("Authorization")) > 1 || len(r.Header.Values("Origin")) > 1 || len(r.Header.Values("Content-Type")) > 1 {
		reply(envelope.Fail(ports.ErrUsage, "", nil))
		return
	}
	if !h.AllowedHosts[strings.ToLower(r.Host)] || r.Header.Get("Origin") != "" && !h.AllowedOrigins[r.Header.Get("Origin")] {
		reply(envelope.Fail(ports.ErrForbidden, "", nil))
		return
	}
	if h.ControllerToken == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+h.ControllerToken)) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		reply(envelope.Fail(ports.ErrNodeAuthRequired, "", nil))
		return
	}
	raw, err := readNodeHTTPBody(w, r, h.MaxBodyBytes)
	if err != nil {
		reply(envelope.FromError(err))
		return
	}
	req, err := decodeNodeAuthorityObject[rpcRequest](raw)
	if err != nil {
		reply(envelope.FromError(err))
		return
	}
	if req.Version != RPCVersion {
		reply(envelope.Fail(ports.ErrUnsupportedVersion, "", nil))
		return
	}
	binding := ports.NodeBinding{Cluster: req.Cluster, Node: req.Node, Instance: req.Instance}
	first := req.Operation == "health" || req.Operation == "validate" || req.Operation == "workflow_validate"
	if err = h.Node.verifyBinding(binding, first); err != nil {
		reply(envelope.FromError(err))
		return
	}
	if req.Operation == "worker_versions" || strings.HasPrefix(req.Operation, "worker_version_") {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(ports.WorkerVersionOperationTimeout + 5*time.Second))
	}
	data, err := h.dispatch(r.Context(), binding, req)
	if err != nil {
		var api *ports.APIError
		if errors.As(err, &api) {
			err = api
		}
		res := envelope.FromError(err)
		if req.Operation == "workflow_integrate" && errorCode(err) == ports.ErrDecisionConflict {
			if m, ok := data.(ports.IntegrationManifest); ok && len(m.Document) > 0 {
				res.Data = envelope.OK(m).Data
			}
		}
		reply(res)
		return
	}
	if evidence, ok := data.(ports.NodeEvidence); ok {
		if evidence.Status != nil && h.Node.HostChecks != nil && h.Node.HostChecks.Store != nil {
			status := h.Node.HostChecks.recoverStatus(r.Context(), *evidence.Status)
			evidence.Status = &status
		}
		if evidence.Trace != nil {
			trace := *evidence.Trace
			trace.Events = slices.Clone(trace.Events)
			for i := range trace.Events {
				if event := &trace.Events[i]; event.Kind == "worker_finished" {
					event.Detail = record.StripWorkerBlockerDetail(event.Detail)
				}
			}
			evidence.Trace = &trace
		}
		data = evidence
	}
	reply(envelope.OK(data))
}

func decodeStrict(raw []byte, dst any) error {
	if err := jsonv2.Unmarshal(raw, dst, jsonv2.RejectUnknownMembers(true), json.FormatDurationAsNano(true)); err != nil {
		return contract.Error(ports.ErrUsage, nil)
	}
	return nil
}

func rpcArgs[T any](raw []byte) (T, error) {
	var args T
	if len(raw) == 0 || raw[0] != '{' {
		return args, contract.Error(ports.ErrUsage, nil)
	}
	return args, decodeStrict(raw, &args)
}

func invoke[Q, A any](ctx context.Context, b ports.NodeBinding, req rpcRequest, fn func(context.Context, ports.NodeBinding, Q) (A, error)) (any, error) {
	q, err := rpcArgs[Q](req.Arguments)
	if err != nil {
		return nil, err
	}
	return fn(ctx, b, q)
}

type memberRequest struct {
	Fence   ports.ParentFence `json:"fence"`
	Command ports.CommandID   `json:"command_id"`
}
type memberReconcileRequest struct {
	memberRequest
	Kind ports.CommandKind `json:"kind"`
}
type childEvidenceRequest struct {
	Fence    ports.ParentFence         `json:"fence"`
	Evidence ports.NodeEvidenceRequest `json:"evidence"`
}

func (h RPCHandler) dispatch(ctx context.Context, b ports.NodeBinding, r rpcRequest) (any, error) {
	n := h.Node
	switch r.Operation {
	case "successor_apply":
		return invoke(ctx, b, r, n.ApplySuccessor)
	case "successor_reconcile":
		return invoke(ctx, b, r, n.ReconcileSuccessor)
	case "successor_read":
		return invoke(ctx, b, r, n.ReadSuccessor)
	case "project_capture", "project_environment", "project_environment_receipt", "project_content", "project_cleanup", "project_attachment":
		return h.projectOperation(ctx, b, r)
	case "host_check", rpcFencedHostCheck:
		q, err := rpcArgs[hostCheckRequest](r.Arguments)
		if err != nil {
			return nil, err
		}
		if requiresFencedHostCheck(q.Operation) != (r.Operation == rpcFencedHostCheck) {
			return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		return n.HostCheck(ctx, b, q)
	case "health":
		if _, err := rpcArgs[struct{}](r.Arguments); err != nil {
			return nil, err
		}
		return n.Health(ctx, b)
	case "worker_versions":
		return invoke(ctx, b, r, n.RefreshWorkerVersions)
	case "worker_version_preview", "worker_version_upgrade", "worker_version_status":
		return invoke(ctx, b, r, func(ctx context.Context, b ports.NodeBinding, q ports.WorkerVersionRequest) (ports.WorkerVersionReceipt, error) {
			return n.manageWorkerVersion(ctx, b, ports.Operation(r.Operation), q)
		})
	case "repository_provision":
		return invoke(ctx, b, r, n.ProvisionRepository)
	case "validate":
		return invoke(ctx, b, r, n.Validate)
	case "apply":
		return invoke(ctx, b, r, n.Apply)
	case "reconcile":
		return invoke(ctx, b, r, n.Reconcile)
	case "evidence":
		return invoke(ctx, b, r, n.Evidence)
	case "lifecycle_read":
		return invoke(ctx, b, r, n.ReadLifecycle)
	case "workflow_validate":
		return invoke(ctx, b, r, n.ValidateParent)
	case "workflow_query":
		return invoke(ctx, b, r, n.QueryChild)
	case "workflow_evidence":
		return invoke(ctx, b, r, func(c context.Context, b ports.NodeBinding, q childEvidenceRequest) (ports.NodeEvidence, error) {
			return n.ChildEvidence(c, b, q.Fence, q.Evidence)
		})
	case "workflow_successor_submit", "workflow_successor_resume", "workflow_successor_input":
		f, err := rpcArgs[ports.ParentFence](r.Arguments)
		if err != nil {
			return nil, err
		}
		if r.Operation == "workflow_successor_input" {
			return nil, n.SyncSuccessorMember(ctx, b, f)
		}
		route := ports.RunInitial
		if r.Operation == "workflow_successor_resume" {
			route = ports.RunResume
		}
		return n.LaunchSuccessorMember(ctx, b, f, route)
	case "workflow_submit":
		return invoke(ctx, b, r, n.SubmitChild)
	case "workflow_resume":
		return invoke(ctx, b, r, n.ResumeChild)
	case "workflow_stop", "workflow_sync_input":
		f, err := rpcArgs[ports.ParentFence](r.Arguments)
		if err != nil {
			return nil, err
		}
		if r.Operation == "workflow_stop" {
			return nil, n.StopChild(ctx, b, f)
		}
		return nil, n.SyncChildInput(ctx, b, f)
	case "workflow_answer", "workflow_recover", "workflow_resolve":
		q, err := rpcArgs[memberRequest](r.Arguments)
		if err != nil {
			return nil, err
		}
		switch r.Operation {
		case "workflow_answer":
			return n.AnswerChild(ctx, b, q.Fence, q.Command)
		case "workflow_recover":
			return n.RecoverChild(ctx, b, q.Fence, q.Command)
		default:
			return n.ResolveChild(ctx, b, q.Fence, q.Command)
		}
	case "workflow_control_reconcile":
		q, err := rpcArgs[memberReconcileRequest](r.Arguments)
		if err != nil {
			return nil, err
		}
		return n.ReconcileMemberControl(ctx, b, q.Fence, q.Command, q.Kind)
	case "workflow_integrate":
		return invoke(ctx, b, r, n.IntegrateChild)
	case "workflow_artifact":
		return invoke(ctx, b, r, n.ExportChild)
	case "workflow_bundle_read":
		return invoke(ctx, b, r, n.ReadBundle)
	case "workflow_bundle_receive":
		return invoke(ctx, b, r, n.ReceiveBundle)
	case "workflow_bundle_publish":
		return invoke(ctx, b, r, n.PublishBundle)
	case "workflow_bundle_status":
		return invoke(ctx, b, r, n.BundleStatus)
	default:
		return nil, contract.Error(ports.ErrNotFound, nil)
	}
}

type NodeEndpoint struct {
	URL   string
	Token string
}

type RPCClient struct {
	// Local is the enrolled in-process node. Its ID is never eligible for
	// network fallback, including after an instance change.
	Local     *Node
	Cluster   ports.ClusterID
	Endpoints map[ports.NodeID]NodeEndpoint
	HTTP      *http.Client
}

var _ ports.NodeRPC = RPCClient{}
var _ MemberCommandReconciler = RPCClient{}

func callRPC[T any](c RPCClient, ctx context.Context, b ports.NodeBinding, name string, args any) (T, error) {
	var out T
	if c.Local != nil && b.Node == c.Local.Binding.Node {
		if c.Cluster == "" || b.Cluster != c.Cluster {
			return out, contract.Error(ports.ErrNodeIdentityMismatch, nil)
		}
		initial := name == "health" || name == "validate" || name == "workflow_validate"
		if err := c.Local.verifyBinding(b, initial); err != nil {
			return out, err
		}
		raw, err := json.Marshal(args)
		if err != nil {
			return out, err
		}
		// Reuse the operation decoder and binding checks without opening a
		// listener. Local results retain the native execution evidence.
		data, err := (RPCHandler{Node: c.Local}).dispatch(ctx, b, rpcRequest{Operation: name, Arguments: raw})
		if data == nil {
			return out, err
		}
		value, ok := data.(T)
		if !ok {
			return out, contract.Error(ports.ErrNodeProtocolError, nil)
		}
		return value, err
	}
	endpoint, ok := c.Endpoints[b.Node]
	if !ok || c.Cluster == "" || c.Cluster != b.Cluster || endpoint.Token == "" || b.Node == "" {
		return out, contract.Error(ports.ErrNodeUnavailable, nil)
	}
	u, err := url.Parse(endpoint.URL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "http" && u.Scheme != "https") || (u.Path != "" && u.Path != "/") {
		return out, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	u.Path = NodeRPCPath
	params, err := json.Marshal(args)
	if err != nil {
		return out, err
	}
	raw, err := json.Marshal(rpcRequest{RPCVersion, b.Cluster, b.Node, b.Instance, name, params})
	if err != nil {
		return out, err
	}
	if len(raw) > maxRPCBytes {
		return out, contract.Error(ports.ErrBodyTooLarge, nil)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(raw))
	if err != nil {
		return out, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+endpoint.Token)
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := noRedirect.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return out, contract.Error(ports.ErrNodeTimeout, nil)
		}
		return out, contract.Error(ports.ErrNodeUnavailable, nil)
	}
	defer response.Body.Close()
	if response.StatusCode == 401 {
		return out, contract.Error(ports.ErrNodeAuthRequired, nil)
	}
	raw, err = io.ReadAll(io.LimitReader(response.Body, maxRPCBytes+1))
	if err != nil || len(raw) > maxRPCBytes {
		return out, contract.Error(ports.ErrNodeProtocolError, nil)
	}
	var reply rpcResponse
	if err = decodeWireObject(raw, &reply); err != nil {
		if response.StatusCode == 404 {
			return out, contract.Error(ports.ErrUnsupportedVersion, nil)
		}
		return out, contract.Error(ports.ErrNodeProtocolError, nil)
	}
	if reply.Version != RPCVersion || reply.SchemaVersion != ports.EnvelopeVersion {
		return out, contract.Error(ports.ErrUnsupportedVersion, nil)
	}
	if reply.Cluster != b.Cluster || reply.Node != b.Node || reply.Instance == "" || b.Instance != "" && reply.Instance != b.Instance {
		return out, contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	if response.StatusCode != envelope.HTTPStatus(reply.Result) || reply.OK != (reply.Error == nil) || len(reply.Data) == 0 {
		return out, contract.Error(ports.ErrNodeProtocolError, nil)
	}
	if reply.OK || name == "workflow_integrate" && reply.Error.Code == ports.ErrDecisionConflict {
		if err = jsonv2.Unmarshal(reply.Data, &out, json.FormatDurationAsNano(true)); err != nil {
			return out, contract.Error(ports.ErrNodeProtocolError, nil)
		}
	}
	if !reply.OK {
		return out, contract.Error(reply.Error.Code, nil)
	}
	return out, nil
}

func (c RPCClient) Health(ctx context.Context, b ports.NodeBinding) (ports.NodeObservation, error) {
	out, err := callRPC[ports.NodeObservation](c, ctx, b, "health", struct{}{})
	if err == nil && (out.Binding.Node != b.Node || out.Binding.Cluster != b.Cluster || out.Binding.Instance == "" || b.Instance != "" && out.Binding.Instance != b.Instance) {
		return ports.NodeObservation{}, contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	return out, err
}
func (c RPCClient) Validate(ctx context.Context, b ports.NodeBinding, q ports.SpecSource) (ports.NodeValidation, error) {
	return callRPC[ports.NodeValidation](c, ctx, b, "validate", q)
}
func (c RPCClient) Apply(ctx context.Context, b ports.NodeBinding, q ports.LeaseCommand) (ports.CommandRecord, error) {
	return callRPC[ports.CommandRecord](c, ctx, b, "apply", q)
}
func (c RPCClient) Reconcile(ctx context.Context, b ports.NodeBinding, q ports.TaskLease) (ports.StatusView, error) {
	return callRPC[ports.StatusView](c, ctx, b, "reconcile", q)
}
func (c RPCClient) Evidence(ctx context.Context, b ports.NodeBinding, q ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	return callRPC[ports.NodeEvidence](c, ctx, b, "evidence", q)
}
func (c RPCClient) ValidateParent(ctx context.Context, b ports.NodeBinding, q ports.SpecSource) (ports.NodeParentValidation, error) {
	return callRPC[ports.NodeParentValidation](c, ctx, b, "workflow_validate", q)
}
func (c RPCClient) QueryChild(ctx context.Context, b ports.NodeBinding, q ports.ParentFence) (ports.ChildReport, error) {
	return callRPC[ports.ChildReport](c, ctx, b, "workflow_query", q)
}
func (c RPCClient) ChildEvidence(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, q ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	return callRPC[ports.NodeEvidence](c, ctx, b, "workflow_evidence", childEvidenceRequest{f, q})
}
func (c RPCClient) SubmitChild(ctx context.Context, b ports.NodeBinding, q ports.ParentFence) (ports.RunID, error) {
	return callRPC[ports.RunID](c, ctx, b, "workflow_submit", q)
}
func (c RPCClient) ResumeChild(ctx context.Context, b ports.NodeBinding, q ports.ParentFence) (ports.RunID, error) {
	return callRPC[ports.RunID](c, ctx, b, "workflow_resume", q)
}
func (c RPCClient) StopChild(ctx context.Context, b ports.NodeBinding, q ports.ParentFence) error {
	_, err := callRPC[struct{}](c, ctx, b, "workflow_stop", q)
	return err
}
func (c RPCClient) SyncChildInput(ctx context.Context, b ports.NodeBinding, q ports.ParentFence) error {
	_, err := callRPC[struct{}](c, ctx, b, "workflow_sync_input", q)
	return err
}
func (c RPCClient) AnswerChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, id ports.CommandID) (ports.ControlReceipt, error) {
	return callRPC[ports.ControlReceipt](c, ctx, b, "workflow_answer", memberRequest{f, id})
}
func (c RPCClient) RecoverChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, id ports.CommandID) (ports.ControlReceipt, error) {
	return callRPC[ports.ControlReceipt](c, ctx, b, "workflow_recover", memberRequest{f, id})
}
func (c RPCClient) ReconcileMemberControl(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, id ports.CommandID, kind ports.CommandKind) (ports.ControlReceipt, error) {
	return callRPC[ports.ControlReceipt](c, ctx, b, "workflow_control_reconcile", memberReconcileRequest{memberRequest{f, id}, kind})
}
func (c RPCClient) IntegrateChild(ctx context.Context, b ports.NodeBinding, q ports.ParentFence) (ports.IntegrationManifest, error) {
	return callRPC[ports.IntegrationManifest](c, ctx, b, "workflow_integrate", q)
}
func (c RPCClient) ResolveChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, id ports.CommandID) (ports.IntegrationManifest, error) {
	return callRPC[ports.IntegrationManifest](c, ctx, b, "workflow_resolve", memberRequest{f, id})
}
func (c RPCClient) ExportChild(ctx context.Context, b ports.NodeBinding, q ports.ParentFence) (ports.DependencyProduct, error) {
	return callRPC[ports.DependencyProduct](c, ctx, b, "workflow_artifact", q)
}
func (c RPCClient) ReadBundle(ctx context.Context, b ports.NodeBinding, q ports.BundleReadRequest) (ports.BundleChunk, error) {
	return callRPC[ports.BundleChunk](c, ctx, b, "workflow_bundle_read", q)
}
func (c RPCClient) ReceiveBundle(ctx context.Context, b ports.NodeBinding, q ports.BundleReceiveRequest) (ports.BundleStatus, error) {
	return callRPC[ports.BundleStatus](c, ctx, b, "workflow_bundle_receive", q)
}
func (c RPCClient) PublishBundle(ctx context.Context, b ports.NodeBinding, q ports.BundleReadRequest) (ports.BundleStatus, error) {
	return callRPC[ports.BundleStatus](c, ctx, b, "workflow_bundle_publish", q)
}
func (c RPCClient) BundleStatus(ctx context.Context, b ports.NodeBinding, q ports.BundleReadRequest) (ports.BundleStatus, error) {
	return callRPC[ports.BundleStatus](c, ctx, b, "workflow_bundle_status", q)
}

func (c RPCClient) ReadLifecycle(ctx context.Context, b ports.NodeBinding, q ports.LifecycleNodeRequest) (ports.LifecycleNodePage, error) {
	return callRPC[ports.LifecycleNodePage](c, ctx, b, "lifecycle_read", q)
}

func (c RPCClient) HostCheck(ctx context.Context, b ports.NodeBinding, req hostCheckRequest) (hostCheckResponse, error) {
	if requiresFencedHostCheck(req.Operation) {
		return callRPC[hostCheckResponse](c, ctx, b, rpcFencedHostCheck, req)
	}
	return callRPC[hostCheckResponse](c, ctx, b, "host_check", req)
}

func (c RPCClient) ProvisionRepository(ctx context.Context, b ports.NodeBinding, q ports.ManagedRepository) (ports.Repository, error) {
	return callRPC[ports.Repository](c, ctx, b, "repository_provision", q)
}
