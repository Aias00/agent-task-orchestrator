package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
)

// Only persistence and node RPC are synthetic. REST, Gateway, Grants, cluster.Service and its
// checkpoint / action-item projections run as they do on a controller.
type unifiedAuthority struct {
	cluster.ServiceAuthority
	row    ports.ClusterTask
	parent *ports.ParentSnapshot
	inputs ports.ParentAuthority
}

type unifiedNode struct {
	ports.NodeRPC
	missing bool
}

func (unifiedNode) Health(context.Context, ports.NodeBinding) (ports.NodeObservation, error) {
	return ports.NodeObservation{}, contract.Error(ports.ErrNodeUnavailable, nil)
}

func (n unifiedNode) Evidence(_ context.Context, _ ports.NodeBinding, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	if n.missing && req.Operation == ports.OpInbox {
		return ports.NodeEvidence{}, contract.Error(ports.ErrNotFound, nil)
	}
	if req.Operation != ports.OpInbox || req.TaskID != taskTwo {
		return ports.NodeEvidence{}, contract.Error(ports.ErrNodeUnavailable, nil)
	}
	total := int64(1)
	return ports.NodeEvidence{Inbox: &ports.Page[ports.Question]{Items: []ports.Question{{
		ID: "request-00000000000000000000000000000005", TaskID: taskOne, Kind: "question", Text: "Public decision?",
	}}, InboxTotal: &total}}, nil
}

func (a unifiedAuthority) Health(context.Context, ports.Caller) (ports.HealthView, error) {
	return ports.HealthView{Authority: ports.ClusterAuthority, Cluster: &a.row.Placement.Node.Cluster, Status: "ready"}, nil
}

func (a unifiedAuthority) ClusterTasks(_ context.Context, q ports.ListRequest) ([]ports.ClusterTask, error) {
	if a.row.Task.ID == "" || q.Cursor != nil && a.row.Task.ID <= *q.Cursor || q.Repo != nil && *q.Repo != a.row.Placement.Repo ||
		q.Node != nil && *q.Node != a.row.Placement.Node.Node {
		return nil, nil
	}
	return []ports.ClusterTask{a.row}, nil
}

func (a unifiedAuthority) ClusterTask(_ context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	if id != a.row.Task.ID {
		return ports.ClusterTask{}, contract.Error(ports.ErrNotFound, nil)
	}
	return a.row, nil
}

func (a unifiedAuthority) ResolveMember(_ context.Context, id ports.TaskID) (*ports.TaskBinding, error) {
	if a.parent != nil && id == a.parent.Children[0].Task.ID {
		return &a.parent.Children[0].Task, nil
	}
	return nil, nil
}
func (a unifiedAuthority) Parent(_ context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	if a.parent != nil && id == a.parent.Task.ID {
		return *a.parent, nil
	}
	return ports.ParentSnapshot{}, contract.Error(ports.ErrNotFound, nil)
}
func (a unifiedAuthority) ReadParentInputs(ctx context.Context, b ports.TaskBinding) ([]ports.InputRecord, error) {
	return a.inputs.ReadParentInputs(ctx, b)
}
func (a unifiedAuthority) ParentIDs(_ context.Context, cursor *ports.TaskID, _ int) ([]ports.TaskID, error) {
	if a.parent != nil && (cursor == nil || *cursor < a.parent.Task.ID) {
		return []ports.TaskID{a.parent.Task.ID}, nil
	}
	return nil, nil
}
func (unifiedAuthority) ParentCommandHistory(context.Context, ports.TaskID, ports.InputPage) (ports.Page[ports.ParentCommand], error) {
	return ports.Page[ports.ParentCommand]{}, nil
}
func (unifiedAuthority) CommandHistory(context.Context, ports.TaskID, ports.InputPage) (ports.Page[ports.CommandRecord], error) {
	return ports.Page[ports.CommandRecord]{}, nil
}
func (a unifiedAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return []ports.NodeObservation{{Binding: a.row.Placement.Node, Current: true, Ready: true, Repositories: []ports.RepoAlias{a.row.Placement.Repo}}}, nil
}

func unifiedController(t *testing.T, root string, id ports.ClusterID, site ports.NodeID, missing bool, extra ...ports.RepoAlias) (*httptest.Server, string) {
	t.Helper()
	node := ports.NodeBinding{Cluster: id, Node: site, Instance: "fixture-instance"}
	old := time.Now().UTC().Add(-time.Hour)
	doc := json.RawMessage(`{"status":"waiting_input","pending":[{"request_id":"request-00000000000000000000000000000005","question":"private-node-question"}]}`)
	if id == "multi" {
		doc = json.RawMessage(`{"status":"waiting_input","pending":[{"request_id":"request-00000000000000000000000000000005"},{"request_id":"request-00000000000000000000000000000006"}]}`)
	}
	a := unifiedAuthority{row: ports.ClusterTask{
		Task:      ports.TaskBinding{ID: taskTwo, Kind: ports.StandaloneTask, Repository: ports.Repository{Alias: "demo"}},
		Placement: ports.Placement{Node: node, Repo: "demo", LocalTaskID: taskOne},
		Status:    "waiting_input", ObservedAt: &old, Snapshot: &ports.StatusView{Document: doc},
	}}
	return serveUnifiedController(t, root, a, unifiedNode{missing: missing}, extra...)
}

func serveUnifiedController(t *testing.T, root string, a unifiedAuthority, rpc unifiedNode, extra ...ports.RepoAlias) (*httptest.Server, string) {
	t.Helper()
	id, site := a.row.Placement.Node.Cluster, a.row.Placement.Node.Node
	read := map[ports.Scope]bool{ports.ScopeRead: true}
	grants := cluster.Grants{Authority: a, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
		"reader": {Scopes: read, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{site: {"demo": true}}},
		"peer":   {Scopes: read, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{site: {"demo": true}}},
		"hidden": {Scopes: read, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{site: {"other": true}}},
	}}
	for _, alias := range extra {
		grants.Principals["reader"].Repositories[site][alias] = true
	}
	svc := cluster.Service{Authority: a, Index: a, Auth: grants, NodesRPC: rpc, RPCTimeout: time.Second}
	server := httptest.NewUnstartedServer(nil)
	cfg := auth.Config{Principals: map[ports.PrincipalID]auth.Principal{}, AllowedHosts: map[string]bool{server.Listener.Addr().String(): true}, MaxBodyBytes: 1 << 20}
	for name, g := range grants.Principals {
		cfg.Principals[name] = auth.Principal{Name: name, Authority: ports.ClusterAuthority, Scopes: g.Scopes, Token: "synthetic-" + string(name) + strings.Repeat("0", 32)}
	}
	server.Config.Handler = (&rest.Service{Config: cfg, Gateway: host.NewClusterGateway(svc, ports.InsightPricing{}, nil), Ops: catalog.ServerOperations(ports.ClusterAuthority, false)}).NewHandler()
	server.StartTLS()
	t.Cleanup(server.Close)
	ca := filepath.Join(root, string(id)+".pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", cfg.Principals["reader"].Token)
	file := filepath.Join(root, string(id)+".json")
	must(t, os.WriteFile(file, []byte(jsonText(t, map[string]any{"local": "desk", "clusters": []any{map[string]any{
		"id": id, "origin": server.URL, "ca_file": ca, "token_env": "ATO_SERVER_TOKEN_FIXTURE",
	}}})), 0600))
	return server, file
}

func TestUnifiedSources(t *testing.T) {
	t.Run("overview project grants", testSourceOverviewGrants)
	t.Run("ledger replacement", testSourceLedgerReplacement)
	t.Run("controller activity", testSourceControllerActivity)
	t.Run("operator credentials and config alias", testSourceOperator)
	t.Run("origin and redirect isolation", testSourceOrigin)
	t.Run("executor observation", testSourceExecutor)
	t.Run("legacy questions", testSourceLegacyQuestions)
	t.Run("parent stop time", testSourceParentStopTime)
	t.Run("local open failure", testSourceLocalFailure)
	t.Run("node namespace pagination", testSourceNodePages)
	t.Run("controller member lookup", testSourceControllerMember)
	t.Run("workflow mirror", testSourceMirror)
	f := newLocal(t)
	f.queries.Layout.TasksDB = f.path
	f.seed(t, taskOne, runTwo, f.repo)
	_, err := f.store.OpenQuestion(f.ctx, ports.Question{TaskID: taskOne, Kind: "question", Text: "private-local-question"}, nil)
	must(t, err)
	server, file := unifiedController(t, f.root, "team", "east", false)
	call := func(want ports.ErrorCode, argv ...string) json.RawMessage {
		t.Helper()
		res := cliReply(t, f.ctx, cli.Options{Gateway: f.gw}, argv...)
		requireReply(t, res, want)
		public := jsonText(t, res)
		if strings.Contains(public, "synthetic-") || strings.Contains(public, server.URL) || strings.Contains(public, file) {
			t.Fatal("source credentials or URL exposed")
		}
		return res.Data
	}
	t.Setenv("ATO_SOURCES_FILE", "")
	legacy := call("", "list")
	if strings.Contains(string(legacy), "task_source") || strings.Contains(string(legacy), string(taskTwo)) {
		t.Fatalf("legacy list changed: %s", legacy)
	}
	t.Setenv("ATO_SOURCES_FILE", file)
	t.Setenv("ATO_HOME", f.root)
	original, err := os.ReadFile(file)
	must(t, err)
	for _, bad := range []string{
		strings.Replace(string(original), server.URL, "http://untrusted.invalid", 1),
		strings.Replace(string(original), server.URL, server.URL+"/other", 1),
		strings.Replace(string(original), `"team"`, `"desk"`, 1),
		strings.Replace(string(original), `"token_env"`, `"token":"private","token_env"`, 1),
	} {
		must(t, os.WriteFile(file, []byte(bad), 0600))
		call(ports.ErrInvalidServerConfig, "list")
	}
	wrongID := strings.Replace(string(original), `"team"`, `"different"`, 1)
	must(t, os.WriteFile(file, []byte(wrongID), 0600))
	call(ports.ErrBindingChanged, "list", "--source", "different")
	must(t, os.WriteFile(file, original, 0600))
	for _, argv := range [][]string{{"list"}, {"status", string(taskOne)}, {"inbox", string(taskOne)}, {"inbox", "--aggregate"}} {
		response := cliReply(t, f.ctx, cli.Options{}, argv...)
		requireReply(t, response, "")
		if !strings.Contains(string(response.Data), "desk:"+string(taskOne)) {
			t.Fatalf("read-only startup %v: %s", argv, response.Data)
		}
	}
	requireReply(t, cliReply(t, f.ctx, cli.Options{}, "inbox"), "")
	t.Run("parent product evidence", testSourceParentEvidence)
	t.Run("standalone status evidence", testSourceStatusEvidence)
	type row struct {
		Ref          string `json:"task_ref"`
		Dependencies []struct {
			ID  string `json:"task_id"`
			Ref string `json:"task_ref"`
		} `json:"dependencies"`
		Parent    string `json:"parent_task_ref"`
		Source    string `json:"task_source"`
		Freshness string `json:"freshness"`
	}
	type page struct {
		Tasks   []row  `json:"tasks"`
		Items   []row  `json:"items"`
		Gaps    []row  `json:"missing_sources"`
		More    bool   `json:"has_more"`
		Next    string `json:"next_cursor"`
		Partial bool   `json:"partial"`
		Errors  []struct {
			Code ports.ErrorCode `json:"code"`
		} `json:"source_errors"`
	}
	list := func(flags ...string) page {
		t.Helper()
		return decode[page](t, call("", append([]string{"list"}, flags...)...))
	}
	desk, team := "desk:"+string(taskOne), "team:"+string(taskTwo)
	all := list()
	if len(all.Tasks) != 2 || all.Tasks[0].Ref != desk || all.Tasks[1].Ref != team || all.Partial {
		t.Fatalf("unified list: %+v", all)
	}
	first := list("--limit", "1")
	last := list("--cursor", first.Next, "--limit", "1")
	if !first.More || len(first.Tasks) != 1 || first.Tasks[0].Ref != desk || last.More || len(last.Tasks) != 1 || last.Tasks[0].Ref != team {
		t.Fatalf("list pages: %+v %+v", first, last)
	}
	call(ports.ErrStaleRequest, "list", "--cursor", first.Next, "--repo", "@demo")
	call(ports.ErrUsage, "list", "--limit", "0")
	call(ports.ErrUsage, "list", "--repo", "@demo", "--source", "https://untrusted.invalid")
	call(ports.ErrUsage, "list", "--repo", f.root, "--source", "team")
	if data := call("", "list", "--source", "team", "--repo", "@demo"); !strings.Contains(string(data), team) || strings.Contains(string(data), desk) {
		t.Fatalf("qualified alias: %s", data)
	}
	if r := list("--repo", "@other"); len(r.Tasks) != 0 {
		t.Fatalf("repo filter ignored: %+v", r)
	}
	if status := call("", "status", string(taskTwo)); !strings.Contains(string(status), team) || !strings.Contains(string(status), "cluster_snapshot") || !strings.Contains(string(status), `"verified":false`) {
		t.Fatalf("cluster status: %s", status)
	}
	if status := call("", "status", desk); !strings.Contains(string(status), desk) {
		t.Fatalf("local status: %s", status)
	}
	inbox := func(flags ...string) page {
		t.Helper()
		return decode[page](t, call("", append([]string{"inbox", "--aggregate"}, flags...)...))
	}
	open := inbox("--limit", "1")
	next := inbox("--cursor", open.Next)
	if only := inbox("--node", "east"); len(only.Items) != 1 || only.Items[0].Ref != team {
		t.Fatalf("node filter: %+v", only)
	}
	if !open.More || len(open.Items) != 1 || open.Items[0].Ref != desk || len(next.Items) != 1 || next.Items[0].Ref != team ||
		next.Items[0].Freshness != "last_known" || len(next.Gaps) != 1 || next.Gaps[0].Source != "team" || !next.Partial {
		t.Fatalf("stale action projection: %+v %+v", open, next)
	}
	t.Run("grant change with identical observations", func(t *testing.T) {
		_, rotated := unifiedController(t, t.TempDir(), "team", "east", false, "empty")
		t.Setenv("ATO_SOURCES_FILE", rotated)
		requireReply(t, cliReply(t, f.ctx, cli.Options{Gateway: f.gw}, "inbox", "--aggregate", "--cursor", open.Next), ports.ErrStaleRequest)
	})
	t.Run("filtered list grant changes", func(t *testing.T) {
		// The controller returns success even when row authorization
		// filters every task. Its first task has not yet been consumed.
		more := list("--repo", "@demo", "--limit", "1")
		if more.Next == "" || len(more.Tasks) != 1 || more.Tasks[0].Ref != desk {
			t.Fatalf("filtered first page: %+v", more)
		}
		continuation := []string{"list", "--repo", "@demo", "--cursor", more.Next}
		if last := decode[page](t, call("", continuation...)); len(last.Tasks) != 1 || last.Tasks[0].Ref != team {
			t.Fatalf("filtered second page: %+v", last)
		}
		t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "synthetic-hidden"+strings.Repeat("0", 32))
		call(ports.ErrStaleRequest, continuation...)
		t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "synthetic-peer"+strings.Repeat("0", 32))
		call(ports.ErrStaleRequest, continuation...)
		_, rotated := unifiedController(t, t.TempDir(), "team", "east", false, "empty")
		t.Setenv("ATO_SOURCES_FILE", rotated)
		call(ports.ErrStaleRequest, continuation...)
	})
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "synthetic-peer"+strings.Repeat("0", 32))
	if peer := inbox(); len(peer.Items) != 2 || peer.Items[0].Ref != desk || peer.Items[1].Ref != team {
		t.Fatalf("expected identical visible rows: %+v", peer)
	}
	call(ports.ErrStaleRequest, "inbox", "--aggregate", "--cursor", open.Next)
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "synthetic-hidden"+strings.Repeat("0", 32))
	if hidden := list(); len(hidden.Tasks) != 1 || hidden.Tasks[0].Ref != desk || hidden.Partial {
		t.Fatalf("hidden repo: %+v", hidden)
	}
	call(ports.ErrNotFound, "status", team)
	call(ports.ErrStaleRequest, "inbox", "--aggregate", "--cursor", open.Next)
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "synthetic-denied"+strings.Repeat("0", 32))
	if denied := list(); len(denied.Tasks) != 1 || !denied.Partial || len(denied.Errors) != 1 || denied.Errors[0].Code != ports.ErrAuthRequired {
		t.Fatalf("denied: %+v", denied)
	}
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "synthetic-reader"+strings.Repeat("0", 32))

	f.seed(t, taskTwo, "", f.repo)
	t.Run("filtered list newly granted repository", func(t *testing.T) {
		t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "synthetic-hidden"+strings.Repeat("0", 32))
		first := list("--repo", "@demo", "--limit", "1")
		if first.Next == "" || len(first.Tasks) != 1 || first.Tasks[0].Ref != desk || first.Partial {
			t.Fatalf("hidden controller should contribute an authorized empty page: %+v", first)
		}
		if last := list("--repo", "@demo", "--cursor", first.Next); len(last.Tasks) != 1 || last.Tasks[0].Ref != "desk:"+string(taskTwo) {
			t.Fatalf("unauthorized controller task: %+v", last)
		}
		t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "synthetic-reader"+strings.Repeat("0", 32))
		call(ports.ErrStaleRequest, "list", "--repo", "@demo", "--cursor", first.Next)
	})
	tie := list("--limit", "1", "--cursor", first.Next)
	if len(tie.Tasks) != 1 || !tie.More || tie.Tasks[0].Ref != "desk:"+string(taskTwo) {
		t.Fatalf("first equal ID: %+v", tie)
	}
	if after := list("--limit", "1", "--cursor", tie.Next); len(after.Tasks) != 1 || after.Tasks[0].Ref != team || after.More {
		t.Fatalf("second equal ID: %+v", after)
	}
	call(ports.ErrTaskIDCollision, "status", string(taskTwo))
	call(ports.ErrTaskIDCollision, "inbox", string(taskTwo))
	t.Run("missing worker evidence", func(t *testing.T) {
		_, missing := unifiedController(t, f.root, "pending", "east", true)
		t.Setenv("ATO_SOURCES_FILE", missing)
		requireReply(t, cliReply(t, f.ctx, cli.Options{}, "inbox", string(taskTwo)), ports.ErrTaskIDCollision)
		requireReply(t, cliReply(t, f.ctx, cli.Options{}, "inbox", "pending:"+string(taskTwo)), ports.ErrNotFound)
	})
	if answer := call("", "inbox", team); !strings.Contains(string(answer), "Public decision?") || strings.Contains(string(answer), string(taskOne)) || !strings.Contains(string(answer), team) {
		t.Fatalf("cluster member identity: %s", answer)
	}
	call("", "status", string(taskTwo), "--source", "team")
	call(ports.ErrUsage, "status", team, "--source", "desk")
	call(ports.ErrUsage, "list", "--source", server.URL)
	if dup := list(); len(dup.Tasks) != 3 || dup.Tasks[1].Ref != "desk:"+string(taskTwo) || dup.Tasks[2].Ref != team {
		t.Fatalf("lost independent authorities: %+v", dup)
	}
	f.app.NodeStore = true
	if worker := list(); len(worker.Tasks) != 1 || worker.Tasks[0].Ref != team {
		t.Fatalf("replica was listed: %+v", worker)
	}
	f.app.NodeStore = false
	replica, err := f.store.OpenQuestion(f.ctx, ports.Question{TaskID: taskTwo, Kind: "question", Text: "private-replica-question"}, nil)
	must(t, err)
	fixtureSQL(t, f, "UPDATE tasks SET origin_kind='cluster' WHERE id=?", taskTwo)
	checkGlobal := func(t *testing.T) {
		t.Helper()
		t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "synthetic-hidden"+strings.Repeat("0", 32))
		res := cliReply(t, f.ctx, cli.Options{}, "inbox", "--limit", "1")
		requireReply(t, res, "")
		doc := decode[map[string]any](t, res.Data)
		if doc["count"] != float64(1) || doc["next_cursor"] != nil || !strings.Contains(string(res.Data), "private-local-question") ||
			strings.Contains(string(res.Data), replica.Text) || strings.Contains(string(res.Data), string(replica.ID)) || strings.Contains(string(res.Data), string(taskTwo)) {
			t.Fatalf("replica affected the global page: %s", res.Data)
		}
	}
	t.Run("global before parent initialization", checkGlobal)
	if views := list(); len(views.Tasks) != 2 || views.Tasks[1].Ref != team {
		t.Fatalf("retained replica: %+v", views)
	}
	call(ports.ErrNotFound, "status", string(taskTwo), "--source", "desk")
	call("", "status", string(taskTwo))

	parents, before := seedParent(t, f)
	t.Run("global with parents", checkGlobal)
	binding := before.Children[0].Task
	child, root := binding.ID, before.Task.ID
	manifest := json.RawMessage(`{"base_commit":"fixture-base"}`)
	_, err = f.store.CreateChildTask(f.ctx, ports.TaskRecord{
		Summary: ports.TaskSummary{Task: binding}, Origin: ports.SubmissionOrigin{Kind: "child_task"},
		Spec:     fixtureWorkerSpec("fixture-base"),
		Worktree: &ports.Worktree{Task: binding, Path: filepath.Join(f.root, string(child)), Ref: "ato/" + string(child), Base: "fixture-base"},
	}, ports.IntegrationManifest{Document: manifest, Base: "fixture-base", Digest: contract.SHA256(manifest)})
	must(t, err)
	fixtureSQL(t, f, "INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'initial','settled',1)", runOne, child)
	fixtureSQL(t, f, "UPDATE tasks SET active_run_id=? WHERE id=?", runOne, child)
	question, err := f.store.OpenQuestion(f.ctx, ports.Question{TaskID: child, Kind: ports.ReviewBudgetQuestion, Text: "Extend review budget?", Reason: "REVIEW_CHANGES_REQUESTED"}, nil)
	must(t, err)
	doc := parentCheckpoint(t, before.Document)
	doc["status"] = "waiting_input"
	member := doc["nodes"].(map[string]any)[binding.ChildName].(map[string]any)
	member["state"], member["run_id"] = "waiting_input", runOne
	after := before
	after.Document, err = contract.Encode(doc)
	must(t, err)
	must(t, parents.SaveTransition(f.ctx, ports.ParentTransition{Before: before, After: after}))
	trust := host.LocalTrust{Rows: f.store, Parents: parents, Repos: f.queries.Repos}
	f.gw.Backend.Authorizer, f.queries.Auth, f.app.Authorization = trust, trust, trust
	f.queries.Parent = &application.ParentCommands{Local: f.app, Service: parent.Service{Authority: parents, Auth: trust}}
	parentRef := "desk:" + string(root)
	for _, args := range [][]string{{"inbox", parentRef}, {"inbox", parentRef, "--child-task-id", string(child)}} {
		data := call("", args...)
		var page struct {
			Requests []struct {
				Kind   string `json:"kind"`
				ID     string `json:"request_id"`
				Ref    string `json:"task_ref"`
				Parent string `json:"parent_task_ref"`
			} `json:"requests"`
		}
		must(t, json.Unmarshal(data, &page))
		if len(page.Requests) != 1 || page.Requests[0].Kind != "review_budget" || page.Requests[0].Ref != "desk:"+string(child) ||
			page.Requests[0].Parent != parentRef || page.Requests[0].ID != string(question.ID) {
			t.Fatalf("member question missing: %s", data)
		}
	}
	filtered := list("--parent-task-id", parentRef)
	if len(filtered.Tasks) != 2 || filtered.Tasks[0].Parent != parentRef || filtered.Tasks[1].Parent != parentRef {
		t.Fatalf("parent filter: %+v", filtered)
	}
	for _, row := range filtered.Tasks {
		if row.Ref == "desk:"+string(before.Final.Task.ID) {
			if len(row.Dependencies) != 1 || row.Dependencies[0].ID != string(child) || row.Dependencies[0].Ref != "desk:"+string(child) {
				t.Fatalf("lost qualified dependency: %+v", row)
			}
		}
	}
	if data := call("", "status", parentRef); !strings.Contains(string(data), "waiting_input") || !strings.Contains(string(data), string(child)) {
		t.Fatalf("blocked parent: %s", data)
	}
	call("", "status", parentRef, "--child-task-id", string(child))
	var overview, diagnostics bytes.Buffer
	if exit := cli.Run(f.ctx, cli.Options{Out: &overview, Err: &diagnostics}, []string{"status", parentRef, "--overview"}); exit != 0 ||
		!strings.Contains(overview.String(), "Source desk") || !strings.Contains(overview.String(), string(child)) {
		t.Fatalf("authorized execution overview: %d %s %s", exit, overview.String(), diagnostics.String())
	}
	for _, args := range [][]string{{"status", parentRef}, {"inbox", parentRef}, {"inbox", "--aggregate", "--parent-task-id", parentRef}} {
		r := cliReply(t, f.ctx, cli.Options{}, args...)
		requireReply(t, r, "")
		if !strings.Contains(string(r.Data), string(child)) {
			t.Fatalf("read-only member missing for %v: %s", args, r.Data)
		}
	}
	if items := inbox("--parent-task-id", parentRef); len(items.Items) != 1 || items.Items[0].Ref != "desk:"+string(child) || items.Items[0].Parent != parentRef {
		t.Fatalf("parent actions: %+v", items)
	}
	if data := call("", "inbox", parentRef); !strings.Contains(string(data), "desk:"+string(child)) {
		t.Fatalf("question not bound to member: %s", data)
	}
	call(ports.ErrUsage, "inbox", parentRef, "--child-task-id", team)
	call(ports.ErrUsage, "list", "--source", "team", "--parent-task-id", parentRef)
	call(ports.ErrNotFound, "status", "team:"+string(child))
	server.Close()
	if partial := list("--limit", "1"); !partial.Partial || len(partial.Tasks) != 1 || len(partial.Errors) != 1 || partial.Errors[0].Code != ports.ErrNodeUnavailable || partial.Next != "" {
		t.Fatalf("outage: %+v", partial)
	}
	call(ports.ErrNodeUnavailable, "status", string(taskOne))
	call("", "status", desk)
	call(ports.ErrNodeUnavailable, "list", "--source", "team")
	call(ports.ErrStaleRequest, "list", "--cursor", first.Next)
	if actions := inbox(); !actions.Partial || len(actions.Items) != 2 || len(actions.Errors) != 1 || actions.Next != "" {
		t.Fatalf("partial inbox: %+v", actions)
	}
}

func testSourceOrigin(t *testing.T) {
	root := isolated(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Error("followed an upstream redirect")
		}
		http.Redirect(w, r, "/redirected", http.StatusFound)
	}))
	defer server.Close()
	ca := filepath.Join(root, "test-ca.pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	path := filepath.Join(root, "sources.json")
	registry := jsonText(t, map[string]any{"clusters": []any{map[string]any{
		"id": "team", "origin": server.URL, "ca_file": ca, "token_env": "ATO_SERVER_TOKEN_FIXTURE",
	}}})
	must(t, os.WriteFile(path, []byte(registry), 0600))
	t.Setenv("ATO_SOURCES_FILE", path)
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "synthetic-reader"+strings.Repeat("0", 32))
	read := func(want ports.ErrorCode, argv ...string) {
		t.Helper()
		reply := cliReply(t, t.Context(), cli.Options{}, argv...)
		requireReply(t, reply, want)
		raw := jsonText(t, reply)
		if strings.Contains(raw, server.URL) || strings.Contains(raw, path) || strings.Contains(raw, "synthetic-") {
			t.Fatal("controller failure exposed private configuration")
		}
	}
	read(ports.ErrUsage, "list", "--source", server.URL)
	read(ports.ErrNodeUnavailable, "list")
	must(t, os.Chmod(path, 0644))
	read(ports.ErrInvalidServerConfig, "list")
}

func testSourceNodePages(t *testing.T) {
	f := newLocal(t)
	_, east := unifiedController(t, f.root, "multi", "east", false)
	_, west := unifiedController(t, f.root, "other", "west", false)
	type config struct {
		Clusters []map[string]any `json:"clusters"`
	}
	var combined config
	for _, path := range []string{east, west} {
		data, err := os.ReadFile(path)
		must(t, err)
		combined.Clusters = append(combined.Clusters, decode[config](t, data).Clusters...)
	}
	must(t, os.WriteFile(east, []byte(jsonText(t, combined)), 0600))
	t.Setenv("ATO_SOURCES_FILE", east)
	for site, owner := range map[string]string{"east": "multi", "west": "other"} {
		r := cliReply(t, f.ctx, cli.Options{}, "list", "--node", site, "--repo", "@demo")
		requireReply(t, r, "")
		var page struct {
			Tasks []struct {
				Ref string `json:"task_ref"`
			} `json:"tasks"`
			Partial bool `json:"partial"`
		}
		must(t, json.Unmarshal(r.Data, &page))
		if page.Partial || len(page.Tasks) != 1 || page.Tasks[0].Ref != owner+":"+string(taskTwo) {
			t.Fatalf("list node filter %s: %s", site, r.Data)
		}
	}
	read := func(want ports.ErrorCode, node string, args ...string) map[string]any {
		t.Helper()
		cmd := append([]string{"inbox", "--aggregate", "--node", node, "--limit", "1"}, args...)
		r := cliReply(t, f.ctx, cli.Options{}, cmd...)
		requireReply(t, r, want)
		if want != "" {
			return nil
		}
		return decode[map[string]any](t, r.Data)
	}
	first := read("", "east")
	cursor, _ := first["next_cursor"].(string)
	if cursor == "" || first["count"] != float64(2) || len(first["source_errors"].([]any)) != 0 {
		t.Fatalf("node namespace blocked first page: %v", first)
	}
	next := read("", "east", "--cursor", cursor)
	if next["next_cursor"] != nil || next["has_more"] != false || reflect.DeepEqual(first["items"], next["items"]) {
		t.Fatalf("bad node continuation: %v", next)
	}
	read(ports.ErrNotFound, "east", "--source", "other")
	read(ports.ErrNotFound, "absent")
}

func testSourceMirror(t *testing.T) {
	_, snapshot := seedParent(t, newLocal(t))
	f := newLocal(t)
	_, file := unifiedController(t, f.root, "team", "east", false)
	t.Setenv("ATO_SOURCES_FILE", file)
	t.Setenv("ATO_HOME", f.root)
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "synthetic-hidden"+strings.Repeat("0", 32))
	node := ports.NodeBinding{Cluster: "team", Node: "east", Instance: "fixture-instance"}
	spec := parentCheckpoint(t, snapshot.Definition.Document)
	spec["bindings"] = map[string]any{"east": map[string]any{"root": f.repo.Root, "key": f.repo.Key}}
	state := parentCheckpoint(t, snapshot.Document)
	state["backend"], state["cluster_id"] = "cluster", node.Cluster
	var err error
	snapshot.Document, err = contract.Encode(state)
	must(t, err)
	snapshot.Definition.Document, err = contract.Encode(spec)
	must(t, err)
	must(t, sqlite.InitializeParents(f.ctx, f.path))
	parents, err := sqlite.OpenParents(f.ctx, f.path, contract.Codec{}, false)
	must(t, err)
	t.Cleanup(func() { must(t, parents.Close()) })
	must(t, parents.SaveClusterMirror(f.ctx, snapshot, node, f.repo, contract.SHA256(snapshot.Document)))
	root, child := string(snapshot.Task.ID), string(snapshot.Children[0].Task.ID)
	member, err := parents.ResolveMember(f.ctx, snapshot.Children[0].Task.ID)
	must(t, err)
	if member == nil || member.ParentID == nil || *member.ParentID != snapshot.Task.ID {
		t.Fatal("missing durable mirror member")
	}
	for _, args := range [][]string{
		{"status", "desk:" + root}, {"status", root}, {"status", "desk:" + child}, {"status", root, "--child-task-id", child},
		{"inbox", "desk:" + root}, {"inbox", child}, {"list", "--parent-task-id", "desk:" + root},
		{"inbox", "--aggregate", "--parent-task-id", root},
	} {
		requireReply(t, cliReply(t, f.ctx, cli.Options{}, args...), ports.ErrNotFound)
	}
}

func testSourceStatusEvidence(t *testing.T) {
	f := newLocal(t)
	t.Setenv("ATO_HOME", f.root)
	t.Setenv("ATO_SOURCES_FILE", "")
	row := f.seed(t, taskOne, runOne, f.repo)
	spec := `{"schema_version":1,"worker_contract":{"commit_on_completion":true,"push_on_completion":true,"acceptance":[{"id":"inspect","kind":"manual","description":"Inspect result","source":"task_contract"}]}}`
	digest := contract.SHA256([]byte(spec))
	head := ports.GitOID(strings.Repeat("a", 40))
	product := ports.ProductID("product-" + strings.Repeat("b", 64))
	doc := jsonText(t, map[string]any{
		"product_id": product, "run_id": runOne, "base": row.Spec.Base,
		"host_finalization": map[string]any{
			"state": "completed", "run_id": runOne, "verified_run_id": runOne, "product_id": product,
			"base_commit": row.Spec.Base, "spec_sha256": digest, "branch": "ato/" + string(taskOne),
			"tree": head, "candidate_commit": head, "commit": head,
		},
	})
	fixtureSQL(t, f, "UPDATE tasks SET spec_json=?,spec_sha256=?,status='completed',product_json=? WHERE id=?", spec, digest, doc, taskOne)
	fixtureSQL(t, f, "UPDATE runs SET phase='settled',outcome='completed',settled_at=created_at WHERE id=?", runOne)
	target := ports.RemoteDeliveryTarget{Ref: "refs/heads/main", Origin: contract.SHA256([]byte("fixture-origin"))}
	key := contract.SHA256([]byte("fixture-request"))
	intent, err := f.store.OpenRemoteDelivery(f.ctx, taskOne, target, "")
	must(t, err)
	_, err = f.store.OpenRemoteDelivery(f.ctx, taskOne, target, key)
	must(t, err)
	_, err = f.store.FinishRemoteDelivery(f.ctx, intent.RemoteDeliveryScope, key, ports.RemoteDeliveryObservation{State: "verified", Head: head, At: time.Now().UTC()})
	must(t, err)
	dir := filepath.Join(host.LayoutFromEnv().ArtifactsDir, string(taskOne))
	must(t, os.MkdirAll(dir, 0700))
	name := string(contract.SHA256([]byte(string(runOne)+"\x00"+string(head)+"\x00"+string(product)))) + ".push"
	receipt := ports.LandingReceipt{Push: "pushed", Head: head, Target: target.Ref}
	must(t, os.WriteFile(filepath.Join(dir, name), []byte(jsonText(t, receipt)), 0600))
	full, err := host.Bootstrap(f.ctx)
	must(t, err)
	t.Cleanup(func() { must(t, full.Close()) })
	read := func(opts cli.Options, flags ...string) map[string]any {
		t.Helper()
		res := cliReply(t, f.ctx, opts, append([]string{"status", string(taskOne)}, flags...)...)
		requireReply(t, res, "")
		return decode[map[string]any](t, res.Data)
	}
	want := read(cli.Options{Host: full, Gateway: full.Gateway}, "--check-history")
	if !strings.Contains(jsonText(t, want["remote_delivery"]), "verified") || !strings.Contains(jsonText(t, want["host_finalization"]), target.Ref) {
		t.Fatalf("missing fixture receipts: %v", want)
	}
	file := filepath.Join(f.root, "local.json")
	must(t, os.WriteFile(file, []byte(`{"local":"desk"}`), 0600))
	t.Setenv("ATO_SOURCES_FILE", file)
	for _, flags := range [][]string{nil, {"--check-history"}} {
		got := read(cli.Options{}, flags...)
		for _, field := range []string{"criterion_evidence", "host_finalization", "remote_delivery"} {
			if !reflect.DeepEqual(got[field], want[field]) {
				t.Fatalf("%v changed %s: got %v, want %v", flags, field, got[field], want[field])
			}
		}
		if !strings.Contains(jsonText(t, got["criterion_evidence"]), "task_contract") || !strings.Contains(jsonText(t, got["criterion_evidence"]), "verified") {
			t.Fatalf("missing contract provenance: %v", got)
		}
	}
}

func testSourceParentEvidence(t *testing.T) {
	f := newGitGraphWithManual(t, 1, "test -f a.txt && test -f b.txt", true,
		graphChild{name: "a", covers: true, manual: true}, graphChild{name: "b", covers: true})
	t.Setenv("ATO_HOME", f.root)
	t.Setenv("ATO_SOURCES_FILE", "")
	f.tick(t)
	executeRepairRun(t, f, 0, "a")
	acceptRepairRun(t, f, f.tick(t).Children[0])
	f.tick(t)
	executeRepairRun(t, f, 1, "b")
	f.tick(t)
	executeRepairRun(t, f, 2, contract.FinalChild)
	acceptRepairRun(t, f, f.tick(t).Final)
	f.tick(t)
	full, err := host.Bootstrap(f.ctx)
	must(t, err)
	t.Cleanup(func() { must(t, full.Close()) })
	local := cli.Options{Host: full, Gateway: full.Gateway}
	read := func(opts cli.Options, flags ...string) []ports.RequirementCoverage {
		t.Helper()
		r := cliReply(t, f.ctx, opts, append([]string{"status", string(f.parentID)}, flags...)...)
		requireReply(t, r, "")
		return decode[struct {
			Rows []ports.RequirementCoverage `json:"requirement_coverage"`
		}](t, r.Data).Rows
	}
	overview := func(opts cli.Options) string {
		t.Helper()
		var out, stderr bytes.Buffer
		opts.Out, opts.Err = &out, &stderr
		if cli.Run(f.ctx, opts, []string{"status", string(f.parentID), "--overview"}) != 0 {
			t.Fatalf("overview failed: %s %s", &out, &stderr)
		}
		return out.String()
	}
	want := read(local)
	if len(want) != 2 || want[0].Status != "passed" || want[1].Status != "passed" ||
		want[0].FinalEvidence == nil || want[1].FinalEvidence == nil || len(want[1].Contributions) == 0 ||
		want[0].FinalEvidence.Source != ports.ProofHostCheck || want[1].FinalEvidence.Source != ports.ProofHuman ||
		want[0].FinalEvidence.ReceiptID == "" || want[1].FinalEvidence.ReceiptID == "" ||
		want[1].Contributions[0].Source != ports.ProofHuman || want[1].Contributions[0].ReceiptID == "" {
		t.Fatalf("expected verified command and approval receipts: %+v", want)
	}
	baseline := overview(local)
	if !reflect.DeepEqual(read(local, "--check-history"), want) {
		t.Fatal("history changed verified coverage")
	}
	file := filepath.Join(f.root, "sources.json")
	must(t, os.WriteFile(file, []byte(`{"local":"desk"}`), 0600))
	t.Setenv("ATO_SOURCES_FILE", file)
	for _, flags := range [][]string{nil, {"--check-history"}} {
		if got := read(cli.Options{}, flags...); !reflect.DeepEqual(got, want) {
			t.Fatalf("%v changed parent evidence: %+v", flags, got)
		}
	}
	if got := overview(cli.Options{}); got != "Source desk\n"+baseline {
		t.Fatalf("overview changed: %s / %s", got, baseline)
	}
	must(t, os.WriteFile(filepath.Join(f.launched[2].Worktree.Path, "a.txt"), []byte("drifted"), 0600))
	drifted := read(cli.Options{})
	if len(drifted) != len(want) {
		t.Fatalf("missing coverage after drift: %+v", drifted)
	}
	for _, r := range drifted {
		if r.Status != "child_evidence_final_pending" || r.FinalEvidence != nil && r.FinalEvidence.ReceiptID != "" {
			t.Fatalf("drift retained final evidence: %+v", r)
		}
	}
}

func testSourceOperator(t *testing.T) {
	root := isolated(t)
	_, file := unifiedController(t, root, "config", "east", false)
	token := filepath.Join(root, "reader.token")
	must(t, os.WriteFile(token, []byte(os.Getenv("ATO_SERVER_TOKEN_FIXTURE")), 0600))
	config, err := os.ReadFile(file)
	must(t, err)
	private := strings.Replace(string(config), `"token_env":"ATO_SERVER_TOKEN_FIXTURE"`, `"token_file":`+jsonText(t, token), 1)
	must(t, os.WriteFile(file, []byte(private), 0600))
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "")
	t.Setenv("ATO_SOURCES_FILE", file)
	t.Setenv("COPIED_SOURCES", file)
	t.Setenv("EMBEDDED_SOURCES", "--registry="+file)
	launch := host.NewLauncher(nil, host.LayoutFromEnv(), "")
	for _, entry := range launch.Environment {
		if strings.Contains(entry, file) || strings.HasPrefix(entry, "ATO_SOURCES_FILE=") {
			t.Fatal("executor inherited private operator configuration")
		}
	}
	for _, argv := range [][]string{
		{"status", string(taskTwo), "--source", "config"},
		{"status", string(taskTwo), "--source=config"},
		{"status", "config:" + string(taskTwo)},
	} {
		var out, diagnostic bytes.Buffer
		exit, handled := cli.RunReadOnly(t.Context(), cli.Options{Out: &out, Err: &diagnostic}, argv)
		if !handled || exit != 0 || !strings.Contains(out.String(), "config:"+string(taskTwo)) ||
			strings.Contains(out.String(), token) || strings.Contains(out.String(), "synthetic-") {
			t.Fatalf("operator read %v handled=%t exit=%d", argv, handled, exit)
		}
	}
}

func testSourceParentStopTime(t *testing.T) {
	f := newLocal(t)
	t.Setenv("ATO_HOME", f.root)
	t.Setenv("ATO_SOURCES_FILE", "")
	parents, p := seedParent(t, f)
	must(t, parents.EnsureLifecycle(f.ctx))
	must(t, parents.RequestParentStop(f.ctx, p.Task.ID, p.Epoch))
	stopped, err := parents.Parent(f.ctx, p.Task.ID)
	must(t, err)
	if stopped.StopAt == nil {
		t.Fatal("missing lifecycle stop request")
	}
	must(t, parents.SaveTransition(f.ctx, ports.ParentTransition{Before: stopped, After: stopped}))
	updated, err := parents.Parent(f.ctx, p.Task.ID)
	must(t, err)
	if !updated.Updated.After(*stopped.StopAt) {
		t.Fatal("expected a later checkpoint after the stop request")
	}
	read := func(target string, opts cli.Options) time.Time {
		t.Helper()
		r := cliReply(t, f.ctx, opts, "status", target)
		requireReply(t, r, "")
		var doc struct {
			Summary struct {
				Primary struct {
					At time.Time `json:"at"`
				} `json:"primary"`
			} `json:"summary"`
		}
		must(t, json.Unmarshal(r.Data, &doc))
		return doc.Summary.Primary.At
	}
	full, err := host.Bootstrap(f.ctx)
	must(t, err)
	t.Cleanup(func() { must(t, full.Close()) })
	ordinary := read(string(p.Task.ID), cli.Options{Host: full, Gateway: full.Gateway})
	file := filepath.Join(f.root, "sources.json")
	must(t, os.WriteFile(file, []byte(`{"local":"desk"}`), 0600))
	t.Setenv("ATO_SOURCES_FILE", file)
	unified := read("desk:"+string(p.Task.ID), cli.Options{})
	if !ordinary.Equal(*stopped.StopAt) || !unified.Equal(ordinary) {
		t.Fatalf("stop time: ordinary %v unified %v ledger %v", ordinary, unified, *stopped.StopAt)
	}
}

func testSourceLegacyQuestions(t *testing.T) {
	f := newLocal(t)
	t.Setenv("ATO_HOME", f.root)
	file := filepath.Join(f.root, "sources.json")
	must(t, os.WriteFile(file, []byte(`{"local":"desk"}`), 0600))
	t.Setenv("ATO_SOURCES_FILE", file)
	workflowService(t, f)
	db := openSQLite(t, sqlite.ParentPath(f.path))
	defer db.Close()
	legacy := "workflow-" + strings.Repeat("0", 32)
	_, err := db.ExecContext(f.ctx, `INSERT INTO workflows VALUES(?,?,?,?,?,?,?,0,0,0,0,'stopped')`,
		legacy, "fixture", "legacy", "fixture", "{}", contract.SHA256([]byte("{}")), `{"status":"stopped"}`)
	must(t, err)
	_, err = db.ExecContext(f.ctx, "INSERT INTO workflow_tasks VALUES(?,?)", taskOne, legacy)
	must(t, err)
	const another ports.TaskID = "task-00000000000000000000000000000003"
	for _, id := range []ports.TaskID{taskOne, taskTwo, another} {
		f.seed(t, id, "", f.repo)
		_, err = f.store.OpenQuestion(f.ctx, ports.Question{TaskID: id, Kind: "question", Text: "decision for " + string(id)}, nil)
		must(t, err)
	}
	for _, request := range []struct {
		args  []string
		field string
	}{
		{[]string{"list"}, "tasks"},
		{[]string{"inbox", "--aggregate"}, "items"},
	} {
		r := cliReply(t, f.ctx, cli.Options{}, request.args...)
		requireReply(t, r, "")
		data := decode[map[string]json.RawMessage](t, r.Data)
		rows := decode[[]map[string]any](t, data[request.field])
		got := map[string]bool{}
		for _, row := range rows {
			got[row["task_ref"].(string)] = true
		}
		if len(rows) != 2 || !got["desk:"+string(taskTwo)] || !got["desk:"+string(another)] {
			t.Fatalf("legacy member affected %v: %s", request.args, r.Data)
		}
	}
	seen := map[string]bool{}
	for _, cursor := range []string{"0", "1"} {
		r := cliReply(t, f.ctx, cli.Options{}, "inbox", "--limit", "1", "--cursor", cursor)
		requireReply(t, r, "")
		var page struct {
			Count    int  `json:"count"`
			Next     *int `json:"next_cursor"`
			Requests []struct {
				ID   string `json:"task_id"`
				Ref  string `json:"task_ref"`
				Text string `json:"question"`
			} `json:"requests"`
		}
		must(t, json.Unmarshal(r.Data, &page))
		if page.Count != 2 || len(page.Requests) != 1 || strings.Contains(string(r.Data), string(taskOne)) ||
			cursor == "0" && (page.Next == nil || *page.Next != 1) || cursor == "1" && page.Next != nil {
			t.Fatalf("legacy member affected inbox page %s: %s", cursor, r.Data)
		}
		q := page.Requests[0]
		if seen[q.ID] || q.Ref != "desk:"+q.ID || q.Text != "decision for "+q.ID {
			t.Fatalf("wrong question on page %s: %s", cursor, r.Data)
		}
		seen[q.ID] = true
	}
	if !seen[string(taskTwo)] || !seen[string(another)] {
		t.Fatalf("incomplete local inbox: %v", seen)
	}
}

func testSourceLocalFailure(t *testing.T) {
	f := newLocal(t)
	_, file := unifiedController(t, f.root, "team", "east", false)
	t.Setenv("ATO_HOME", f.root)
	t.Setenv("ATO_SOURCES_FILE", file)
	f.seed(t, taskOne, "", f.repo)
	read := func(want ports.ErrorCode, argv ...string) map[string]any {
		t.Helper()
		r := cliReply(t, f.ctx, cli.Options{}, argv...)
		requireReply(t, r, want)
		if want != "" {
			return nil
		}
		return decode[map[string]any](t, r.Data)
	}
	cursor := read("", "list", "--limit", "1")["next_cursor"].(string)
	broken := isolated(t)
	t.Setenv("ATO_HOME", broken)
	must(t, os.Mkdir(filepath.Join(broken, "tasks.db"), 0700))
	read("", "status", "team:"+string(taskTwo))
	read("", "status", string(taskTwo), "--source", "team")
	for _, argv := range [][]string{{"status", string(taskTwo)}, {"inbox", string(taskTwo)}, {"list", "--source", "desk"}} {
		r := cliReply(t, f.ctx, cli.Options{}, argv...)
		if r.OK || r.Error.Code == ports.ErrNotFound {
			t.Fatalf("unavailable ledger treated as absence: %v %+v", argv, r)
		}
	}
	partial := read("", "list", "--repo", "@demo")
	if partial["partial"] != true || len(partial["source_errors"].([]any)) != 1 || len(partial["tasks"].([]any)) != 1 || partial["next_cursor"] != nil {
		t.Fatalf("local outage hidden by filter: %+v", partial)
	}
	read(ports.ErrStaleRequest, "list", "--limit", "1", "--cursor", cursor)
}

func testSourceExecutor(t *testing.T) {
	f := newReviewRegression(t, regressionGroup(false), nil)
	t.Setenv("ATO_HOME", f.root)
	identity, err := (platform.Inspector{}).Identify(f.ctx, os.Getpid())
	must(t, err)
	full, err := host.Bootstrap(f.ctx)
	must(t, err)
	t.Cleanup(func() { must(t, full.Close()) })
	run, err := full.Local.ClaimRun(f.ctx, ports.RunClaim{TaskID: taskOne, RunID: runOne, Identity: identity})
	must(t, err)
	binding := run.Binding
	binding.Attempt = 1
	inputs, err := full.Local.FreezeInputs(f.ctx, binding)
	must(t, err)
	product := ports.ProductID("product-" + strings.Repeat("b", 64))
	req := ports.CheckRequest{Binding: binding, Worktree: *f.prep.Worktree, Snapshot: &product, Inputs: inputs, Criteria: f.prep.Frozen.Contract.Acceptance}
	dispatch, err := full.Local.OpenCheckDispatch(f.ctx, req)
	must(t, err)
	req.Dispatch = &dispatch
	must(t, full.Local.StartCheckExecution(f.ctx, req, contract.SHA256([]byte("fixture manifest"))))
	cfg := f.prep.Frozen.Reviewer
	_, err = full.Local.BeginReviewGroup(f.ctx, ports.ReviewGroup{Binding: ports.ReviewerRequestBinding{
		Run: binding, Round: 1, Product: product, ConfigSHA: cfg.Digest}, Config: *cfg})
	must(t, err)
	file := filepath.Join(f.root, "sources.json")
	must(t, os.WriteFile(file, []byte(`{"local":"desk"}`), 0600))
	read := func(opts cli.Options) map[string]any {
		t.Helper()
		r := cliReply(t, f.ctx, opts, "status", string(taskOne))
		requireReply(t, r, "")
		return decode[map[string]any](t, r.Data)
	}
	compare := func() map[string]any {
		t.Helper()
		t.Setenv("ATO_SOURCES_FILE", "")
		want := read(cli.Options{Host: full, Gateway: full.Gateway})
		t.Setenv("ATO_SOURCES_FILE", file)
		got := read(cli.Options{})
		for _, k := range []string{"host_check_progress", "review_panel"} {
			if want[k] == nil || !reflect.DeepEqual(got[k], want[k]) {
				t.Fatalf("changed %s: %v vs %v", k, got[k], want[k])
			}
		}
		return got
	}
	if live := compare(); !strings.Contains(jsonText(t, live["host_check_progress"]), `"state":"running"`) {
		t.Fatalf("live check missing: %v", live["host_check_progress"])
	}
	fixtureSQL(t, f.localFixture, "UPDATE runs SET pid_identity='prior-birth' WHERE id=?", runOne)
	if dead := compare(); !strings.Contains(jsonText(t, dead["review_panel"]), "OWNER_NOT_LIVE") {
		t.Fatalf("orphaned review appeared live: %v", dead["review_panel"])
	}
}

func (n unifiedNode) ChildEvidence(_ context.Context, _ ports.NodeBinding, fence ports.ParentFence, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	if n.missing || req.Operation != ports.OpInbox {
		return ports.NodeEvidence{}, contract.Error(ports.ErrNotFound, nil)
	}
	return ports.NodeEvidence{Inbox: &ports.Page[ports.Question]{Items: []ports.Question{{
		ID: "request-00000000000000000000000000000008", TaskID: req.TaskID, RunID: fence.RunID, Kind: "question", Text: "Public child decision?",
	}}}}, nil
}

func testSourceControllerMember(t *testing.T) {
	f := newLocal(t)
	parents, snapshot := seedParent(t, f)
	t.Setenv("ATO_HOME", f.root)
	root, child := string(snapshot.Task.ID), string(snapshot.Children[0].Task.ID)
	site := ports.NodeID("east")
	snapshot.Task.Owner = "reader"
	snapshot.Definition.Children[0].Execution = &site
	snapshot.Definition.FinalExecution = &site
	snapshot.Definition.NodeRepositories = map[ports.NodeID]ports.Repository{site: {Alias: "demo"}}
	snapshot.Children[0].RunID = pointer(runOne)
	snapshot.Children[0].State = "waiting_input"
	controller := func(id ports.ClusterID, missing bool) string {
		t.Helper()
		node := ports.NodeBinding{Cluster: id, Node: site, Instance: "fixture-instance"}
		a := unifiedAuthority{parent: &snapshot, inputs: parents, row: ports.ClusterTask{Placement: ports.Placement{Node: node, Repo: "demo"}}}
		_, file := serveUnifiedController(t, f.root, a, unifiedNode{missing: missing})
		return file
	}
	read := func(want ports.ErrorCode, target, member string) string {
		t.Helper()
		r := cliReply(t, f.ctx, cli.Options{}, "inbox", target, "--child-task-id", member)
		requireReply(t, r, want)
		return string(r.Data)
	}
	// Start with an empty second ledger, then select the ledger with the same IDs.
	t.Setenv("ATO_HOME", newLocal(t).root)
	t.Setenv("ATO_SOURCES_FILE", controller("team", false))
	query := func(args ...string) json.RawMessage {
		t.Helper()
		r := cliReply(t, f.ctx, cli.Options{}, args...)
		requireReply(t, r, "")
		return r.Data
	}
	type identity struct {
		Ref     string `json:"task_ref"`
		Parent  string `json:"parent_task_ref"`
		Backend string `json:"backend"`
		Node    string `json:"execution_node_id"`
	}
	type members struct {
		Tasks []identity `json:"tasks"`
	}
	all := decode[members](t, query("list", "--source", "team", "--node", string(site))).Tasks
	if len(all) != 3 {
		t.Fatalf("expected controller parent, child and final: %+v", all)
	}
	for _, row := range all {
		if row.Backend != "cluster" || row.Ref == "team:"+root && row.Node != "" || row.Ref != "team:"+root && row.Node != string(site) {
			t.Fatalf("incorrect controller task placement: %+v", row)
		}
	}
	rows := decode[members](t, query("list", "--parent-task-id", "team:"+root, "--node", string(site))).Tasks
	if len(rows) != 2 {
		t.Fatalf("controller members: %+v", rows)
	}
	for _, row := range rows {
		if row.Parent != "team:"+root || row.Backend != "cluster" || row.Node != string(site) {
			t.Fatalf("incorrect list placement: %+v", row)
		}
	}
	requireReply(t, cliReply(t, f.ctx, cli.Options{}, "list", "--parent-task-id", "team:"+root, "--node", "west"), ports.ErrNotFound)
	want := identity{Ref: "team:" + child, Parent: "team:" + root, Backend: "cluster", Node: string(site)}
	for _, args := range [][]string{{"status", "team:" + child}, {"status", "team:" + root, "--child-task-id", child}} {
		if got := decode[identity](t, query(args...)); got != want {
			t.Fatalf("member placement for %v: %+v", args, got)
		}
	}
	parent := decode[struct {
		Children []identity `json:"children"`
	}](t, query("status", "team:"+root))
	if len(parent.Children) != 1 || parent.Children[0] != want {
		t.Fatalf("embedded placement: %+v", parent.Children)
	}
	read(ports.ErrNotFound, root, string(taskOne))
	read(ports.ErrNotFound, "team:"+root, string(taskOne))
	if got := read("", root, child); !strings.Contains(got, "Public child decision?") || !strings.Contains(got, "team:"+child) {
		t.Fatalf("child inbox: %s", got)
	}
	t.Setenv("ATO_SOURCES_FILE", controller("pending", true))
	read(ports.ErrNodeUnavailable, root, child)
	read(ports.ErrNotFound, root, string(taskOne))
	read(ports.ErrNotFound, "pending:"+root, child)
	t.Setenv("ATO_HOME", f.root)
	read(ports.ErrTaskIDCollision, root, child)
	read("", "desk:"+root, child)
	// Another visible authority owns the ID, but as a standalone task.
	other := newLocal(t)
	other.seed(t, snapshot.Task.ID, "", other.repo)
	t.Setenv("ATO_HOME", other.root)
	t.Setenv("ATO_SOURCES_FILE", controller("team", false))
	requireReply(t, cliReply(t, f.ctx, cli.Options{}, "status", root), ports.ErrTaskIDCollision)
	for _, args := range [][]string{{"list"}, {"inbox", "--aggregate"}} {
		args = append(args, "--limit", "1", "--parent-task-id")
		requireReply(t, cliReply(t, f.ctx, cli.Options{}, append(args, root)...), ports.ErrTaskIDCollision)
		page := query(append(args, "team:"+root)...)
		if args[0] == "list" {
			next, _ := decode[map[string]any](t, page)["next_cursor"].(string)
			if next == "" {
				t.Fatal("missing qualified member continuation")
			}
			query("list", "--parent-task-id", "team:"+root, "--cursor", next)
		}
	}
}

func testSourceOverviewGrants(t *testing.T) {
	f := newLocal(t)
	t.Setenv("ATO_HOME", f.root)
	t.Setenv("ATO_PROJECT_CONTROL_ID", "desk-control")
	f.seed(t, taskOne, runOne, f.repo)
	f.claim(t, taskOne, runOne)
	observer, err := host.Bootstrap(f.ctx)
	must(t, err)
	current, run, err := observer.Local.WatchdogTarget(f.ctx, taskOne)
	must(t, err)
	must(t, observer.Local.SaveWatchdog(f.ctx, ports.WatchdogSample{
		Task: current.Summary.Task, Run: &run.Binding, Revision: current.Revision, At: time.Now().Add(-time.Second),
		State: ports.ObservationWitnessed, Detail: json.RawMessage(`{"execution":"quiet","owner_disposition":"live"}`),
	}, nil))
	must(t, observer.Close())

	file := filepath.Join(f.root, "sources.json")
	must(t, os.WriteFile(file, []byte(`{"local":"desk"}`), 0600))
	check := func(visible bool) {
		t.Helper()
		t.Setenv("ATO_SOURCES_FILE", "")
		full, err := host.Bootstrap(f.ctx)
		must(t, err)
		defer full.Close()
		opts := cli.Options{Host: full, Gateway: full.Gateway}
		args := []string{"status", string(taskOne), "--overview"}
		if !visible {
			requireReply(t, cliReply(t, f.ctx, opts, args...), ports.ErrUsage)
			t.Setenv("ATO_SOURCES_FILE", file)
			requireReply(t, cliReply(t, f.ctx, cli.Options{}, args...), ports.ErrUsage)
			return
		}
		card, err := full.Gateway.Backend.Board.Group(f.ctx, auth.LocalCaller(), taskOne)
		must(t, err)
		if card.Root.Activity != "quiet" {
			t.Fatalf("missing worker activity: %+v", card.Root)
		}
		var ordinary, unified bytes.Buffer
		opts.Out = &ordinary
		if cli.Run(f.ctx, opts, args) != 0 || !strings.HasPrefix(ordinary.String(), "Task "+string(taskOne)) {
			t.Fatalf("ordinary overview: %s", &ordinary)
		}
		t.Setenv("ATO_SOURCES_FILE", file)
		if cli.Run(f.ctx, cli.Options{Out: &unified}, args) != 0 || unified.String() != "Source desk\n"+ordinary.String() {
			t.Fatalf("unified overview: %s", &unified)
		}
	}
	check(true)
	// A configured sidecar that cannot be opened must not be treated as absent.
	t.Setenv("ATO_SOURCES_FILE", file)
	projectPath := sqlite.ProjectPath(f.path)
	must(t, os.Symlink(filepath.Join(f.root, "missing-collaboration.db"), projectPath))
	requireReply(t, cliReply(t, f.ctx, cli.Options{}, "status", string(taskOne), "--overview"), ports.ErrLocalSchemaMismatch)
	must(t, os.Remove(projectPath))

	must(t, sqlite.MigrateProjects(f.ctx, f.path, host.LocalProjectControl()))
	db := openSQLite(t, projectPath)
	_, err = db.ExecContext(f.ctx, `
		INSERT INTO collab_principals VALUES ('owner','human',1),('@local','human',1);
		INSERT INTO collab_workspaces VALUES ('workspace','Workspace','owner');
		INSERT INTO collab_projects VALUES ('project','workspace','Project','[]');
		INSERT INTO collab_members VALUES ('project','@local','guest',1);
		INSERT INTO collab_issues VALUES ('issue','project',1,1,'Private','','triage','','{}');
		INSERT INTO collab_issue_shares VALUES ('issue','@local',1);
		INSERT INTO collab_task_links VALUES ('issue','local','desk-control',?1,'delivery',1,0,'','owner','owner');`, taskOne)
	must(t, err)
	check(false)
	_, err = db.ExecContext(f.ctx, "UPDATE collab_task_links SET shared=1")
	must(t, err)
	check(true)
	_, err = db.ExecContext(f.ctx, "UPDATE collab_issue_shares SET active=0")
	must(t, err)
	check(false)
	t.Setenv("ATO_PROJECT_CONTROL_ID", "another-control")
	denied := cliReply(t, f.ctx, cli.Options{}, "status", string(taskOne), "--overview")
	requireReply(t, denied, ports.ErrBindingChanged)
}

func testSourceLedgerReplacement(t *testing.T) {
	first, second := newLocal(t), newLocal(t)
	first.seed(t, taskOne, "", first.repo)
	first.seed(t, taskTwo, "", first.repo)
	second.seed(t, taskOne, "", second.repo)
	dir := t.TempDir()
	file := filepath.Join(dir, "sources.json")
	must(t, os.WriteFile(file, []byte(`{"local":"desk"}`), 0600))
	t.Setenv("ATO_SOURCES_FILE", file)
	link := filepath.Join(dir, "current")
	t.Setenv("ATO_HOME", link)
	must(t, os.Symlink(first.root, link))
	args := []string{"list", "--limit", "1"}
	continuation := func() []string {
		t.Helper()
		r := cliReply(t, first.ctx, cli.Options{}, args...)
		requireReply(t, r, "")
		page := decode[map[string]any](t, r.Data)
		cursor, _ := page["next_cursor"].(string)
		if cursor == "" {
			t.Fatal("missing continuation")
		}
		next := append([]string{}, args...)
		next = append(next, "--cursor", cursor)
		requireReply(t, cliReply(t, first.ctx, cli.Options{}, next...), "")
		return next
	}
	next := continuation()
	must(t, os.Remove(link))
	must(t, os.Symlink(second.root, link))
	requireReply(t, cliReply(t, first.ctx, cli.Options{}, next...), ports.ErrStaleRequest)

	// Replace the database itself under an unchanged, physical home path.
	stableHome := t.TempDir()
	dbPath := filepath.Join(stableHome, filepath.Base(first.path))
	must(t, os.Rename(backupTimelineStore(t, first), dbPath))
	t.Setenv("ATO_HOME", stableHome)
	next = continuation()
	must(t, os.Rename(backupTimelineStore(t, second), dbPath))
	requireReply(t, cliReply(t, first.ctx, cli.Options{}, next...), ports.ErrStaleRequest)
	requireReply(t, cliReply(t, first.ctx, cli.Options{}, args...), "")
}

func (a unifiedAuthority) ClusterBoardAuthority(context.Context, ports.ClusterBoardReadScope) (ports.ClusterBoardAuthorityView, error) {
	node := a.row.Placement.Node
	now := time.Now().UTC()
	return ports.ClusterBoardAuthorityView{
		Now: now, Tasks: []ports.ClusterTask{a.row},
		Nodes: map[ports.NodeID]ports.NodeObservation{node.Node: {Binding: node, Ready: true, Current: true}},
		Observations: map[ports.TaskID]ports.ClusterBoardObservation{
			a.row.Task.ID: {Node: node, ObservedAt: now, BoardObservation: ports.BoardObservation{
				ExecutionBinding: ports.ExecutionBinding{TaskID: a.row.Placement.LocalTaskID, RunID: pointer(runOne)},
				Activity:         "quiet", ActiveWorkerAt: &now, ActiveWorker: pointer(true), RunActive: true,
			}},
		},
	}, nil
}

func testSourceControllerActivity(t *testing.T) {
	root := isolated(t)
	node := ports.NodeBinding{Cluster: "team", Node: "east", Instance: "fixture-instance"}
	a := unifiedAuthority{row: ports.ClusterTask{
		Task:      ports.TaskBinding{ID: taskTwo, Kind: ports.StandaloneTask, Repository: ports.Repository{Alias: "demo"}},
		Placement: ports.Placement{Node: node, Repo: "demo", LocalTaskID: taskOne},
		Status:    "running", Snapshot: &ports.StatusView{Document: json.RawMessage(jsonText(t, map[string]any{
			"status": "running", "execution": map[string]any{"run_id": runOne},
		}))},
	}}
	server, file := serveUnifiedController(t, root, a, unifiedNode{})
	t.Setenv("ATO_SOURCES_FILE", file)
	reader := sources.ClusterReader{ID: node.Cluster, Origin: server.URL, Client: server.Client(), Token: os.Getenv("ATO_SERVER_TOKEN_FIXTURE")}
	result := reader.Read(t.Context(), ports.OpStatus, map[string]any{"task_id": string(taskTwo), "overview": true})
	requireReply(t, result, "")
	if card := decode[ports.ExecutionCard](t, result.Data); card.Activity != "quiet" {
		t.Fatalf("missing controller activity: %+v", card)
	}
	var out, stderr bytes.Buffer
	code := cli.Run(t.Context(), cli.Options{Out: &out, Err: &stderr}, []string{"status", "team:" + string(taskTwo), "--overview"})
	if code != 0 || !strings.HasPrefix(out.String(), "Source team\nTask "+string(taskTwo)+"  running [") {
		t.Fatalf("controller overview: %d %s %s", code, &out, &stderr)
	}
}
