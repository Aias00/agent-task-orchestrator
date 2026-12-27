package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

const (
	rotatedFixture = "syntheticInboxRotationValue"
	lateFixture    = "syntheticInputListRotationValue"
	publicFixture  = "Upstream already emits launchId"
)

type fixtureBlockerPolicy interface {
	RejectWorkerBlockerDetails(ports.JSONDocument) bool
}

type blockerQueries struct {
	ports.TaskQueries
	fixtureBlockerPolicy
	status    func() ports.StatusView
	inbox     func()
	inputList func()
	timeline  *ports.TimelinePage
}

func (q blockerQueries) Status(context.Context, ports.Caller, ports.StatusRequest) (ports.StatusView, error) {
	return q.status(), nil
}

func (q blockerQueries) Inbox(context.Context, ports.Caller, ports.InboxRequest) (ports.Page[ports.Question], error) {
	q.inbox()
	return ports.Page[ports.Question]{}, nil
}

func (q blockerQueries) InputList(context.Context, ports.Caller, ports.InputListRequest) (ports.InputListView, error) {
	q.inputList()
	return ports.InputListView{}, nil
}

func (q blockerQueries) Trace(context.Context, ports.Caller, ports.TraceRequest) (ports.TraceView, error) {
	return ports.TraceView{Timeline: q.timeline}, nil
}

func (q blockerQueries) Evidence(context.Context, ports.Caller, ports.EvidenceRequest) (ports.EvidenceView, error) {
	return ports.EvidenceView{Section: ports.EvidenceTrace, Timeline: q.timeline}, nil
}

type blockerAuthorizer func(ports.Operation)

func (allow blockerAuthorizer) Authorize(_ context.Context, req ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	allow(req.Operation)
	return ports.AuthorizedScope{}, nil
}

func blockerStatus(t *testing.T, binding ports.TaskBinding, run ports.RunID, observation string) ports.StatusView {
	t.Helper()
	details := ports.WorkerBlockerDetails{Version: 1, Category: "missing_interface", Missing: []string{"launchId"},
		Evidence: []ports.WorkerBlockerEvidence{{Path: "internal/bootstrap.go", Observation: observation}},
		Affected: []string{"storage"}, SuggestedOwner: "bootstrap", NextStep: "Map launchId"}
	doc, err := json.Marshal(map[string]any{"worker_blocker": ports.WorkerBlockerReceipt{Source: "worker", Run: run, Event: 11, Details: details}})
	if err != nil {
		t.Fatal(err)
	}
	return ports.StatusView{Task: ports.TaskSummary{Task: binding, State: "blocked"}, Document: doc,
		Run: &ports.RunRecord{Binding: ports.RunBinding{Task: binding, RunID: run}, State: ports.RunSettled}}
}

func blockerParent(t *testing.T, private string) ports.StatusView {
	t.Helper()
	root := ports.TaskBinding{ID: "task-00000000000000000000000000000001", Kind: ports.ParentTask}
	snapshot := &ports.ParentSnapshot{Task: root, Status: "blocked"}
	generation := ports.Generation(2)
	for i, observation := range []string{private, publicFixture, lateFixture} {
		id := ports.TaskID("task-0000000000000000000000000000000" + string(rune('2'+i)))
		run := ports.RunID("run-0000000000000000000000000000000" + string(rune('2'+i)))
		binding := ports.TaskBinding{ID: id, Kind: ports.ChildTask, ParentID: &root.ID, Generation: &generation}
		if i == 2 {
			binding.Kind = ports.FinalTask
		}
		view := blockerStatus(t, binding, run, observation)
		member := ports.ChildSnapshot{Task: binding, Generation: generation, State: "blocked", RunID: &run, Observation: &view}
		if i == 2 {
			snapshot.Final = member
		} else {
			snapshot.Children = append(snapshot.Children, member)
		}
	}
	return ports.StatusView{Task: ports.TaskSummary{Task: root, State: "blocked"}, Parent: snapshot}
}

func blockerConfig(value string) auth.Config {
	return auth.Config{Principals: map[ports.PrincipalID]auth.Principal{"fixture": {Token: value}}}
}

func TestDetailedTaskSurfaceRechecksWorkerBlockersAfterInbox(t *testing.T) {
	for _, backend := range []string{"local", "cluster"} {
		t.Run(backend, func(t *testing.T) {
			store := auth.NewConfigStore(blockerConfig("syntheticInitialValue"))
			protected := func() []string { return store.Current().ProtectedTokens() }
			var policy fixtureBlockerPolicy = &host.LocalQueries{App: &application.Local{RejectMaterial: func(raw []byte) bool {
				return !bytes.Equal(provider.Redact(raw, protected()), raw)
			}}}
			caller := auth.LocalCaller()
			ctx := t.Context()
			if backend == "cluster" {
				policy = cluster.Service{CurrentProtectedValues: protected}
				caller = ports.Caller{Principal: "fixture", Authority: ports.ClusterAuthority, Origin: ports.OriginREST}
				ctx = auth.WithPrincipal(ctx, auth.Principal{Name: "fixture", Authority: ports.ClusterAuthority,
					Scopes: map[ports.Scope]bool{ports.ScopeRead: true}})
			}
			view := blockerParent(t, rotatedFixture)
			stage := 0
			q := blockerQueries{fixtureBlockerPolicy: policy, status: func() ports.StatusView {
				if stage != 0 {
					t.Fatal("status was read out of order")
				}
				stage++
				return view
			}, inbox: func() {
				if stage != 1 {
					t.Fatal("inbox was read out of order")
				}
				stage++
				store.Swap(blockerConfig(rotatedFixture))
			}, inputList: func() {
				if stage != 2 {
					t.Fatal("input list was read out of order")
				}
				stage++
				store.Swap(blockerConfig(lateFixture))
			}}
			g := gateway.Gateway{Backend: gateway.Backend{Queries: q, Authorizer: blockerAuthorizer(func(ports.Operation) {}), Projector: presentation.New()}}
			result := g.Call(ctx, caller, ports.OpTaskSurface, map[string]any{"task_id": string(view.Task.Task.ID), "details": true})
			var out presentation.TaskSurface
			if stage != 3 || !result.OK || json.Unmarshal(result.Data, &out) != nil || out.Details == nil || len(out.Members) != 3 {
				t.Fatalf("expected the full detailed surface, got %+v", result.Error)
			}
			if bytes.Contains(result.Data, []byte(rotatedFixture)) || bytes.Contains(result.Data, []byte(lateFixture)) ||
				out.Members[0].WorkerBlocker != nil || out.Members[2].WorkerBlocker != nil {
				t.Fatal("final surface exposed a newly protected diagnostic")
			}
			public := out.Members[1].WorkerBlocker
			want := presentation.WorkerBlocker(*view.Parent.Children[1].Observation)
			got, _ := json.Marshal(public)
			expected, _ := json.Marshal(want)
			if public == nil || !bytes.Equal(got, expected) || out.Members[0].Status != "blocked" || out.Members[0].Run == nil {
				t.Fatal("public diagnostic or bound task state was lost")
			}
		})
	}
}

func TestParentStatusRechecksBothProjectedWorkerBlockerCopies(t *testing.T) {
	store := auth.NewConfigStore(blockerConfig("syntheticInitialValue"))
	policy := cluster.Service{CurrentProtectedValues: func() []string { return store.Current().ProtectedTokens() }}
	view := blockerParent(t, rotatedFixture)
	g := gateway.Gateway{Backend: gateway.Backend{Projector: presentation.New(),
		Queries: blockerQueries{fixtureBlockerPolicy: policy, status: func() ports.StatusView { return view }},
		Authorizer: blockerAuthorizer(func(op ports.Operation) {
			if op == ports.OpEvidence {
				// The parent summary authorizes its link after status was projected.
				store.Swap(blockerConfig(rotatedFixture))
			}
		}),
	}}
	raw := g.Call(t.Context(), auth.LocalCaller(), ports.OpStatus, map[string]any{"task_id": string(view.Task.Task.ID)})
	if !raw.OK || bytes.Contains(raw.Data, []byte(rotatedFixture)) || bytes.Count(raw.Data, []byte(publicFixture)) != 2 {
		t.Fatal("parent status did not protect both copies while retaining the public diagnostic")
	}
}

type blockerIngress struct {
	ports.IngressStore
	finish func()
}

func (i blockerIngress) StartIngress(context.Context, ports.IngressAttempt) error { return nil }

func (i blockerIngress) FinishIngress(context.Context, ports.IngressAttempt) error {
	i.finish()
	return nil
}

func TestTimelineRechecksListedAndExactWorkerBlockerAfterIngress(t *testing.T) {
	for _, op := range []ports.Operation{ports.OpTrace, ports.OpEvidence} {
		t.Run(string(op), func(t *testing.T) {
			store := auth.NewConfigStore(blockerConfig("syntheticInitialValue"))
			policy := cluster.Service{CurrentProtectedValues: func() []string { return store.Current().ProtectedTokens() }}
			binding := ports.TaskBinding{ID: "task-00000000000000000000000000000001", Kind: ports.StandaloneTask}
			run := ports.RunID("run-00000000000000000000000000000001")
			private := presentation.WorkerBlocker(blockerStatus(t, binding, run, rotatedFixture))
			public := presentation.WorkerBlocker(blockerStatus(t, binding, run, publicFixture))
			private.Event++
			finish := func(receipt *ports.WorkerBlockerReceipt) ports.TimelineEvent {
				return ports.TimelineEvent{ID: receipt.Event, Kind: "worker_finished", RunID: &run, WorkerBlocker: receipt}
			}
			exact := finish(private)
			page := &ports.TimelinePage{Version: ports.TimelineVersion, TaskID: binding.ID, RunID: &run,
				Events: []ports.TimelineEvent{finish(public), exact}, Event: &exact}
			g := gateway.Gateway{Backend: gateway.Backend{Projector: presentation.New(),
				Queries: blockerQueries{fixtureBlockerPolicy: policy, timeline: page},
				Ingress: blockerIngress{finish: func() { store.Swap(blockerConfig(rotatedFixture)) }},
			}}
			args := map[string]any{"task_id": string(binding.ID), "run_id": string(run), "event_id": int64(exact.ID)}
			if op == ports.OpEvidence {
				args["section"] = "trace"
			}
			result := g.Call(t.Context(), auth.LocalCaller(), op, args)
			var out ports.TimelinePage
			if !result.OK || json.Unmarshal(result.Data, &out) != nil || len(out.Events) != 2 || out.Event == nil {
				t.Fatalf("expected the complete timeline, got %+v", result.Error)
			}
			if bytes.Contains(result.Data, []byte(rotatedFixture)) || out.Event.WorkerBlocker != nil || out.Events[1].WorkerBlocker != nil ||
				!bytes.Contains(result.Data, []byte(publicFixture)) || out.Events[0].WorkerBlocker == nil || out.Event.ID != exact.ID {
				t.Fatal("final timeline lost public evidence or exposed a newly protected diagnostic")
			}
		})
	}
}
