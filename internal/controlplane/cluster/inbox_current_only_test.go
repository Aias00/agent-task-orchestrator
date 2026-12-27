package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type inboxTestAuthority struct {
	ServiceAuthority
	row    ports.ClusterTask
	parent ports.ParentSnapshot
	node   ports.NodeObservation
}

func (a *inboxTestAuthority) ResolveMember(context.Context, ports.TaskID) (*ports.TaskBinding, error) {
	return nil, nil
}

func (a *inboxTestAuthority) ClusterTask(_ context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	if id == a.row.Task.ID {
		return a.row, nil
	}
	return ports.ClusterTask{}, contract.Error(ports.ErrNotFound, nil)
}

func (a *inboxTestAuthority) Parent(_ context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	if id == a.parent.Task.ID {
		return a.parent, nil
	}
	return ports.ParentSnapshot{}, contract.Error(ports.ErrNotFound, nil)
}

func (a *inboxTestAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return []ports.NodeObservation{a.node}, nil
}

type inboxTestRPC struct {
	ports.NodeRPC
	calls int
	items []ports.Question
}

func (r *inboxTestRPC) Evidence(_ context.Context, _ ports.NodeBinding, _ ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	r.calls++
	total := int64(len(r.items))
	return ports.NodeEvidence{Inbox: &ports.Page[ports.Question]{Items: append([]ports.Question(nil), r.items...), InboxTotal: &total}}, nil
}

func (r *inboxTestRPC) ChildEvidence(_ context.Context, _ ports.NodeBinding, _ ports.ParentFence, _ ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	r.calls++
	total := int64(len(r.items))
	return ports.NodeEvidence{Inbox: &ports.Page[ports.Question]{Items: append([]ports.Question(nil), r.items...), InboxTotal: &total}}, nil
}

func TestClusterInboxCurrentOnlySuppressesClosedAndMismatchedRuns(t *testing.T) {
	ctx := context.Background()
	node := ports.NodeBinding{Cluster: "fixture", Node: "n1", Instance: "inst-1"}
	repo := ports.Repository{Alias: "demo"}
	rootID := ports.TaskID(boardTestID("task", 1))
	localID := ports.TaskID(boardTestID("task", 2))
	parentID := ports.TaskID(boardTestID("task", 3))
	memberID := ports.TaskID(boardTestID("task", 4))
	finalID := ports.TaskID(boardTestID("task", 5))
	otherID := ports.TaskID(boardTestID("task", 9))
	run1 := ports.RunID(boardTestID("run", 1))
	run2 := ports.RunID(boardTestID("run", 2))
	qID := ports.RequestID(boardTestID("request", 1))

	auth := &inboxTestAuthority{
		node: ports.NodeObservation{Binding: node, Current: true, Ready: true},
		row: ports.ClusterTask{
			Task:      ports.TaskBinding{ID: rootID, Kind: ports.StandaloneTask, LocalTaskID: &localID, Repository: repo},
			Placement: ports.Placement{Node: node, Repo: repo.Alias, LocalTaskID: localID},
			Status:    "waiting_input",
			Snapshot:  &ports.StatusView{Document: fmt.Appendf(nil, `{"status":"waiting_input","execution":{"run_id":%q}}`, run1)},
		},
		parent: ports.ParentSnapshot{
			Task:     ports.TaskBinding{ID: parentID, Kind: ports.ParentTask, Owner: "alice"},
			Status:   "waiting_input",
			Document: json.RawMessage(`{"nodes":{"step":{},"__final__":{}}}`),
			Definition: ports.ParentDefinition{
				NodeRepositories: map[ports.NodeID]ports.Repository{node.Node: repo},
				MaxParallel:      1,
				Children:         []ports.ChildDefinition{{Name: "step", Execution: &node.Node}},
				FinalExecution:   &node.Node,
			},
			Children: []ports.ChildSnapshot{{
				Task:  ports.TaskBinding{ID: memberID, Kind: ports.ChildTask, ChildName: "step", ParentID: &parentID},
				State: "waiting_input",
				RunID: &run1,
			}},
			Final: ports.ChildSnapshot{
				Task:  ports.TaskBinding{ID: finalID, Kind: ports.FinalTask, ChildName: "__final__", ParentID: &parentID},
				State: "queued",
			},
		},
	}
	rpc := &inboxTestRPC{}
	grant := PrincipalGrant{
		Scopes:       map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true},
		Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node.Node: {repo.Alias: true}},
	}
	caller := ports.Caller{Principal: "alice", Origin: ports.OriginREST, Authority: ports.ClusterAuthority}
	svc := Service{
		Authority:  auth,
		Auth:       Grants{Authority: auth, Principals: map[ports.PrincipalID]PrincipalGrant{caller.Principal: grant}},
		NodesRPC:   rpc,
		RPCTimeout: time.Second,
	}

	// Standalone closed states & Desired=="stop" return empty without calling node RPC.
	rpc.items = []ports.Question{{ID: qID, TaskID: localID, RunID: &run1, Text: "secret"}}
	for _, st := range []ports.TaskState{"completed", "stopped", "cancelled", "awaiting_acceptance"} {
		auth.row.Desired = ""
		auth.row.Status = st
		page, err := svc.Inbox(ctx, caller, ports.InboxRequest{Target: &ports.TaskTarget{TaskID: rootID}, CurrentOnly: true})
		if err != nil || len(page.Items) != 0 || rpc.calls != 0 || page.InboxTotal == nil || *page.InboxTotal != 0 {
			t.Fatalf("standalone state %s leaked or called RPC: page=%+v err=%v calls=%d", st, page, err, rpc.calls)
		}
	}
	auth.row.Status = "waiting_input"
	auth.row.Desired = "stop"
	page, err := svc.Inbox(ctx, caller, ports.InboxRequest{Target: &ports.TaskTarget{TaskID: rootID}, CurrentOnly: true})
	if err != nil || len(page.Items) != 0 || rpc.calls != 0 {
		t.Fatalf("standalone desired=stop leaked: page=%+v err=%v calls=%d", page, err, rpc.calls)
	}

	// Standalone raced run on node is filtered out cleanly (not HTTP 502).
	auth.row.Desired = ""
	rpc.items = []ports.Question{{ID: qID, TaskID: localID, RunID: &run2, Text: "newer-run"}}
	page, err = svc.Inbox(ctx, caller, ports.InboxRequest{Target: &ports.TaskTarget{TaskID: rootID}, CurrentOnly: true})
	if err != nil || len(page.Items) != 0 || rpc.calls != 1 {
		t.Fatalf("standalone mismatched run not filtered: page=%+v err=%v calls=%d", page, err, rpc.calls)
	}

	// Standalone wrong TaskID triggers ErrNodeProtocolError.
	rpc.items = []ports.Question{{ID: qID, TaskID: otherID, RunID: &run1, Text: "wrong-task"}}
	if _, err := svc.Inbox(ctx, caller, ports.InboxRequest{Target: &ports.TaskTarget{TaskID: rootID}, CurrentOnly: true}); errorCode(err) != ports.ErrNodeProtocolError {
		t.Fatalf("standalone wrong task got %v, want %s", err, ports.ErrNodeProtocolError)
	}

	// Standalone pre-first-run question (RunID == nil) is preserved when snapshot has no run_id.
	auth.row.Status = "queued"
	auth.row.Snapshot = nil
	rpc.items = []ports.Question{{ID: qID, TaskID: localID, RunID: nil, Text: "pre-run"}}
	page, err = svc.Inbox(ctx, caller, ports.InboxRequest{Target: &ports.TaskTarget{TaskID: rootID}, CurrentOnly: true})
	if err != nil || len(page.Items) != 1 || page.Items[0].TaskID != rootID {
		t.Fatalf("pre-run question dropped: page=%+v err=%v", page, err)
	}

	// Invalid page rejected even on closed task.
	badLimit := 0
	auth.row.Status = "completed"
	if _, err := svc.Inbox(ctx, caller, ports.InboxRequest{
		Target:      &ports.TaskTarget{TaskID: rootID},
		Page:        ports.InputPage{Limit: &badLimit},
		CurrentOnly: true,
	}); errorCode(err) != ports.ErrUsage {
		t.Fatalf("invalid page got %v, want %s", err, ports.ErrUsage)
	}

	// Parent closed statuses, p.Stop, member closed/reconciling states, and nil ch.RunID skip RPC.
	rpc.calls = 0
	rpc.items = []ports.Question{{ID: qID, TaskID: memberID, RunID: &run1, Text: "member-secret"}}
	memberTarget := &ports.TaskTarget{TaskID: parentID, ChildTaskID: &memberID}
	for _, pst := range []ports.TaskState{"completed", "notifying", "stopped", "cancelled"} {
		auth.parent.Stop = false
		auth.parent.Status = pst
		auth.parent.Children[0].State = "waiting_input"
		auth.parent.Children[0].RunID = &run1
		page, err := svc.Inbox(ctx, caller, ports.InboxRequest{Target: memberTarget, CurrentOnly: true})
		if err != nil || len(page.Items) != 0 || rpc.calls != 0 {
			t.Fatalf("parent state %s leaked: page=%+v err=%v calls=%d", pst, page, err, rpc.calls)
		}
	}
	auth.parent.Status = "waiting_input"
	auth.parent.Stop = true
	if page, err := svc.Inbox(ctx, caller, ports.InboxRequest{Target: memberTarget, CurrentOnly: true}); err != nil || len(page.Items) != 0 || rpc.calls != 0 {
		t.Fatalf("parent stop leaked: page=%+v err=%v calls=%d", page, err, rpc.calls)
	}
	auth.parent.Stop = false
	for _, mst := range []string{"stopped", "cancelled", "passed", "awaiting_acceptance", "invalidating", "invalidated", "resetting"} {
		auth.parent.Children[0].State = mst
		page, err := svc.Inbox(ctx, caller, ports.InboxRequest{Target: memberTarget, CurrentOnly: true})
		if err != nil || len(page.Items) != 0 || rpc.calls != 0 {
			t.Fatalf("member state %s leaked: page=%+v err=%v calls=%d", mst, page, err, rpc.calls)
		}
	}
	auth.parent.Children[0].State = "waiting_input"
	auth.parent.Children[0].RunID = nil
	if page, err := svc.Inbox(ctx, caller, ports.InboxRequest{Target: memberTarget, CurrentOnly: true}); err != nil || len(page.Items) != 0 || rpc.calls != 0 {
		t.Fatalf("nil member RunID called RPC or leaked: page=%+v err=%v calls=%d", page, err, rpc.calls)
	}

	// Member raced ahead to run2 on node is filtered cleanly (not ErrNodeProtocolError).
	auth.parent.Children[0].RunID = &run1
	rpc.items = []ports.Question{{ID: qID, TaskID: memberID, RunID: &run2, Text: "raced-member-run"}}
	page, err = svc.Inbox(ctx, caller, ports.InboxRequest{Target: memberTarget, CurrentOnly: true})
	if err != nil || len(page.Items) != 0 || rpc.calls != 1 {
		t.Fatalf("raced member run returned error or leaked: page=%+v err=%v calls=%d", page, err, rpc.calls)
	}
}
