package cluster

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type NodeProxyHandlerConfig struct {
	BudgetGrants           *Grants
	Backend                NodeAuthorityBackend
	NodeTokens             map[ports.NodeID]string
	AllowedHosts           map[string]bool
	MaxBodyBytes           int64
	PolicySource           func() (allowedHosts map[string]bool, maxBodyBytes int64)
	FenceTimeout           time.Duration
	MaxActiveFencesPerNode int
}

// NodeProxyHandler serves node authority on the controller. The caller owns
// the backend and closes it after shutting down the handler.
type NodeProxyHandler struct {
	budgetGrants *Grants
	backend      NodeAuthorityBackend
	cluster      ports.ClusterID
	tokens       map[ports.NodeID][sha256.Size]byte
	hosts        map[string]bool
	bodyLimit    int64
	policySource func() (map[string]bool, int64)
	fenceTime    time.Duration
	fenceLimit   int
	ctx          context.Context
	cancel       context.CancelFunc

	mu       sync.Mutex
	active   map[ports.NodeID]int
	sessions map[string]*nodeFenceSession
	workers  sync.WaitGroup
	stopped  chan struct{}
}

var _ http.Handler = (*NodeProxyHandler)(nil)

func normalizeProxyPolicy(hosts map[string]bool, limit int64) (map[string]bool, int64, bool) {
	if limit < 0 {
		return nil, 0, false
	}
	normalized := make(map[string]bool, len(hosts))
	for host, allowed := range hosts {
		if allowed && host != "" {
			normalized[strings.ToLower(host)] = true
		}
	}
	if len(normalized) == 0 {
		return nil, 0, false
	}
	bodyLimit := int64(maxRPCBytes)
	if limit > 0 {
		bodyLimit = min(bodyLimit, limit)
	}
	return normalized, bodyLimit, true
}

func NewNodeProxyHandler(config NodeProxyHandlerConfig) (*NodeProxyHandler, error) {
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	if config.Backend == nil || !contract.ValidAlias(string(config.Backend.ClusterID())) ||
		len(config.NodeTokens) == 0 || config.MaxBodyBytes < 0 ||
		config.FenceTimeout < 0 || config.MaxActiveFencesPerNode < 0 {
		return nil, bad
	}
	rawHosts, rawLimit := config.AllowedHosts, config.MaxBodyBytes
	if config.PolicySource != nil {
		rawHosts, rawLimit = config.PolicySource()
	}
	hosts, bodyLimit, ok := normalizeProxyPolicy(rawHosts, rawLimit)
	if !ok {
		return nil, bad
	}
	if sessions, ok := config.Backend.(interface {
		ControllerSession() ports.ControllerAuthority
	}); ok {
		pinned, ok := sessions.ControllerSession().(NodeAuthorityBackend)
		if !ok {
			return nil, bad
		}
		config.Backend = pinned
	}
	h := &NodeProxyHandler{
		budgetGrants: config.BudgetGrants, backend: config.Backend, cluster: config.Backend.ClusterID(), tokens: make(map[ports.NodeID][sha256.Size]byte),
		hosts: hosts, bodyLimit: bodyLimit, policySource: config.PolicySource, fenceTime: defaultFenceTimeout, fenceLimit: defaultFenceLimit,
		active: make(map[ports.NodeID]int), sessions: make(map[string]*nodeFenceSession), stopped: make(chan struct{}),
	}
	seen := make(map[[sha256.Size]byte]bool)
	for node, token := range config.NodeTokens {
		digest := sha256.Sum256([]byte(token))
		if !contract.ValidAlias(string(node)) || !validProxyToken(token) || seen[digest] {
			return nil, bad
		}
		seen[digest] = true
		h.tokens[node] = digest
	}
	if config.FenceTimeout > 0 {
		h.fenceTime = min(config.FenceTimeout, maxFenceTimeout)
	}
	if config.MaxActiveFencesPerNode > 0 {
		h.fenceLimit = config.MaxActiveFencesPerNode
	}
	h.ctx, h.cancel = context.WithCancel(context.Background())
	return h, nil
}

func (h *NodeProxyHandler) currentPolicy() (map[string]bool, int64) {
	if h.policySource == nil {
		return h.hosts, h.bodyLimit
	}
	rawHosts, rawLimit := h.policySource()
	hosts, bodyLimit, ok := normalizeProxyPolicy(rawHosts, rawLimit)
	if !ok {
		return nil, 0
	}
	return hosts, bodyLimit
}

func validProxyToken(token string) bool {
	return token != "" && len(token) <= 4096 && strings.IndexFunc(token, func(r rune) bool { return r < 33 || r > 126 }) < 0
}

func (h *NodeProxyHandler) authenticate(r *http.Request) ports.NodeID {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return ""
	}
	token, bearer := strings.CutPrefix(values[0], "Bearer ")
	if !bearer || !validProxyToken(token) {
		return ""
	}
	digest := sha256.Sum256([]byte(token))
	var authenticated ports.NodeID
	for node, expected := range h.tokens {
		if subtle.ConstantTimeCompare(digest[:], expected[:]) == 1 {
			authenticated = node
		}
	}
	return authenticated
}

func (h *NodeProxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(out any, err error) {
		ok := err == nil
		data := json.RawMessage("null")
		var api *ports.APIError
		if ok {
			var marshalErr error
			data, marshalErr = json.Marshal(out)
			if marshalErr != nil || len(data) > maxRPCBytes-256 {
				err = contract.Error(ports.ErrInternal, nil)
				ok, data = false, json.RawMessage("null")
			}
		}
		if !ok {
			// Return the public code with its canned message. Backend errors may
			// contain database connection information or other private details.
			var source *ports.APIError
			errors.As(err, &source)
			api = contract.Error(proxyErrorCode(err), proxyTaskErrorID(source))
			err = api
		}
		setNodeHTTPHeaders(w)
		w.WriteHeader(contract.HTTPStatus(err))
		_ = json.NewEncoder(w).Encode(nodeAuthorityResponse{nodeAuthorityVersion, &ok, data, api})
	}
	fail := func(code ports.ErrorCode) { reply(nil, contract.Error(code, nil)) }
	hosts, bodyLimit := h.currentPolicy()
	node := h.authenticate(r)
	if node == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
		fail(ports.ErrAuthRequired)
		return
	}
	if session, ok := h.backend.(interface{ CheckSession(context.Context) error }); ok {
		if err := session.CheckSession(r.Context()); err != nil {
			fail(ports.ErrForbidden)
			return
		}
	}
	if !hosts[strings.ToLower(r.Host)] || len(r.Header.Values("Origin")) > 0 {
		fail(ports.ErrForbidden)
		return
	}
	if code := nodeHTTPRoute(r, NodeAuthorityPath); code != "" {
		if code == ports.ErrMethodNotAllowed {
			w.Header().Set("Allow", http.MethodPost)
		}
		fail(code)
		return
	}
	raw, err := readNodeHTTPBody(w, r, bodyLimit)
	if err != nil {
		reply(nil, err)
		return
	}
	request, err := decodeNodeAuthorityObject[nodeAuthorityRequest](raw)
	if err != nil {
		reply(nil, err)
		return
	}
	if request.Protocol != nodeAuthorityVersion {
		fail(ports.ErrUnsupportedVersion)
		return
	}
	if request.Binding.Node != node || request.Binding.Cluster != h.cluster {
		fail(ports.ErrForbidden)
		return
	}
	if h.ctx.Err() != nil {
		fail(ports.ErrClusterUnavailable)
		return
	}
	out, err := h.dispatchWire(r.Context(), request)
	reply(out, err)
}

func (h *NodeProxyHandler) scopedTask(ctx context.Context, binding ports.NodeBinding, id ports.TaskID) (ports.ClusterTask, error) {
	task, err := h.backend.ClusterTask(ctx, id)
	if err != nil {
		return ports.ClusterTask{}, err
	}
	if !taskPlacedOnNode(task, id, binding) {
		return ports.ClusterTask{}, contract.Error(ports.ErrForbidden, nil)
	}
	return task, nil
}

func taskPlacedOnNode(t ports.ClusterTask, id ports.TaskID, binding ports.NodeBinding) bool {
	return t.Task.ID == id && t.Placement.Node.Node == binding.Node && t.Placement.Node.Cluster == binding.Cluster
}

func (h *NodeProxyHandler) scopedPublicationTask(ctx context.Context, binding ports.NodeBinding, l ports.TaskLease, r ports.RunBinding) (ports.ClusterTask, error) {
	forbidden := contract.Error(ports.ErrForbidden, nil)
	if r.Task.Node == nil || *r.Task.Node != binding || binding.Instance == "" || r.Task.ID != l.TaskID {
		return ports.ClusterTask{}, forbidden
	}
	t, err := h.scopedTask(ctx, binding, l.TaskID)
	if err != nil {
		return ports.ClusterTask{}, err
	}
	if r.Task.LocalTaskID != nil && *r.Task.LocalTaskID != t.Placement.LocalTaskID {
		return ports.ClusterTask{}, forbidden
	}
	return t, nil
}

func placedOnNode(p ports.ParentSnapshot, child string, node ports.NodeID) bool {
	if child == "" || child == contract.FinalChild {
		if p.Definition.FinalExecution != nil && *p.Definition.FinalExecution == node ||
			p.Definition.Integration != nil && *p.Definition.Integration == node {
			return true
		}
	}
	for _, placement := range p.Definition.Children {
		if (child == "" || child == placement.Name) && placement.Execution != nil && *placement.Execution == node {
			return true
		}
	}
	return false
}

func (h *NodeProxyHandler) scopedParent(ctx context.Context, binding ports.NodeBinding, id ports.TaskID, child string) (ports.ParentSnapshot, error) {
	p, err := h.backend.Parent(ctx, id)
	if err != nil {
		return ports.ParentSnapshot{}, err
	}
	if p.Task.ID != id || !placedOnNode(p, child, binding.Node) {
		return ports.ParentSnapshot{}, contract.Error(ports.ErrForbidden, nil)
	}
	return p, nil
}

func parentWire(p ports.ParentSnapshot) proxyParentSnapshot {
	return proxyParentSnapshot{record.ExecutionParent(p), p.Graph}
}

func (h *NodeProxyHandler) dispatchWire(ctx context.Context, r nodeAuthorityRequest) (any, error) {
	binding := r.Binding
	forbidden := contract.Error(ports.ErrForbidden, nil)
	switch r.Operation {
	case opBudget:
		return h.routeBudget(ctx, r)
	case opVerifyHostCheck:
		q, err := decodeProxyCheckSite(r.Arguments)
		if err != nil {
			return nil, err
		}
		if err := verifyCheckSite(ctx, h.backend, nil, binding, q); err != nil {
			return nil, err
		}
		if q.Manifest == nil {
			return nil, nil
		}
		return proxyCheckSiteDecision{VerifiedInputRevision: &q.Manifest.Plan.InputRevision}, nil
	case opBindHeartbeat, opRecordHeartbeat:
		q, err := decodeNodeAuthorityObject[proxyHeartbeat](r.Arguments)
		if err != nil {
			return nil, err
		}
		if q.Observation.Binding != binding || binding.Instance == "" {
			return nil, forbidden
		}
		if runtime := q.Observation.Runtime; runtime != nil && (runtime.Binding == nil || *runtime.Binding != binding) {
			return nil, forbidden
		}
		if r.Operation == opBindHeartbeat {
			digest := h.tokens[binding.Node]
			return nil, h.backend.BindNodeHeartbeat(ctx, q.Observation, q.Repositories, ports.SHA256(hex.EncodeToString(digest[:])))
		}
		if q.Repositories != nil {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		return nil, h.backend.RecordNodeHeartbeat(ctx, q.Observation)
	case opClusterTask, opClusterInputs, opPendingCommand, opParentSnapshot:
		q, err := decodeNodeAuthorityObject[proxyTaskID](r.Arguments)
		if err != nil {
			return nil, err
		}
		if r.Operation == opParentSnapshot {
			p, err := h.scopedParent(ctx, binding, q.TaskID, "")
			return parentWire(p), err
		}
		t, err := h.scopedTask(ctx, binding, q.TaskID)
		if err != nil || r.Operation == opClusterTask {
			return t, err
		}
		if r.Operation == opClusterInputs {
			return h.backend.ClusterInputs(ctx, q.TaskID)
		}
		return h.backend.PendingCommand(ctx, q.TaskID)
	case opParentCommand:
		q, err := decodeNodeAuthorityObject[proxyParentCommand](r.Arguments)
		if err != nil {
			return nil, err
		}
		p, err := h.scopedParent(ctx, binding, q.Parent, "")
		if err != nil {
			return nil, err
		}
		cmd, err := h.backend.ParentCommand(ctx, q.Parent, q.ID)
		if err != nil {
			return nil, err
		}
		if cmd.ParentID != q.Parent || cmd.ID != q.ID ||
			cmd.Target.ChildName != "" && !placedOnNode(p, cmd.Target.ChildName, binding.Node) {
			return nil, contract.Error(ports.ErrNotFound, &q.Parent)
		}
		return cmd, nil
	case opCommandHistory, opParentHistory:
		q, err := decodeNodeAuthorityObject[proxyHistory](r.Arguments)
		if err != nil {
			return nil, err
		}
		if r.Operation == opCommandHistory {
			if _, err := h.scopedTask(ctx, binding, q.TaskID); err != nil {
				return nil, err
			}
			return h.backend.CommandHistory(ctx, q.TaskID, q.Page)
		}
		p, err := h.scopedParent(ctx, binding, q.TaskID, "")
		if err != nil {
			return nil, err
		}
		page, err := h.backend.ParentCommandHistory(ctx, q.TaskID, q.Page)
		if err != nil {
			return nil, err
		}
		var visible []ports.ParentCommand
		for _, cmd := range page.Items {
			if cmd.Target.ChildName == "" || placedOnNode(p, cmd.Target.ChildName, binding.Node) {
				visible = append(visible, cmd)
			}
		}
		page.Items = visible
		return page, nil
	case opFenceTask:
		lease, err := decodeNodeAuthorityObject[ports.TaskLease](r.Arguments)
		if err != nil {
			return nil, err
		}
		if binding.Instance == "" {
			return nil, forbidden
		}
		if _, err := h.scopedTask(ctx, binding, lease.TaskID); err != nil {
			return nil, err
		}
		task, err := h.backend.FenceTask(ctx, lease, &binding)
		if err == nil && !taskPlacedOnNode(task, lease.TaskID, binding) {
			return nil, forbidden
		}
		return task, err
	case opSettleCommand:
		q, err := decodeNodeAuthorityObject[ports.ClusterSettlement](r.Arguments)
		if err != nil {
			return nil, err
		}
		if q.Fault != nil {
			return nil, forbidden
		}
		if q.Command != nil && q.Command.TaskID != q.Lease.TaskID {
			return nil, forbidden
		}
		// Standalone placement's node ID is fixed on admission. PostgreSQL
		// still validates the lease and command against that same row under lock.
		t, err := h.scopedTask(ctx, binding, q.Lease.TaskID)
		if err != nil {
			return nil, err
		}
		if q.Snapshot != nil {
			observed := q.Snapshot.Task.Task
			if observed.ID != t.Task.ID && observed.ID != t.Placement.LocalTaskID ||
				observed.Node != nil && (observed.Node.Node != binding.Node || observed.Node.Cluster != binding.Cluster) {
				return nil, forbidden
			}
		}
		return nil, h.backend.SettleCommand(ctx, q)
	case opBeginPublication:
		q, err := decodeNodeAuthorityObject[proxyPublication](r.Arguments)
		if err != nil {
			return nil, err
		}
		if _, err := h.scopedPublicationTask(ctx, binding, q.Lease, q.Run); err != nil {
			return nil, err
		}
		return nil, h.backend.BeginInputPublication(ctx, q.Lease, q.Run, q.Input)
	case opFenceParent:
		f, err := decodeNodeAuthorityObject[ports.ParentFence](r.Arguments)
		if err != nil {
			return nil, err
		}
		if binding.Instance == "" || f.ChildName == "" {
			return nil, forbidden
		}
		if _, err := h.scopedParent(ctx, binding, f.ParentID, f.ChildName); err != nil {
			return nil, err
		}
		p, err := h.backend.FenceParent(ctx, f, binding)
		if err == nil && (p.Task.ID != f.ParentID || !placedOnNode(p, f.ChildName, binding.Node)) {
			return nil, forbidden
		}
		return parentWire(p), err
	case opTaskCommandFence, opTaskCommandInputs, opStandaloneInputs, opParentFence, opPublicationFence, opHostCheckDispatch:
		if binding.Instance == "" {
			return nil, forbidden
		}
		return h.beginFence(ctx, binding, r)
	case opFinishFence:
		q, err := decodeNodeAuthorityObject[proxyFenceFinish](r.Arguments)
		if err != nil {
			return nil, err
		}
		return h.finishFence(ctx, binding.Node, q)
	default:
		return nil, forbidden
	}
}

type nodeFenceSession struct {
	node        ports.NodeID
	publication bool
	ready       chan proxyFenceStart
	finish      chan proxyFenceFinish
	done        chan struct{}
	result      ports.GitPublication
	err         error
	finishing   bool // guarded by NodeProxyHandler.mu
}

func (h *NodeProxyHandler) beginFence(ctx context.Context, binding ports.NodeBinding, r nodeAuthorityRequest) (proxyFenceStart, error) {
	h.mu.Lock()
	if h.ctx.Err() != nil || ctx.Err() != nil {
		h.mu.Unlock()
		return proxyFenceStart{}, contract.Error(ports.ErrClusterUnavailable, nil)
	}
	if h.active[binding.Node] >= h.fenceLimit {
		h.mu.Unlock()
		return proxyFenceStart{}, contract.Error(ports.ErrNodeCapacity, nil)
	}
	h.active[binding.Node]++
	h.workers.Add(1)
	h.mu.Unlock()

	fenced, cancel := context.WithTimeout(h.ctx, h.fenceTime)
	s := &nodeFenceSession{node: binding.Node, publication: r.Operation == opPublicationFence,
		ready: make(chan proxyFenceStart), finish: make(chan proxyFenceFinish, 1), done: make(chan struct{})}
	go func() {
		defer h.workers.Done()
		defer cancel()
		var id string
		defer func() {
			if recover() != nil {
				s.err = contract.Error(ports.ErrInternal, nil)
			}
			h.mu.Lock()
			delete(h.sessions, id)
			h.active[binding.Node]--
			if h.active[binding.Node] == 0 {
				delete(h.active, binding.Node)
			}
			close(s.done)
			h.mu.Unlock()
		}()
		wait := func(snapshot any) (ports.GitPublication, error) {
			var pub ports.GitPublication
			data, err := json.Marshal(snapshot)
			if err != nil || len(data) > maxRPCBytes-512 {
				return pub, contract.Error(ports.ErrBodyTooLarge, nil)
			}
			var key [32]byte
			if _, err := rand.Read(key[:]); err != nil {
				return pub, contract.Error(ports.ErrInternal, nil)
			}
			sessionID := hex.EncodeToString(key[:])
			h.mu.Lock()
			if h.sessions[sessionID] != nil {
				h.mu.Unlock()
				return pub, contract.Error(ports.ErrInternal, nil)
			}
			id = sessionID
			h.sessions[id] = s
			h.mu.Unlock()
			select {
			case s.ready <- proxyFenceStart{Session: id, Timeout: int64(h.fenceTime), Data: data}:
			case <-fenced.Done():
				return pub, fenced.Err()
			}
			select {
			case <-fenced.Done():
				return pub, fenced.Err()
			case decision := <-s.finish:
				if err := fenced.Err(); err != nil {
					return pub, err
				}
				if !*decision.Commit {
					return pub, contract.Error(decision.ErrorCode, nil)
				}
				if decision.Publication != nil {
					pub = *decision.Publication
				}
				return pub, nil
			}
		}
		if _, singleWriter := h.backend.(interface{ RevalidateRemoteFences() }); singleWriter {
			s.result, s.err = h.remoteFence(fenced, binding, r, wait)
		} else {
			s.result, s.err = h.runFence(fenced, binding, r, wait)
		}
	}()
	select {
	case out := <-s.ready:
		if ctx.Err() != nil {
			cancel()
			return proxyFenceStart{}, ctx.Err()
		}
		if fenced.Err() != nil {
			return proxyFenceStart{}, fenced.Err()
		}
		return out, nil
	case <-s.done:
	case <-ctx.Done():
		cancel()
		return proxyFenceStart{}, ctx.Err()
	case <-fenced.Done():
		// The worker also cancels fenced after publishing its result.
		select {
		case <-s.done:
		default:
			return proxyFenceStart{}, fenced.Err()
		}
	}
	if s.err == nil {
		return proxyFenceStart{}, contract.Error(ports.ErrInternal, nil)
	}
	return proxyFenceStart{}, s.err
}

// The node performs the effect once, against its durable journal. Only
// synchronous validation callbacks run inside SQLite. Recheck the exact
// lease, placement, inputs and control snapshot before acknowledging it.
func (h *NodeProxyHandler) remoteFence(ctx context.Context, binding ports.NodeBinding, r nodeAuthorityRequest, wait func(any) (ports.GitPublication, error)) (ports.GitPublication, error) {
	var empty ports.GitPublication
	if pins, ok := h.backend.(interface {
		PinRemoteExecutionGrants(context.Context) (ports.FileLease, error)
	}); ok && remoteExecutionEffect(r) {
		lease, err := pins.PinRemoteExecutionGrants(ctx)
		if err != nil {
			return empty, err
		}
		defer lease.Release()
	}
	var snapshot any
	_, err := h.runFence(ctx, binding, r, func(v any) (ports.GitPublication, error) {
		snapshot = v
		return empty, nil
	})
	if err != nil {
		return empty, err
	}
	if snapshot == nil {
		return empty, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	result, err := wait(snapshot)
	if err != nil {
		return empty, err
	}
	return h.runFence(ctx, binding, r, func(current any) (ports.GitPublication, error) {
		if err := ctx.Err(); err != nil {
			return empty, err
		}
		before, e := json.Marshal(snapshot)
		if e != nil {
			return empty, e
		}
		after, e := json.Marshal(current)
		if e != nil {
			return empty, e
		}
		if !bytes.Equal(before, after) {
			return empty, contract.Error(ports.ErrStaleRequest, nil)
		}
		return result, nil
	})
}

func remoteExecutionEffect(r nodeAuthorityRequest) bool {
	switch r.Operation {
	case opTaskCommandInputs:
		return true
	case opTaskCommandFence:
		q, err := decodeNodeAuthorityObject[ports.LeaseCommand](r.Arguments)
		return err == nil && q.Prepare
	case opParentFence:
		q, err := decodeNodeAuthorityObject[proxyParentFence](r.Arguments)
		return err == nil && q.Fence.Effect != ""
	default:
		return false
	}
}

func (h *NodeProxyHandler) runFence(ctx context.Context, binding ports.NodeBinding, r nodeAuthorityRequest,
	wait func(any) (ports.GitPublication, error)) (pub ports.GitPublication, err error) {
	forbidden := contract.Error(ports.ErrForbidden, nil)
	switch r.Operation {
	case opHostCheckDispatch:
		q, err := decodeProxyCheckSite(r.Arguments)
		if err != nil {
			return pub, err
		}
		return pub, withCheckSiteDispatch(ctx, h.backend, binding, q, func(context.Context) error {
			_, err := wait(struct{}{})
			return err
		})
	case opTaskCommandFence, opTaskCommandInputs:
		q, err := decodeNodeAuthorityObject[ports.LeaseCommand](r.Arguments)
		if err != nil {
			return pub, err
		}
		if q.Node != binding {
			return pub, forbidden
		}
		if _, err := h.scopedTask(ctx, binding, q.Lease.TaskID); err != nil {
			return pub, err
		}
		callback := func(_ context.Context, t ports.ClusterTask, cmd ports.CommandRecord, inputs []ports.InputRecord) error {
			if !taskPlacedOnNode(t, q.Lease.TaskID, binding) || cmd.TaskID != q.Lease.TaskID {
				return forbidden
			}
			_, err := wait(proxyTaskCommandSnapshot{t, cmd, inputs})
			return err
		}
		if r.Operation == opTaskCommandFence {
			return pub, h.backend.WithTaskCommandFence(ctx, q, func(c context.Context, t ports.ClusterTask, cmd ports.CommandRecord) error {
				return callback(c, t, cmd, nil)
			})
		}
		return pub, h.backend.WithTaskCommandInputs(ctx, q, callback)
	case opStandaloneInputs:
		lease, err := decodeNodeAuthorityObject[ports.TaskLease](r.Arguments)
		if err != nil {
			return pub, err
		}
		if _, err := h.scopedTask(ctx, binding, lease.TaskID); err != nil {
			return pub, err
		}
		return pub, h.backend.WithStandaloneInputs(ctx, lease, binding, func(_ context.Context, t ports.ClusterTask, inputs []ports.InputRecord) error {
			if !taskPlacedOnNode(t, lease.TaskID, binding) {
				return forbidden
			}
			_, err := wait(proxyStandaloneSnapshot{t, inputs})
			return err
		})
	case opParentFence:
		q, err := decodeNodeAuthorityObject[proxyParentFence](r.Arguments)
		if err != nil {
			return pub, err
		}
		if q.Fence.ChildName == "" {
			return pub, forbidden
		}
		if _, err := h.scopedParent(ctx, binding, q.Fence.ParentID, q.Fence.ChildName); err != nil {
			return pub, err
		}
		return pub, h.backend.WithParentFence(ctx, q.Fence, binding, q.AllowStop, func(_ context.Context, p ports.ParentSnapshot) error {
			if p.Task.ID != q.Fence.ParentID || !placedOnNode(p, q.Fence.ChildName, binding.Node) {
				return forbidden
			}
			_, err := wait(parentWire(p))
			return err
		})
	case opPublicationFence:
		q, err := decodeNodeAuthorityObject[proxyPublicationFence](r.Arguments)
		if err != nil {
			return pub, err
		}
		t, err := h.scopedPublicationTask(ctx, binding, q.Lease, q.Run)
		if err != nil {
			return pub, err
		}
		// The task and local task IDs are fixed at admission. The publication
		// fence verifies the current node incarnation and run under its lock.
		authoritative := q.Run
		authoritative.Task = t.Task
		authoritative.Task.Node = &binding
		authoritative.Task.LocalTaskID = &t.Placement.LocalTaskID
		return h.backend.WithInputPublication(ctx, q.Lease, q.Run, func(context.Context) (ports.GitPublication, error) {
			return wait(authoritative)
		})
	default:
		return pub, forbidden
	}
}

func (h *NodeProxyHandler) finishFence(ctx context.Context, node ports.NodeID, q proxyFenceFinish) (any, error) {
	forbidden := contract.Error(ports.ErrForbidden, nil)
	bad := contract.Error(ports.ErrUsage, nil)
	h.mu.Lock()
	s := h.sessions[q.Session]
	if s == nil || s.node != node {
		h.mu.Unlock()
		return nil, forbidden
	}
	if q.Commit == nil || *q.Commit && (q.ErrorCode != "" || (q.Publication != nil) != s.publication) ||
		!*q.Commit && (q.ErrorCode != contract.Error(q.ErrorCode, nil).Code || q.Publication != nil) {
		h.mu.Unlock()
		return nil, bad
	}
	if s.finishing {
		h.mu.Unlock()
		return nil, contract.Error(ports.ErrBusy, nil)
	}
	s.finishing = true
	s.finish <- q
	h.mu.Unlock()
	select {
	case <-s.done:
		if s.publication {
			return s.result, s.err
		}
		return nil, s.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Shutdown cancels all outstanding fence transactions and waits for rollback.
func (h *NodeProxyHandler) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	if h.ctx.Err() == nil {
		h.cancel()
		go func() {
			h.workers.Wait()
			close(h.stopped)
		}()
	}
	h.mu.Unlock()
	select {
	case <-h.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *NodeProxyHandler) Close() error { return h.Shutdown(context.Background()) }
