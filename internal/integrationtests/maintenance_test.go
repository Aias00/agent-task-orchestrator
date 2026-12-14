package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

type maintenanceFixture struct {
	*localFixture
	node     *cluster.Node
	rpc      cluster.RPCClient
	spec     ports.FrozenSpec
	launches []ports.RunPreparation
	drop     bool
	replay   bool
}

const fixtureNodeHost = "node.invalid"
const fixtureNodeToken = "synthetic-controller-token-0123456789"
const fixturePrincipalToken = "synthetic-principal-token-0123456789"

func newMaintenanceNode(t *testing.T) *maintenanceFixture {
	t.Helper()
	return newMaintenanceNodeAt(t, "edge")
}

func newMaintenanceNodeAt(t *testing.T, node ports.NodeID) *maintenanceFixture {
	t.Helper()
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires temporary local Git worktrees")
	}
	f := &maintenanceFixture{localFixture: newLocal(t)}
	must(t, os.MkdirAll(f.repo.Root, 0700))
	git := fixtureGit(t, f.localFixture)
	git(f.repo.Root, "init", "--object-format=sha1")
	git(f.repo.Root, "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-m", "base")
	raw := json.RawMessage(`{"worker_contract":{"acceptance":[]}}`)
	f.spec = ports.FrozenSpec{Repo: f.repo, Base: ports.GitOID(git(f.repo.Root, "rev-parse", "HEAD")), Document: raw, Digest: contract.SHA256(raw)}
	repo := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"), ArtifactsDir: filepath.Join(f.root, "artifacts"),
		FrozenSpec: func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return f.spec, nil }}
	f.queries.Git, f.app.Worktrees, f.app.Products = repo, repo, repo
	path := filepath.Join(f.root, "node", "journal.db")
	must(t, sqlite.InitializeNode(f.ctx, path))
	journal, err := sqlite.OpenNode(f.ctx, path, contract.Codec{}, false)
	must(t, err)
	t.Cleanup(func() { must(t, journal.Close()) })
	binding, err := journal.BindNode(f.ctx, "fixture", node)
	must(t, err)
	h := &host.RuntimeHost{App: f.app, Queries: f.queries, Node: &binding}
	launch := launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		f.launches = append(f.launches, p)
		identity, err := f.process.Identify(ctx, os.Getpid())
		if err != nil {
			return ports.LaunchReceipt{}, err
		}
		claim := ports.RunClaim{TaskID: p.Task.ID, RunID: p.RunID, Identity: identity}
		run, err := f.store.ClaimRun(ctx, claim)
		if err != nil {
			return ports.LaunchReceipt{}, err
		}
		row, err := f.store.Task(ctx, p.Task.ID)
		if err != nil {
			return ports.LaunchReceipt{}, err
		}
		_, err = f.store.SettleRun(ctx, ports.RunOutcome{Run: run.Binding, ExpectedRevision: row.Revision, State: "blocked"})
		return ports.LaunchReceipt{State: ports.EffectApplied}, err
	}}
	f.node = &cluster.Node{Binding: binding, Journal: journal, Repositories: f.queries.Repos,
		Runtime: cluster.LocalNodeRuntime{Store: f.store, Journal: journal, Git: repo, Host: h, Launcher: launch}}
	handler := cluster.RPCHandler{Node: f.node, ControllerToken: fixtureNodeToken, AllowedHosts: map[string]bool{fixtureNodeHost: true}}
	f.rpc = cluster.RPCClient{Cluster: binding.Cluster, Endpoints: map[ports.NodeID]cluster.NodeEndpoint{
		binding.Node: {URL: "https://" + fixtureNodeHost, Token: fixtureNodeToken},
	}, HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		wire := decode[struct{ Operation string }](t, body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if f.replay && wire.Operation == "apply" {
			f.replay = false
			retry := r.Clone(r.Context())
			retry.Body = io.NopCloser(bytes.NewReader(body))
			again := httptest.NewRecorder()
			handler.ServeHTTP(again, retry)
			if again.Code != w.Code || !bytes.Equal(again.Body.Bytes(), w.Body.Bytes()) {
				t.Fatalf("node apply replay changed from %d %s to %d %s", w.Code, w.Body, again.Code, again.Body)
			}
		}
		if f.drop && wire.Operation == "apply" {
			f.drop = false
			return nil, errors.New("synthetic lost response after node settlement")
		}
		return w.Result(), nil
	})}}
	return f
}

func (f *maintenanceFixture) task() ports.ClusterTask {
	b := f.node.Binding
	return ports.ClusterTask{Task: ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo, Node: &b},
		Spec: f.spec, RawSpec: f.spec.Document, Version: 1, Desired: "run",
		Placement: ports.Placement{Node: b, Repo: f.repo.Alias, LocalTaskID: taskOne, Reserved: true}}
}

type maintenanceNodeAuthority struct {
	cluster.NodeAuthority
	task    ports.ClusterTask
	command ports.CommandRecord
	journal ports.NodeJournal
	before  func()
}

func (a *maintenanceNodeAuthority) WithTaskCommandFence(ctx context.Context, q ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord) error) error {
	if a.before != nil {
		fence := ports.NodeFence{Binding: q.Node, TaskID: q.Lease.TaskID, Epoch: q.Lease.Epoch, Version: q.Version}
		entry, err := a.journal.ReadCommand(ctx, fence, a.command)
		if err != nil {
			return err
		}
		if entry != nil && entry.State == ports.EffectUnknown {
			a.before()
			a.before = nil
		}
	}
	return fn(ctx, a.task, a.command)
}

func (a *maintenanceNodeAuthority) WithTaskCommandInputs(ctx context.Context, _ ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error) error {
	return fn(ctx, a.task, a.command, nil)
}

func (a *maintenanceNodeAuthority) SettleCommand(_ context.Context, s ports.ClusterSettlement) error {
	a.command = *s.Command
	return nil
}

func TestNodeV2MaintenanceEffectsAndReplay(t *testing.T) {
	f := newMaintenanceNode(t)
	a := &maintenanceNodeAuthority{task: f.task(), journal: f.node.Journal}
	f.node.Authority = a
	b := f.node.Binding
	epoch := ports.Epoch(0)
	apply := func(k ports.CommandKind, payload string, want ports.ErrorCode) ports.CommandRecord {
		t.Helper()
		epoch++
		id, err := contract.NewID("command")
		must(t, err)
		args := json.RawMessage(payload)
		sha, err := contract.ClusterCommandDigest(taskOne, string(k), a.task.Version, args)
		must(t, err)
		a.command = ports.CommandRecord{ID: ports.CommandID(id), TaskID: taskOne, Principal: "fixture", Kind: k, Version: a.task.Version,
			Payload: args, Digest: sha, State: ports.CommandUnknown}
		req := ports.LeaseCommand{Lease: ports.TaskLease{TaskID: taskOne, Owner: "fixture", Epoch: epoch}, Command: a.command.ID, Node: b, Version: a.command.Version}
		if k == ports.CommandRecheck {
			wrong := req
			wrong.Node.Instance = "retired-incarnation"
			_, err := f.rpc.Apply(f.ctx, b, wrong)
			requireCode(t, err, ports.ErrNodeIdentityMismatch)
		}
		out, err := f.rpc.Apply(f.ctx, b, req)
		if err != nil {
			row, readErr := f.store.Task(f.ctx, taskOne)
			t.Fatalf("%s: %v (launches=%d local state=%s, read=%v)", k, err, len(f.launches), row.Summary.State, readErr)
		}
		requireReply(t, decode[envelope.Result](t, out.Result), want)
		again, err := f.rpc.Apply(f.ctx, b, req)
		must(t, err)
		if out.State != again.State || !bytes.Equal(out.Result, again.Result) {
			t.Fatalf("%s retained receipt changed: %s vs %s", k, out.Result, again.Result)
		}
		return out
	}
	apply(ports.CommandSubmit, "{}", "")
	apply(ports.CommandSetReviewer, `{"kind":"codex","model":"synthetic-review-model","effort":"low"}`, "")
	row, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	if row.Reviewer == nil || row.Reviewer.Agent.Model == nil || *row.Reviewer.Agent.Model != "synthetic-review-model" {
		t.Fatalf("reviewer was not configured: %+v", row.Reviewer)
	}
	apply(ports.CommandSetReviewer, `{"kind":"invalid"}`, ports.ErrInvalidSpec)
	ask := apply(ports.CommandAsk, `{"kind":"confirm","question":"Proceed?","reason":"fixture"}`, "")
	qid, err := contract.CommandQuestionID(ask.ID)
	must(t, err)
	questions, err := f.store.Questions(f.ctx, pointer(taskOne), nil)
	must(t, err)
	if len(questions) != 1 || questions[0].ID != qid || questions[0].RunID == nil || *questions[0].RunID != f.launches[0].RunID {
		t.Fatalf("ask did not retain exactly one run-bound question: %+v", questions)
	}
	f.replay = true
	apply(ports.CommandRecheck, `{"checks_only":true}`, ports.ErrNotResumable)
	if f.replay {
		t.Fatal("fixture did not replay the rejected recheck over node RPC")
	}
	apply(ports.CommandAnswer, `{"question_id":"`+string(qid)+`","answer":"Proceed"}`, "")
	a.task.Version++
	apply(ports.CommandRecheck, `{"checks_only":true}`, "")
	if len(f.launches) != 2 || f.launches[1].Kind != ports.RunRecheck || !f.launches[1].ChecksOnly || !f.launches[1].VerificationOnly {
		t.Fatalf("recheck did not launch exactly one verification-only run: %+v", f.launches)
	}
	epoch++
	// Invalidate the fenced command after reservation and before the local effect.
	a.before = func() {
		a.task.Version++
		a.task.Desired = "stop"
	}
	id, err := contract.NewID("command")
	must(t, err)
	payload := json.RawMessage(`{"kind":"confirm","question":"Stale generation"}`)
	digest, err := contract.ClusterCommandDigest(taskOne, string(ports.CommandAsk), a.task.Version, payload)
	must(t, err)
	a.command = ports.CommandRecord{ID: ports.CommandID(id), TaskID: taskOne, Principal: "fixture", Kind: ports.CommandAsk, Version: a.task.Version,
		Payload: payload, Digest: digest, State: ports.CommandUnknown}
	stale := ports.LeaseCommand{Lease: ports.TaskLease{TaskID: taskOne, Owner: "fixture", Epoch: epoch}, Command: a.command.ID, Node: b, Version: a.command.Version}
	_, err = f.rpc.Apply(f.ctx, b, stale)
	requireCode(t, err, ports.ErrStaleRequest)
	stale.Lease.Epoch++
	reconciled, err := f.rpc.Apply(f.ctx, b, stale)
	must(t, err)
	requireReply(t, decode[envelope.Result](t, reconciled.Result), ports.ErrLaunchFailed)
	questions, err = f.store.Questions(f.ctx, pointer(taskOne), nil)
	must(t, err)
	if len(questions) != 1 {
		t.Fatalf("stale maintenance published a question: %+v", questions)
	}
	epoch = stale.Lease.Epoch
	apply(ports.CommandStop, "{}", "")
	dirty := filepath.Join(row.Worktree.Path, "untracked.txt")
	must(t, os.WriteFile(dirty, []byte("preserve me"), 0600))
	apply(ports.CommandCleanup, `{"confirm":false}`, ports.ErrUsage)
	apply(ports.CommandCleanup, `{"confirm":true}`, ports.ErrCleanupBlocked)
	if _, err := os.Stat(dirty); err != nil {
		t.Fatal(err)
	}
	must(t, os.Remove(dirty))
	apply(ports.CommandCleanup, `{"confirm":true}`, "")
	row, err = f.store.Task(f.ctx, taskOne)
	must(t, err)
	if _, err := os.Stat(row.Worktree.Path); row.WorktreeState != "removed" || !os.IsNotExist(err) {
		t.Fatalf("cleanup did not remove the exact checkout: %s, %v", row.WorktreeState, err)
	}
}

func maintenanceMCP(t *testing.T, h http.Handler, ctx context.Context, token, method string, params map[string]any) json.RawMessage {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	must(t, err)
	req := request(ctx, http.MethodPost, "/mcp", string(body), "")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var msg struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	must(t, json.Unmarshal(w.Body.Bytes(), &msg))
	if w.Code != http.StatusOK || len(msg.Result) == 0 || len(msg.Error) != 0 {
		t.Fatalf("MCP %s HTTP %d: %s", method, w.Code, w.Body)
	}
	return msg.Result
}

func TestPGClusterMaintenancePublicEntrypoints(t *testing.T) {
	pool, ctx := privatePostgres(t)
	f := newMaintenanceNode(t)
	b := f.node.Binding
	config := filepath.Join(f.root, "controller.json")
	must(t, os.WriteFile(config, []byte(`{
		"cluster_id":"fixture","dsn_env":"ATO_CLUSTER_FIXTURE_DSN","stdio_principal":"fixture","allowed_hosts":["fixture.invalid"],
		"nodes":{"edge":{"url":"https://node.invalid","token_env":"ATO_CLUSTER_FIXTURE_NODE_TOKEN","repositories":["demo"],"capacity":2}},
		"principals":{"fixture":{"token_env":"ATO_SERVER_TOKEN_FIXTURE","scopes":["read","control","maintain"],"grants":{"edge":["demo"]}}}
	}`), 0600))
	t.Setenv("ATO_CLUSTER_FIXTURE_DSN", pool.Config().ConnString())
	t.Setenv("ATO_CLUSTER_FIXTURE_NODE_TOKEN", fixtureNodeToken)
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", fixturePrincipalToken)
	runCLI := func(action string, args ...string) envelope.Result {
		t.Helper()
		var stdout, stderr bytes.Buffer
		argv := append([]string{"cluster", action, "--config", config}, args...)
		code := cli.Run(ctx, cli.Options{Out: &stdout, Err: &stderr}, argv)
		got := decode[envelope.Result](t, stdout.Bytes())
		if code == 0 != got.OK {
			t.Fatalf("%s exited %d: %s %s", action, code, stdout.String(), stderr.String())
		}
		return got
	}
	requireReply(t, runCLI("init"), "")
	var policy ports.JSONDocument
	var policySHA ports.SHA256
	must(t, pool.QueryRow(ctx, "SELECT policy,policy_sha256 FROM ato_cluster.meta").Scan(&policy, &policySHA))
	tokenSHA := contract.SHA256([]byte(fixtureNodeToken))
	a := &postgres.Store{Pool: pool, Cluster: b.Cluster, Policy: policy, PolicySHA: policySHA, Codec: contract.Codec{},
		Nodes: map[ports.NodeID]postgres.NodeConfig{b.Node: {Capacity: 2, Repositories: []ports.RepoAlias{f.repo.Alias}, TokenSHA: tokenSHA}}}
	now := time.Now().UTC()
	must(t, a.BindNodeHeartbeat(ctx, ports.NodeObservation{Binding: b, Capacity: 2, Repositories: []ports.RepoAlias{f.repo.Alias},
		ObservedAt: &now, Ready: true, Current: true, Runtime: &ports.RuntimeInstance{Binding: &b,
			Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}},
		[]ports.Repository{f.repo}, tokenSHA))
	f.node.Authority = a
	grants := map[ports.PrincipalID]cluster.PrincipalGrant{}
	principals := map[ports.PrincipalID]auth.Principal{}
	for _, actor := range []auth.Principal{
		{Name: "fixture", Token: fixturePrincipalToken, Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true, ports.ScopeMaintain: true}},
		{Name: "human", Token: "synthetic-human-token-0123456789", Scopes: map[ports.Scope]bool{ports.ScopeHuman: true}},
		{Name: "reader", Token: "synthetic-reader-token-0123456789", Scopes: map[ports.Scope]bool{ports.ScopeRead: true}},
		{Name: "elsewhere", Token: "synthetic-elsewhere-token-0123456789", Scopes: map[ports.Scope]bool{ports.ScopeMaintain: true}},
	} {
		repos := map[ports.RepoAlias]bool{"demo": actor.Name != "elsewhere"}
		actor.Authority, actor.Repos = ports.ClusterAuthority, repos
		grants[actor.Name] = cluster.PrincipalGrant{Scopes: actor.Scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{b.Node: repos}}
		principals[actor.Name] = actor
	}
	service, scheduler, err := cluster.NewController(a, a, a, f.rpc, grants, "test-scheduler", time.Minute, 5*time.Second)
	must(t, err)
	tick := func() {
		t.Helper()
		did, err := scheduler.Tick(ctx)
		must(t, err)
		if !did {
			t.Fatal("scheduler did not claim the pending command")
		}
	}
	gw := &gateway.Gateway{Backend: gateway.Backend{Commands: service, Authorizer: service.Auth}}
	handler := (&rest.Service{Gateway: gw, Config: auth.Config{Principals: principals,
		AllowedHosts: map[string]bool{"fixture.invalid": true}, MaxBodyBytes: 1 << 20},
		Ops: catalog.NetworkOperations(ports.ClusterAuthority), MCPPath: "/mcp"}).NewHandler()
	post := func(actor ports.PrincipalID, route, body, key string) envelope.Result {
		t.Helper()
		req := request(ctx, http.MethodPost, "/api/v1/tasks/"+string(taskOne)+"/"+route, body, key)
		req.Header.Set("Authorization", "Bearer "+principals[actor].Token)
		return replyFrom(t, handler, req)
	}
	task := f.task()
	_, err = a.AdmitCommand(ctx, ports.ClusterAdmission{Kind: ports.CommandSubmit, Task: task.Task, Frozen: &task,
		Request: ports.RequestIntent{Operation: ports.OpSubmit, Key: "seed", Digest: contract.SHA256([]byte("seed")),
			Caller: auth.NetworkCaller(principals["fixture"], ports.OriginCLI, ports.ClusterAuthority)}})
	must(t, err)
	tick()

	list := maintenanceMCP(t, handler, ctx, principals["reader"].Token, "tools/list", nil)
	for _, tool := range []string{"ato_land", "ato_ask", "ato_recheck", "ato_cleanup", "ato_set_reviewer"} {
		if bytes.Contains(list, []byte(`"`+tool+`"`)) {
			t.Fatalf("read-only MCP advertised %s", tool)
		}
	}
	requireReply(t, post("reader", "cleanup", `{"confirm":true}`, "forbidden"), ports.ErrForbidden)
	requireReply(t, post("elsewhere", "recheck", `{}`, "hidden"), ports.ErrNotFound)
	requireReply(t, post("fixture", "cleanup", `{}`, "unconfirmed"), ports.ErrUsage)
	requireReply(t, post("fixture", "reviewer", `{"kind":"codex","sandbox":"workspace-write"}`, "sandbox"), ports.ErrUsage)
	requireReply(t, post("fixture", "recheck", `{}`, ""), ports.ErrUsage)
	requireReply(t, post("fixture", "recheck", `{"generation":1}`, "caller-generation"), ports.ErrUsage)

	command := runCLI("set-reviewer", "--task-id", string(taskOne), "--request-id", "reviewer", "--kind", "codex", "--model", "synthetic-review-model")
	requireReply(t, command, "")
	f.drop = true
	tick()
	fixtureArgs := map[string]any{"request_id": "ask", "task_id": taskOne, "kind": "confirm", "question": "Proceed?"}
	content := maintenanceMCP(t, handler, ctx, principals["fixture"].Token, "tools/call",
		map[string]any{"name": "ato_ask", "arguments": fixtureArgs})
	called := decode[struct {
		StructuredContent envelope.Result `json:"structuredContent"`
	}](t, content)
	requireReply(t, called.StructuredContent, "")
	row, err := f.store.Task(ctx, taskOne)
	must(t, err)
	if row.Reviewer == nil {
		t.Fatal("lost reply discarded the committed reviewer change")
	}
	askBody := `{"kind":"confirm","question":"Proceed?"}`
	ask := post("fixture", "ask", askBody, "ask")
	requireReply(t, ask, "")
	requireReply(t, post("fixture", "ask", `{"kind":"confirm","question":"Different"}`, "ask"), ports.ErrRequestConflict)
	if !bytes.Equal(called.StructuredContent.Data, ask.Data) {
		t.Fatalf("MCP and REST returned different command identities: %s vs %s", called.StructuredContent.Data, ask.Data)
	}
	f.replay = true
	tick()
	if f.replay {
		t.Fatal("scheduler did not exercise the node apply replay")
	}
	ask = post("fixture", "ask", askBody, "ask")
	requireReply(t, ask, "")
	answer := decode[struct {
		ID    ports.RequestID `json:"request_id"`
		State string          `json:"state"`
	}](t, ask.Data)
	if answer.State != "open" || !contract.ValidID(string(answer.ID), "request") {
		t.Fatalf("ask did not report the observed question: %s", ask.Data)
	}
	requireReply(t, post("fixture", "recheck", `{"checks_only":true}`, "open-question"), "")
	tick()
	requireReply(t, post("fixture", "recheck", `{"checks_only":true}`, "open-question"), ports.ErrNotResumable)
	requireReply(t, post("human", "questions/"+string(answer.ID)+"/answer", `{"answer":"Proceed"}`, "answer"), "")
	tick()
	requireReply(t, post("fixture", "recheck", `{"checks_only":true}`, "checks-only"), "")
	tick()
	recheck := post("fixture", "recheck", `{"checks_only":true}`, "checks-only")
	requireReply(t, recheck, "")
	if receipt := decode[ports.ControlReceipt](t, recheck.Data); receipt.RunID == nil || !f.launches[len(f.launches)-1].ChecksOnly || len(f.launches) != 2 {
		t.Fatalf("wrong recheck receipt or launch: %+v, %v", receipt, f.launches)
	}
	requireReply(t, runCLI("stop", "--task-id", string(taskOne), "--request-id", "stop"), "")
	tick()
	requireReply(t, runCLI("cleanup", "--task-id", string(taskOne), "--request-id", "cleanup", "--confirm"), "")
	tick()
	requireReply(t, post("fixture", "cleanup", `{"confirm":true}`, "cleanup"), "")
	row, err = f.store.Task(ctx, taskOne)
	must(t, err)
	if row.WorktreeState != "removed" {
		t.Fatalf("cleanup did not reach the pinned worktree: %s", row.WorktreeState)
	}
}

type askTransportRecorder struct {
	ports.TaskCommands
	caller ports.Caller
	ask    ports.AskRequest
	calls  int
}

func (r *askTransportRecorder) Ask(_ context.Context, c ports.Caller, q ports.AskRequest) (ports.Question, error) {
	r.caller, r.ask = c, q
	r.calls++
	return ports.Question{TaskID: q.TaskID, State: "pending"}, nil
}

func TestClusterMaintenanceTransportScope(t *testing.T) {
	isolated(t)
	recorder := &askTransportRecorder{}
	cfg := auth.Config{Principals: map[ports.PrincipalID]auth.Principal{
		"controller": {Name: "controller", Token: fixturePrincipalToken, Authority: ports.ClusterAuthority, Scopes: map[ports.Scope]bool{ports.ScopeControl: true}},
		"reader":     {Name: "reader", Token: "reader-token", Authority: ports.ClusterAuthority, Scopes: map[ports.Scope]bool{ports.ScopeRead: true}},
		"local":      {Name: "local", Token: "fixture-token", Authority: ports.LocalAuthority, Scopes: map[ports.Scope]bool{ports.ScopeControl: true}},
	}, AllowedHosts: map[string]bool{"fixture.invalid": true}, MaxBodyBytes: 1 << 20}
	handler := (&rest.Service{Gateway: &gateway.Gateway{Backend: gateway.Backend{Commands: recorder}}, Config: cfg,
		Ops: catalog.NetworkOperations(ports.ClusterAuthority), MCPPath: "/mcp"}).NewHandler()
	args := map[string]any{"request_id": "stable-key", "task_id": taskOne, "kind": "confirm", "question": "Proceed?"}
	result := maintenanceMCP(t, handler, t.Context(), fixturePrincipalToken, "tools/call", map[string]any{"name": "ato_ask", "arguments": args})
	called := decode[struct {
		StructuredContent envelope.Result `json:"structuredContent"`
	}](t, result)
	requireReply(t, called.StructuredContent, "")
	if recorder.calls != 1 || recorder.caller.Origin != ports.OriginMCP || recorder.ask.Key == nil || *recorder.ask.Key != "stable-key" ||
		recorder.ask.TaskID != taskOne || recorder.ask.Question != "Proceed?" {
		t.Fatalf("wrong typed MCP request: %+v %+v", recorder.caller, recorder.ask)
	}
	for _, actor := range []ports.PrincipalID{"reader", "local"} {
		result := maintenanceMCP(t, handler, t.Context(), cfg.Principals[actor].Token, "tools/list", nil)
		if bytes.Contains(result, []byte(`"ato_ask"`)) {
			t.Fatalf("%s advertised the writable cluster tool: %s", actor, result)
		}
	}
	path := "/api/v1/tasks/" + string(taskOne) + "/ask"
	post := func(token, key string) envelope.Result {
		req := request(t.Context(), http.MethodPost, path, `{"kind":"confirm","question":"Proceed?"}`, key)
		req.Header.Set("Authorization", "Bearer "+token)
		return replyFrom(t, handler, req)
	}
	requireReply(t, post("reader-token", "stable-key"), ports.ErrForbidden)
	requireReply(t, post("fixture-token", "stable-key"), ports.ErrNotFound)
	requireReply(t, post(fixturePrincipalToken, ""), ports.ErrUsage)
	requireReply(t, post(fixturePrincipalToken, "stable-key"), "")
	if recorder.calls != 2 || recorder.caller.Origin != ports.OriginREST {
		t.Fatalf("unexpected REST dispatch: calls=%d origin=%s", recorder.calls, recorder.caller.Origin)
	}
}

func TestStandaloneRESTCleanupWithRealWorktree(t *testing.T) {
	f := newMaintenanceNode(t)
	b := localDecisionProductTask(t, f)
	row, err := f.store.Task(f.ctx, b.ID)
	must(t, err)
	path := row.Worktree.Path
	principal := f.cfg.Principals["fixture"]
	principal.LocalMaintenance = true
	f.cfg.Principals["fixture"] = principal
	reader := principal
	reader.Name = "reader"
	reader.Token = "reader-fixture"
	reader.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	f.cfg.Principals["reader"] = reader
	h := (&rest.Service{Config: f.cfg, Gateway: f.gw, Ops: catalog.NetworkOperations(ports.LocalAuthority)}).NewHandler()
	post := func(token, body string) (int, envelope.Result) {
		r := request(f.ctx, http.MethodPost, "/api/v1/tasks/"+string(b.ID)+"/cleanup", body, "feishu-clean-test")
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, decode[envelope.Result](t, w.Body.Bytes())
	}
	_, res := post(reader.Token, `{"confirm":true}`)
	requireReply(t, res, ports.ErrForbidden)
	_, res = post(principal.Token, `{"confirm":false}`)
	requireReply(t, res, ports.ErrUsage)
	if _, err = os.Stat(path); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		status, reply := post(principal.Token, `{"confirm":true}`)
		requireReply(t, reply, "")
		rec := decode[ports.ControlReceipt](t, reply.Data)
		if status != http.StatusAccepted || rec.Task.ID != b.ID || rec.State != ports.EffectApplied {
			t.Fatalf("status=%d receipt=%+v", status, rec)
		}
	}
	if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree still present: %v", err)
	}
}

func TestLandOnBoundExecutionNode(t *testing.T) {
	t.Run("completed", func(t *testing.T) { testLandOnNode(t, false, "") })
	t.Run("force review", func(t *testing.T) { testLandOnNode(t, true, "") })
	t.Run("wrong input digest", func(t *testing.T) { testLandOnNode(t, true, ports.ErrInputPending) })
	t.Run("wrong product", func(t *testing.T) { testLandOnNode(t, true, ports.ErrProductChanged) })
}

func TestClusterStatusSettledWorkerEvidence(t *testing.T) {
	f := newLocal(t)
	row := f.seed(t, taskOne, runOne, f.repo)
	run := f.claim(t, taskOne, runOne)
	current, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	reason := ports.ErrorCode("WORKER_BLOCKED")
	next := "Supply the missing fixture."
	_, err = f.store.SettleRun(f.ctx, ports.RunOutcome{Run: run, ExpectedRevision: current.Revision,
		State: "blocked", Reason: &reason, NextStep: &next, Stage: []byte(`{"stage_id":"implement","turn":3}`)})
	must(t, err)
	node := ports.NodeBinding{Cluster: "fixture", Node: "edge", Instance: "test-instance"}
	binding := row.Summary.Task
	binding.Node = &node
	h := host.RuntimeHost{App: f.app, Queries: f.queries, Node: &node}
	query := ports.NodeEvidenceRequest{TaskID: taskOne, Operation: ports.OpStatus,
		Status: &ports.StatusRequest{Target: ports.TaskTarget{TaskID: taskOne}}}
	read, err := h.ReadEvidence(f.ctx, binding, query)
	must(t, err)
	if read.Status == nil || read.Status.Run == nil || read.Status.Run.Binding.Attempt != 3 ||
		read.Status.Execution.Explanation.State != "idle" {
		t.Fatal("settled node evidence lost the worker attempt or execution state")
	}
	fields := decode[map[string]any](t, read.Status.Document)
	if fields["next_step"] != next {
		t.Fatalf("lost settled worker guidance: %v", fields["next_step"])
	}
}

func testLandOnNode(t *testing.T, forceReview bool, want ports.ErrorCode) {
	f := newMaintenanceNode(t)
	if forceReview {
		f.spec.Document = json.RawMessage(`{"worker_contract":{"acceptance":[{"id":"node","kind":"command","checks":[["grep","-qx","node product","verified"]]}]}}`)
		f.spec.Digest = contract.SHA256(f.spec.Document)
	}
	clusterTask := f.task()
	binding := clusterTask.Task
	git := fixtureGit(t, f.localFixture)
	git(f.repo.Root, "branch", "-M", "main")
	remote := filepath.Join(f.root, "remote.git")
	git(f.root, "init", "--bare", "--template=", remote)
	git(f.repo.Root, "remote", "add", "origin", "file://"+remote)
	wt, err := f.app.Worktrees.Create(f.ctx, binding, f.spec)
	must(t, err)
	_, err = f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}, Worktree: &wt, Spec: f.spec, Origin: ports.SubmissionOrigin{Kind: "cluster"}}, Run: &ports.RunPreparation{Task: binding, RunID: runOne, Kind: ports.RunInitial, Frozen: f.spec}})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(wt.Path, "verified"), []byte("node product"), 0600))
	if forceReview {
		settleCheckedLanding(t, f.localFixture, f.app.Products, wt)
	} else {
		product, err := f.app.Products.Snapshot(f.ctx, wt)
		must(t, err)
		raw, err := json.Marshal(map[string]any{"product_id": product.ID, "base": f.spec.Base, "run_id": runOne})
		must(t, err)
		fixtureSQL(t, f.localFixture, "UPDATE tasks SET status='completed', product_json=? WHERE id=?", string(raw), binding.ID)
		fixtureSQL(t, f.localFixture, "UPDATE runs SET phase='settled', outcome='completed',settled_at=created_at WHERE id=?", runOne)
	}
	f.app.Locks = platform.Locks{}
	id, err := contract.NewID("command")
	must(t, err)
	args := map[string]any{"push": true, "force_review": forceReview, "_instance_id": clusterTask.Placement.Node.Instance, "_run_id": runOne}
	// The completed case exercises an older command with no input fields.
	if forceReview {
		row, err := f.store.Task(f.ctx, binding.ID)
		must(t, err)
		args["_input_revision"], args["_input_sha256"] = 0, contract.SHA256([]byte("[]"))
		args["_product_id"] = row.Product.ID
		switch want {
		case ports.ErrInputPending:
			args["_input_sha256"] = contract.SHA256([]byte("wrong input"))
		case ports.ErrProductChanged:
			args["_product_id"] = "product-" + string(contract.SHA256([]byte("wrong product")))
		}
	}
	before := git(f.repo.Root, "rev-parse", "main")
	payload, err := json.Marshal(args)
	must(t, err)
	digest, err := contract.ClusterCommandDigest(binding.ID, string(ports.CommandLand), clusterTask.Version, payload)
	must(t, err)
	cmd := ports.CommandRecord{ID: ports.CommandID(id), TaskID: binding.ID, Principal: "fixture", Kind: ports.CommandLand, Version: clusterTask.Version, Payload: payload, Digest: digest, State: ports.CommandUnknown}
	f.node.Authority = &maintenanceNodeAuthority{task: clusterTask, command: cmd, journal: f.node.Journal}
	req := ports.LeaseCommand{Lease: ports.TaskLease{TaskID: binding.ID, Owner: "fixture", Epoch: 1}, Command: cmd.ID, Node: f.node.Binding, Version: cmd.Version}
	f.replay = true
	result, err := f.rpc.Apply(f.ctx, f.node.Binding, req)
	must(t, err)
	requireReply(t, decode[envelope.Result](t, result.Result), want)
	if want != "" {
		if f.replay || !bytes.Equal(before, git(f.repo.Root, "rev-parse", "main")) || len(git(remote, "for-each-ref", "refs/heads/")) != 0 {
			t.Fatal("rejected node landing changed a branch or lost its replay")
		}
		return
	}
	if f.replay || !bytes.Equal(git(f.repo.Root, "rev-parse", "main"), git(remote, "rev-parse", "main")) || string(git(remote, "show", "main:verified")) != "node product" {
		t.Fatal("execution node did not land, push and replay the same receipt")
	}
}
