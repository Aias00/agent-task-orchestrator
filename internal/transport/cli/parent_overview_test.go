package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

func TestClusterFinalRepairCommands(t *testing.T) {
	parentID := ports.TaskID("task-" + strings.Repeat("1", 32))
	finalID := ports.TaskID("task-" + strings.Repeat("2", 32))
	childID := ports.TaskID("task-" + strings.Repeat("3", 32))
	final := presentation.OverviewMemberStatus{TaskID: finalID}
	var out bytes.Buffer
	writeFinalRepair(&out, parentID, presentation.FinalRepairGuidance{
		Kind: "checks_failed", Final: final, CanRecheck: true,
		Evidence: presentation.ParentEvidenceLink{TaskID: finalID, Section: ports.EvidenceChecks},
		Failures: []presentation.FinalRepairFailure{{Candidates: []presentation.FinalRepairCandidate{{
			Member: presentation.OverviewMemberStatus{TaskID: childID}, CanResume: true, CanAddInput: true,
		}}}},
	}, true)
	writeFinalRepair(&out, parentID, presentation.FinalRepairGuidance{
		Kind: "integration_conflict", Final: final, CanResolve: true,
		Evidence: presentation.ParentEvidenceLink{TaskID: finalID, Section: ports.EvidenceManifest},
	}, true)
	writeFinalRepair(&out, parentID, presentation.FinalRepairGuidance{
		Kind: "review_changes_requested", Final: final, ReviewState: "current", ReviewID: 23,
		Evidence:      presentation.ParentEvidenceLink{TaskID: finalID, Section: ports.EvidenceReviews},
		ReviewSection: ports.ReviewFindings,
	}, true)
	wantKeys := map[ports.Operation]string{
		ports.OpResume: "RESUME_REQUEST_ID", ports.OpInputAdd: "INPUT_ADD_REQUEST_ID",
		ports.OpRecheck: "RECHECK_REQUEST_ID", ports.OpResolve: "RESOLVE_REQUEST_ID",
	}
	for _, line := range strings.Split(out.String(), "\n") {
		_, command, found := strings.Cut(line, "ato cluster ")
		if !found {
			continue
		}
		head, quoted, hasText := strings.Cut(command, " --text '")
		fields := strings.Fields(head)
		op := ports.Operation(strings.ReplaceAll(fields[0], "-", "_"))
		args := map[string]any{}
		for i := 1; i+1 < len(fields); i += 2 {
			flag := strings.ReplaceAll(strings.TrimPrefix(fields[i], "--"), "-", "_")
			if flag != "config" {
				args[flag] = fields[i+1]
			}
		}
		if hasText {
			args["text"] = strings.TrimSuffix(quoted, "'")
		}
		if op == ports.OpResolve && args["commit"] == "COMMIT" {
			args["commit"] = strings.Repeat("a", 40)
		}
		if key, mutation := wantKeys[op]; mutation {
			if args["request_id"] != key {
				t.Fatalf("%s use of request key, want %s: %q", op, key, line)
			}
			delete(wantKeys, op)
		}
		if _, err := validate.ClusterArguments(op, args); err != nil {
			t.Fatalf("rendered cluster command fails validation: %q: %v", line, err)
		}
	}
	if len(wantKeys) != 0 || !strings.Contains(out.String(), "Reuse the ID and arguments when retrying the same operation") {
		t.Fatalf("missing commands or retry guidance: %s", out.String())
	}
}

type overviewAuthority struct {
	cluster.ServiceAuthority
	snapshot ports.ParentSnapshot
}

func (a overviewAuthority) Parent(_ context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	if id != a.snapshot.Task.ID {
		return ports.ParentSnapshot{}, contract.Error(ports.ErrNotFound, nil)
	}
	return a.snapshot, nil
}

func (a overviewAuthority) ResolveMember(_ context.Context, id ports.TaskID) (*ports.TaskBinding, error) {
	for _, child := range a.snapshot.Children {
		if child.Task.ID == id {
			return &child.Task, nil
		}
	}
	if a.snapshot.Final.Task.ID == id {
		return &a.snapshot.Final.Task, nil
	}
	return nil, nil
}

func (a overviewAuthority) ParentCommandHistory(context.Context, ports.TaskID, ports.InputPage) (ports.Page[ports.ParentCommand], error) {
	return ports.Page[ports.ParentCommand]{}, nil
}

func (a overviewAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return nil, nil
}

func TestParentOverviewStatus(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	ctx := context.Background()
	id := ports.TaskID("task-00000000000000000000000000000001")
	repo := ports.Repository{Alias: "demo", Root: filepath.Join(root, "demo"), Key: "demo"}
	member := func(suffix, name, state, document string) ports.ChildSnapshot {
		taskID := ports.TaskID("task-0000000000000000000000000000000" + suffix)
		return ports.ChildSnapshot{Task: ports.TaskBinding{ID: taskID, ParentID: &id, ChildName: name, Kind: ports.ChildTask,
			Repository: repo}, State: state, Document: json.RawMessage(document)}
	}
	storage := member("2", "storage-adapter", "blocked", `{"error":"INPUT_PENDING","private":"secret"}`)
	covered := ports.Revision(1)
	storage.Input = ports.InputProgress{Stored: 2, Covered: &covered, Pending: true}
	cli := member("3", "cli-update", "running", `{}`)
	integration := member("4", "integration-tests", "pending", `{"blocked_by":["storage-adapter","cli-update"]}`)
	human := member("5", "manual-check", "awaiting_acceptance", `{}`)
	unknown := member("6", "unobserved", "unknown", `{}`)
	final := member("7", "__final__", "pending", `{}`)
	final.Task.Kind = ports.FinalTask
	snapshot := ports.ParentSnapshot{
		Task: ports.TaskBinding{ID: id, Kind: ports.ParentTask, Owner: "reader", Repository: repo},
		Definition: ports.ParentDefinition{MaxParallel: 2, Children: []ports.ChildDefinition{
			{Name: storage.Task.ChildName}, {Name: cli.Task.ChildName},
			{Name: integration.Task.ChildName, DependsOn: []string{storage.Task.ChildName, cli.Task.ChildName}},
			{Name: human.Task.ChildName}, {Name: unknown.Task.ChildName},
		}},
		Children: []ports.ChildSnapshot{storage, cli, integration, human, unknown}, Final: final,
		Status: "running", Updated: time.Unix(123, 0),
	}
	localAuthority := overviewAuthority{snapshot: snapshot}
	trust := host.LocalTrust{Parents: localAuthority}
	local := &host.LocalQueries{Auth: trust, Parent: &application.ParentCommands{Service: parent.Service{Authority: localAuthority, Auth: trust}}}
	localGateway := &gateway.Gateway{Backend: gateway.Backend{Queries: local, Authorizer: trust, Projector: presentation.New()}}

	var stdout, stderr bytes.Buffer
	opts := Options{Gateway: localGateway, Out: &stdout, Err: &stderr}
	if code := Run(ctx, opts, []string{"status", string(id), "--overview"}); code != 0 {
		t.Fatalf("overview exit %d, stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	table := stdout.String()
	for _, want := range []string{
		string(id) + "  running", "1 running, 1 blocked, 1 waiting on deps, 1 waiting on human, 1 unknown",
		"Checkpoint 1970-01-01T00:02:03Z · control epoch 0", "Graph slots occupied 2/2 at checkpoint",
		"Wait: input pending", "Input revisions: stored 2, selected ?, prepared ?, covered 1",
		"storage-adapter", string(storage.Task.ID), "INPUT_PENDING", "inspect evidence / controller",
		"cli-update", "integration-tests", "storage-adapter, cli-update", "Final verifier",
	} {
		if !strings.Contains(table, want) {
			t.Errorf("overview table lacks %q:\n%s", want, table)
		}
	}

	stdout.Reset()
	if code := Run(ctx, opts, []string{"status", string(id)}); code != 0 {
		t.Fatalf("default status exit %d: %s", code, &stdout)
	}
	checkOverviewLegacyStatus(t, stdout.Bytes(), true)
	args := map[string]any{"task_id": string(id), "overview": true}
	if res := localGateway.Call(ctx, auth.LocalCaller(), ports.OpStatus, map[string]any{"task_id": string(id), "child_task_id": string(cli.Task.ID), "overview": true}); res.OK || res.Error.Code != ports.ErrUsage {
		t.Fatalf("overview accepted a child selector: %+v", res)
	}
	localView := decodeOverview(t, localGateway.Call(ctx, auth.LocalCaller(), ports.OpStatus, args))
	if localView.ChildCount != 5 || !maps.Equal(localView.Counts, map[string]int{
		"running": 1, "blocked": 1, "waiting_dependencies": 1, "waiting_human": 1, "unknown": 1,
	}) || localView.FinalAcceptance == nil || localView.FinalAcceptance.TaskID != final.Task.ID {
		t.Fatalf("wrong child/final counts: %+v", localView)
	}
	blocked, running, waiting, awaiting, missing := localView.Children[0], localView.Children[1], localView.Children[2], localView.Children[3], localView.Children[4]
	if blocked.Status != "blocked" || blocked.Reason != "INPUT_PENDING" || blocked.Responsible != "controller" ||
		running.Status != "running" || running.Reason != "" ||
		waiting.Status != "pending" || waiting.Category != "waiting_dependencies" ||
		!reflect.DeepEqual(waiting.WaitingFor, []presentation.OverviewMemberStatus{blocked.OverviewMemberStatus, running.OverviewMemberStatus}) ||
		awaiting.Responsible != "human" || len(awaiting.NextActions) != 1 || awaiting.NextActions[0].Operation != "accept" ||
		missing.Status != "unknown" || missing.Reason != "unknown" || missing.Responsible != "unknown" {
		t.Fatalf("wrong overview rows: %+v", localView.Children)
	}

	node := ports.NodeID("demo-node")
	snapshot.Definition.NodeRepositories = map[ports.NodeID]ports.Repository{node: repo}
	clusterAuthority := overviewAuthority{snapshot: snapshot}
	principal := auth.Principal{Name: "reader", Token: "test-token", Authority: ports.ClusterAuthority, Scopes: map[ports.Scope]bool{ports.ScopeRead: true}}
	grants := cluster.Grants{Authority: clusterAuthority, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
		principal.Name: {Scopes: principal.Scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node: {repo.Alias: true}}},
	}}
	service := cluster.Service{Authority: clusterAuthority, Auth: grants}
	clusterGateway := &gateway.Gateway{Backend: gateway.Backend{Queries: service, Authorizer: grants, Projector: presentation.New()}}
	handler := (&http.Service{Gateway: clusterGateway, Ops: catalog.LocalOperations, Config: auth.Config{
		AllowedHosts: map[string]bool{"example.com": true}, Principals: map[ports.PrincipalID]auth.Principal{principal.Name: principal},
	}}).NewHandler()
	request := httptest.NewRequest("GET", "/api/v1/tasks/"+string(id)+"?overview=true", nil)
	request.Header.Set("Authorization", "Bearer "+principal.Token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var result envelope.Result
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil {
		t.Fatalf("cluster REST overview %d: %s", response.Code, response.Body)
	}
	clusterView := decodeOverview(t, result)
	caller := auth.NetworkCaller(principal, ports.OriginCLI, ports.ClusterAuthority)
	clusterCtx := auth.WithPrincipal(ctx, principal)
	if fromCLI := decodeOverview(t, clusterGateway.Call(clusterCtx, caller, ports.OpStatus, args)); !reflect.DeepEqual(fromCLI, clusterView) {
		t.Fatalf("cluster CLI and REST disagree:\n%+v\n%+v", fromCLI, clusterView)
	}
	if len(clusterView.Children[3].NextActions) != 0 || clusterView.Children[3].NextStep != "unknown" {
		t.Fatalf("read-only caller received an acceptance action: %+v", clusterView.Children[3])
	}
	localView.Children[3] = clusterView.Children[3]
	if !reflect.DeepEqual(localView, clusterView) {
		t.Fatalf("local and cluster disagree:\n%+v\n%+v", localView, clusterView)
	}
	defaultClusterStatus := clusterGateway.Call(clusterCtx, caller, ports.OpStatus, map[string]any{"task_id": string(id)})
	wire, err := json.Marshal(defaultClusterStatus)
	if err != nil {
		t.Fatal(err)
	}
	checkOverviewLegacyStatus(t, wire, false)
}

func decodeOverview(t *testing.T, res envelope.Result) presentation.ParentOverview {
	t.Helper()
	var view presentation.ParentOverview
	if !res.OK || json.Unmarshal(res.Data, &view) != nil || view.Status != "running" || view.Source != "parent_checkpoint" {
		t.Fatalf("invalid parent overview: %+v %s", res.Error, res.Data)
	}
	if strings.Contains(string(res.Data), "secret") {
		t.Fatalf("overview leaked private checkpoint fields: %s", res.Data)
	}
	return view
}

func checkOverviewLegacyStatus(t *testing.T, wire []byte, local bool) {
	t.Helper()
	var res envelope.Result
	var doc map[string]json.RawMessage
	if json.Unmarshal(wire, &res) != nil || !res.OK || res.SchemaVersion != ports.EnvelopeVersion ||
		json.Unmarshal(res.Data, &doc) != nil || string(doc["status"]) != `"running"` ||
		doc["progress"] == nil || doc["children"] == nil || doc["final_acceptance"] == nil ||
		doc["counts"] != nil || doc["overview"] != nil || doc["graph_capacity"] != nil || (doc["parent"] != nil) != local {
		t.Fatalf("default status changed: %s", wire)
	}
}

type overviewSurfaceQueries struct {
	ports.TaskQueries
	parentSnapshot ports.ParentSnapshot
}

func (q overviewSurfaceQueries) Status(context.Context, ports.Caller, ports.StatusRequest) (ports.StatusView, error) {
	p := q.parentSnapshot
	return ports.StatusView{Task: ports.TaskSummary{Task: p.Task, State: p.Status, Updated: p.Updated}, Parent: &p}, nil
}

func (q overviewSurfaceQueries) ActionItems(context.Context, ports.Caller, ports.ActionItemsRequest) (ports.ActionItemsPage, error) {
	return ports.ActionItemsPage{}, nil
}

func TestParentSummaryAcrossStatusAndTaskSurface(t *testing.T) {
	now := time.Now().UTC()
	id := ports.TaskID("task-00000000000000000000000000000021")
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: id, Kind: ports.ParentTask, Owner: "@local"},
		Status: "running", Updated: now}
	gen, count := ports.Generation(1), 2
	run := ports.RunID("run-00000000000000000000000000000001")
	for i, name := range []string{"build", "fixtures", "verify"} {
		childID := ports.TaskID("task-0000000000000000000000000000002" + string(rune('2'+i)))
		sample := ports.WorkerActivity{Task: childID, Run: run, Generation: &gen, At: now, FullRace: &count}
		document, err := json.Marshal(map[string]any{"worker_activity": sample})
		if err != nil {
			t.Fatal(err)
		}
		p.Children = append(p.Children, ports.ChildSnapshot{
			Task:  ports.TaskBinding{ID: childID, ParentID: &id, ChildName: name, Kind: ports.ChildTask, Generation: &gen},
			State: "running", Generation: gen, RunID: &run, Document: document})
	}
	authority := overviewAuthority{snapshot: p}
	trust := host.LocalTrust{Parents: authority}
	g := &gateway.Gateway{Backend: gateway.Backend{Queries: overviewSurfaceQueries{parentSnapshot: p}, Authorizer: trust, Projector: presentation.New()}}
	ctx, c := t.Context(), auth.LocalCaller()
	args := map[string]any{"task_id": string(id)}
	surface := g.Call(ctx, c, ports.OpTaskSurface, args)
	var workbench presentation.TaskSurface
	if !surface.OK || json.Unmarshal(surface.Data, &workbench) != nil {
		t.Fatalf("task surface response: %+v", surface)
	}
	status := g.Call(ctx, c, ports.OpStatus, args)
	var doc struct {
		Summary *presentation.ParentSummary `json:"summary"`
	}
	if !status.OK || json.Unmarshal(status.Data, &doc) != nil {
		t.Fatalf("machine status response: %+v", status)
	}
	if doc.Summary == nil || !reflect.DeepEqual(doc.Summary, workbench.Summary) || doc.Summary.Activity.FullRace != 6 {
		t.Fatalf("status and workbench disagree: %+v / %+v", doc.Summary, workbench.Summary)
	}
	var stdout, stderr bytes.Buffer
	opts := Options{Gateway: g, Out: &stdout, Err: &stderr}
	if code := Run(ctx, opts, []string{"status", string(id), "--overview"}); code != 0 ||
		!strings.Contains(stdout.String(), "6 observed full race commands") ||
		strings.Index(stdout.String(), "6 observed full race commands") > strings.Index(stdout.String(), "CHILD / ID") {
		t.Fatalf("CLI overlooked the shared summary: %s (%d)", stdout.String(), code)
	}
}
