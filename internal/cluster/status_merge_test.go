package cluster

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func TestStatusMergesOnlyBoundPublicExecutionEvidence(t *testing.T) {
	generation, stale := ports.Generation(4), ports.Generation(3)
	run := ports.RunID("child-run")
	local := ports.TaskBinding{ID: "child", Generation: &generation, Repository: ports.Repository{Root: "/private/tree"}}
	binding := ports.RunBinding{Task: local, RunID: run, Attempt: 2, Owner: "private-owner"}
	node := &ports.StatusView{
		Task: ports.TaskSummary{Task: local, State: "completed"},
		Run:  &ports.RunRecord{Binding: binding, State: ports.RunRunning, Stage: []byte(`{"private":true}`)},
		Execution: ports.ExecutionView{
			Current: true,
			Inputs:  ports.InputProgress{Stored: 6, Pending: true},
			Handoff: &ports.Handoff{Binding: binding, Status: "prepared", Facts: []byte(`{"private":true}`),
				Inputs: ports.InputSnapshot{Revision: 5}, Dispatch: &ports.EventRef{TaskID: local.ID, RunID: &run, ID: 7}},
		},
	}
	result := ports.StatusView{
		Task:      ports.TaskSummary{Task: ports.TaskBinding{ID: local.ID}, State: "reconciling"},
		Execution: ports.ExecutionView{Policy: ports.ObserverOnly, Source: "parent_checkpoint"},
	}
	(Service{}).mergeNodeStatus(&result, node, local.ID, run, &stale)
	(Service{}).mergeNodeStatus(&result, node, local.ID, "older-run", &generation)
	if result.Run != nil || result.Execution.Handoff != nil {
		t.Fatal("mismatched generation or run contributed evidence")
	}
	(Service{}).mergeNodeStatus(&result, node, local.ID, run, &generation)
	if result.Task.State != "reconciling" || result.Execution.Current || result.Execution.Source != "node_read" ||
		result.Execution.Policy != ports.ObserverOnly || result.Execution.Inputs.Stored != 6 {
		t.Fatalf("incorrect authority or input evidence: %+v", result)
	}
	if result.Run == nil || result.Run.Binding.Attempt != 2 || result.Run.Binding.Owner != "" ||
		result.Run.Binding.Task.Repository.Root != "" || len(result.Run.Stage) != 0 {
		t.Fatalf("incorrect public run: %+v", result.Run)
	}
	proof := result.Execution.Handoff
	if proof == nil || proof.Status != "prepared" || proof.Inputs.Revision != 5 ||
		proof.Dispatch == nil || proof.Dispatch.ID != 7 || len(proof.Facts) != 0 {
		t.Fatalf("incorrect public proof: %+v", proof)
	}
}

type standaloneEvidenceRPC struct {
	ports.NodeRPC
	read func(ports.NodeEvidenceRequest) ports.NodeEvidence
}

func (r standaloneEvidenceRPC) Evidence(_ context.Context, _ ports.NodeBinding, q ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	return r.read(q), nil
}

func standaloneEvidenceService(t *testing.T, state ports.TaskState, rpc standaloneEvidenceRPC) (Service, ports.TaskBinding, ports.RunID, ports.Caller) {
	t.Helper()
	node := ports.NodeBinding{Cluster: "test", Node: "edge", Instance: "pinned"}
	task := ports.TaskBinding{ID: "task-00000000000000000000000000000001", Kind: ports.StandaloneTask, Node: &node}
	run := ports.RunID("run-00000000000000000000000000000002")
	doc, err := json.Marshal(map[string]any{"execution": map[string]any{"run_id": run}})
	if err != nil {
		t.Fatal(err)
	}
	service := Service{
		Authority: observerStatusAuthority{task: ports.ClusterTask{Task: task, Status: state,
			Placement: ports.Placement{LocalTaskID: task.ID, Node: node}, Snapshot: &ports.StatusView{Document: doc}}},
		Auth: observerStatusScope{task}, NodesRPC: rpc, RPCTimeout: time.Second,
	}
	caller := ports.Caller{Authority: ports.ClusterAuthority, Principal: "operator", Origin: ports.OriginCLI}
	return service, task, run, caller
}

func TestClusterSurfaceRejectsUnboundStageAfterBaselineResume(t *testing.T) {
	var reported ports.StatusView
	service, task, run, caller := standaloneEvidenceService(t, "running", standaloneEvidenceRPC{
		read: func(ports.NodeEvidenceRequest) ports.NodeEvidence { return ports.NodeEvidence{Status: &reported} },
	})
	prior := "run-00000000000000000000000000000001"
	reported = ports.StatusView{
		Task:      ports.TaskSummary{Task: task, State: "running"},
		Run:       &ports.RunRecord{Binding: ports.RunBinding{Task: task, RunID: run}, State: ports.RunRunning},
		Execution: ports.ExecutionView{Current: true, Activity: ports.ObservationWitnessed},
	}
	g := gateway.Gateway{Backend: gateway.Backend{Queries: service, Authorizer: service.Auth, Projector: presentation.New()}}
	for _, tc := range []struct{ name, stage, want string }{
		{"baseline kept settled stage", `"stage_id":"verify","turn":3,"steps":[{"stage_id":"verify","step_id":"checks","state":"completed","attempts":3}]`, ""},
		{"stage still bound to previous run", `"run_id":"` + prior + `","stage_id":"verify","turn":3`, ""},
		{"current run wrote stage", `"run_id":"` + string(run) + `","stage_id":"implement","turn":1,"steps":[{"stage_id":"implement","step_id":"worker","state":"running","attempts":1}]`, "implement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reported.Run.Stage = json.RawMessage("{" + tc.stage + "}")
			reply := g.Call(t.Context(), caller, ports.OpTaskSurface, map[string]any{"task_id": string(task.ID)})
			var surface presentation.TaskSurface
			if !reply.OK || json.Unmarshal(reply.Data, &surface) != nil || surface.Task.Run == nil || *surface.Task.Run != run {
				t.Fatalf("lost claimed run: %+v", reply)
			}
			got := surface.Task.Progress
			if got == nil || got.Stage != tc.want ||
				tc.want == "" && (got.State != "unknown" || got.Attempt != 0 || got.Step != "") ||
				tc.want != "" && (got.State != "observed" || got.Attempt != 1 || got.Step != "worker") {
				t.Fatalf("incorrect current progress: %+v", got)
			}
		})
	}
}

func TestClusterProjectsRemoteWorkerBlockers(t *testing.T) {
	const privateNode = "syntheticControllerNodeKey43"
	const retired = "syntheticRetiredUserKey43"
	const current = "syntheticCurrentUserKey43"
	const rotated = "syntheticRotatedUserKey43"
	config := func(token string) auth.Config {
		return auth.Config{Principals: map[ports.PrincipalID]auth.Principal{"operator": {Token: token}}}
	}
	store := auth.NewConfigStore(config(retired))
	store.Swap(config(current))
	const finish ports.EventID = 9
	const instance = "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
	section := ports.EvidenceTrace
	var observed ports.NodeEvidence
	var nodeStarted, nodeResumed chan struct{}
	service, task, run, caller := standaloneEvidenceService(t, "blocked", standaloneEvidenceRPC{
		read: func(q ports.NodeEvidenceRequest) ports.NodeEvidence {
			if nodeStarted != nil {
				close(nodeStarted)
				<-nodeResumed
			}
			switch q.Operation {
			case ports.OpStatus:
				return ports.NodeEvidence{Status: observed.Status}
			case ports.OpTrace:
				view := *observed.Trace
				return ports.NodeEvidence{Trace: &view}
			default:
				view := *observed.Evidence
				return ports.NodeEvidence{Evidence: &view}
			}
		},
	})
	service.ProtectedValues = []string{privateNode}
	service.CurrentProtectedValues = func() []string { return store.Current().ProtectedTokens() }
	query := map[string]any{"task_id": string(task.ID)}
	g := gateway.Gateway{Backend: gateway.Backend{Queries: service, Authorizer: service.Auth, Projector: presentation.New()}}
	for _, fixture := range []struct{ name, value string }{
		{"static node token", privateNode},
		{"retired principal token", retired},
		{"active principal token", current},
		{"unconfigured GitLab PAT", "glpat-" + strings.Repeat("x", 20)},
		{"public diagnostic", "launchId was already supplied"},
		{"token rotated during RPC", rotated},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			value := fixture.value
			read := func(query func()) {
				t.Helper()
				if value != rotated {
					query()
					return
				}
				// Each endpoint starts before the credential has been published.
				store = auth.NewConfigStore(config(current))
				nodeStarted, nodeResumed = make(chan struct{}), make(chan struct{})
				done := make(chan struct{})
				go func() {
					defer close(done)
					query()
				}()
				select {
				case <-nodeStarted:
					store.Swap(config(rotated))
					close(nodeResumed)
					<-done
				case <-done:
					t.Fatal("query did not read node evidence")
				case <-time.After(5 * time.Second):
					close(nodeResumed)
					<-done
					t.Fatal("query did not reach the paused node read")
				}
				nodeStarted, nodeResumed = nil, nil
			}
			details := ports.WorkerBlockerDetails{Version: 1, Category: "missing_interface",
				Evidence: []ports.WorkerBlockerEvidence{{Path: "internal/bootstrap.go", Observation: value}}}
			receipt := &ports.WorkerBlockerReceipt{Source: "worker", Run: run, Event: finish, Details: details}
			doc, err := json.Marshal(map[string]any{"worker_blocker": receipt})
			if err != nil {
				t.Fatal(err)
			}
			event := ports.TimelineEvent{ID: finish, RunID: &run, Kind: "worker_finished", WorkerBlocker: receipt,
				Ref: ports.TimelineRef{TaskID: task.ID, RunID: &run, EventID: finish, SourceInstance: instance}}
			page := &ports.TimelinePage{Version: ports.TimelineVersion, TaskID: task.ID, RunID: &run,
				Source: task.Node.Node, SourceInstance: instance, Events: []ports.TimelineEvent{event}}
			observed.Status = &ports.StatusView{Task: ports.TaskSummary{Task: task, State: "blocked"}, Document: doc,
				Run: &ports.RunRecord{Binding: ports.RunBinding{Task: task, RunID: run}, State: ports.RunSettled}}
			observed.Trace = &ports.TraceView{Timeline: page}
			observed.Evidence = &ports.EvidenceView{Section: section, Target: task, Timeline: page}
			allowed := value == "launchId was already supplied"
			check := func(label string, output []byte) {
				t.Helper()
				if strings.Contains(string(output), value) != allowed ||
					strings.Contains(string(output), `"worker_blocker"`) != allowed {
					t.Fatalf("%s produced an incorrect receipt: %s", label, output)
				}
			}
			for _, op := range []ports.Operation{ports.OpStatus, ports.OpTaskSurface} {
				var reply envelope.Result
				read(func() { reply = g.Call(t.Context(), caller, op, query) })
				if !reply.OK || !strings.Contains(string(reply.Data), string(run)) ||
					!strings.Contains(string(reply.Data), `"blocked"`) {
					t.Fatalf("%s lost task state or run: %+v", op, reply)
				}
				check(string(op), reply.Data)
			}
			target := ports.TaskTarget{TaskID: task.ID}
			for _, exact := range []bool{false, true} {
				options := &ports.TimelineQuery{RunID: &run}
				page.Event = nil
				if exact {
					options.EventID, options.SourceInstance, page.Event = &event.ID, &event.Ref.SourceInstance, &event
				}
				var trace ports.TraceView
				read(func() {
					trace, err = service.Trace(t.Context(), caller, ports.TraceRequest{Target: target, Timeline: options})
				})
				if err != nil {
					t.Fatal(err)
				}
				var evidence ports.EvidenceView
				read(func() {
					evidence, err = service.Evidence(t.Context(), caller, ports.EvidenceRequest{Target: target, Section: &section, Timeline: options})
				})
				if err != nil {
					t.Fatal(err)
				}
				for _, result := range []*ports.TimelinePage{trace.Timeline, evidence.Timeline} {
					preservesFinish := func(got ports.TimelineEvent) bool {
						return got.ID == finish && got.Kind == "worker_finished" && got.RunID != nil && *got.RunID == run &&
							got.Ref.TaskID == task.ID && got.Ref.EventID == finish && got.Ref.RunID != nil && *got.Ref.RunID == run
					}
					if len(result.Events) != 1 || !preservesFinish(result.Events[0]) ||
						exact && (result.Event == nil || !preservesFinish(*result.Event)) {
						t.Fatalf("lost authorized finish event: %+v", result)
					}
					raw, err := json.Marshal(result)
					if err != nil {
						t.Fatal(err)
					}
					check("timeline", raw)
				}
			}
		})
	}
	t.Run("ordinary evidence from baseline node", func(t *testing.T) {
		legacy := `{"events":[{"id":9,"run_id":"` + string(run) + `","kind":"worker_finished","detail":` +
			`{"attempt":2,"status":"blocked","reported":true,"blocker_details":{"version":1,"category":"other","next_step":"` + privateNode + `"}}}],"next_cursor":9}`
		observed.Evidence = &ports.EvidenceView{Target: task, Section: section, Document: json.RawMessage(legacy)}
		reply := g.Call(t.Context(), caller, ports.OpEvidence, map[string]any{"task_id": string(task.ID), "section": string(section)})
		if !reply.OK {
			t.Fatalf("ordinary trace evidence failed: %+v", reply)
		}
		raw := string(reply.Data)
		if strings.Contains(raw, "blocker_details") || strings.Contains(raw, privateNode) {
			t.Fatalf("legacy trace exposed the diagnostic: %s", raw)
		}
		for _, want := range []string{`"id":9`, `"kind":"worker_finished"`, `"attempt":2`, `"status":"blocked"`, `"reported":true`, `"next_cursor":9`, string(run)} {
			if !strings.Contains(raw, want) {
				t.Fatalf("ordinary trace lost %s: %s", want, raw)
			}
		}
	})
}

func TestStatusMergesOnlyBoundWorkerBlocker(t *testing.T) {
	generation, stale := ports.Generation(4), ports.Generation(3)
	run := ports.RunID("child-run")
	binding := ports.TaskBinding{ID: "child", Generation: &generation}
	task := ports.TaskSummary{Task: binding, State: "blocked"}
	node := &ports.StatusView{Task: task,
		Run:      &ports.RunRecord{Binding: ports.RunBinding{Task: binding, RunID: run}, State: ports.RunSettled},
		Document: []byte(`{"worker_blocker":{"source":"worker","run_id":"child-run","event_id":12,"details":{"version":1,"category":"missing_interface","affected":["storage"]}}}`),
	}
	result := ports.StatusView{Task: task}
	(Service{}).mergeNodeStatus(&result, node, binding.ID, run, &stale)
	(Service{}).mergeNodeStatus(&result, node, binding.ID, "old-run", &generation)
	p := presentation.New()
	if p.Status(result)["worker_blocker"] != nil {
		t.Fatal("mismatched generation or run contributed a worker receipt")
	}
	(Service{}).mergeNodeStatus(&result, node, binding.ID, run, &generation)
	got, _ := p.Status(result)["worker_blocker"].(*ports.WorkerBlockerReceipt)
	if got == nil || got.Event != 12 || got.Run != run || got.Source != "worker" || got.Details.Category != "missing_interface" {
		t.Fatalf("node receipt was lost: %+v", got)
	}
	node.Document = nil
	(Service{}).mergeNodeStatus(&result, node, binding.ID, run, &generation)
	if p.Status(result)["worker_blocker"] != nil {
		t.Fatal("the latest read reused an absent receipt")
	}
}

func TestClusterStatusLandingAndWorkerProgress(t *testing.T) {
	commit := strings.Repeat("a", 40)
	target := strings.Repeat("b", 40)
	for _, tc := range []struct {
		state                         ports.TaskState
		runState                      ports.RunState
		stage, phase, execution, next string
	}{
		{"completed", ports.RunSettled, "host_finalization", "completed", "idle", ""},
		{"running", ports.RunRunning, "verify", "host_checks", "active", ""},
		{"blocked", ports.RunSettled, "implement", "blocked", "idle", "Supply the missing fixture."},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			var observed ports.StatusView
			s, task, run, caller := standaloneEvidenceService(t, tc.state, standaloneEvidenceRPC{
				read: func(ports.NodeEvidenceRequest) ports.NodeEvidence { return ports.NodeEvidence{Status: &observed} },
			})
			const private = "syntheticControllerNodeKey43"
			s.ProtectedValues = []string{private}
			activity := ports.ObservationUnknown
			if tc.runState == ports.RunRunning {
				activity = ports.ObservationWitnessed
			}
			stage, err := json.Marshal(map[string]any{"run_id": run, "stage_id": tc.stage, "turn": 2})
			if err != nil {
				t.Fatal(err)
			}
			observed = ports.StatusView{Task: ports.TaskSummary{Task: task, State: tc.state},
				Run:       &ports.RunRecord{Binding: ports.RunBinding{RunID: run, Task: task}, State: tc.runState, Stage: stage},
				Execution: ports.ExecutionView{Current: true, Activity: activity, Explanation: ports.Explanation{State: tc.execution}}}
			fields := map[string]any{"next_step": tc.next}
			if tc.state == "completed" {
				fields["product"] = map[string]any{"product_id": "checked", "commit": nil, "credentials": private}
				fields["host_finalization"] = map[string]any{"product_id": "checked", "state": "completed", "commit": commit, "branch": "ato/task", "push": "pushed", "target_ref": "refs/heads/main", "target_commit": target, "external_token": private}
			}
			read := func() map[string]any {
				t.Helper()
				var err error
				observed.Document, err = json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				view, err := s.Status(t.Context(), caller, ports.StatusRequest{Target: ports.TaskTarget{TaskID: task.ID}})
				if err != nil {
					t.Fatal(err)
				}
				data, err := json.Marshal(presentation.New().Status(view))
				if err != nil || strings.Contains(string(data), private) || strings.Contains(string(data), "glpat-") {
					t.Fatal("unsafe cluster status", err)
				}
				var result map[string]any
				if err := json.Unmarshal(data, &result); err != nil {
					t.Fatal(err)
				}
				return result
			}
			result := read()
			for _, key := range []string{"progress", "explanation"} {
				if result[key].(map[string]any)["phase"] != tc.phase {
					t.Fatalf("wrong %s: %+v", key, result[key])
				}
			}
			if result["stage"].(map[string]any)["turn"] != float64(2) {
				t.Fatalf("lost stage: %+v", result["stage"])
			}
			switch tc.state {
			case "running":
				observed.Run.Stage = nil
				sample := map[string]any{"stage": "verify", "run_id": run, "execution_verified": true}
				fields["watchdog"] = map[string]any{"state": "observing", "observation": map[string]any{"current": true, "last_sample": sample}}
				if read()["progress"].(map[string]any)["phase"] != "host_checks" {
					t.Fatal("lost the verified watchdog stage")
				}
				sample["run_id"] = "stale"
				if read()["stage"] != nil {
					t.Fatal("used another run's watchdog stage")
				}
			case "blocked":
				if result["next_step"] != tc.next {
					t.Fatal("lost worker guidance")
				}
				for _, sensitive := range []string{private, "glpat-" + strings.Repeat("x", 20), "https://user:example@fixture.invalid"} {
					fields["next_step"] = "Inspect " + sensitive
					if read()["next_step"] != nil {
						t.Fatal("exposed private guidance")
					}
				}
			case "completed":
				host := result["host_finalization"].(map[string]any)
				if host["commit"] != commit || host["branch"] != "ato/task" || host["target_ref"] != "refs/heads/main" || host["target_commit"] != target || host["push_state"] != "pushed" ||
					result["product"].(map[string]any)["commit"] != commit {
					t.Fatal("lost published product or target", result)
				}
			}
			observed.Run.Binding.RunID = "stale"
			result = read()
			if result["stage"] != nil || result["product"] != nil || result["next_step"] != nil || result["host_finalization"] != nil {
				t.Fatal("mixed in another run's status")
			}
		})
	}
}
