package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
)

type observerStatusAuthority struct {
	ServiceAuthority
	task ports.ClusterTask
}

func (a observerStatusAuthority) ClusterTask(context.Context, ports.TaskID) (ports.ClusterTask, error) {
	return a.task, nil
}

func (observerStatusAuthority) CommandHistory(context.Context, ports.TaskID, ports.InputPage) (ports.Page[ports.CommandRecord], error) {
	return ports.Page[ports.CommandRecord]{}, nil
}

type observerStatusScope struct{ task ports.TaskBinding }

func (a observerStatusScope) Authorize(context.Context, ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	return ports.AuthorizedScope{Task: &a.task}, nil
}

type observerTimeoutRPC struct {
	nodeTestRPC
	evidenceCalls int
}

func (r *observerTimeoutRPC) Evidence(context.Context, ports.NodeBinding, ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	r.evidenceCalls++
	return ports.NodeEvidence{}, &ports.APIError{Code: ports.ErrNodeTimeout}
}

func TestObserverNodeTimeoutPreservesReservationAndCheckpoint(t *testing.T) {
	const id ports.TaskID = "task-00000000000000000000000000000001"
	checkpoint := []byte(`{"status":"running","execution":{"run_id":"run-00000000000000000000000000000001","state":"running","verified":true},"watchdog":{"observation":{"state":"active","current":true,"sampled_at":100,"last_sample":{"state":"active"}}}}`)
	task := ports.TaskBinding{ID: id, Kind: ports.StandaloneTask}
	placed := ports.Placement{LocalTaskID: id, Reserved: true, Node: ports.NodeBinding{Cluster: "fixture", Node: "node-a", Instance: "node-instance"}}
	at := time.Unix(101, 0)
	lease := ports.TaskLease{TaskID: id, Owner: "fixture", Epoch: 7}
	a := &schedulerTestAuthority{lease: lease, task: ports.ClusterTask{Task: task, Placement: placed, Status: "running", ObservedAt: &at,
		Snapshot: &ports.StatusView{Document: checkpoint}},
		command: ports.CommandRecord{TaskID: id, State: ports.CommandUnknown, Kind: ports.CommandSubmit}}
	n := &observerTimeoutRPC{nodeTestRPC: nodeTestRPC{reconcileError: ports.ErrNodeTimeout}}
	s := Scheduler{Authority: a, Nodes: n, Owner: lease.Owner, LeaseDuration: time.Minute, RPCTimeout: time.Second}
	did, err := s.Tick(t.Context())
	report := a.settlement
	if err != nil || !did || !a.released || n.reconciles != 1 || n.applies != 0 || report == nil ||
		report.Lease.TaskID != lease.TaskID || report.Lease.Epoch != lease.Epoch || report.Lease.Owner != lease.Owner ||
		report.Snapshot != nil || report.Command != nil || report.Fault == nil || *report.Fault != ports.ErrNodeTimeout ||
		!a.task.Placement.Reserved || !bytes.Equal(a.task.Snapshot.Document, checkpoint) {
		t.Fatalf("timeout crossed authority boundary: did %t error %v report %+v node %+v", did, err, report, n)
	}

	// PostgreSQL's fault-only UPDATE preserves placement and snapshot. Feed
	// that row shape to the public planner and fail only the status RPC.
	observed := a.task
	observed.Status, observed.Fault = "reconciling", report.Fault
	service := Service{Authority: observerStatusAuthority{task: observed}, Auth: observerStatusScope{task},
		NodesRPC: n, RPCTimeout: time.Second}
	view, err := service.Status(t.Context(), ports.Caller{Authority: ports.ClusterAuthority, Principal: "fixture"},
		ports.StatusRequest{Target: ports.TaskTarget{TaskID: id}})
	if err != nil || n.evidenceCalls != 1 || view.Task.Blocker == nil || *view.Task.Blocker != ports.ErrNodeTimeout ||
		view.Execution.Current || view.Execution.Source != "cluster_snapshot" {
		t.Fatalf("timeout status lost the controller evidence: %+v %v", view, err)
	}
	doc := presentation.New().Status(view)
	raw, ok := doc["watchdog"].(json.RawMessage)
	if !ok {
		t.Fatalf("public status lost watchdog checkpoint: %+v", doc)
	}
	var watchdog struct {
		Observation struct {
			State   string
			Current bool
			Last    struct{ State string } `json:"last_sample"`
		} `json:"observation"`
	}
	if err := json.Unmarshal(raw, &watchdog); err != nil || watchdog.Observation.State != "active" ||
		!watchdog.Observation.Current || watchdog.Observation.Last.State != "active" {
		t.Fatalf("unexpected node-authored watchdog snapshot after timeout: %s (%v)", raw, err)
	}
}
