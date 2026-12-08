package http

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
)

const (
	acceptanceTask = "task-10000000000000000000000000000001"
	acceptanceRoot = "task-10000000000000000000000000000002"
	acceptanceRun  = "run-10000000000000000000000000000001"
	acceptanceBase = "0000000000000000000000000000000000000001"
)

type workbenchAcceptanceFixture struct {
	ports.TaskQueries
	ports.TaskCommands
	view       ports.StatusView
	target     ports.TaskTarget
	rejectRead bool
	reject     bool
	read       int
	attempts   int
	accepted   []ports.AcceptRequest
	decision   *ports.DecisionReceipt
}

func (f *workbenchAcceptanceFixture) matches(target ports.TaskTarget) bool {
	if target.TaskID != f.target.TaskID {
		return false
	}
	if f.target.ChildTaskID == nil {
		return target.ChildTaskID == nil
	}
	return target.ChildTaskID != nil && *target.ChildTaskID == *f.target.ChildTaskID
}

func (f *workbenchAcceptanceFixture) Authorize(ctx context.Context, req ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	p, _ := auth.PrincipalFromContext(ctx)
	if req.Task == nil || !f.matches(*req.Task) || req.Caller != auth.NetworkCaller(p, ports.OriginREST, p.Authority) ||
		req.Operation == ports.OpTaskSurface && f.rejectRead || req.Operation == ports.OpAccept && f.reject {
		return ports.AuthorizedScope{}, contract.Error(ports.ErrNotFound, nil)
	}
	return ports.AuthorizedScope{Task: &f.view.Task.Task}, nil
}

func (f *workbenchAcceptanceFixture) Status(_ context.Context, _ ports.Caller, req ports.StatusRequest) (ports.StatusView, error) {
	f.read++
	if !f.matches(req.Target) || !req.Surface {
		return ports.StatusView{}, contract.Error(ports.ErrNotFound, nil)
	}
	return f.view, nil
}

func (f *workbenchAcceptanceFixture) standaloneRecord() ports.TaskRecord {
	status := record.Get[record.Object](record.Object{"status": f.view.Document}, "status")
	product := record.Get[record.Object](status, "product")
	p := &ports.Product{
		ID: record.Get[ports.ProductID](product, "product_id"), Base: acceptanceBase,
		Run: ports.RunBinding{Task: f.view.Task.Task, RunID: acceptanceRun},
	}
	return ports.TaskRecord{Summary: f.view.Task, Spec: ports.FrozenSpec{Base: acceptanceBase}, Product: p}
}

func (f *workbenchAcceptanceFixture) Accept(_ context.Context, caller ports.Caller, req ports.AcceptRequest) (ports.ControlReceipt, error) {
	f.attempts++
	m := f.view.SurfaceMember
	if m == nil {
		return ports.ControlReceipt{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	binding, err := parent.ResolveMemberAcceptance(*m, req)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: f.target.TaskID}, Stop: f.view.SurfaceStopped}
	if err := parent.CheckAcceptanceBinding(p, m, binding, req.Note, req.OccurrenceID); err != nil {
		return ports.ControlReceipt{}, err
	}
	m.State, m.Approval = "passed", binding
	f.decision = task.NewDecision(task.MemberDecision(m.Task.ID, *binding), caller, 1)
	detail, err := json.Marshal(map[string]*ports.DecisionReceipt{"decision": f.decision})
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	f.accepted = append(f.accepted, req)
	return ports.ControlReceipt{State: ports.EffectApplied, Detail: detail}, nil
}

func acceptanceFixture(state string, kind ports.TaskKind) *workbenchAcceptanceFixture {
	taskID, rootID, runID := ports.TaskID(acceptanceTask), ports.TaskID(acceptanceRoot), ports.RunID(acceptanceRun)
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	input := contract.SHA256([]byte("frozen input"))
	binding := ports.TaskBinding{ID: taskID, Kind: kind}
	view := ports.StatusView{
		Task:     ports.TaskSummary{Task: binding, State: ports.TaskState(state)},
		Run:      &ports.RunRecord{Binding: ports.RunBinding{Task: binding, RunID: runID}, State: ports.RunSettled},
		Document: ports.JSONDocument(fmt.Sprintf(`{"product":{"product_id":%q,"run_id":%q}}`, product, runID)),
		Criteria: []ports.CriterionEvidence{{Criterion: ports.Criterion{Kind: ports.ManualCriterion}, State: "pending"}},
	}
	if state == "blocked" {
		reason := ports.ErrorCode("MANUAL_REQUIRED")
		view.Task.Blocker = &reason
	}
	target := ports.TaskTarget{TaskID: taskID}
	if kind != ports.StandaloneTask {
		generation := ports.Generation(3)
		view.Task.Task.ParentID, view.Task.Task.Generation = &rootID, &generation
		target = ports.TaskTarget{TaskID: rootID, ChildTaskID: &taskID}
		view.Run.Binding.Task = view.Task.Task
		member := ports.ChildSnapshot{Task: view.Task.Task, State: "awaiting_acceptance", RunID: &runID, Generation: generation,
			Manifest:    &ports.IntegrationManifest{Digest: input},
			Artifact:    &ports.DependencyProduct{TaskID: taskID, RunID: runID, Generation: generation, ProductID: product},
			Observation: &view,
			Document:    ports.JSONDocument(`{"manual_criteria":["review"]}`),
		}
		p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: rootID}}
		return &workbenchAcceptanceFixture{view: presentation.MemberSurfaceView(p, member), target: target}
	} else if state == "completed" {
		decision := task.BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAccept, TaskID: taskID, RunID: &runID, ProductID: product})
		view.AcceptanceOccurrence = &decision
	}
	return &workbenchAcceptanceFixture{view: view, target: target}
}

func workbenchAcceptanceHandler(f *workbenchAcceptanceFixture, cluster bool) (*Service, http.Handler) {
	s, _ := testBrowserService()
	s.Cluster, s.BasePath = cluster, "/mounted"
	for name, p := range s.Config.Principals {
		if cluster {
			p.Authority = ports.ClusterAuthority
		}
		if name == "alice" {
			p.Scopes[ports.ScopeHuman] = true
		}
		s.Config.Principals[name] = p
	}
	if cluster {
		s.Ops = catalog.ServerOperations(ports.ClusterAuthority, false)
	}
	s.Gateway.Backend.Queries, s.Gateway.Backend.Commands, s.Gateway.Backend.Authorizer = f, f, f
	return s, s.NewHandler()
}

func acceptanceLink(f *workbenchAcceptanceFixture) string {
	q := url.Values{"task_id": {string(f.view.Task.Task.ID)}, "root_task_id": {string(f.target.TaskID)}}
	if f.view.AcceptanceOccurrence != nil {
		q.Set("occurrence_id", f.view.AcceptanceOccurrence.ID)
	}
	return "/mounted/workbench?" + q.Encode()
}

func workbenchAcceptanceForm(t *testing.T, w *httptest.ResponseRecorder) url.Values {
	t.Helper()
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `value="accept"`) {
		t.Fatalf("missing acceptance form: %d %s", w.Code, w.Body)
	}
	form := url.Values{"action": {"accept"}, "evidence": {"reviewed the product"}}
	for _, field := range []string{"binding", "request_id"} {
		match := regexp.MustCompile(`name="` + field + `" value="([a-z0-9-]+)"`).FindStringSubmatch(w.Body.String())
		if match == nil {
			t.Fatalf("form omitted %s: %s", field, w.Body)
		}
		form.Set(field, match[1])
	}
	return form
}

func TestWorkbenchAcceptanceDeepLinks(t *testing.T) {
	for _, kind := range []ports.TaskKind{ports.StandaloneTask, ports.ChildTask, ports.FinalTask} {
		for _, state := range []string{"awaiting_acceptance", "blocked", "completed"} {
			t.Run(string(kind)+"/"+state, func(t *testing.T) {
				f := acceptanceFixture(state, kind)
				s, h := workbenchAcceptanceHandler(f, kind != ports.StandaloneTask)
				var checkout *workbenchCheckoutFixture
				var current ports.Product
				if kind == ports.StandaloneTask {
					checkout = newWorkbenchCheckout(t, s, f)
					current = checkout.publish(t, "review this checkout")
				}
				link := acceptanceLink(f)
				anonymous := sendBrowserRequest(h, link, nil)
				if anonymous.Code != http.StatusUnauthorized || !strings.Contains(anonymous.Body.String(), `value="login"`) ||
					strings.Contains(anonymous.Body.String(), acceptanceTask) || f.read != 0 {
					t.Fatalf("anonymous task lookup: %d %s", anonymous.Code, anonymous.Body)
				}
				cookie := browserResponseCookie(t, sendBrowserRequest(h, link, url.Values{
					"action": {"login"}, "credential": {s.Config.Principals["alice"].Token},
				}), link)
				get := sendBrowserRequest(h, link, nil, cookie)
				if kind == ports.StandaloneTask && state != "completed" {
					row, err := checkout.store.Task(t.Context(), f.target.TaskID)
					if err != nil {
						t.Fatal(err)
					}
					if err := task.ValidateAcceptance(row, &current.ID, nil, nil, nil); err == nil {
						t.Fatal("standalone checkpoint unexpectedly admits acceptance")
					}
					assertReadOnlyAcceptance(t, get, f, http.StatusOK)
					assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, url.Values{"action": {"accept"}}, cookie), f, http.StatusConflict)
					return
				}
				form := workbenchAcceptanceForm(t, get)
				if f.attempts != 0 {
					t.Fatal("opening the link sent an acceptance")
				}
				response := sendBrowserRequest(h, link, form, cookie)
				if checkout != nil {
					checkout.assertDecision(t, response, current.ID)
					assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, nil, cookie), f, http.StatusOK)
					return
				}
				if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "操作已记录。") || len(f.accepted) != 1 {
					t.Fatalf("acceptance response: %d %s, calls=%d", response.Code, response.Body, len(f.accepted))
				}
				req := f.accepted[0]
				if !f.matches(req.Target) || req.Key == nil || string(*req.Key) != form.Get("request_id") ||
					string(req.Note) != form.Get("evidence") {
					t.Fatalf("incorrect command target or inputs: %+v", req)
				}
				if o := f.view.AcceptanceOccurrence; o != nil {
					if req.Binding != nil || req.OccurrenceID != o.ID || f.decision == nil || f.decision.State != "recorded" ||
						f.decision.Actor != "alice" || f.decision.Occurrence.ID != o.ID || f.decision.Occurrence.ProductID != o.ProductID {
						t.Fatalf("acceptance lost its occurrence: %+v", req)
					}
				}
				if m := f.view.SurfaceMember; m != nil && (m.Approval == nil || *m.Approval != *task.MemberAcceptance(*m)) {
					t.Fatalf("member approval was not recorded: %+v", m.Approval)
				}
				if refresh := sendBrowserRequest(h, link, nil, cookie); refresh.Code != http.StatusOK ||
					strings.Contains(refresh.Body.String(), `value="accept"`) {
					t.Fatalf("recorded approval still offers acceptance: %d %s", refresh.Code, refresh.Body)
				}
			})
		}
	}
}

func assertReadOnlyAcceptance(t *testing.T, w *httptest.ResponseRecorder, f *workbenchAcceptanceFixture, status int) {
	t.Helper()
	body := w.Body.String()
	if w.Code != status || !strings.Contains(body, "/mounted/tasks/"+acceptanceTask) ||
		!strings.Contains(body, "<code>"+string(f.view.Task.State)+"</code>") ||
		strings.Contains(body, `value="accept"`) || f.attempts != 0 {
		t.Fatalf("read-only acceptance returned %d and dispatched %d commands: %s", w.Code, f.attempts, body)
	}
	if reason := f.view.Task.Blocker; reason != nil && !strings.Contains(body, "<code>"+string(*reason)+"</code>") {
		t.Fatalf("read-only acceptance omitted the blocker: %s", body)
	}
}

func TestWorkbenchAcceptanceUsesParentCheckpoint(t *testing.T) {
	for _, state := range []string{"blocked", "completed", "passed"} {
		t.Run(state, func(t *testing.T) {
			f := acceptanceFixture("completed", ports.FinalTask)
			m := f.view.SurfaceMember
			m.State = state
			if state == "blocked" {
				m.Document = ports.JSONDocument(`{"error":"MANUAL_REQUIRED","manual_criteria":["review"]}`)
			}
			p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: f.target.TaskID}}
			f.view = presentation.MemberSurfaceView(p, *m)
			s, h := workbenchAcceptanceHandler(f, false)
			link := acceptanceLink(f)
			cookie := browserResponseCookie(t, sendBrowserRequest(h, link, url.Values{
				"action": {"login"}, "credential": {s.Config.Principals["alice"].Token},
			}), link)
			get := sendBrowserRequest(h, link, nil, cookie)
			if state != "passed" {
				if err := parent.CheckAcceptanceBinding(p, m, task.MemberAcceptance(*m), []byte("reviewed"), ""); err == nil {
					t.Fatal("fixture checkpoint unexpectedly admits acceptance")
				}
				assertReadOnlyAcceptance(t, get, f, http.StatusOK)
				assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, url.Values{"action": {"accept"}}, cookie), f, http.StatusConflict)
				return
			}
			form := workbenchAcceptanceForm(t, get)
			note := form.Get("evidence")
			form.Set("evidence", " ")
			if w := sendBrowserRequest(h, link, form, cookie); w.Code != http.StatusBadRequest || f.attempts != 0 {
				t.Fatalf("missing member note reached the command authority: %d %s", w.Code, w.Body)
			}
			form.Set("evidence", note)
			w := sendBrowserRequest(h, link, form, cookie)
			want := task.MemberDecision(m.Task.ID, *task.MemberAcceptance(*m))
			if w.Code != http.StatusOK || f.decision == nil || f.decision.Occurrence.ID != want.ID {
				t.Fatalf("passed checkpoint acceptance did not record current binding: %d %s", w.Code, w.Body)
			}
		})
	}
}

type workbenchCheckoutFixture struct {
	fixture  *workbenchAcceptanceFixture
	store    *sqlite.Local
	db       *sql.DB
	worktree ports.Worktree
	products *gitops.Repository
}

func newWorkbenchCheckout(t *testing.T, s *Service, f *workbenchAcceptanceFixture) *workbenchCheckoutFixture {
	t.Helper()
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(dir, "repo")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "/usr/bin/git", args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ALLOW_PROTOCOL="}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v\n%s%s", args, err, out, stderr.String())
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet", "--template=", repo)
	git("-C", repo, "-c", "user.name=Workbench Fixture", "-c", "user.email=fixture@example.invalid",
		"commit", "--quiet", "--allow-empty", "-m", "initial checkout")
	base := ports.GitOID(git("-C", repo, "rev-parse", "HEAD"))
	binding := f.view.Task.Task
	binding.Repository = ports.Repository{Root: repo, Key: ports.RepoKey(filepath.Join(repo, ".git"))}
	f.view.Task.Task, f.view.Run.Binding.Task = binding, binding
	spec := ports.FrozenSpec{Base: base, Repo: binding.Repository, Document: ports.JSONDocument(
		`{"schema_version":1,"worker_contract":{"agent":{"kind":"codex","transport":"app_server"},"acceptance":[{"id":"review","kind":"manual","description":"Review the fixture"}]}}`)}
	spec.Digest = contract.SHA256(spec.Document)

	codec := contract.Codec{}
	path := filepath.Join(dir, "tasks.db")
	if err := sqlite.InitializeLocal(ctx, path); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.OpenLocal(ctx, path, codec, "workbench-fixture", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	journalPath := sqlite.RequestPath(path)
	if err := sqlite.InitializeRequests(ctx, journalPath); err != nil {
		t.Fatal(err)
	}
	journal, err := sqlite.OpenRequests(ctx, journalPath, codec, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	products := &gitops.Repository{WorktreesDir: filepath.Join(dir, "worktrees"),
		FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
			row, err := store.Task(ctx, b.ID)
			return row.Spec, err
		}}
	wt, err := products.Create(ctx, binding, spec)
	if err != nil {
		t.Fatal(err)
	}
	run := f.view.Run.Binding.RunID
	if _, err := store.CreateTask(ctx, ports.TaskCreation{
		Task: ports.TaskRecord{Summary: f.view.Task, Spec: spec, Worktree: &wt},
		Run:  &ports.RunPreparation{Task: binding, RunID: run, Kind: ports.RunInitial, Frozen: spec},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE runs SET phase='settled',outcome='completed',settled_at=created_at WHERE id=?", run); err != nil {
		t.Fatal(err)
	}
	s.Gateway.Backend.Commands = &application.Local{Rows: store, Control: store, Journal: journal, Authorization: f,
		Products: products, Locks: platform.Locks{}, StateRoot: dir}
	return &workbenchCheckoutFixture{fixture: f, store: store, db: db, worktree: wt, products: products}
}

func (c *workbenchCheckoutFixture) writeProduct(t *testing.T, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(c.worktree.Path, "product.txt"), []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func (c *workbenchCheckoutFixture) publish(t *testing.T, contents string) ports.Product {
	t.Helper()
	c.writeProduct(t, contents)
	ctx, view := t.Context(), &c.fixture.view
	product, err := c.products.Snapshot(ctx, c.worktree)
	if err != nil {
		t.Fatal(err)
	}
	run := view.Run.Binding.RunID
	doc := fmt.Sprintf(`{"product_id":%q,"run_id":%q,"base":%q}`, product.ID, run, product.Base)
	if _, err := c.db.ExecContext(ctx, `UPDATE tasks SET status=?,reason=?,product_json=?,worktree_state='present' WHERE id=?`,
		view.Task.State, view.Task.Blocker, doc, view.Task.Task.ID); err != nil {
		t.Fatal(err)
	}
	view.Document = ports.JSONDocument(`{"product":` + doc + `}`)
	row, err := c.store.Task(ctx, view.Task.Task.ID)
	if err != nil {
		t.Fatal(err)
	}
	view.AcceptanceOccurrence = task.ProductDecision(row, &run)
	return product
}

func (c *workbenchCheckoutFixture) assertDecision(t *testing.T, w *httptest.ResponseRecorder, product ports.ProductID) {
	t.Helper()
	o := c.fixture.view.AcceptanceOccurrence
	if o == nil {
		t.Fatal("published product has no acceptance occurrence")
	}
	decision, err := c.store.ReadDecision(t.Context(), o.TaskID, o.ID)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "操作已记录。") || err != nil || decision.State != "recorded" ||
		decision.Actor != "alice" || decision.Occurrence.ID != o.ID || decision.Occurrence.ProductID != product {
		t.Fatalf("standalone acceptance: %d %s, decision=%+v, err=%v", w.Code, w.Body, decision, err)
	}
}

func TestWorkbenchLocalAcceptanceRequiresCurrentProductAndBase(t *testing.T) {
	f := acceptanceFixture("completed", ports.StandaloneTask)
	s, h := workbenchAcceptanceHandler(f, false)
	checkout := newWorkbenchCheckout(t, s, f)
	checkout.publish(t, "original checkout")
	link := acceptanceLink(f)
	cookie := browserResponseCookie(t, sendBrowserRequest(h, link, url.Values{
		"action": {"login"}, "credential": {s.Config.Principals["alice"].Token},
	}), link)
	form := workbenchAcceptanceForm(t, sendBrowserRequest(h, link, nil, cookie))
	checkout.writeProduct(t, "modified checkout")
	assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, nil, cookie), f, http.StatusOK)
	assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, form, cookie), f, http.StatusConflict)
	checkout.writeProduct(t, "original checkout")
	workbenchAcceptanceForm(t, sendBrowserRequest(h, link, nil, cookie))
	if _, err := checkout.db.ExecContext(t.Context(), `UPDATE tasks SET product_json=json_set(product_json,'$.base',?) WHERE id=?`,
		acceptanceBase, f.target.TaskID); err != nil {
		t.Fatal(err)
	}
	assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, nil, cookie), f, http.StatusOK)
	assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, form, cookie), f, http.StatusConflict)
}

func TestWorkbenchLocalAcceptanceWithoutCheckoutBackend(t *testing.T) {
	f := acceptanceFixture("completed", ports.StandaloneTask)
	s, h := workbenchAcceptanceHandler(f, false)
	checkout := newWorkbenchCheckout(t, s, f)
	checkout.publish(t, "review this checkout")
	link := acceptanceLink(f)
	cookie := browserResponseCookie(t, sendBrowserRequest(h, link, url.Values{
		"action": {"login"}, "credential": {s.Config.Principals["alice"].Token},
	}), link)
	form := workbenchAcceptanceForm(t, sendBrowserRequest(h, link, nil, cookie))
	s.Gateway.Backend.Commands = f
	assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, nil, cookie), f, http.StatusOK)
	assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, form, cookie), f, http.StatusConflict)
}

func TestWorkbenchAcceptanceIgnoresReceiptForEarlierProduct(t *testing.T) {
	f := acceptanceFixture("completed", ports.StandaloneTask)
	s, h := workbenchAcceptanceHandler(f, false)
	checkout := newWorkbenchCheckout(t, s, f)
	oldProduct := checkout.publish(t, "earlier product").ID
	id, run := f.target.TaskID, f.view.Run.Binding.RunID
	ctx := t.Context()
	old, err := checkout.store.Task(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checkout.store.RecordAcceptance(ctx, old, ports.AcceptRequest{Actor: ports.Caller{Principal: "previous-reviewer"}}); err != nil {
		t.Fatal(err)
	}
	currentProduct := checkout.publish(t, "replacement product").ID
	if oldProduct == currentProduct {
		t.Fatal("checkout snapshots must distinguish the two products")
	}
	current, err := checkout.store.Task(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, f.view.Criteria, err = checkout.store.VerificationSnapshot(ctx, current.Summary.Task, false); err != nil {
		t.Fatal(err)
	}
	if len(f.view.Criteria) != 1 || f.view.Criteria[0].State != "pending" {
		t.Fatalf("the new product must retain its pending manual criterion: %+v", f.view.Criteria)
	}
	link := acceptanceLink(f)
	cookie := browserResponseCookie(t, sendBrowserRequest(h, link, url.Values{
		"action": {"login"}, "credential": {s.Config.Principals["alice"].Token},
	}), link)
	receiptStatus := func(appliedProduct ports.ProductID) ports.JSONDocument {
		return ports.JSONDocument(fmt.Sprintf(`{"product":{"product_id":%q,"run_id":%q},"acceptance":{"state":"applied","run_id":%q,"product_id":%q}}`,
			currentProduct, run, run, appliedProduct))
	}
	f.view.Document = receiptStatus(currentProduct)
	assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, nil, cookie), f, http.StatusOK)
	f.view.Document = receiptStatus(oldProduct)
	workbenchAcceptanceForm(t, sendBrowserRequest(h, link, nil, cookie))
	// The local status projection also supports older summaries with just a run ID.
	f.view.Document = ports.JSONDocument(fmt.Sprintf(`{"product":{"product_id":%q,"run_id":%q},"acceptance":{"state":"applied","run_id":%q}}`,
		currentProduct, run, run))
	form := workbenchAcceptanceForm(t, sendBrowserRequest(h, link, nil, cookie))
	checkout.assertDecision(t, sendBrowserRequest(h, link, form, cookie), currentProduct)
}

func TestWorkbenchAcceptanceNoticeCannotApproveReplacementProduct(t *testing.T) {
	for _, kind := range []ports.TaskKind{ports.StandaloneTask, ports.FinalTask} {
		t.Run(string(kind), func(t *testing.T) {
			f := acceptanceFixture("completed", kind)
			s, h := workbenchAcceptanceHandler(f, false)
			var checkout *workbenchCheckoutFixture
			if kind == ports.StandaloneTask {
				checkout = newWorkbenchCheckout(t, s, f)
				checkout.publish(t, "earlier product")
			}
			old := f.view.AcceptanceOccurrence
			q := url.Values{"task_id": {acceptanceTask}, "root_task_id": {string(f.target.TaskID)},
				"product_id": {string(old.ProductID)}, "run_id": {string(*old.RunID)}}
			if kind == ports.FinalTask {
				q.Set("generation", fmt.Sprint(*old.Generation))
			}
			link := "/mounted/workbench?" + q.Encode()
			cookie := browserResponseCookie(t, sendBrowserRequest(h, link, url.Values{
				"action": {"login"}, "credential": {s.Config.Principals["alice"].Token},
			}), link)
			if m := f.view.SurfaceMember; m != nil {
				m.Artifact.ProductID = ports.ProductID("product-" + strings.Repeat("b", 64))
				f.view = presentation.MemberSurfaceView(ports.ParentSnapshot{Task: ports.TaskBinding{ID: f.target.TaskID}}, *m)
			} else {
				checkout.publish(t, "replacement product")
			}
			assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, nil, cookie), f, http.StatusConflict)
			assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, url.Values{"action": {"accept"}}, cookie), f, http.StatusConflict)
			q.Set("product_id", string(f.view.AcceptanceOccurrence.ProductID))
			workbenchAcceptanceForm(t, sendBrowserRequest(h, "/mounted/workbench?"+q.Encode(), nil, cookie))
			q.Set("run_id", "run-10000000000000000000000000000002")
			assertReadOnlyAcceptance(t, sendBrowserRequest(h, "/mounted/workbench?"+q.Encode(), nil, cookie), f, http.StatusConflict)
			if kind == ports.FinalTask {
				q.Set("run_id", acceptanceRun)
				q.Set("generation", "2")
				assertReadOnlyAcceptance(t, sendBrowserRequest(h, "/mounted/workbench?"+q.Encode(), nil, cookie), f, http.StatusConflict)
			}
		})
	}
}

func TestWorkbenchClusterStandaloneRequiresCheckoutWitness(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		storedFlag   bool
	}{
		{name: "unavailable criteria without pending flag", source: "cluster_snapshot"},
		{name: "stored flag after checkout changed", source: "cluster_snapshot", storedFlag: true},
		{name: "node status after checkout changed", source: "node_read", storedFlag: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := acceptanceFixture("completed", ports.StandaloneTask)
			o := f.view.AcceptanceOccurrence
			f.view.Execution.Source = tc.source
			if tc.source == "cluster_snapshot" {
				f.view.SurfaceRun, f.view.Run = o.RunID, nil
				reason := "source_unavailable"
				f.view.Criteria[0].Reason = &reason
			}
			status := record.Get[record.Object](record.Object{"status": f.view.Document}, "status")
			if err := status.Set("acceptance_occurrence", o); err != nil {
				t.Fatal(err)
			}
			if tc.storedFlag {
				row := f.standaloneRecord()
				row.Spec.Contract.Acceptance = []ports.Criterion{{ID: "review", Kind: ports.ManualCriterion}}
				pending := task.ManualActionPending(row)
				changed := ports.ProductID("product-" + strings.Repeat("b", 64))
				if !pending || contract.PublicError(task.ValidateAcceptance(row, &changed, nil, nil, nil)).Code != ports.ErrProductChanged {
					t.Fatal("fixture must have a stored pending product that fails checkout validation")
				}
				if err := status.Set("action_item_details", map[string]bool{"manual_pending": pending}); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			if f.view.Document, err = contract.Encode(status); err != nil {
				t.Fatal(err)
			}
			s, h := workbenchAcceptanceHandler(f, true)
			link := acceptanceLink(f)
			cookie := browserResponseCookie(t, sendBrowserRequest(h, link, url.Values{
				"action": {"login"}, "credential": {s.Config.Principals["alice"].Token},
			}), link)
			// Submit a form pinned to the stored occurrence, as a previously
			// rendered page would. The POST must repeat the eligibility check.
			pin, err := contract.Digest([]any{acceptanceTask, acceptanceTask, o.ProductID, *o.RunID, ports.Generation(0), ports.SHA256(""), o.ID})
			if err != nil {
				t.Fatal(err)
			}
			key, err := contract.NewID("request")
			if err != nil {
				t.Fatal(err)
			}
			form := url.Values{"action": {"accept"}, "binding": {string(pin)}, "request_id": {key}, "evidence": {"reviewed"}}
			assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, nil, cookie), f, http.StatusOK)
			assertReadOnlyAcceptance(t, sendBrowserRequest(h, link, form, cookie), f, http.StatusConflict)
		})
	}
}

func TestWorkbenchAcceptanceRejectsUnauthorizedAndStaleLinks(t *testing.T) {
	f := acceptanceFixture("completed", ports.StandaloneTask)
	s, h := workbenchAcceptanceHandler(f, false)
	checkout := newWorkbenchCheckout(t, s, f)
	checkout.publish(t, "original product")
	link := acceptanceLink(f)
	login := func(name ports.PrincipalID) *http.Cookie {
		t.Helper()
		return browserResponseCookie(t, sendBrowserRequest(h, link, url.Values{
			"action": {"login"}, "credential": {s.Config.Principals[name].Token},
		}), link)
	}
	alice, bob := login("alice"), login("bob")
	expect := func(w *httptest.ResponseRecorder, status int) {
		t.Helper()
		if w.Code != status || strings.Contains(w.Body.String(), `value="accept"`) || f.attempts != 0 {
			t.Fatalf("wanted %d, got %d and %d command attempts: %s", status, w.Code, f.attempts, w.Body)
		}
	}
	expect(sendBrowserRequest(h, link, nil, bob), http.StatusForbidden)
	f.rejectRead = true
	expect(sendBrowserRequest(h, link, nil, alice), http.StatusNotFound)
	f.rejectRead = false
	f.reject = true
	expect(sendBrowserRequest(h, link, nil, alice), http.StatusForbidden)
	f.reject = false

	wrongRoot := strings.Replace(link, "root_task_id="+acceptanceTask, "root_task_id="+acceptanceRoot, 1)
	expect(sendBrowserRequest(h, wrongRoot, nil, alice), http.StatusNotFound)
	badValue := "<script>alert(1)</script>"
	badLink := "/mounted/workbench?task_id=" + url.QueryEscape(badValue)
	malformed := sendBrowserRequest(h, badLink, nil, alice)
	expect(malformed, http.StatusBadRequest)
	if strings.Contains(malformed.Body.String(), badValue) {
		t.Fatal("malformed link was reflected in the response")
	}
	expect(sendBrowserRequest(h, link+"&task_id="+acceptanceRoot, nil, alice), http.StatusBadRequest)
	expect(sendBrowserRequest(h, "/mounted/workbench?task_id=%XX", nil, alice), http.StatusBadRequest)
	wrongOccurrence := strings.Replace(link, f.view.AcceptanceOccurrence.ID, "occurrence-"+strings.Repeat("b", 64), 1)
	expect(sendBrowserRequest(h, wrongOccurrence, nil, alice), http.StatusConflict)

	form := workbenchAcceptanceForm(t, sendBrowserRequest(h, link, nil, alice))
	req := httptest.NewRequest(http.MethodPost, browserTestOrigin+link, strings.NewReader(form.Encode()))
	req.AddCookie(alice)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://different.example.invalid")
	crossOrigin := httptest.NewRecorder()
	h.ServeHTTP(crossOrigin, req)
	expect(crossOrigin, http.StatusForbidden)

	linkWithoutOccurrence := "/mounted/workbench?task_id=" + acceptanceTask
	form = workbenchAcceptanceForm(t, sendBrowserRequest(h, linkWithoutOccurrence, nil, alice))
	checkout.publish(t, "replacement product")
	f.view.AcceptanceOccurrence = nil
	expect(sendBrowserRequest(h, linkWithoutOccurrence, form, alice), http.StatusConflict)
	f.view.Criteria[0].State = "passed"
	expect(sendBrowserRequest(h, linkWithoutOccurrence, nil, alice), http.StatusOK)
	f.view.Criteria = nil
	expect(sendBrowserRequest(h, linkWithoutOccurrence, nil, alice), http.StatusOK)
}

func TestWorkbenchPreservesProjectLink(t *testing.T) {
	s, _ := workbenchAcceptanceHandler(acceptanceFixture("completed", ports.StandaloneTask), false)
	s.Config.ExecutionBoardEnabled = true
	s.ExecutionBoardAssets = browserTestBoardAssets(t)
	h := s.NewHandler()
	const project = "project-10000000000000000000000000000001"
	link := "/mounted/workbench?project=" + project
	w := sendBrowserRequest(h, link, nil)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `name="project_id" value="`+project+`"`) {
		t.Fatalf("workbench login link %s: %d %s", link, w.Code, w.Body)
	}
	cookie := browserResponseCookie(t, sendBrowserRequest(h, "/mounted/workbench", url.Values{
		"action": {"login"}, "credential": {s.Config.Principals["alice"].Token}, "project_id": {project},
	}), link)
	w = sendBrowserRequest(h, link, nil, cookie)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `href="/mounted/workbench/board/?project_id=`+project+`"`) {
		t.Fatalf("workbench board link %s: %d %s", link, w.Code, w.Body)
	}
}

type workbenchArtifactFixture struct {
	*workbenchAcceptanceFixture
	patch    []byte
	manifest ports.ArtifactManifest
	reads    []int64
}

func (f *workbenchArtifactFixture) Inbox(context.Context, ports.Caller, ports.InboxRequest) (ports.Page[ports.Question], error) {
	return ports.Page[ports.Question]{}, nil
}

func (f *workbenchArtifactFixture) InputList(context.Context, ports.Caller, ports.InputListRequest) (ports.InputListView, error) {
	return ports.InputListView{}, nil
}

func (f *workbenchArtifactFixture) Artifact(_ context.Context, _ ports.Caller, id ports.TaskID) (ports.ArtifactManifest, error) {
	if id != f.manifest.Task {
		return ports.ArtifactManifest{}, contract.Error(ports.ErrNotFound, nil)
	}
	return f.manifest, nil
}

func (f *workbenchArtifactFixture) ArtifactRead(_ context.Context, _ ports.Caller, req ports.ArtifactReadRequest) (ports.ArtifactChunk, error) {
	if req.TaskID != f.manifest.Task || req.ArtifactID != f.manifest.ID || req.Offset < 0 || req.Offset >= f.manifest.Bytes {
		return ports.ArtifactChunk{}, contract.Error(ports.ErrNotFound, nil)
	}
	f.reads = append(f.reads, req.Offset)
	end := min(req.Offset+8, f.manifest.Bytes)
	chunk := ports.ArtifactChunk{Manifest: f.manifest, Offset: req.Offset, Data: f.patch[req.Offset:end]}
	if end < f.manifest.Bytes {
		chunk.NextOffset = &end
	}
	return chunk, nil
}

func (f *workbenchArtifactFixture) Authorize(ctx context.Context, req ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if req.Operation == ports.OpArtifactRead && req.Caller.Principal != "alice" {
		return ports.AuthorizedScope{}, contract.Error(ports.ErrNotFound, nil)
	}
	return f.workbenchAcceptanceFixture.Authorize(ctx, req)
}

func TestWorkbenchDownloadsArtifactFromTaskPage(t *testing.T) {
	patch := []byte("diff --git a/file b/file\n\x00\xff\n")
	f := &workbenchArtifactFixture{
		workbenchAcceptanceFixture: acceptanceFixture("completed", ports.StandaloneTask),
		patch:                      patch,
		manifest: ports.ArtifactManifest{
			ID: contract.SHA256([]byte("manifest")), Task: acceptanceTask,
			Bytes: int64(len(patch)), PatchSHA: contract.SHA256(patch),
		},
	}
	s, _ := workbenchAcceptanceHandler(f.workbenchAcceptanceFixture, false)
	s.Gateway.Backend.Queries, s.Gateway.Backend.Authorizer = f, f
	h := s.NewHandler()

	const entry = "/mounted/workbench"
	login := func(name, field, target string) *http.Cookie {
		t.Helper()
		form := url.Values{"action": {"login"}, "credential": {s.Config.Principals[ports.PrincipalID(name)].Token}}
		if field != "" {
			form.Set(field, acceptanceTask)
		}
		return browserResponseCookie(t, sendBrowserRequest(h, entry, form), target)
	}
	cookie := login("alice", "", entry)
	w := sendBrowserRequest(h, "/mounted/tasks/"+acceptanceTask, nil, cookie)
	match := regexp.MustCompile(`href="([^"]+)">取回任务产物</a>`).FindStringSubmatch(w.Body.String())
	if w.Code != http.StatusOK || match == nil {
		t.Fatalf("task page did not link to its artifact: %d %s", w.Code, w.Body)
	}
	link := match[1]
	w = sendBrowserRequest(h, link, nil)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `name="task_id" value="`+acceptanceTask+`"`) ||
		len(f.reads) != 0 {
		t.Fatalf("unauthenticated download did not preserve the task: %d %s", w.Code, w.Body)
	}
	cookie = login("alice", "task_id", link)
	w = sendBrowserRequest(h, link, nil, cookie)
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), patch) || len(f.reads) < 2 ||
		w.Header().Get("Content-Disposition") != `attachment; filename="`+acceptanceTask+`.patch"` {
		t.Fatalf("task artifact download failed: %d %q %v", w.Code, w.Body.Bytes(), w.Header())
	}
	bob := login("bob", "", entry)
	reads := len(f.reads)
	if w := sendBrowserRequest(h, link, nil, bob); w.Code != http.StatusNotFound || len(f.reads) != reads ||
		w.Header().Get("Content-Disposition") != "" {
		t.Fatalf("denied caller reached the artifact read: %d %s", w.Code, w.Body)
	}
}
