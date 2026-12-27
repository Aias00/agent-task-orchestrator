package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func requireCode(t *testing.T, err error, code ports.ErrorCode) {
	t.Helper()
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != code {
		t.Fatalf("error = %v, want %s", err, code)
	}
}

func requireReply(t *testing.T, reply envelope.Result, code ports.ErrorCode) {
	t.Helper()
	if code == "" && reply.OK {
		return
	}
	if code != "" && !reply.OK && reply.Error != nil && reply.Error.Code == code {
		return
	}
	t.Fatalf("reply = %+v, want code %q", reply, code)
}

func isolated(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	t.Setenv("HOME", root)
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("ATO_REPO_ROOT", "")
	return root
}

type fakeProcess struct {
	disposition  ports.ProcessDisposition
	inspectError error
	onInspect    func(context.Context)
	groupCalls   int
	children     ports.ProcessInspector
	self         *ports.ProcessIdentity
}

func (p *fakeProcess) Identify(ctx context.Context, pid int) (ports.ProcessIdentity, error) {
	if p.self != nil && pid == p.self.PID {
		return *p.self, nil
	}
	if p.children != nil && pid != os.Getpid() {
		return p.children.Identify(ctx, pid)
	}
	return ports.ProcessIdentity{PID: pid, Birth: "fixture-birth"}, nil
}
func (p *fakeProcess) Inspect(ctx context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
	if p.onInspect != nil {
		p.onInspect(ctx)
	}
	if p.children != nil && id.PID != os.Getpid() {
		return p.children.Inspect(ctx, id)
	}
	return ports.ProcessObservation{Identity: id, Disposition: p.disposition, GroupID: &id.PID}, p.inspectError
}
func (p *fakeProcess) Members(ctx context.Context, pgid int) ([]ports.ProcessIdentity, error) {
	if p.children != nil && pgid != os.Getpid() {
		return p.children.Members(ctx, pgid)
	}
	return nil, p.inspectError
}
func (p *fakeProcess) StopOwnedGroup(ctx context.Context, group ports.ProcessGroup, grace time.Duration) (ports.ProcessDisposition, error) {
	if p.children != nil && group.Leader.PID != os.Getpid() {
		return p.children.StopOwnedGroup(ctx, group, grace)
	}
	p.groupCalls++
	return p.disposition, p.inspectError
}

type localFixture struct {
	ctx        context.Context
	root, path string
	store      *sqlite.Local
	journal    *sqlite.Requests
	process    *fakeProcess
	app        *application.Local
	gw         *gateway.Gateway
	queries    *host.LocalQueries
	cfg        auth.Config
	repo       ports.Repository
}

func fixtureWorkerSpec(base ports.GitOID) ports.FrozenSpec {
	doc := ports.JSONDocument(`{"worker_contract":{"acceptance":[]}}`)
	return ports.FrozenSpec{Document: doc, Base: base, Digest: contract.SHA256(doc)}
}

func newLocal(t *testing.T) *localFixture {
	t.Helper()
	root := isolated(t)
	ctx := t.Context()
	path := filepath.Join(root, "tasks.db")
	must(t, sqlite.InitializeLocal(ctx, path))
	must(t, sqlite.InitializeRequests(ctx, sqlite.RequestPath(path)))
	process := &fakeProcess{disposition: ports.ProcessLive}
	codec := contract.Codec{}
	store, err := sqlite.OpenLocal(ctx, path, codec, "synthetic", false, process)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	journal, err := sqlite.OpenRequests(ctx, sqlite.RequestPath(path), codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, journal.Close()) })
	repo := ports.Repository{Alias: "demo", Root: filepath.Join(root, "demo"), Key: ports.RepoKey(filepath.Join(root, "demo", ".git"))}
	repos := map[ports.RepoAlias]ports.Repository{"demo": repo}
	trust := host.LocalTrust{Rows: store, Repos: repos}
	app := &application.Local{Rows: store, Runs: store, Control: store, Material: store, Journal: journal, Authorization: trust, Codec: codec,
		Stopper: runtime.Stopper{Rows: store, Runs: store, Inspector: process}, StateRoot: root, RejectMaterial: func([]byte) bool { return false }}
	queries := &host.LocalQueries{App: app, Store: store, Auth: trust, Repos: repos, Runtime: root}
	gw := &gateway.Gateway{Backend: gateway.Backend{Commands: app, Queries: queries, Authorizer: trust, Codec: codec, Projector: presentation.New()}}
	principal := auth.Principal{Name: "fixture", Token: "fixture-token", Scopes: map[ports.Scope]bool{}, Repos: map[ports.RepoAlias]bool{"demo": true}, Authority: ports.LocalAuthority}
	for _, meta := range catalog.LocalOperations {
		principal.Scopes[meta.Scope] = true
	}
	cfg := auth.Config{Principals: map[ports.PrincipalID]auth.Principal{principal.Name: principal}, AllowedHosts: map[string]bool{"fixture.invalid": true}, MaxBodyBytes: 1 << 20}
	return &localFixture{ctx: ctx, root: root, path: path, store: store, journal: journal, process: process, app: app, gw: gw, queries: queries, cfg: cfg, repo: repo}
}

func (f *localFixture) handler() http.Handler {
	return (&rest.Service{Config: f.cfg, Gateway: f.gw, Ops: catalog.LocalOperations, MCPPath: "/mcp"}).NewHandler()
}

func request(ctx context.Context, method, path, body, key string) *http.Request {
	r := httptest.NewRequest(method, "https://fixture.invalid"+path, bytes.NewBufferString(body)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer fixture-token")
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	return r
}

type resumeBindingRecorder struct {
	ports.TaskCommands
	bindings []*ports.ResumeBinding
}

func (r *resumeBindingRecorder) Resume(_ context.Context, _ ports.Caller, req ports.ResumeRequest) (ports.ControlReceipt, error) {
	r.bindings = append(r.bindings, req.Expected)
	return ports.ControlReceipt{}, nil
}

func TestResumeBindingAcrossRESTAndMCP(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	recorder := &resumeBindingRecorder{TaskCommands: f.app}
	f.gw.Backend.Commands = recorder
	h := f.handler()
	run, generation, epoch := runOne, ports.Generation(2), ports.Epoch(3)
	for _, surface := range []string{"REST", "MCP"} {
		t.Run(surface, func(t *testing.T) {
			resume := func(t *testing.T, key string, binding map[string]any) envelope.Result {
				t.Helper()
				if surface == "REST" {
					return replyFrom(t, h, request(f.ctx, http.MethodPost, taskPath(taskOne)+"/resume",
						jsonText(t, map[string]any{"expected_binding": binding}), key))
				}
				return workflowMCP(t, f, h, "ato_resume", map[string]any{
					"task_id": taskOne, "request_id": key, "expected_binding": binding,
				})
			}
			binding := map[string]any{"run_id": run, "generation": generation, "control_epoch": epoch}
			for _, tc := range []struct {
				name   string
				fields map[string]any
			}{
				{"null-flag", map[string]any{"only_if_blocked": nil}},
				{"string-flag", map[string]any{"only_if_blocked": "true"}},
				{"number-flag", map[string]any{"only_if_blocked": 1}},
				{"case-alias", map[string]any{"only_if_blockeD": false}},
				{"unicode-alias", map[string]any{"only_if_blocKed": false}},
				{"case-alias-with-flag", map[string]any{"only_if_blocked": true, "only_if_blockeD": false}},
				{"unicode-alias-with-flag", map[string]any{"only_if_blocked": true, "only_if_blocKed": false}},
				{"case-alias-with-run", map[string]any{"run_iD": run}},
				{"case-alias-with-generation", map[string]any{"generatioN": generation}},
				{"case-alias-with-epoch", map[string]any{"control_epocH": epoch}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					invalid := map[string]any{"run_id": run, "generation": generation, "control_epoch": epoch}
					for key, value := range tc.fields {
						invalid[key] = value
					}
					start := len(recorder.bindings)
					reply := resume(t, tc.name, invalid)
					if len(recorder.bindings) != start {
						t.Error("invalid resume binding reached the backend")
					}
					requireReply(t, reply, ports.ErrUsage)
				})
			}
			start := len(recorder.bindings)
			binding["only_if_blocked"] = true
			requireReply(t, resume(t, "blocked-only", binding), "")
			binding["only_if_blocked"] = false
			requireReply(t, resume(t, "explicit-false", binding), "")
			requireReply(t, resume(t, "nullable-binding", map[string]any{"run_id": nil, "generation": nil, "control_epoch": nil}), "")
			want := []*ports.ResumeBinding{
				{Run: &run, Generation: &generation, Epoch: &epoch, OnlyIfBlocked: true},
				{Run: &run, Generation: &generation, Epoch: &epoch},
				{},
			}
			if got := recorder.bindings[start:]; !reflect.DeepEqual(got, want) {
				t.Fatalf("unexpected resume bindings: %+v", got)
			}
		})
	}
}

func replyFrom(t *testing.T, h http.Handler, r *http.Request) envelope.Result {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return decode[envelope.Result](t, w.Body.Bytes())
}

func decode[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var result T
	must(t, json.Unmarshal(raw, &result))
	return result
}

const taskOne ports.TaskID = "task-00000000000000000000000000000001"
const taskTwo ports.TaskID = "task-00000000000000000000000000000002"
const runOne ports.RunID = "run-00000000000000000000000000000001"
const runTwo ports.RunID = "run-00000000000000000000000000000002"
const session = "12345678-1234-4234-9234-123456789abc"

func (f *localFixture) seed(t *testing.T, id ports.TaskID, run ports.RunID, repo ports.Repository) ports.TaskRecord {
	t.Helper()
	binding := ports.TaskBinding{ID: id, Kind: ports.StandaloneTask, Repository: repo}
	spec := ports.FrozenSpec{Base: "0000000000000000000000000000000000000001",
		Document: ports.JSONDocument(`{"schema_version":1,"worker_contract":{"agent":{"kind":"codex","transport":"app_server"},"acceptance":[]}}`)}
	spec.Digest = contract.SHA256(spec.Document)
	wt := ports.Worktree{Task: binding, Path: filepath.Join(f.root, string(id)), Ref: "ato/" + string(id), Base: spec.Base}
	target := session
	create := ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}, Spec: spec, Worktree: &wt,
		Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: &target}}}
	if run != "" {
		create.Run = &ports.RunPreparation{Task: binding, RunID: run, Kind: ports.RunInitial, Frozen: spec}
	}
	row, err := f.store.CreateTask(f.ctx, create)
	must(t, err)
	return row
}

func (f *localFixture) claim(t *testing.T, id ports.TaskID, run ports.RunID) ports.RunBinding {
	t.Helper()
	ident, err := f.process.Identify(f.ctx, os.Getpid())
	must(t, err)
	record, err := f.store.ClaimRun(f.ctx, ports.RunClaim{TaskID: id, RunID: run, Identity: ident})
	must(t, err)
	return record.Binding
}

func TestC02TransportTaskBinding(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, "", f.repo)
	other := ports.Repository{Root: filepath.Join(f.root, "hidden"), Key: "hidden"}
	f.seed(t, taskTwo, "", other)
	h := f.handler()
	path := "/api/v1/tasks/" + string(taskOne)
	requireReply(t, replyFrom(t, h, request(f.ctx, "GET", path, "", "")), "")
	requireReply(t, replyFrom(t, h, request(f.ctx, "GET", "/api/v1/tasks/"+string(taskTwo), "", "")), ports.ErrNotFound)
	requireReply(t, replyFrom(t, h, request(f.ctx, "GET", path+"?child_task_id="+string(taskTwo), "", "")), ports.ErrParentTaskControl)
	var out, stderr bytes.Buffer
	code := cli.Run(f.ctx, cli.Options{Gateway: f.gw, Out: &out, Err: &stderr}, []string{"status", string(taskOne), "--child-task-id", string(taskTwo)})
	if code == 0 {
		t.Fatalf("CLI accepted foreign selector: %s", out.String())
	}
	requireReply(t, decode[envelope.Result](t, out.Bytes()), ports.ErrParentTaskControl)
}

func TestC03TracePagesAndRevocation(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	f.seed(t, taskTwo, runTwo, f.repo)
	left, right := f.claim(t, taskOne, runOne), f.claim(t, taskTwo, runTwo)
	for range 205 {
		for _, b := range []ports.RunBinding{left, right} {
			must(t, f.store.SaveProgress(f.ctx, ports.RunProgress{Run: b, Event: &ports.Event{Kind: "fixture_event", Detail: json.RawMessage(`{}`)}}))
		}
	}
	h := f.handler()
	path := "/api/v1/tasks/" + string(taskOne) + "/trace"
	legacy := replyFrom(t, h, request(f.ctx, "GET", path, "", ""))
	requireReply(t, legacy, "")
	legacyFields := decode[map[string]json.RawMessage](t, legacy.Data)
	for _, field := range []string{"next_cursor", "paginated", "has_more"} {
		if _, exists := legacyFields[field]; exists {
			t.Fatalf("legacy trace contains pagination field %s", field)
		}
	}
	zero := ports.EventID(0)
	expected, err := f.store.Events(f.ctx, taskOne, &zero, 200)
	must(t, err)
	if len(expected) != 200 {
		t.Fatalf("first backend page size: %d", len(expected))
	}
	last := expected[199].Ref.ID
	tail, err := f.store.Events(f.ctx, taskOne, &last, 200)
	expected = append(expected, tail...)
	must(t, err)
	if len(expected) < 205 {
		t.Fatalf("fixture has only %d events", len(expected))
	}
	query := "?limit=17"
	count := 0
	for page := 0; page < 20; page++ {
		result := replyFrom(t, h, request(f.ctx, "GET", path+query, "", ""))
		requireReply(t, result, "")
		wire := decode[map[string]json.RawMessage](t, result.Data)
		if wire["next_cursor"] == nil {
			t.Fatal("paginated trace omitted its cursor")
		}
		got := decode[struct {
			Task   ports.TaskID `json:"task_id"`
			Events []struct {
				ID   ports.EventID
				Run  *ports.RunID `json:"run_id"`
				Kind string       `json:"kind"`
			}
			Cursor *ports.EventID `json:"next_cursor"`
		}](t, result.Data)
		if got.Task != taskOne || len(got.Events) != min(17, len(expected)-count) {
			t.Fatalf("invalid task or page size: %+v", got)
		}
		for _, e := range got.Events {
			if count >= len(expected) || e.ID != expected[count].Ref.ID ||
				(e.Kind == "fixture_event" && (e.Run == nil || *e.Run != runOne)) {
				t.Fatalf("event %d: %+v", count, e)
			}
			count++
		}
		if got.Cursor == nil {
			if count != len(expected) {
				t.Fatalf("last page ended at %d of %d, cursor=%v", count, len(expected), got.Cursor)
			}
			return
		}
		if count == len(expected) || count == 0 || *got.Cursor != expected[count-1].Ref.ID {
			t.Fatalf("wrong cursor: %+v", got)
		}
		query = fmt.Sprintf("?limit=17&cursor=%d", *got.Cursor)
		if page == 0 {
			p := f.cfg.Principals["fixture"]
			delete(p.Repos, "demo")
			requireReply(t, replyFrom(t, h, request(f.ctx, "GET", path+query, "", "")), ports.ErrNotFound)
			p.Repos["demo"] = true
		}
	}
	t.Fatal("trace never reached its last page")
}

type lostResponse struct {
	header http.Header
	writes int
}

func (w *lostResponse) Header() http.Header { return w.header }
func (*lostResponse) WriteHeader(int)       {}
func (w *lostResponse) Write([]byte) (int, error) {
	w.writes++
	return 0, errors.New("synthetic disconnect after commit")
}

func TestC04InputRequestLostResponse(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	path := "/api/v1/tasks/" + string(taskOne) + "/inputs"
	h := f.handler()
	const body = `{"text":"an isolated revision"}`
	lost := &lostResponse{header: make(http.Header)}
	h.ServeHTTP(lost, request(f.ctx, "POST", path, body, "fixture-request"))
	inputs, err := f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	if lost.writes != 1 || len(inputs) != 1 {
		t.Fatalf("fault must follow a commit: writes=%d inputs=%+v", lost.writes, inputs)
	}
	first := replyFrom(t, h, request(f.ctx, "POST", path, body, "fixture-request"))
	requireReply(t, first, "")
	second := replyFrom(t, h, request(f.ctx, "POST", path, body, "fixture-request"))
	requireReply(t, second, "")
	if !bytes.Equal(first.Data, second.Data) {
		t.Fatalf("receipt changed: %s vs %s", first.Data, second.Data)
	}
	requireReply(t, replyFrom(t, h, request(f.ctx, "POST", path, `{"text":"different"}`, "fixture-request")), ports.ErrRequestConflict)
	after, err := f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	if len(after) != 1 || after[0].Revision != inputs[0].Revision {
		t.Fatalf("replay altered input history: %+v", after)
	}
	runs, err := f.store.Runs(f.ctx, taskOne)
	must(t, err)
	if len(runs) != 1 || runs[0].Binding.RunID != runOne {
		t.Fatalf("run history changed: %+v", runs)
	}
}

type inputCommitFault struct {
	ports.TaskMaterialTx
}

func (f inputCommitFault) AppendInput(ctx context.Context, task ports.TaskBinding, principal ports.PrincipalID, origin ports.Origin,
	req ports.InputAddRequest) (ports.InputRecord, error) {
	row, err := f.TaskMaterialTx.AppendInput(ctx, task, principal, origin, req)
	if err != nil {
		return row, err
	}
	return row, errors.New("fixture crash after material transaction committed")
}

func TestInputRequestRecoversBetweenMaterialAndReceiptCommits(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	f.app.Material = inputCommitFault{TaskMaterialTx: f.store}
	path := "/api/v1/tasks/" + string(taskOne) + "/inputs"
	h := f.handler()
	const body = `{"text":"synthetic material"}`
	requireReply(t, replyFrom(t, h, request(f.ctx, "POST", path, body, "retry")), ports.ErrRequestUnresolved)
	before, err := f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	if len(before) != 1 || before[0].Revision != 1 {
		t.Fatalf("expected material to survive the lost acknowledgement: %+v", before)
	}
	f.app.Material = f.store
	retry := replyFrom(t, h, request(f.ctx, "POST", path, body, "retry"))
	requireReply(t, retry, "")
	items := replyFrom(t, h, request(f.ctx, "GET", path, "", ""))
	requireReply(t, items, "")
	type material struct {
		ID       string         `json:"id"`
		Revision ports.Revision `json:"revision"`
		Text     string         `json:"text"`
		Digest   ports.SHA256   `json:"digest"`
	}
	page := decode[struct {
		Inputs []material `json:"inputs"`
	}](t, items.Data)
	saved := decode[material](t, retry.Data)
	if len(page.Inputs) != 1 || page.Inputs[0] != saved || saved.ID != before[0].ID || saved.Digest != before[0].Digest ||
		saved.Revision != before[0].Revision || saved.Text != before[0].Text {
		t.Fatalf("recovered receipt %s differs from input listing %s", retry.Data, items.Data)
	}
	after, err := f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	if len(after) != 1 || after[0].ID != before[0].ID || after[0].Revision != before[0].Revision {
		t.Fatalf("replay created a new revision: %+v", after)
	}
}

func TestLocalCLIInboxWithoutTaskKeepsNetworkTaskScope(t *testing.T) {
	f := newLocal(t)
	for _, id := range []ports.TaskID{taskOne, taskTwo} {
		f.seed(t, id, "", f.repo)
		_, err := f.store.OpenQuestion(f.ctx, ports.Question{
			TaskID: id, Kind: "question", Text: "Synthetic question", Reason: "fixture",
		}, nil)
		must(t, err)
	}
	var stdout, stderr bytes.Buffer
	opts := cli.Options{Gateway: f.gw, Out: &stdout, Err: &stderr}
	if code := cli.Run(f.ctx, opts, []string{"inbox", "--limit", "1"}); code != 0 {
		t.Fatalf("inbox exit %d: %s %s", code, stdout.String(), stderr.String())
	}
	reply := decode[envelope.Result](t, stdout.Bytes())
	requireReply(t, reply, "")
	var page struct {
		Requests   []json.RawMessage `json:"requests"`
		Count      int               `json:"count"`
		NextCursor *int              `json:"next_cursor"`
		TaskID     *ports.TaskID     `json:"task_id"`
	}
	must(t, json.Unmarshal(reply.Data, &page))
	if page.Count != 2 || len(page.Requests) != 1 || page.NextCursor == nil || *page.NextCursor != 1 || page.TaskID != nil {
		t.Fatalf("unscoped inbox page: %s", reply.Data)
	}
	principal := f.cfg.Principals["fixture"]
	caller := auth.NetworkCaller(principal, ports.OriginREST, ports.LocalAuthority)
	requireReply(t, f.gw.Call(f.ctx, caller, ports.OpInbox, nil), ports.ErrUsage)
	requireReply(t, f.gw.Call(f.ctx, auth.LocalCaller(), ports.OpInbox, map[string]any{
		"child_task_id": string(taskOne),
	}), ports.ErrUsage)
	requireReply(t, f.gw.Call(f.ctx, auth.LocalCaller(), ports.OpInbox, map[string]any{
		"task_id": string(taskOne), "child_task_id": "invalid",
	}), ports.ErrInvalidID)
	requireReply(t, f.gw.Call(f.ctx, auth.LocalCaller(), ports.OpInbox, map[string]any{
		"limit": int64(101),
	}), ports.ErrUsage)
}
