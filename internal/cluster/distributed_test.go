package cluster

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type schedulerTestAuthority struct {
	ports.ClusterAuthorityTx
	lease      ports.TaskLease
	task       ports.ClusterTask
	command    ports.CommandRecord
	settlement *ports.ClusterSettlement
	released   bool
}

func (a *schedulerTestAuthority) ClaimTask(context.Context, ports.OwnerID, time.Duration) (*ports.TaskLease, error) {
	return &a.lease, nil
}
func (a *schedulerTestAuthority) FenceTask(context.Context, ports.TaskLease, *ports.NodeBinding) (ports.ClusterTask, error) {
	return a.task, nil
}
func (a *schedulerTestAuthority) PendingCommand(context.Context, ports.TaskID) (*ports.CommandRecord, error) {
	return &a.command, nil
}
func (a *schedulerTestAuthority) SettleCommand(_ context.Context, s ports.ClusterSettlement) error {
	a.settlement = &s
	return nil
}
func (a *schedulerTestAuthority) ReleaseLease(context.Context, ports.TaskLease) error {
	a.released = true
	return nil
}

type nodeTestRPC struct {
	ports.NodeRPC
	reconciles int
	applies    int
}

func (n *nodeTestRPC) Apply(context.Context, ports.NodeBinding, ports.LeaseCommand) (ports.CommandRecord, error) {
	n.applies++
	return ports.CommandRecord{}, nil
}
func (n *nodeTestRPC) Reconcile(context.Context, ports.NodeBinding, ports.TaskLease) (ports.StatusView, error) {
	n.reconciles++
	return ports.StatusView{}, &ports.APIError{Code: ports.ErrNodeUnavailable}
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
