package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type rpcEvidenceFixture struct {
	ParentNodeRuntime
	activity ports.MemberActivity
	page     ports.TimelinePage
	trace    ports.TraceView
}

type rpcEvidenceAuthority struct {
	ParentNodeAuthority
	parent ports.ParentSnapshot
}

func (a rpcEvidenceAuthority) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return a.parent, nil
}

func (f rpcEvidenceFixture) ReadMemberEvidence(_ context.Context, _ ports.ChildExecution, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	switch req.Operation {
	case ports.OpStatus:
		return ports.NodeEvidence{Activity: &f.activity}, nil
	case ports.OpTrace:
		if req.Trace.Timeline == nil {
			return ports.NodeEvidence{Trace: &f.trace}, nil
		}
		return ports.NodeEvidence{Trace: &ports.TraceView{Timeline: &f.page}}, nil
	default:
		return ports.NodeEvidence{Evidence: &ports.EvidenceView{Timeline: &f.page}}, nil
	}
}

func TestNodeEvidenceRPC(t *testing.T) {
	b := ports.NodeBinding{Cluster: "fixture", Node: "edge", Instance: "current"}
	parentID := ports.TaskID("task-00000000000000000000000000000001")
	childID := ports.TaskID("task-00000000000000000000000000000002")
	run := ports.RunID("run-00000000000000000000000000000001")
	gen := ports.Generation(2)
	repo := ports.Repository{Alias: "fixture", Root: "/fixture/repo"}
	fence := ports.ParentFence{ParentID: parentID, ChildName: "child", ControlEpoch: 3, Generation: gen, RunID: &run}
	child := ports.ChildSnapshot{State: "running", Generation: gen, RunID: &run,
		Task: ports.TaskBinding{ID: childID, Kind: ports.ChildTask, ParentID: &parentID, ChildName: "child", Generation: &gen}}
	parent := ports.ParentSnapshot{Task: ports.TaskBinding{ID: parentID}, Epoch: fence.ControlEpoch,
		Children: []ports.ChildSnapshot{child}, Final: ports.ChildSnapshot{Task: ports.TaskBinding{ChildName: "__final__"}},
		Document: json.RawMessage(`{"nodes":{"child":{},"__final__":{}}}`),
		Definition: ports.ParentDefinition{MaxParallel: 1, Document: json.RawMessage(`{}`),
			Children:         []ports.ChildDefinition{{Name: "child", Execution: &b.Node}},
			NodeRepositories: map[ports.NodeID]ports.Repository{b.Node: repo}}}
	witness := ports.ActivityBinding{Parent: parentID, Task: childID, Run: run, Generation: gen, Epoch: parent.Epoch}
	event := ports.TimelineEvent{ID: 9, RunID: &run, Kind: "worker_finished",
		Ref: ports.TimelineRef{TaskID: childID, RunID: &run, EventID: 9, SourceInstance: "synthetic-source"},
		WorkerBlocker: &ports.WorkerBlockerReceipt{Source: "worker", Run: run, Event: 9,
			Details: ports.WorkerBlockerDetails{Version: 1, Category: "missing_interface", Missing: []string{"launchId"}}}}
	activity := ports.TimelineEvent{ID: 8, RunID: &run, Kind: ports.WorkerProtocolActivityEvent,
		Ref: ports.TimelineRef{TaskID: childID, RunID: &run, EventID: 8, SourceInstance: event.Ref.SourceInstance},
		WorkerActivity: &ports.WorkerProtocolActivity{Attempt: 2, Dispatch: 6, Sequence: 1,
			Transport: ports.WorkerAppServer, Phase: "stream_started", Stream: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}
	const private = "syntheticHistoricalProviderKey43"
	legacyFinish := ports.Event{Ref: ports.EventRef{ID: event.ID, TaskID: childID, RunID: &run}, Kind: event.Kind,
		Detail: json.RawMessage(`{"attempt":2,"status":"blocked","reported":true,"blocker_details":{"version":1,"category":"missing_evidence","evidence":[{"path":"internal/bootstrap.go","observation":"` + private + `"}]}}`)}
	runtime := rpcEvidenceFixture{
		activity: ports.MemberActivity{Binding: witness, At: time.Now().UTC(), Stage: "verify", StageRun: run, Step: "checks", Attempt: 2, ChildLive: true},
		page: ports.TimelinePage{Version: ports.TimelineVersion, TaskID: childID, RunID: &run, Generation: &gen,
			Source: b.Node, SourceInstance: event.Ref.SourceInstance, Events: []ports.TimelineEvent{activity, event}, Event: &event},
		trace: ports.TraceView{RunID: &run, Events: []ports.Event{legacyFinish}},
	}
	n := &Node{Binding: b, Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo},
		Parent: &ParentNode{Authority: rpcEvidenceAuthority{parent: parent}, Runtime: runtime}}
	h := RPCHandler{Node: n, ControllerToken: "fixture-token", AllowedHosts: map[string]bool{"node.invalid": true}}
	send := func(r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	client := RPCClient{Cluster: b.Cluster, Endpoints: map[ports.NodeID]NodeEndpoint{b.Node: {URL: "https://node.invalid", Token: h.ControllerToken}},
		HTTP: &http.Client{Transport: nodeEvidenceTransport(func(r *http.Request) (*http.Response, error) {
			return send(r).Result(), nil
		})}}
	traceSection := ports.EvidenceTrace
	timeline := &ports.TimelineQuery{RunID: &run, EventID: &event.ID}
	for _, q := range []ports.NodeEvidenceRequest{
		{TaskID: childID, Operation: ports.OpStatus, Activity: &witness},
		{TaskID: childID, Operation: ports.OpTrace, Trace: &ports.TraceRequest{}},
		{TaskID: childID, Operation: ports.OpTrace, TimelinePrincipal: ports.NodeControllerPrincipal, Trace: &ports.TraceRequest{Timeline: timeline}},
		{TaskID: childID, Operation: ports.OpEvidence, TimelinePrincipal: ports.NodeControllerPrincipal, Evidence: &ports.EvidenceRequest{Section: &traceSection, Timeline: timeline}},
	} {
		name := string(q.Operation)
		if q.Trace != nil && q.Trace.Timeline == nil {
			name += "_unversioned"
		}
		t.Run(name, func(t *testing.T) {
			out, err := client.ChildEvidence(t.Context(), b, fence, q)
			if err != nil {
				t.Fatal(err)
			}
			if q.Operation == ports.OpStatus {
				if out.Activity == nil || out.Activity.StageRun != run || out.Activity.Step != "checks" || out.Activity.Attempt != 2 {
					t.Fatalf("RPC lost step evidence: %+v", out.Activity)
				}
				return
			}
			if q.Trace != nil && q.Trace.Timeline == nil {
				if out.Trace == nil {
					t.Fatal("missing ordinary trace response")
				}
				{
					trace := out.Trace
					if trace.Timeline != nil || len(trace.Events) != 1 {
						t.Fatalf("ordinary trace lost shape or event: %+v", trace)
					}
					finish := trace.Events[0]
					// Raw traces omit the structured blocker details.
					var detail map[string]json.RawMessage
					if err := json.Unmarshal(finish.Detail, &detail); err != nil || len(detail) != 3 ||
						string(detail["attempt"]) != "2" || string(detail["status"]) != `"blocked"` || string(detail["reported"]) != "true" ||
						bytes.Contains(finish.Detail, []byte(private)) || finish.Kind != event.Kind || finish.Ref.ID != event.ID ||
						finish.Ref.TaskID != childID || finish.Ref.RunID == nil || *finish.Ref.RunID != run {
						t.Fatal("ordinary trace exposed the diagnostic or lost legacy metadata")
					}
				}
				if !bytes.Contains(runtime.trace.Events[0].Detail, []byte(private)) {
					t.Fatal("wire projection mutated the original trace event")
				}
				return
			}
			var page *ports.TimelinePage
			if q.Operation == ports.OpTrace && out.Trace != nil {
				page = out.Trace.Timeline
			} else if out.Evidence != nil {
				page = out.Evidence.Timeline
			}
			if page == nil || len(page.Events) != 2 || page.Events[0].WorkerActivity == nil || page.Events[1].WorkerBlocker == nil ||
				page.Event == nil || page.Event.WorkerBlocker == nil || page.Event.WorkerBlocker.Event != event.ID {
				t.Fatalf("RPC lost activity or the finish receipt: %+v", page)
			}
		})
	}
}

type nodeEvidenceTransport func(*http.Request) (*http.Response, error)

func (f nodeEvidenceTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHealthRPCRepositoryStates(t *testing.T) {
	b := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "live"}
	node := &Node{Binding: b, Observation: func(context.Context) (ports.NodeObservation, error) {
		return ports.NodeObservation{Binding: b, RepositoryStates: []ports.RepositoryState{{Alias: "fixture", AutoFetchEnabled: true}}}, nil
	}}
	h := RPCHandler{Node: node, ControllerToken: "fixture", AllowedHosts: map[string]bool{"node.invalid": true}}
	c := RPCClient{Cluster: b.Cluster, Endpoints: map[ports.NodeID]NodeEndpoint{b.Node: {URL: "https://node.invalid", Token: h.ControllerToken}},
		HTTP: &http.Client{Transport: proxyTestRoundTripper(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w.Result(), nil
		})}}
	obs, err := c.Health(t.Context(), b)
	if err != nil || len(obs.RepositoryStates) != 1 || obs.RepositoryStates[0].Alias != "fixture" {
		t.Fatalf("health %+v %v", obs, err)
	}
}
