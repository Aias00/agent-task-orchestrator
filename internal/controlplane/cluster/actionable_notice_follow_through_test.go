package cluster

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type followThroughAuthority struct {
	ServiceAuthority
	p record.Parent
}

func (a followThroughAuthority) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return a.p.ParentSnapshot, nil
}

func (a followThroughAuthority) ReadParentFollowThrough(context.Context, ports.TaskID, ports.PrincipalID) ([]ports.NoticeFollowThrough, error) {
	return a.p.FollowThroughStatus(time.Now()), nil
}

func TestActionableNoticeFollowThroughClusterAnsweredItems(t *testing.T) {
	const first, second ports.RequestID = "request-00000000000000000000000000000001", "request-00000000000000000000000000000002"
	run, gen, site := ports.RunID("run-00000000000000000000000000000001"), ports.Generation(1), ports.NodeID("fixture")
	p := record.Parent{Backend: "cluster", Nodes: map[string]record.Object{"verify": {}}}
	p.Task = ports.TaskBinding{ID: "task-00000000000000000000000000000001", Owner: "fixture", Kind: ports.ParentTask}
	p.Definition = ports.ParentDefinition{Children: []ports.ChildDefinition{{Name: "verify", Execution: &site}},
		FinalExecution: &site, NodeRepositories: map[ports.NodeID]ports.Repository{site: {Alias: "demo"}}}
	p.Final.Task.ChildName = "__final__"
	observed := time.Now().Add(-2 * ports.ActionObservationTTL)
	node := p.Nodes["verify"]
	if err := node.Set("action_items", ports.ActionObservation{RunID: &run, Generation: &gen, ObservedAt: &observed, Questions: []ports.RequestID{first, second}}); err != nil {
		t.Fatal(err)
	}
	doc, err := json.Marshal(node)
	if err != nil {
		t.Fatal(err)
	}
	p.Children = []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: "task-00000000000000000000000000000002", ParentID: &p.Task.ID,
		ChildName: "verify", Generation: &gen, Kind: ports.ChildTask}, RunID: &run, Generation: gen, State: "waiting_input", Document: doc}}
	caller := ports.Caller{Authority: ports.ClusterAuthority, Principal: p.Task.Owner}
	for _, all := range []bool{false, true} {
		if err := p.CheckFollowThroughAnswers(func(_ record.ParentNotification, id ports.RequestID) (bool, *time.Time, error) {
			return all || id == first, new(time.Now()), nil
		}); err != nil {
			t.Fatal(err)
		}
		s := Service{Authority: followThroughAuthority{p: p}, Auth: observerStatusScope{p.Task}}
		view := actionItemView{now: time.Now()}
		if err := s.parentActionItems(t.Context(), caller, ports.ActionItemsRequest{}, &view, p.Task.ID); err != nil {
			t.Fatal(err)
		}
		s.finishActionItems(t.Context(), &view)
		if all {
			if len(view.items) != 1 || view.items[0].FollowThrough == nil || view.items[0].FollowThrough.Reason != "ANSWER_RECORDED" || len(view.gaps) != 0 {
				t.Errorf("answered checkpoint did not hand off to controller: %+v", view)
			}
		} else if len(view.items) != 1 || view.items[0].ID != string(second) {
			t.Errorf("expected only the unanswered question: %+v", view.items)
		}
	}
}
