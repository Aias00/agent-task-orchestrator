package cluster

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type schedulerTestAuthority struct {
	ports.ClusterAuthorityTx
	lease      ports.TaskLease
	task       ports.ClusterTask
	command    ports.CommandRecord
	settlement *ports.ClusterSettlement
	settleErr  error
	releaseErr error
	released   bool
	protocol   *ports.APIError
}

func (a *schedulerTestAuthority) ClaimTask(context.Context, ports.OwnerID, time.Duration) (*ports.TaskLease, error) {
	return &a.lease, nil
}
func (a *schedulerTestAuthority) FenceTask(context.Context, ports.TaskLease, *ports.NodeBinding) (ports.ClusterTask, error) {
	return a.task, nil
}
func (a *schedulerTestAuthority) CheckNodeProtocol(context.Context, ports.NodeBinding) error {
	if a.protocol != nil {
		return a.protocol
	}
	return nil
}
func (a *schedulerTestAuthority) PendingCommand(context.Context, ports.TaskID) (*ports.CommandRecord, error) {
	return &a.command, nil
}
func (a *schedulerTestAuthority) SettleCommand(_ context.Context, s ports.ClusterSettlement) error {
	a.settlement = &s
	return a.settleErr
}
func (a *schedulerTestAuthority) ReleaseLease(context.Context, ports.TaskLease) error {
	a.released = true
	return a.releaseErr
}

type nodeTestRPC struct {
	ports.NodeRPC
	reconciles     int
	applies        int
	inputSyncs     int
	reconcileError ports.ErrorCode
	applyReply     ports.CommandRecord
}

func (n *nodeTestRPC) Apply(context.Context, ports.NodeBinding, ports.LeaseCommand) (ports.CommandRecord, error) {
	n.applies++
	return n.applyReply, nil
}
func (n *nodeTestRPC) Reconcile(context.Context, ports.NodeBinding, ports.TaskLease) (ports.StatusView, error) {
	n.reconciles++
	code := n.reconcileError
	if code == "" {
		code = ports.ErrNodeUnavailable
	}
	return ports.StatusView{}, &ports.APIError{Code: code}
}
func (n *nodeTestRPC) SyncChildInput(context.Context, ports.NodeBinding, ports.ParentFence) error {
	n.inputSyncs++
	return nil
}

type remoteInputAuthority struct {
	ports.ParentAuthority
	snapshot ports.ParentSnapshot
	node     ports.NodeObservation
}

func (a remoteInputAuthority) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return a.snapshot, nil
}

func (a remoteInputAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return []ports.NodeObservation{a.node}, nil
}

func TestRemotePrelaunchInputSyncLeavesPrefixToFencedLaunch(t *testing.T) {
	nodeID := ports.NodeID("node")
	p := ports.ParentSnapshot{
		Task: ports.TaskBinding{ID: "parent"},
		Definition: ports.ParentDefinition{Children: []ports.ChildDefinition{
			{Name: "build", Execution: &nodeID},
		}},
	}
	ch := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "child", ChildName: "build"}, State: "preparing"}
	p.Children = []ports.ChildSnapshot{ch}
	a := remoteInputAuthority{snapshot: p, node: ports.NodeObservation{
		Binding: ports.NodeBinding{Cluster: "cluster", Node: nodeID, Instance: "node-instance"},
	}}
	n := &nodeTestRPC{}
	r := RemoteBackend{Authority: a, Inventory: a, Nodes: n, Timeout: time.Second}
	ex := ports.ChildExecution{Parent: p.Task.ID, Child: ch}
	if err := r.SyncChildInputs(t.Context(), ex); err != nil || n.inputSyncs != 0 {
		t.Fatalf("prelaunch synchronization used the live RPC: err=%v calls=%d", err, n.inputSyncs)
	}
	version := ports.ErrUnsupportedVersion
	a.node.Error = &version
	r.Inventory = a
	if err := r.SyncChildInputs(t.Context(), ex); errorCode(err) != version || n.inputSyncs != 0 {
		t.Fatalf("incompatible node bypassed prelaunch validation: err=%v calls=%d", err, n.inputSyncs)
	}
	run := ports.RunID("run")
	ch.RunID, ch.State = &run, "running"
	a.node.Error, a.snapshot.Children = nil, []ports.ChildSnapshot{ch}
	r.Authority, r.Inventory, ex.Child = a, a, ch
	if err := r.SyncChildInputs(t.Context(), ex); err != nil || n.inputSyncs != 1 {
		t.Fatalf("live synchronization lost its RPC: err=%v calls=%d", err, n.inputSyncs)
	}
}

func TestTickDoesNotRepeatAppliedStopOnReleaseFailure(t *testing.T) {
	release := errors.New("release failed")
	cmd := ports.CommandRecord{TaskID: "task-stop", Kind: ports.CommandStop, State: ports.CommandPending}
	a := &schedulerTestAuthority{lease: ports.TaskLease{TaskID: cmd.TaskID}, command: cmd, releaseErr: release}
	n := &nodeTestRPC{applyReply: cmd}
	n.applyReply.State = ports.CommandAcknowledged
	s := Scheduler{Authority: a, Nodes: n, Owner: "owner", LeaseDuration: time.Minute, RPCTimeout: time.Second}
	worked, err := s.Tick(t.Context())
	if !worked || !errors.Is(err, release) || n.applies != 1 || n.reconciles != 0 ||
		a.settlement == nil || a.settlement.Command == nil || a.settlement.Command.State != ports.CommandUnknown {
		t.Fatalf("worked=%v err=%v node=%+v settlement=%+v", worked, err, n, a.settlement)
	}
}

func TestTickReportsReleaseFailure(t *testing.T) {
	release := errors.New("release failed")
	for _, operation := range []error{nil, errors.New("settle failed")} {
		a := &schedulerTestAuthority{
			lease:      ports.TaskLease{TaskID: "task-release"},
			command:    ports.CommandRecord{State: ports.CommandUnknown},
			settleErr:  operation,
			releaseErr: release,
		}
		n := &nodeTestRPC{}
		s := Scheduler{Authority: a, Nodes: n, Owner: "owner", LeaseDuration: time.Minute, RPCTimeout: time.Second}
		worked, err := s.Tick(t.Context())
		if !worked || !errors.Is(err, release) || !strings.Contains(err.Error(), string(a.lease.TaskID)) ||
			(operation != nil && !errors.Is(err, operation)) || n.applies != 0 || n.reconciles != 1 {
			t.Fatalf("worked=%v err=%v node=%+v", worked, err, n)
		}
	}
}

func TestOfflineUnknownOnlyReconciles(t *testing.T) {
	id := ports.TaskID("task-" + strings.Repeat("a", 32))
	a := &schedulerTestAuthority{lease: ports.TaskLease{TaskID: id, Owner: "owner-a", Epoch: 3},
		task:    ports.ClusterTask{Task: ports.TaskBinding{ID: id}, Placement: ports.Placement{Reserved: true}},
		command: ports.CommandRecord{TaskID: id, Kind: ports.CommandSubmit, State: ports.CommandUnknown}}
	n := &nodeTestRPC{}
	s := Scheduler{Authority: a, Nodes: n, Owner: "owner-a", LeaseDuration: time.Minute, RPCTimeout: time.Second}
	did, err := s.Tick(context.Background())
	if err != nil || !did || n.applies != 0 || n.reconciles != 1 || !a.released || a.settlement == nil ||
		a.settlement.Command != nil || a.settlement.Snapshot != nil || a.settlement.Fault == nil || *a.settlement.Fault != ports.ErrNodeUnavailable {
		t.Fatalf("offline unknown dispatch changed effects: did=%v err=%v calls=%+v settlement=%+v", did, err, n, a.settlement)
	}
}

func TestReconcileBusyDoesNotIssuePendingLaunch(t *testing.T) {
	id := ports.TaskID("task-" + strings.Repeat("a", 32))
	fence := ports.TaskLease{TaskID: id, Owner: "owner-a", Epoch: 3}
	a := &schedulerTestAuthority{
		lease:   fence,
		task:    ports.ClusterTask{Task: ports.TaskBinding{ID: id}, Placement: ports.Placement{Reserved: true}},
		command: ports.CommandRecord{TaskID: id, Kind: ports.CommandSubmit, State: ports.CommandPending},
	}
	n := &nodeTestRPC{reconcileError: ports.ErrBusy}
	s := Scheduler{Authority: a, Nodes: n, Owner: fence.Owner, LeaseDuration: time.Minute, RPCTimeout: time.Second}
	did, err := s.Tick(t.Context())
	if err != nil || !did || n.reconciles != 1 || n.applies != 0 || !a.released {
		t.Fatalf("pending launch crossed a failed reconciliation: did=%t err=%v RPC=%+v", did, err, n)
	}
	report := a.settlement
	if report == nil || report.Lease.TaskID != fence.TaskID || report.Lease.Owner != fence.Owner || report.Lease.Epoch != fence.Epoch ||
		report.Command != nil || report.Snapshot != nil || report.Fault == nil || *report.Fault != ports.ErrBusy {
		t.Fatalf("expected only a fenced BUSY report: %+v", report)
	}
}

func TestSchedulerRejectsIncompatibleNodeBeforeRPC(t *testing.T) {
	id := ports.TaskID("task-" + strings.Repeat("a", 32))
	a := &schedulerTestAuthority{
		lease:    ports.TaskLease{TaskID: id, Owner: "owner-a", Epoch: 3},
		task:     ports.ClusterTask{Task: ports.TaskBinding{ID: id}, Placement: ports.Placement{Reserved: true}},
		command:  ports.CommandRecord{TaskID: id, Kind: ports.CommandSubmit, State: ports.CommandPending},
		protocol: &ports.APIError{Code: ports.ErrUnsupportedVersion},
	}
	n := &nodeTestRPC{}
	s := Scheduler{Authority: a, Nodes: n, Owner: "owner-a", LeaseDuration: time.Minute, RPCTimeout: time.Second}
	did, err := s.Tick(t.Context())
	if err != nil || !did || n.applies != 0 || n.reconciles != 0 || !a.released || a.settlement == nil ||
		a.settlement.Command != nil || a.settlement.Fault == nil || *a.settlement.Fault != ports.ErrUnsupportedVersion {
		t.Fatalf("incompatible node reached dispatch: did=%v err=%v calls=%+v settlement=%+v", did, err, n, a.settlement)
	}
}

func TestNodeWireRejectsVersionRoleAndIncarnation(t *testing.T) {
	n := &Node{Binding: ports.NodeBinding{Cluster: "c", Node: "n", Instance: "i"}}
	cases := []struct {
		name, token, origin, instance string
		version                       int
		want                          ports.ErrorCode
	}{
		{"old version", "token", "", "i", 1, ports.ErrUnsupportedVersion},
		{"public principal", "public", "", "i", RPCVersion, ports.ErrNodeAuthRequired},
		{"cross origin", "token", "https://elsewhere.invalid", "i", RPCVersion, ports.ErrForbidden},
		{"old incarnation", "token", "", "retired", RPCVersion, ports.ErrNodeIdentityMismatch},
	}
	h := RPCHandler{Node: n, ControllerToken: "token", AllowedHosts: map[string]bool{"node.invalid": true}}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			doc, err := json.Marshal(rpcRequest{Version: test.version, Cluster: "c", Node: "n", Instance: ports.InstanceID(test.instance),
				Operation: "apply", Arguments: json.RawMessage("{}")})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "https://node.invalid"+NodeRPCPath, bytes.NewReader(doc))
			req.Header.Set("Authorization", "Bearer "+test.token)
			req.Header.Set("Content-Type", "application/json")
			if test.origin != "" {
				req.Header.Set("Origin", test.origin)
			}
			out := httptest.NewRecorder()
			h.ServeHTTP(out, req)
			var reply rpcResponse
			if err = json.Unmarshal(out.Body.Bytes(), &reply); err != nil || reply.Error == nil || reply.Error.Code != test.want {
				t.Fatalf("wrong rejection: %s (%v)", out.Body, err)
			}
		})
	}
}

func packedFixture(t *testing.T, objectType byte, body []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	out.WriteString("PACK")
	out.Write([]byte{0, 0, 0, 2, 0, 0, 0, 1})
	if len(body) > 15 {
		t.Fatal("test object header must fit one byte")
	}
	out.WriteByte(objectType<<4 | byte(len(body)))
	if objectType == 6 {
		out.WriteByte(1)
	}
	z := zlib.NewWriter(&out)
	if _, err := z.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	out.Write(make([]byte, 20))
	return out.Bytes()
}

func TestBundleRejectsDeltaExpansionBeforeGit(t *testing.T) {
	body := binary.AppendUvarint(nil, 1)
	body = binary.AppendUvarint(body, maxObjectBytes+1)
	if err := boundPack(packedFixture(t, 6, body), 20); errorCode(err) != ports.ErrArtifactTooLarge {
		t.Fatalf("delta bound: %v", err)
	}
	if err := boundPack(packedFixture(t, 3, []byte("fixture")), 20); err != nil {
		t.Fatal(err)
	}
}
