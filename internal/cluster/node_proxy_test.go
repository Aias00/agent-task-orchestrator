package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

const (
	proxyTokenA = "synthetic-proxy-token-a"
	proxyTokenB = "synthetic-proxy-token-b"
	proxyTaskA  = "task-0123456789abcdef0123456789abcdef"
)

var (
	proxyNodeA = ports.NodeBinding{Cluster: "fixture", Node: "node-a", Instance: "instance-a"}
	proxyNodeB = ports.NodeBinding{Cluster: "fixture", Node: "node-b", Instance: "instance-b"}
)

type proxyTestAuthority struct {
	NodeAuthorityBackend
	task             ports.ClusterTask
	command          ports.CommandRecord
	parent           ports.ParentSnapshot
	inputs           []ports.InputRecord
	foreignFenceTask bool
	bound            atomic.Int32
	heartbeats       atomic.Int32
	settled          atomic.Int32
	published        atomic.Int32
	inFence          atomic.Int32
	commitErr        atomic.Bool
	outcomes         chan error
}

func newProxyTestAuthority() *proxyTestAuthority {
	return &proxyTestAuthority{
		task: ports.ClusterTask{Task: ports.TaskBinding{ID: proxyTaskA, Node: &proxyNodeA},
			Placement: ports.Placement{Node: proxyNodeA, LocalTaskID: "local-a", Reserved: true},
			RawSpec:   json.RawMessage(`{"purpose":"<fixture>","revision":9007199254740993}`), Desired: "run", Version: 2},
		command: ports.CommandRecord{ID: "command-a", TaskID: proxyTaskA, State: ports.CommandPending,
			Payload: json.RawMessage(`{"message":"<fixture>"}`)},
		parent: ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent-a"},
			Definition: ports.ParentDefinition{Integration: &proxyNodeA.Node, FinalExecution: &proxyNodeB.Node,
				Children: []ports.ChildDefinition{{Name: "alpha", Execution: &proxyNodeA.Node}}},
			Graph: []ports.GraphRevision{{Actor: "fixture"}}},
		inputs:   []ports.InputRecord{{TaskID: proxyTaskA, Text: "committed input", Revision: 1}},
		outcomes: make(chan error, 128),
	}
}

func (*proxyTestAuthority) ClusterID() ports.ClusterID { return proxyNodeA.Cluster }
func (*proxyTestAuthority) Close() error               { return nil }
func (a *proxyTestAuthority) BindNodeHeartbeat(_ context.Context, o ports.NodeObservation, rs []ports.Repository, sha ports.SHA256) error {
	if o.Binding != proxyNodeA || len(rs) != 1 || sha != contract.SHA256([]byte(proxyTokenA)) {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	a.bound.Add(1)
	return nil
}
func (a *proxyTestAuthority) RecordNodeHeartbeat(context.Context, ports.NodeObservation) error {
	a.heartbeats.Add(1)
	return nil
}
func (a *proxyTestAuthority) ClusterTask(_ context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	if id == "task-empty" {
		t := a.task
		t.Task.ID = id
		return t, nil
	}
	if id != a.task.Task.ID {
		return ports.ClusterTask{}, contract.Error(ports.ErrNotFound, nil)
	}
	return a.task, nil
}
func (a *proxyTestAuthority) ClusterInputs(context.Context, ports.TaskID) ([]ports.InputRecord, error) {
	return a.inputs, nil
}
func (a *proxyTestAuthority) PendingCommand(_ context.Context, id ports.TaskID) (*ports.CommandRecord, error) {
	if id == "task-empty" {
		return nil, nil
	}
	return &a.command, nil
}
func (a *proxyTestAuthority) CommandHistory(context.Context, ports.TaskID, ports.InputPage) (ports.Page[ports.CommandRecord], error) {
	return ports.Page[ports.CommandRecord]{Items: []ports.CommandRecord{a.command}}, nil
}
func (a *proxyTestAuthority) FenceTask(context.Context, ports.TaskLease, *ports.NodeBinding) (ports.ClusterTask, error) {
	task := a.task
	if a.foreignFenceTask {
		task.Placement.Node = proxyNodeB
	}
	return task, nil
}
func (a *proxyTestAuthority) SettleCommand(_ context.Context, s ports.ClusterSettlement) error {
	if s.Command == nil || s.Command.ID != a.command.ID {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	a.settled.Add(1)
	return nil
}
func (a *proxyTestAuthority) BeginInputPublication(context.Context, ports.TaskLease, ports.RunBinding, ports.InputSnapshot) error {
	a.published.Add(1)
	return nil
}
func (a *proxyTestAuthority) Parent(_ context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	if id == "parent-private" {
		p := a.parent
		p.Task.ID = id
		p.Definition.FinalExecution = nil
		return p, nil
	}
	if id != a.parent.Task.ID {
		return ports.ParentSnapshot{}, contract.Error(ports.ErrNotFound, nil)
	}
	return a.parent, nil
}
func (a *proxyTestAuthority) FenceParent(context.Context, ports.ParentFence, ports.NodeBinding) (ports.ParentSnapshot, error) {
	return a.parent, nil
}
func (a *proxyTestAuthority) ParentCommandHistory(context.Context, ports.TaskID, ports.InputPage) (ports.Page[ports.ParentCommand], error) {
	cursor := int64(2)
	return ports.Page[ports.ParentCommand]{Items: []ports.ParentCommand{
		{ID: "child-command", Target: ports.ParentFence{ChildName: "alpha"}},
		{ID: "shared-command"},
	}, HasMore: true, NextCursor: &cursor}, nil
}

func (a *proxyTestAuthority) transact(ctx context.Context, callback func(context.Context) error) (err error) {
	a.inFence.Add(1)
	defer func() {
		a.inFence.Add(-1)
		a.outcomes <- err
	}()
	err = callback(ctx)
	if err == nil && a.commitErr.Load() {
		err = contract.ErrorDetail(ports.ErrLeaseLost, &a.task.Task.ID, "private fixture connection string")
	}
	return err
}
func (a *proxyTestAuthority) WithTaskCommandFence(ctx context.Context, _ ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord) error) error {
	task := a.task
	if a.foreignFenceTask {
		task.Placement.Node = proxyNodeB
	}
	return a.transact(ctx, func(c context.Context) error { return fn(c, task, a.command) })
}
func (a *proxyTestAuthority) WithTaskCommandInputs(ctx context.Context, _ ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error) error {
	return a.transact(ctx, func(c context.Context) error { return fn(c, a.task, a.command, a.inputs) })
}
func (a *proxyTestAuthority) WithStandaloneInputs(ctx context.Context, _ ports.TaskLease, _ ports.NodeBinding, fn func(context.Context, ports.ClusterTask, []ports.InputRecord) error) error {
	return a.transact(ctx, func(c context.Context) error { return fn(c, a.task, a.inputs) })
}
func (a *proxyTestAuthority) WithParentFence(ctx context.Context, _ ports.ParentFence, _ ports.NodeBinding, _ bool, fn func(context.Context, ports.ParentSnapshot) error) error {
	return a.transact(ctx, func(c context.Context) error { return fn(c, a.parent) })
}
func (a *proxyTestAuthority) WithInputPublication(ctx context.Context, _ ports.TaskLease, _ ports.RunBinding, fn func(context.Context) (ports.GitPublication, error)) (out ports.GitPublication, err error) {
	err = a.transact(ctx, func(c context.Context) error {
		var err error
		out, err = fn(c)
		return err
	})
	return out, err
}

// The worker sandbox may disallow binding TCP sockets. A pipe still exercises
// the real client's HTTP transport and TLS handshake against httptest.Server.
type proxyTestListener struct {
	connections chan net.Conn
	done        chan struct{}
	closeOnce   sync.Once
}

func (l *proxyTestListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.connections:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *proxyTestListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }

func (l *proxyTestListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return nil
}

func (l *proxyTestListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.connections <- server:
		return client, nil
	case <-l.done:
		return nil, errors.Join(net.ErrClosed, client.Close(), server.Close())
	case <-ctx.Done():
		return nil, errors.Join(ctx.Err(), client.Close(), server.Close())
	}
}

func proxyServer(t *testing.T, a *proxyTestAuthority, config NodeProxyHandlerConfig, tls bool) (*NodeProxyHandler, *httptest.Server) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	var pipe *proxyTestListener
	if errors.Is(err, os.ErrPermission) {
		pipe = &proxyTestListener{connections: make(chan net.Conn), done: make(chan struct{})}
		listener = pipe
	} else if err != nil {
		t.Fatal(err)
	}
	s := &httptest.Server{Listener: listener, Config: &http.Server{}}
	config.Backend = a
	config.NodeTokens = map[ports.NodeID]string{proxyNodeA.Node: proxyTokenA, proxyNodeB.Node: proxyTokenB}
	config.AllowedHosts = map[string]bool{s.Listener.Addr().String(): true}
	h, err := NewNodeProxyHandler(config)
	if err != nil {
		s.Listener.Close()
		t.Fatal(err)
	}
	s.Config.Handler = h
	if tls {
		s.StartTLS()
	} else {
		s.Start()
	}
	if pipe != nil {
		s.Client().Transport.(*http.Transport).DialContext = pipe.dial
	}
	t.Cleanup(s.Close)
	t.Cleanup(func() { _ = h.Close() })
	return h, s
}

func testProxyClient(t *testing.T, s *httptest.Server, node ports.NodeBinding, token string) *NodeProxyClient {
	t.Helper()
	config := NodeProxyClientConfig{Cluster: node.Cluster, Node: node.Node, ControllerURL: s.URL, Token: token, AllowHTTP: s.TLS == nil}
	if s.TLS != nil {
		config.CAFile = filepath.Join(t.TempDir(), "ca.pem")
		cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
		if err := os.WriteFile(config.CAFile, cert, 0600); err != nil {
			t.Fatal(err)
		}
	}
	c, err := NewNodeProxyClient(config)
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport.(*http.Transport).DialContext = s.Client().Transport.(*http.Transport).DialContext
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func proxyOutcome(t *testing.T, a *proxyTestAuthority) error {
	t.Helper()
	select {
	case err := <-a.outcomes:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("backend did not leave its transaction")
		return nil
	}
}

func TestNodeProxyAuthorityRoundTrip(t *testing.T) {
	a := newProxyTestAuthority()
	_, s := proxyServer(t, a, NodeProxyHandlerConfig{}, true)
	c := testProxyClient(t, s, proxyNodeA, proxyTokenA)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	o := ports.NodeObservation{Binding: proxyNodeA, ObservedAt: &now, Runtime: &ports.RuntimeInstance{Binding: &proxyNodeA}}
	if err := c.BindNodeHeartbeat(ctx, o, []ports.Repository{{Alias: "repo"}}, contract.SHA256([]byte(proxyTokenA))); err != nil || a.bound.Load() != 1 {
		t.Fatalf("bind: %v", err)
	}
	o.Board = []ports.BoardObservation{{WorkerStarts: new(2)}}
	if err := c.RecordNodeHeartbeat(ctx, o); err != nil || a.heartbeats.Load() != 1 {
		t.Fatalf("heartbeat: %v", err)
	}
	if got, err := c.ClusterTask(ctx, a.task.Task.ID); err != nil || got.Placement != a.task.Placement ||
		!bytes.Contains(got.RawSpec, []byte("9007199254740993")) {
		t.Fatalf("task: %#v, %v", got, err)
	}
	if inputs, err := c.ClusterInputs(ctx, a.task.Task.ID); err != nil || len(inputs) != 1 || inputs[0].Text != a.inputs[0].Text {
		t.Fatalf("inputs: %v, %v", inputs, err)
	}
	if cmd, err := c.PendingCommand(ctx, a.task.Task.ID); err != nil || cmd == nil || cmd.ID != a.command.ID {
		t.Fatalf("pending: %v, %v", cmd, err)
	}
	if cmd, err := c.PendingCommand(ctx, "task-empty"); err != nil || cmd != nil {
		t.Fatalf("empty pending: %v, %v", cmd, err)
	}
	if page, err := c.CommandHistory(ctx, a.task.Task.ID, ports.InputPage{}); err != nil || len(page.Items) != 1 || page.Items[0].ID != a.command.ID {
		t.Fatalf("command history: %v, %v", page, err)
	}
	lease := ports.TaskLease{TaskID: a.task.Task.ID, Owner: "controller", Epoch: 3, Until: now.Add(time.Minute)}
	if got, err := c.FenceTask(ctx, lease, &proxyNodeA); err != nil || got.Task.ID != a.task.Task.ID {
		t.Fatalf("fence task: %v, %v", got.Task.ID, err)
	}
	snapshot := ports.StatusView{
		Task:     ports.TaskSummary{Task: ports.TaskBinding{ID: a.task.Placement.LocalTaskID, Node: &proxyNodeA}},
		Document: json.RawMessage(`{"status":"running"}`),
	}
	if err := c.SettleCommand(ctx, ports.ClusterSettlement{Lease: lease, Command: &a.command, Snapshot: &snapshot}); err != nil || a.settled.Load() != 1 {
		t.Fatalf("settle: %v", err)
	}
	pf := ports.ParentFence{ParentID: a.parent.Task.ID, ChildName: "alpha"}
	if got, err := c.Parent(ctx, pf.ParentID); err != nil || got.Task.ID != pf.ParentID || len(got.Graph) != 1 {
		t.Fatalf("parent graph: %v, %v", got.Graph, err)
	}
	if got, err := c.FenceParent(ctx, pf, proxyNodeA); err != nil || got.Task.ID != pf.ParentID {
		t.Fatalf("fence parent: %v, %v", got.Task.ID, err)
	}
	other := testProxyClient(t, s, proxyNodeB, proxyTokenB)
	if page, err := other.ParentCommandHistory(ctx, pf.ParentID, ports.InputPage{}); err != nil ||
		len(page.Items) != 1 || page.Items[0].ID != "shared-command" || !page.HasMore || page.NextCursor == nil {
		t.Fatalf("scoped parent command history: %v, %v", page, err)
	}

	q := ports.LeaseCommand{Node: proxyNodeA, Lease: lease, Command: a.command.ID, Version: a.task.Version}
	assertFence := func(ctx context.Context) {
		t.Helper()
		deadline, ok := ctx.Deadline()
		if a.inFence.Load() != 1 || !ok || time.Until(deadline) > defaultFenceTimeout {
			t.Errorf("callback did not run with a bounded, active backend fence")
		}
	}
	if err := c.WithTaskCommandFence(ctx, q, func(c context.Context, task ports.ClusterTask, cmd ports.CommandRecord) error {
		assertFence(c)
		if task.Task.ID != a.task.Task.ID || cmd.ID != a.command.ID {
			t.Error("incorrect task command snapshot")
		}
		return nil
	}); err != nil || proxyOutcome(t, a) != nil || a.inFence.Load() != 0 {
		t.Fatalf("task fence: %v", err)
	}
	if err := c.WithTaskCommandInputs(ctx, q, func(c context.Context, task ports.ClusterTask, cmd ports.CommandRecord, inputs []ports.InputRecord) error {
		assertFence(c)
		if task.Task.ID != a.task.Task.ID || cmd.ID != a.command.ID || len(inputs) != 1 || inputs[0].Revision != 1 {
			t.Error("incorrect fenced input prefix")
		}
		return nil
	}); err != nil || proxyOutcome(t, a) != nil {
		t.Fatalf("task command inputs: %v", err)
	}
	if err := c.WithStandaloneInputs(ctx, lease, proxyNodeA, func(c context.Context, task ports.ClusterTask, inputs []ports.InputRecord) error {
		assertFence(c)
		if task.Task.ID != a.task.Task.ID || len(inputs) != 1 || inputs[0].Revision != 1 {
			t.Error("incorrect standalone input prefix")
		}
		return nil
	}); err != nil || proxyOutcome(t, a) != nil {
		t.Fatalf("standalone inputs: %v", err)
	}
	if err := c.WithParentFence(ctx, pf, proxyNodeA, true, func(c context.Context, p ports.ParentSnapshot) error {
		assertFence(c)
		if p.Task.ID != pf.ParentID || len(p.Graph) != 1 {
			t.Error("incorrect parent snapshot")
		}
		return nil
	}); err != nil || proxyOutcome(t, a) != nil {
		t.Fatalf("parent fence: %v", err)
	}

	forged := ports.TaskID("local-other")
	run := ports.RunBinding{Task: a.task.Task, RunID: "run-a"}
	if err := c.BeginInputPublication(ctx, lease, run, ports.InputSnapshot{Revision: 1}); err != nil || a.published.Load() != 1 {
		t.Fatalf("publication intent: %v", err)
	}
	pub, err := c.WithInputPublication(ctx, lease, run, func(c context.Context) (ports.GitPublication, error) {
		assertFence(c)
		local := run
		local.Task.ID = a.task.Placement.LocalTaskID
		if !record.ClusterFenceMatches(c, local) {
			t.Error("callback did not receive the authoritative local publication fence")
		}
		local.Task.ID = forged
		if record.ClusterFenceMatches(c, local) {
			t.Error("callback received a fence for another local task ID")
		}
		return ports.GitPublication{State: ports.EffectApplied}, nil
	})
	if err != nil || pub.State != ports.EffectApplied || proxyOutcome(t, a) != nil {
		t.Fatalf("publication fence: %v, %v", pub.State, err)
	}
}

type proxyTestRoundTripper func(*http.Request) (*http.Response, error)

func (f proxyTestRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNodeProxyHeartbeatPreservesLegacyControllerCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name     string
		attempts int
	}{{"current controller", 1}, {"without Worker diagnostics", 2}, {"without repository states", 3},
		{"without diff gap", 4}, {"without worker starts", 5}} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &NodeProxyClient{
				binding: proxyNodeA, url: "https://fixture.invalid" + NodeAuthorityPath, token: proxyTokenA,
				http: &http.Client{Transport: proxyTestRoundTripper(func(r *http.Request) (*http.Response, error) {
					calls++
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					if bytes.Contains(raw, []byte(`"worker_diagnostics":`)) != (calls == 1) ||
						bytes.Contains(raw, []byte(`"repository_states":`)) != (calls <= 2) ||
						bytes.Contains(raw, []byte(`"diff_unavailable_at":`)) != (calls <= 3) ||
						bytes.Contains(raw, []byte(`"worker_starts":2`)) != (calls <= 4) ||
						!bytes.Contains(raw, []byte(`"activity":"quiet"`)) || !bytes.Contains(raw, []byte(`"execution_count":1`)) {
						t.Fatalf("heartbeat %d has unexpected fields: %s", calls, raw)
					}
					reply := nodeAuthorityResponse{Protocol: nodeAuthorityVersion, OK: new(true), Data: json.RawMessage(`{}`)}
					status := http.StatusOK
					if calls < tc.attempts {
						reply.OK, reply.Data, reply.Error = new(false), json.RawMessage(`null`), contract.Error(ports.ErrInvalidJSON, nil)
						status = contract.HTTPStatus(reply.Error)
					}
					body, err := json.Marshal(reply)
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(bytes.NewReader(body))}, err
				})},
			}
			now := time.Now().UTC()
			observation := ports.NodeObservation{Binding: proxyNodeA, RepositoryStates: []ports.RepositoryState{{Alias: "fixture"}}, Board: []ports.BoardObservation{
				{ExecutionCount: 1, WorkerStarts: new(2), Activity: "quiet", DiffUnavailableAt: &now},
			}}
			observation.Capabilities.WorkerDiagnostics = []ports.WorkerDiagnostic{{Provider: ports.ProviderPi, Protocol: "batch"}}
			if err := client.RecordNodeHeartbeat(t.Context(), observation); err != nil || calls != tc.attempts ||
				observation.Board[0].DiffUnavailableAt != &now || !record.Equal(observation.Board[0].WorkerStarts, new(2)) {
				t.Fatalf("heartbeat retry calls = %d, err = %v", calls, err)
			}
		})
	}
}

func TestNodeProxyAcceptsAdditiveResponseFields(t *testing.T) {
	a := newProxyTestAuthority()
	_, s := proxyServer(t, a, NodeProxyHandlerConfig{}, false)
	c := testProxyClient(t, s, proxyNodeA, proxyTokenA)
	transport := c.http.Transport.(*http.Transport)
	t.Cleanup(transport.CloseIdleConnections)
	c.http.Transport = proxyTestRoundTripper(func(r *http.Request) (*http.Response, error) {
		response, err := transport.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return nil, err
		}
		body = bytes.Replace(body, []byte(`"data":{`), []byte(`"data":{"controller_field":true,`), 1)
		body = bytes.Replace(body, []byte(`"snapshot":{`), []byte(`"snapshot":{"controller_field":true,`), 1)
		response.Body = io.NopCloser(bytes.NewReader(body))
		response.ContentLength = int64(len(body))
		return response, nil
	})
	if task, err := c.ClusterTask(t.Context(), a.task.Task.ID); err != nil || task.Task.ID != a.task.Task.ID {
		t.Fatalf("task with additive response field: %v, %v", task.Task.ID, err)
	}
	q := ports.LeaseCommand{Node: proxyNodeA, Lease: ports.TaskLease{TaskID: a.task.Task.ID}}
	called := false
	err := c.WithTaskCommandFence(t.Context(), q, func(_ context.Context, task ports.ClusterTask, cmd ports.CommandRecord) error {
		called = true
		if task.Task.ID != a.task.Task.ID || cmd.ID != a.command.ID {
			t.Error("incorrect task command snapshot")
		}
		return nil
	})
	if err != nil || !called || proxyOutcome(t, a) != nil {
		t.Fatalf("fence with additive response fields: callback ran=%t, err=%v", called, err)
	}
}

func TestNodeProxyFenceRollbackAndCommitError(t *testing.T) {
	a := newProxyTestAuthority()
	_, s := proxyServer(t, a, NodeProxyHandlerConfig{}, false)
	c := testProxyClient(t, s, proxyNodeA, proxyTokenA)
	q := ports.LeaseCommand{Node: proxyNodeA, Lease: ports.TaskLease{TaskID: a.task.Task.ID}}
	localErr := contract.ErrorDetail(ports.ErrStopped, nil, "private callback detail")
	if err := c.WithTaskCommandFence(t.Context(), q, func(context.Context, ports.ClusterTask, ports.CommandRecord) error {
		return localErr
	}); !errors.Is(err, localErr) {
		t.Fatalf("local callback error: %v", err)
	}
	if err := proxyOutcome(t, a); errorCode(err) != ports.ErrStopped || strings.Contains(err.Error(), "private") {
		t.Fatalf("backend rollback error: %v", err)
	}

	func() {
		defer func() {
			if recover() != "synthetic panic" {
				t.Error("callback panic was lost")
			}
		}()
		_ = c.WithTaskCommandFence(t.Context(), q, func(context.Context, ports.ClusterTask, ports.CommandRecord) error {
			panic("synthetic panic")
		})
	}()
	if err := proxyOutcome(t, a); errorCode(err) != ports.ErrInternal {
		t.Fatalf("panic must roll back: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := c.WithTaskCommandFence(ctx, q, func(context.Context, ports.ClusterTask, ports.CommandRecord) error {
		cancel()
		return nil
	}); !errors.Is(err, context.Canceled) || errorCode(proxyOutcome(t, a)) != ports.ErrNodeTimeout {
		t.Fatalf("canceled request must roll back: %v", err)
	}

	a.commitErr.Store(true)
	err := c.WithTaskCommandFence(t.Context(), q, func(context.Context, ports.ClusterTask, ports.CommandRecord) error { return nil })
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != ports.ErrLeaseLost || api.TaskID == nil || *api.TaskID != a.task.Task.ID ||
		strings.Contains(api.Message, "private") || errorCode(proxyOutcome(t, a)) != ports.ErrLeaseLost {
		t.Fatalf("backend commit failure: %v", err)
	}
}

func TestNodeProxyRejectsForeignFencedSnapshot(t *testing.T) {
	a := newProxyTestAuthority()
	a.foreignFenceTask = true
	_, s := proxyServer(t, a, NodeProxyHandlerConfig{}, false)
	c := testProxyClient(t, s, proxyNodeA, proxyTokenA)
	q := ports.LeaseCommand{Node: proxyNodeA, Lease: ports.TaskLease{TaskID: a.task.Task.ID}}
	if _, err := c.FenceTask(t.Context(), q.Lease, &proxyNodeA); errorCode(err) != ports.ErrForbidden {
		t.Fatalf("unary fence returned a foreign snapshot: %v", err)
	}
	err := c.WithTaskCommandFence(t.Context(), q, func(context.Context, ports.ClusterTask, ports.CommandRecord) error {
		t.Error("received a snapshot placed on a different node")
		return nil
	})
	if errorCode(err) != ports.ErrForbidden || errorCode(proxyOutcome(t, a)) != ports.ErrForbidden {
		t.Fatalf("foreign fenced snapshot must roll back: %v", err)
	}
}

func proxyRequestBody(t *testing.T, b ports.NodeBinding, op string, q any) []byte {
	t.Helper()
	params, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(nodeAuthorityRequest{nodeAuthorityVersion, b, op, params})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestNodeProxySecurityBoundary(t *testing.T) {
	a := newProxyTestAuthority()
	h, s := proxyServer(t, a, NodeProxyHandlerConfig{MaxBodyBytes: 2048}, false)
	c := testProxyClient(t, s, proxyNodeA, proxyTokenA)
	lease := ports.TaskLease{TaskID: a.task.Task.ID}
	q := ports.LeaseCommand{Node: proxyNodeA, Lease: lease}
	start, err := callNodeAuthority[proxyFenceStart](t.Context(), c, proxyNodeA, opTaskCommandFence, q)
	if err != nil {
		t.Fatal(err)
	}
	commit := true
	path := s.URL + NodeAuthorityPath
	valid := proxyRequestBody(t, proxyNodeA, opClusterTask, proxyTaskID{lease.TaskID})
	fromB := func(op string, args any) []byte { return proxyRequestBody(t, proxyNodeB, op, args) }
	foreignCluster := proxyNodeA
	foreignCluster.Cluster = "other"
	run := ports.RunBinding{Task: a.task.Task, RunID: "run-a"}
	foreignLocalRun := run
	foreignLocalID := ports.TaskID("local-other")
	foreignLocalRun.Task.LocalTaskID = &foreignLocalID
	foreignRuntime := proxyHeartbeat{Observation: ports.NodeObservation{Binding: proxyNodeA,
		Runtime: &ports.RuntimeInstance{Binding: &proxyNodeB}}}
	faultCode := ports.ErrNodeProtocolError
	foreignSnapshot := &ports.StatusView{Task: ports.TaskSummary{Task: ports.TaskBinding{ID: lease.TaskID, Node: &proxyNodeB}}}
	for _, tc := range []struct {
		name   string
		token  string
		body   []byte
		status int
		code   ports.ErrorCode
		alter  func(*http.Request)
	}{
		{"missing token", "", valid, 401, ports.ErrAuthRequired, nil},
		{"wrong token", "fixture-invalid-token", valid, 401, ports.ErrAuthRequired, nil},
		{"duplicate authorization", proxyTokenA, valid, 401, ports.ErrAuthRequired, func(r *http.Request) { r.Header.Add("Authorization", "Bearer "+proxyTokenB) }},
		{"other host", proxyTokenA, valid, 403, ports.ErrForbidden, func(r *http.Request) { r.Host = "fixture.invalid" }},
		{"browser origin", proxyTokenA, valid, 403, ports.ErrForbidden, func(r *http.Request) { r.Header.Set("Origin", "https://attacker.example") }},
		{"method", proxyTokenA, valid, 405, ports.ErrMethodNotAllowed, func(r *http.Request) { r.Method = http.MethodGet }},
		{"media", proxyTokenA, valid, 400, ports.ErrUsage, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }},
		{"body limit", proxyTokenA, bytes.Repeat([]byte(" "), 2049), 413, ports.ErrBodyTooLarge, nil},
		{"unknown field", proxyTokenA, append([]byte(`{"unexpected":true,`), valid[1:]...), 400, ports.ErrInvalidJSON, nil},
		{"duplicate key", proxyTokenA, append([]byte(`{"protocol":1,`), valid[1:]...), 400, ports.ErrInvalidJSON, nil},
		{"wrong key case", proxyTokenA, bytes.Replace(valid, []byte(`"node_binding"`), []byte(`"Node_Binding"`), 1), 400, ports.ErrInvalidJSON, nil},
		{"unknown argument", proxyTokenA, bytes.Replace(valid, []byte(`"arguments":{`), []byte(`"arguments":{"unknown":true,`), 1), 400, ports.ErrInvalidJSON, nil},
		{"trailing body", proxyTokenA, append(bytes.Clone(valid), []byte(` {}`)...), 400, ports.ErrInvalidJSON, nil},
		{"wrong cluster", proxyTokenA, proxyRequestBody(t, foreignCluster, opClusterTask, proxyTaskID{lease.TaskID}), 403, ports.ErrForbidden, nil},
		{"foreign envelope node", proxyTokenB, valid, 403, ports.ErrForbidden, nil},
		{"foreign bind", proxyTokenB, fromB(opBindHeartbeat, proxyHeartbeat{Observation: ports.NodeObservation{Binding: proxyNodeA}}), 403, ports.ErrForbidden, nil},
		{"foreign heartbeat", proxyTokenB, fromB(opRecordHeartbeat, proxyHeartbeat{Observation: ports.NodeObservation{Binding: proxyNodeA}}), 403, ports.ErrForbidden, nil},
		{"foreign runtime heartbeat", proxyTokenA, proxyRequestBody(t, proxyNodeA, opRecordHeartbeat, foreignRuntime), 403, ports.ErrForbidden, nil},
		{"foreign task", proxyTokenB, fromB(opClusterTask, proxyTaskID{lease.TaskID}), 403, ports.ErrForbidden, nil},
		{"foreign task inputs", proxyTokenB, fromB(opClusterInputs, proxyTaskID{lease.TaskID}), 403, ports.ErrForbidden, nil},
		{"foreign task pending", proxyTokenB, fromB(opPendingCommand, proxyTaskID{lease.TaskID}), 403, ports.ErrForbidden, nil},
		{"foreign cmd history", proxyTokenB, fromB(opCommandHistory, proxyHistory{TaskID: lease.TaskID}), 403, ports.ErrForbidden, nil},
		{"foreign unary task fence", proxyTokenB, fromB(opFenceTask, lease), 403, ports.ErrForbidden, nil},
		{"foreign task fence", proxyTokenB, fromB(opTaskCommandFence, ports.LeaseCommand{Node: proxyNodeB, Lease: lease}), 403, ports.ErrForbidden, nil},
		{"foreign task inputs fence", proxyTokenB, fromB(opTaskCommandInputs, ports.LeaseCommand{Node: proxyNodeB, Lease: lease}), 403, ports.ErrForbidden, nil},
		{"foreign standalone inputs fence", proxyTokenB, fromB(opStandaloneInputs, lease), 403, ports.ErrForbidden, nil},
		{"foreign settlement", proxyTokenB, fromB(opSettleCommand, ports.ClusterSettlement{Lease: lease, Command: &a.command}), 403, ports.ErrForbidden, nil},
		{"settlement fault rejected", proxyTokenA, proxyRequestBody(t, proxyNodeA, opSettleCommand,
			ports.ClusterSettlement{Lease: lease, Fault: &faultCode}), 403, ports.ErrForbidden, nil},
		{"foreign settlement snapshot", proxyTokenA, proxyRequestBody(t, proxyNodeA, opSettleCommand,
			ports.ClusterSettlement{Lease: lease, Command: &a.command, Snapshot: foreignSnapshot}), 403, ports.ErrForbidden, nil},
		{"foreign publication", proxyTokenB, fromB(opBeginPublication, proxyPublication{Lease: lease, Run: run}), 403, ports.ErrForbidden, nil},
		{"foreign publication fence", proxyTokenB, fromB(opPublicationFence, proxyPublicationFence{lease, run}), 403, ports.ErrForbidden, nil},
		{"foreign local publication", proxyTokenA, proxyRequestBody(t, proxyNodeA, opBeginPublication, proxyPublication{Lease: lease, Run: foreignLocalRun}), 403, ports.ErrForbidden, nil},
		{"foreign local publication fence", proxyTokenA, proxyRequestBody(t, proxyNodeA, opPublicationFence, proxyPublicationFence{lease, foreignLocalRun}), 403, ports.ErrForbidden, nil},
		{"foreign parent", proxyTokenB, fromB(opParentSnapshot, proxyTaskID{"parent-private"}), 403, ports.ErrForbidden, nil},
		{"foreign parent commands", proxyTokenB, fromB(opParentHistory, proxyHistory{TaskID: "parent-private"}), 403, ports.ErrForbidden, nil},
		{"foreign child fence", proxyTokenB, fromB(opFenceParent, ports.ParentFence{ParentID: a.parent.Task.ID, ChildName: "alpha"}), 403, ports.ErrForbidden, nil},
		{"foreign child callback fence", proxyTokenB, fromB(opParentFence, proxyParentFence{Fence: ports.ParentFence{ParentID: a.parent.Task.ID, ChildName: "alpha"}}), 403, ports.ErrForbidden, nil},
		{"foreign finish", proxyTokenB, fromB(opFinishFence, proxyFenceFinish{Session: start.Session, Commit: &commit}), 403, ports.ErrForbidden, nil},
		{"unknown operation", proxyTokenA, proxyRequestBody(t, proxyNodeA, "claim_task", struct{}{}), 403, ports.ErrForbidden, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(tc.body))
			r.Header.Set("Content-Type", "application/json")
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			if tc.alter != nil {
				tc.alter(r)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			var reply nodeAuthorityResponse
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != tc.status || reply.Error == nil || reply.Error.Code != tc.code {
				t.Fatalf("HTTP %d: %s", w.Code, w.Body.Bytes())
			}
			if strings.Contains(w.Body.String(), proxyTokenA) || strings.Contains(w.Body.String(), proxyTokenB) {
				t.Fatal("response exposed a token")
			}
		})
	}
	if a.heartbeats.Load() != 0 || a.bound.Load() != 0 || a.settled.Load() != 0 || a.published.Load() != 0 || a.inFence.Load() != 1 {
		t.Fatal("foreign request reached an authority mutation")
	}
	if _, err := callNodeAuthority[struct{}](t.Context(), c, proxyNodeA, opFinishFence, proxyFenceFinish{Session: start.Session, Commit: &commit}); err != nil || proxyOutcome(t, a) != nil {
		t.Fatalf("owner finish: %v", err)
	}
	if _, err := c.AdmitCommand(t.Context(), ports.ClusterAdmission{}); errorCode(err) != ports.ErrForbidden {
		t.Fatalf("controller-only admission: %v", err)
	}
	if _, err := c.ClaimTask(t.Context(), "owner", time.Second); errorCode(err) != ports.ErrForbidden {
		t.Fatalf("controller-only claim: %v", err)
	}
	if _, err := c.CreateParent(t.Context(), ports.ParentAdmission{}); errorCode(err) != ports.ErrForbidden {
		t.Fatalf("controller-only parent creation: %v", err)
	}
}

func TestNodeProxyFenceTimeoutLimitAndShutdown(t *testing.T) {
	a := newProxyTestAuthority()
	h, s := proxyServer(t, a, NodeProxyHandlerConfig{FenceTimeout: time.Second, MaxActiveFencesPerNode: 1}, false)
	c := testProxyClient(t, s, proxyNodeA, proxyTokenA)
	ctx := t.Context()
	q := ports.LeaseCommand{Node: proxyNodeA, Lease: ports.TaskLease{TaskID: a.task.Task.ID}}
	if _, err := callNodeAuthority[proxyFenceStart](ctx, c, proxyNodeA, opTaskCommandFence, q); err != nil {
		t.Fatal(err)
	}
	// The first transaction holds the single slot until it has rolled back.
	if _, err := callNodeAuthority[proxyFenceStart](ctx, c, proxyNodeA, opTaskCommandFence, q); errorCode(err) != ports.ErrNodeCapacity {
		t.Fatalf("concurrent fence cap: %v", err)
	}
	other := testProxyClient(t, s, proxyNodeB, proxyTokenB)
	parent := proxyParentFence{Fence: ports.ParentFence{ParentID: a.parent.Task.ID, ChildName: contract.FinalChild}}
	start, err := callNodeAuthority[proxyFenceStart](ctx, other, proxyNodeB, opParentFence, parent)
	if err != nil {
		t.Fatalf("other node's slot: %v", err)
	}
	commit := true
	if _, err := callNodeAuthority[struct{}](ctx, other, proxyNodeB, opFinishFence, proxyFenceFinish{Session: start.Session, Commit: &commit}); err != nil {
		t.Fatal(err)
	}
	if err := proxyOutcome(t, a); err != nil {
		t.Fatalf("other node commit: %v", err)
	}
	if err := proxyOutcome(t, a); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("orphan fence must time out and roll back: %v", err)
	}
	// A transaction returns before its worker frees the slot. Wait for that
	// cleanup to finish without depending on a fixed scheduling delay.
	deadline, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for {
		_, err := callNodeAuthority[proxyFenceStart](deadline, c, proxyNodeA, opTaskCommandFence, q)
		if err == nil {
			break
		}
		if errorCode(err) != ports.ErrNodeCapacity {
			t.Fatal(err)
		}
	}
	if err := h.Shutdown(deadline); err != nil {
		t.Fatal(err)
	}
	if err := proxyOutcome(t, a); !errors.Is(err, context.Canceled) || a.inFence.Load() != 0 {
		t.Fatalf("shutdown did not roll back the active transaction: %v", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.sessions) != 0 || h.active[proxyNodeA.Node] != 0 || h.active[proxyNodeB.Node] != 0 {
		t.Fatal("closed handler retained a fence")
	}
}

func TestNodeProxyPolicySourceReloadAndFIFOCAFile(t *testing.T) {
	a := newProxyTestAuthority()
	var mu sync.RWMutex
	hosts := map[string]bool{"alpha.internal:8788": true}
	limit := int64(2048)
	h, err := NewNodeProxyHandler(NodeProxyHandlerConfig{
		Backend:    a,
		NodeTokens: map[ports.NodeID]string{proxyNodeA.Node: proxyTokenA},
		PolicySource: func() (map[string]bool, int64) {
			mu.RLock()
			defer mu.RUnlock()
			out := make(map[string]bool, len(hosts))
			for k, v := range hosts {
				out[k] = v
			}
			return out, limit
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	body := proxyRequestBody(t, proxyNodeA, opClusterTask, proxyTaskID{a.task.Task.ID})
	call := func(host string) int {
		r := httptest.NewRequest(http.MethodPost, "https://"+host+NodeAuthorityPath, bytes.NewReader(body))
		r.Host = host
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+proxyTokenA)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if code := call("alpha.internal:8788"); code != http.StatusOK {
		t.Fatalf("initial allowed host: HTTP %d", code)
	}
	if code := call("beta.internal:8788"); code != http.StatusForbidden {
		t.Fatalf("unlisted host: HTTP %d", code)
	}
	mu.Lock()
	hosts = map[string]bool{"beta.internal:8788": true}
	mu.Unlock()
	if code := call("alpha.internal:8788"); code != http.StatusForbidden {
		t.Fatalf("revoked host: HTTP %d", code)
	}
	if code := call("beta.internal:8788"); code != http.StatusOK {
		t.Fatalf("reloaded allowed host: HTTP %d", code)
	}

	fifo := filepath.Join(t.TempDir(), "ca.fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := NewNodeProxyClient(NodeProxyClientConfig{
			Cluster:       proxyNodeA.Cluster,
			Node:          proxyNodeA.Node,
			ControllerURL: "https://controller.example.invalid:8788",
			Token:         proxyTokenA,
			CAFile:        fifo,
		})
		done <- err
	}()
	select {
	case err := <-done:
		if errorCode(err) != ports.ErrInvalidServerConfig {
			t.Fatalf("FIFO ca_file: got %v, want ErrInvalidServerConfig", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("FIFO ca_file hung NewNodeProxyClient")
	}
}
