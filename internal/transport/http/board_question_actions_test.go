package http_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

type questionAuthority struct {
	*boardClusterAuthority
	row       ports.ClusterTask
	parent    ports.ParentSnapshot
	admitted  []ports.ClusterAdmission
	decisions map[string]ports.DecisionReceipt
}

func (a *questionAuthority) ResolveMember(context.Context, ports.TaskID) (*ports.TaskBinding, error) {
	return nil, nil
}

func (a *questionAuthority) Parent(_ context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	if id == a.parent.Task.ID {
		return a.parent, nil
	}
	return ports.ParentSnapshot{}, contract.Error(ports.ErrNotFound, nil)
}

func (a *questionAuthority) ClusterTask(_ context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	if id != a.row.Task.ID {
		return ports.ClusterTask{}, contract.Error(ports.ErrNotFound, nil)
	}
	return a.row, nil
}

func (a *questionAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return []ports.NodeObservation{a.view.Nodes[a.row.Placement.Node.Node]}, nil
}

func (a *questionAuthority) AdmitCommand(_ context.Context, admission ports.ClusterAdmission) (ports.AdmissionReceipt, error) {
	a.admitted = append(a.admitted, admission)
	return ports.AdmissionReceipt{Task: a.row.Task, Command: ports.CommandRecord{
		ID: "command-00000000000000000000000000000001", Kind: admission.Kind, State: ports.CommandPending,
	}}, nil
}

func (a *questionAuthority) ReadSettledDecision(_ context.Context, id ports.TaskID, parent *ports.TaskID, occurrence string) (*ports.DecisionReceipt, error) {
	if saved, ok := a.decisions[occurrence]; ok && id == a.row.Task.ID && parent == nil {
		return &saved, nil
	}
	return nil, nil
}

type questionRPC struct {
	ports.NodeRPC
	t      *testing.T
	node   ports.NodeBinding
	target ports.TaskID
	row    ports.Question
	reads  int
	member ports.Question
	fence  ports.TaskID
}

func (r *questionRPC) Evidence(_ context.Context, binding ports.NodeBinding, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	r.reads++
	if req.TaskID != r.target || binding != r.node {
		r.t.Fatalf("unexpected target %s on %+v", req.TaskID, binding)
	}
	switch req.Operation {
	case ports.OpInbox:
		if req.Inbox == nil || !req.Inbox.CurrentOnly || req.Inbox.Target == nil || req.Inbox.Target.TaskID != r.target {
			r.t.Fatalf("unexpected inbox read %+v", req.Inbox)
		}
		return ports.NodeEvidence{Inbox: &ports.Page[ports.Question]{Items: []ports.Question{r.row}}}, nil
	case ports.OpDecisionReceipt:
		return ports.NodeEvidence{}, contract.Error(ports.ErrNotFound, nil)
	default:
		r.t.Fatalf("unexpected operation %s", req.Operation)
		return ports.NodeEvidence{}, nil
	}
}

func (r *questionRPC) ChildEvidence(_ context.Context, binding ports.NodeBinding, fence ports.ParentFence, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	r.reads++
	if req.Operation != ports.OpInbox || req.TaskID != r.member.TaskID || binding != r.node ||
		fence.ParentID != r.fence || fence.ChildName != "step" || req.Inbox == nil || req.Inbox.Target == nil ||
		req.Inbox.Target.TaskID != r.member.TaskID || !req.Inbox.CurrentOnly {
		r.t.Fatalf("unexpected member read %+v %+v", req, fence)
	}
	return ports.NodeEvidence{Inbox: &ports.Page[ports.Question]{Items: []ports.Question{r.member}}}, nil
}

func TestBoardQuestionActionsCluster(t *testing.T) {
	cfg := boardConfig(ports.ClusterAuthority)
	cfg.ExecutionBoardActions = true
	node := ports.NodeBinding{Cluster: "fixture", Node: "visible", Instance: "synthetic-node"}
	root := ports.TaskID("task-00000000000000000000000000000001")
	local := ports.TaskID("task-00000000000000000000000000000002")
	parent := ports.TaskID("task-00000000000000000000000000000003")
	member := ports.TaskID("task-00000000000000000000000000000004")
	final := ports.TaskID("task-00000000000000000000000000000005")
	run := ports.RunID("run-00000000000000000000000000000001")
	id := ports.RequestID("request-00000000000000000000000000000001")
	o := task.BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAnswer, TaskID: local, QuestionID: id, RunID: &run})
	generation := ports.Generation(0)
	memberQuestion := task.BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAnswer, TaskID: member,
		QuestionID: "request-00000000000000000000000000000002", RunID: &run, Generation: &generation})
	now := time.Now()
	repo := ports.Repository{Alias: "allowed"}
	row := ports.ClusterTask{Task: ports.TaskBinding{ID: root, Kind: ports.StandaloneTask, LocalTaskID: &local},
		Placement: ports.Placement{Node: node, Repo: repo.Alias, LocalTaskID: local}, Status: "waiting_input",
		Snapshot: &ports.StatusView{Document: fmt.Appendf(nil, `{"status":"waiting_input","execution":{"run_id":%q}}`, run)}}
	authority := &questionAuthority{
		boardClusterAuthority: &boardClusterAuthority{view: ports.ClusterBoardAuthorityView{Now: now, Tasks: []ports.ClusterTask{row},
			Nodes: map[ports.NodeID]ports.NodeObservation{node.Node: {Binding: node, Current: true, Ready: true}},
			Observations: map[ports.TaskID]ports.ClusterBoardObservation{root: {Node: node, ObservedAt: now,
				BoardObservation: ports.BoardObservation{ExecutionBinding: ports.ExecutionBinding{TaskID: local, RunID: &run},
					Questions: []ports.BoardQuestion{{ID: id, Occurrence: &o}}}}},
		}},
		row: row, decisions: map[string]ports.DecisionReceipt{},
		parent: ports.ParentSnapshot{Task: ports.TaskBinding{ID: parent, Kind: ports.ParentTask, Owner: "alice"},
			Status: "waiting_input", Document: json.RawMessage(`{"nodes":{"step":{},"__final__":{}}}`),
			Definition: ports.ParentDefinition{NodeRepositories: map[ports.NodeID]ports.Repository{node.Node: repo},
				MaxParallel: 1, Children: []ports.ChildDefinition{{Name: "step", Execution: &node.Node}}, FinalExecution: &node.Node},
			Children: []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: member, Kind: ports.ChildTask, ChildName: "step", ParentID: &parent},
				State: "waiting_input", RunID: &run}},
			Final: ports.ChildSnapshot{Task: ports.TaskBinding{ID: final, Kind: ports.FinalTask, ChildName: "__final__", ParentID: &parent},
				State: "awaiting_acceptance"},
		},
	}
	authority.view.Parents = []ports.ParentSnapshot{authority.parent}
	authority.view.Projects = map[ports.TaskID]ports.ProjectID{parent: "project-00000000000000000000000000000001"}
	authority.view.Observations[member] = ports.ClusterBoardObservation{Node: node, ObservedAt: now,
		BoardObservation: ports.BoardObservation{ExecutionBinding: ports.ExecutionBinding{TaskID: member, RunID: &run, Generation: &generation},
			Questions: []ports.BoardQuestion{{ID: memberQuestion.QuestionID, Occurrence: &memberQuestion}}}}
	rpc := &questionRPC{t: t, node: node, target: root, row: ports.Question{
		ID: id, TaskID: local, RunID: &run, Kind: "clarification", Text: "private synthetic cluster body", Occurrence: &o,
	}, fence: parent, member: ports.Question{ID: memberQuestion.QuestionID, TaskID: member, RunID: &run,
		Kind: "clarification", Text: "private synthetic member body", Occurrence: &memberQuestion}}
	grants := map[ports.PrincipalID]cluster.PrincipalGrant{"alice": {Scopes: cfg.Principals["alice"].Scopes,
		Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node.Node: {repo.Alias: true}}}}
	service, _, err := cluster.NewController(authority, authority, authority, rpc, grants, "fixture", time.Minute, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	store := auth.NewConfigStore(cfg)
	h := (&rest.Service{ConfigSource: store.Current, Gateway: host.NewClusterGateway(service, cfg.InsightPricing, nil),
		Cluster: true, BasePath: "/local", Ops: catalog.ServerOperations(ports.ClusterAuthority, false), ExecutionBoardAssets: boardAssets(t)}).NewHandler()
	deep := boardMount + "?task_id=" + string(root) + "&occurrence_id=" + o.ID
	cookie := boardLogin(t, h, deep, cfg.Principals["alice"].Token)
	read := func(path string, headers map[string]string) *httptest.ResponseRecorder {
		return boardRequest(h, http.MethodGet, path, "", cookie, headers)
	}
	path := boardAPI + "execution-board?assigned_to_me=true"
	summary := read(path, nil)
	page := boardPage(t, summary)
	if page.AssignedCount != 2 || len(page.Groups) != 2 || page.Groups[1].FinalAcceptance != nil ||
		strings.Contains(summary.Body.String(), rpc.row.Text) || strings.Contains(summary.Body.String(), rpc.member.Text) {
		t.Fatalf("cluster inbox summary %d %s", summary.Code, summary.Body)
	}
	if res := read(path, map[string]string{"If-None-Match": summary.Header().Get("ETag")}); res.Code != 304 || rpc.reads != 0 {
		t.Fatalf("conditional read %d, node reads %d", res.Code, rpc.reads)
	}
	if res := read(boardAPI+"tasks/"+string(parent)+"/inbox", nil); res.Code != 409 || rpc.reads != 0 {
		t.Fatalf("parent aggregate reads %d, node reads %d", res.Code, rpc.reads)
	}
	path = boardAPI + "tasks/" + string(root)
	if res := read(path+"/inbox", nil); res.Code != 200 || !strings.Contains(res.Body.String(), rpc.row.Text) ||
		strings.Contains(res.Body.String(), string(local)) || rpc.reads != 1 {
		t.Fatalf("targeted read %d %s, node reads %d", res.Code, res.Body, rpc.reads)
	}

	post := func(suffix, body, key string) *httptest.ResponseRecorder {
		return boardRequest(h, http.MethodPost, path+suffix, body, cookie, map[string]string{
			"Idempotency-Key": key, "Origin": boardOrigin, "Content-Type": "application/json",
		})
	}
	suffix := "/questions/" + string(id) + "/answer"
	answer := post(suffix, fmt.Sprintf(`{"answer":"yes","occurrence_id":%q}`, o.ID), "fixture-cluster-answer")
	var reply ports.Envelope[ports.ControlReceipt]
	if err := json.Unmarshal(answer.Body.Bytes(), &reply); err != nil || answer.Code != 200 || reply.Data == nil ||
		reply.Data.State != ports.EffectPrepared || reply.Data.Task.ID != root || len(authority.admitted) != 1 ||
		authority.admitted[0].Request.Key != "fixture-cluster-answer" || rpc.reads != 1 {
		t.Fatalf("answer preparation %d %s, admissions %d, node reads %d", answer.Code, answer.Body, len(authority.admitted), rpc.reads)
	}
	decision := path + "/decisions/" + o.ID
	if res := read(decision, nil); res.Code != 404 || rpc.reads != 2 {
		t.Fatalf("decision before settlement %d %s, node reads %d", res.Code, res.Body, rpc.reads)
	}
	authority.decisions[o.ID] = *task.NewDecision(o, ports.Caller{Principal: "alice", Origin: ports.OriginREST}, float64(now.Unix()))
	res := read(decision, nil)
	var recorded ports.Envelope[ports.DecisionReceipt]
	if err := json.Unmarshal(res.Body.Bytes(), &recorded); err != nil || res.Code != 200 || recorded.Data == nil ||
		recorded.Data.State != "recorded" || recorded.Data.Occurrence.TaskID != root || rpc.reads != 2 {
		t.Fatalf("settled decision %d %s, node reads %d", res.Code, res.Body, rpc.reads)
	}
	approval := task.BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAccept, TaskID: local, RunID: &run})
	authority.decisions[approval.ID] = *task.NewDecision(approval, ports.Caller{Principal: "alice"}, float64(now.Unix()))
	if res := read(path+"/decisions/"+approval.ID, nil); res.Code != 404 {
		t.Fatalf("manual approval leaked through board receipt %d %s", res.Code, res.Body)
	}
	native := boardRequest(h, http.MethodGet, "/local/api/v1/tasks/"+string(root)+"/decisions/"+approval.ID, "", nil,
		map[string]string{"Authorization": "Bearer " + cfg.Principals["alice"].Token})
	if native.Code != 200 || !strings.Contains(native.Body.String(), approval.ID) {
		t.Fatalf("original decision receipt %d %s", native.Code, native.Body)
	}

	memberPath := boardAPI + "tasks/" + string(parent) + "/inbox?child_task_id=" + string(member)
	if res := read(memberPath, nil); res.Code != 200 || !strings.Contains(res.Body.String(), rpc.member.Text) || rpc.reads != 3 {
		t.Fatalf("targeted member read %d %s, node reads %d", res.Code, res.Body, rpc.reads)
	}
	alice := cfg.Principals["alice"]
	alice.Scopes = map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}
	cfg.Principals["alice"] = alice
	store.Swap(cfg)
	if res := read(decision, nil); res.Code != 403 || rpc.reads != 3 {
		t.Fatalf("decision after revocation %d %s, node reads %d", res.Code, res.Body, rpc.reads)
	}
	if res := read(memberPath, nil); res.Code != 403 || rpc.reads != 3 {
		t.Fatalf("member after revocation %d %s, node reads %d", res.Code, res.Body, rpc.reads)
	}
	if res := read(boardAPI+"execution-board", nil); boardPage(t, res).AssignedCount != 0 || strings.Contains(res.Body.String(), o.ID) {
		t.Fatalf("question after revocation %d %s", res.Code, res.Body)
	}
	if res := post("/resume", "{}", "fixture-cluster-resume"); res.Code != 202 || len(authority.admitted) != 2 ||
		authority.admitted[1].Kind != ports.CommandResume || authority.admitted[1].Request.Key != "fixture-cluster-resume" {
		t.Fatalf("resume preparation %d %s, admissions %d", res.Code, res.Body, len(authority.admitted))
	}
}
