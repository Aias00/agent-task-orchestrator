package cluster

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

// RPCVersion is separate from the Python wire v1. Typed requests carry node
// incarnation and complete fences, and old nodes fail closed on this route.
const RPCVersion = 2
const NodeRPCPath = "/node/v2/rpc"
const maxRPCBytes = 8 << 20

// Baseline v2 nodes ignore this request header, and baseline controllers
// strictly decode the response. Expand the typed evidence only on opt-in.
const repositoryStatesHeader = "Ato-Node-Repository-States"
const workerDiagnosticsHeader = "Ato-Node-Worker-Diagnostics"
const workerVersionsHeader = "Ato-Node-Worker-Versions"
const nodeEvidenceHeader = "Ato-Node-Evidence"
const workerDetailsV1 = "worker-details-v1"
const workerActivityHeader = "Ato-Node-Worker-Activity"
const nodeCapabilitiesHeader = "Ato-Node-Capabilities"
const hostCheckV1 = "host-check-v1"
const fencedHostCheckV1 = "host-check-fenced-v1"
const rpcFencedHostCheck = "host_check_fenced"
const rpcFencedHostCheckCapabilities = "host_check_fenced_capabilities"

func requiresFencedHostCheck(operation string) bool {
	switch operation {
	case "prepare", "receive", "continue", "fail":
		return true
	default:
		return isDestinationCheck(operation)
	}
}

func nodeResponseCapability(op string) string {
	switch op {
	case rpcFencedHostCheck, rpcFencedHostCheckCapabilities:
		return fencedHostCheckV1
	case "worker_versions", "worker_version_preview", "worker_version_upgrade", "worker_version_status":
		return "worker-versions-v1"
	case "host_check", "host_check_capabilities":
		return hostCheckV1
	}
	return ""
}

func hostCheckOptIn(h http.Header) bool {
	return len(h.Values(nodeCapabilitiesHeader)) == 1 && h.Get(nodeCapabilitiesHeader) == hostCheckV1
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
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(envelope.HTTPStatus(out))
		_ = json.NewEncoder(w).Encode(rpcResponse{out, RPCVersion, b.Cluster, b.Node, b.Instance})
	}
	if r.URL.Path != NodeRPCPath || r.URL.RawQuery != "" {
		reply(envelope.Fail(ports.ErrNotFound, "", nil))
		return
	}
	if r.Method != http.MethodPost {
		reply(envelope.Fail(ports.ErrMethodNotAllowed, "", nil))
		return
	}
	for _, key := range []string{"Authorization", "Origin", "Content-Type", nodeEvidenceHeader, nodeCapabilitiesHeader, workerActivityHeader, workerDiagnosticsHeader, workerVersionsHeader} {
		if len(r.Header.Values(key)) > 1 {
			reply(envelope.Fail(ports.ErrUsage, "", nil))
			return
		}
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
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		reply(envelope.Fail(ports.ErrUsage, "", nil))
		return
	}
	limit := int64(maxRPCBytes)
	if h.MaxBodyBytes > 0 {
		limit = min(limit, h.MaxBodyBytes)
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			reply(envelope.Fail(ports.ErrBodyTooLarge, "", nil))
			return
		}
		reply(envelope.Fail(ports.ErrInvalidJSON, "", nil))
		return
	}
	if _, err = (contract.Codec{}).StrictObject(raw, ports.ErrInvalidJSON); err != nil {
		reply(envelope.FromError(err))
		return
	}
	var req rpcRequest
	if err = decodeStrict(raw, &req); err != nil {
		reply(envelope.FromError(err))
		return
	}
	if req.Version != RPCVersion {
		reply(envelope.Fail(ports.ErrUnsupportedVersion, "", nil))
		return
	}
	extendedChecks := hostCheckOptIn(r.Header)
	checkCapability := nodeResponseCapability(req.Operation)
	if extendedChecks {
		capability := hostCheckV1
		if checkCapability != "" {
			capability = checkCapability
		}
		w.Header().Set(nodeCapabilitiesHeader, capability)
	}
	binding := ports.NodeBinding{Cluster: req.Cluster, Node: req.Node, Instance: req.Instance}
	first := req.Operation == "health" || req.Operation == "validate" || req.Operation == "workflow_validate"
	if err = h.Node.verifyBinding(binding, first); err != nil {
		reply(envelope.FromError(err))
		return
	}
	if checkCapability != "" && !extendedChecks {
		reply(envelope.Fail(ports.ErrUnsupportedCapability, "", nil))
		return
	}
	if checkCapability == "worker-versions-v1" {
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
		data = nodeEvidenceForWire(evidence, r.Header.Get(nodeEvidenceHeader) == workerDetailsV1, r.Header.Get(workerActivityHeader) == "1")
	}
	if v, ok := data.(ports.NodeObservation); ok {
		if r.Header.Get(repositoryStatesHeader) != "1" {
			v.RepositoryStates = nil
		}
		if r.Header.Get(workerDiagnosticsHeader) != "1" {
			v.Capabilities = v.Capabilities.WithoutWorkerDiagnostics()
		} else if r.Header.Get(workerVersionsHeader) != "1" {
			// Earlier controllers strictly decode the diagnostic rows.
			v.Capabilities.WorkerDiagnostics = slices.Clone(v.Capabilities.WorkerDiagnostics)
			for i := range v.Capabilities.WorkerDiagnostics {
				row := &v.Capabilities.WorkerDiagnostics[i]
				row.Management, row.Freshness, row.VersionProbe, row.AvailableVersions = "", "", "", nil
			}
		}
		data = v
	}
	if !extendedChecks {
		data = baselineHostCheckData(data)
	}
	reply(envelope.OK(data))
}

func nodeEvidenceForWire(out ports.NodeEvidence, extended, workerActivity bool) ports.NodeEvidence {
	if !extended && out.Activity != nil {
		sample := *out.Activity
		sample.StageRun, sample.Step, sample.Attempt = "", "", 0
		out.Activity = &sample
	}
	if out.Trace != nil {
		trace := *out.Trace
		if (!extended || !workerActivity) && trace.Timeline != nil {
			trace.Timeline = timelineForWire(*trace.Timeline, extended, workerActivity)
		}
		trace.Events = slices.Clone(trace.Events)
		for i := range trace.Events {
			event := &trace.Events[i]
			if event.Kind == "worker_finished" {
				event.Detail = record.StripWorkerBlockerDetail(event.Detail)
			}
		}
		out.Trace = &trace
	}
	if (!extended || !workerActivity) && out.Evidence != nil && out.Evidence.Timeline != nil {
		evidence := *out.Evidence
		evidence.Timeline = timelineForWire(*evidence.Timeline, extended, workerActivity)
		out.Evidence = &evidence
	}
	return out
}

// Project typed fields only. Opaque documents retain their original content
// and digests, including a FrozenSpec's normalized document.
func baselineHostCheckData(data any) any {
	switch v := data.(type) {
	case ports.NodeObservation:
		v.Board = baselineCheckBoard(v.Board)
		return v
	case ports.StatusView:
		return baselineCheckStatus(v)
	case ports.NodeEvidence:
		v.Status = baselineCheckStatusPtr(v.Status)
		if v.Trace != nil && v.Trace.Execution != nil && v.Trace.Execution.HostCheck != nil {
			trace, execution := *v.Trace, *v.Trace.Execution
			execution.HostCheck = nil
			trace.Execution = &execution
			v.Trace = &trace
		}
		return v
	case ports.ChildReport:
		v.HostCheck = nil
		return v
	case ports.NodeValidation:
		v.Spec = baselineCheckSpec(v.Spec)
		return v
	case ports.NodeParentValidation:
		v.Definition = baselineCheckDefinition(v.Definition)
		v.Board = baselineCheckBoard(v.Board)
		return v
	}
	return data
}

func baselineCheckBoard(v []ports.BoardObservation) []ports.BoardObservation {
	out := slices.Clone(v)
	for i := range out {
		out[i].HostCheck = nil
	}
	return out
}

func baselineCheckSpec(v ports.FrozenSpec) ports.FrozenSpec {
	v.Contract.Acceptance = slices.Clone(v.Contract.Acceptance)
	for i := range v.Contract.Acceptance {
		v.Contract.Acceptance[i].RequiresLoopback = false
	}
	return v
}

func baselineCheckDefinition(v ports.ParentDefinition) ports.ParentDefinition {
	v.Spec = baselineCheckSpec(v.Spec)
	v.Children = slices.Clone(v.Children)
	for i := range v.Children {
		v.Children[i].Spec = baselineCheckSpec(v.Children[i].Spec)
	}
	return v
}

func baselineCheckParent(v ports.ParentSnapshot) ports.ParentSnapshot {
	v.Definition = baselineCheckDefinition(v.Definition)
	v.Children = slices.Clone(v.Children)
	for i := range v.Children {
		v.Children[i].Observation = baselineCheckStatusPtr(v.Children[i].Observation)
	}
	v.Final.Observation = baselineCheckStatusPtr(v.Final.Observation)
	return v
}

func baselineCheckStatusPtr(v *ports.StatusView) *ports.StatusView {
	if v == nil {
		return nil
	}
	out := baselineCheckStatus(*v)
	return &out
}

func baselineCheckStatus(v ports.StatusView) ports.StatusView {
	v.HostCheckHandoff, v.Execution.HostCheck = nil, nil
	v.Checks = slices.Clone(v.Checks)
	for i := range v.Checks {
		v.Checks[i].Delegated = nil
	}
	v.Criteria = slices.Clone(v.Criteria)
	for i := range v.Criteria {
		v.Criteria[i].Criterion.RequiresLoopback = false
	}
	if v.Parent != nil {
		p := baselineCheckParent(*v.Parent)
		v.Parent = &p
	}
	if v.NodeObservation != nil {
		o := *v.NodeObservation
		o.Board = baselineCheckBoard(o.Board)
		v.NodeObservation = &o
	}
	return v
}

func timelineForWire(page ports.TimelinePage, workerDetails, workerActivity bool) *ports.TimelinePage {
	project := func(event *ports.TimelineEvent) {
		if !workerDetails {
			event.WorkerBlocker = nil
		}
		if !workerActivity {
			event.WorkerActivity = nil
		}
	}
	page.Events = slices.Clone(page.Events)
	for i := range page.Events {
		project(&page.Events[i])
	}
	if page.Event != nil {
		event := *page.Event
		project(&event)
		page.Event = &event
	}
	return &page
}

func decodeStrict(raw []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return contract.Error(ports.ErrUsage, nil)
	}
	if _, err := d.Token(); err != io.EOF {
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
	case "project_capture", "project_environment", "project_environment_receipt", "project_content", "project_cleanup", "project_attachment":
		return h.projectOperation(ctx, b, r)
	case "host_check_capabilities", rpcFencedHostCheckCapabilities:
		if _, err := rpcArgs[struct{}](r.Arguments); err != nil {
			return nil, err
		}
		if n.HostChecks == nil {
			return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		return struct{}{}, nil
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
	Cluster   ports.ClusterID
	Endpoints map[ports.NodeID]NodeEndpoint
	HTTP      *http.Client
}

var _ ports.NodeRPC = RPCClient{}
var _ MemberCommandReconciler = RPCClient{}

func callRPC[T any](c RPCClient, ctx context.Context, b ports.NodeBinding, name string, args any) (T, error) {
	var out T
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
	req.Header.Set(nodeCapabilitiesHeader, hostCheckV1)
	if name == "health" {
		req.Header.Set(repositoryStatesHeader, "1")
		req.Header.Set(workerDiagnosticsHeader, "1")
		req.Header.Set(workerVersionsHeader, "1")
	}
	if name == "evidence" || name == "workflow_evidence" {
		req.Header.Set(nodeEvidenceHeader, workerDetailsV1)
		req.Header.Set(workerActivityHeader, "1")
	}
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
	if _, err = (contract.Codec{}).StrictObject(raw, ports.ErrInvalidJSON); err != nil {
		if response.StatusCode == 404 {
			return out, contract.Error(ports.ErrUnsupportedVersion, nil)
		}
		return out, contract.Error(ports.ErrNodeProtocolError, nil)
	}
	var reply rpcResponse
	if err = decodeStrict(raw, &reply); err != nil {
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
	if capability := nodeResponseCapability(name); capability != "" &&
		(len(response.Header.Values(nodeCapabilitiesHeader)) != 1 || response.Header.Get(nodeCapabilitiesHeader) != capability) {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if reply.OK || name == "workflow_integrate" && reply.Error.Code == ports.ErrDecisionConflict {
		if err = decodeStrict(reply.Data, &out); err != nil {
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
		if _, err := callRPC[struct{}](c, ctx, b, rpcFencedHostCheckCapabilities, struct{}{}); err != nil {
			return hostCheckResponse{}, err
		}
		// A listener can roll back after negotiation while keeping its
		// instance ID. Require the fenced capability on every response.
		return callRPC[hostCheckResponse](c, ctx, b, rpcFencedHostCheck, req)
	}
	return callRPC[hostCheckResponse](c, ctx, b, "host_check", req)
}

func (c RPCClient) ProvisionRepository(ctx context.Context, b ports.NodeBinding, q ports.ManagedRepository) (ports.Repository, error) {
	return callRPC[ports.Repository](c, ctx, b, "repository_provision", q)
}
