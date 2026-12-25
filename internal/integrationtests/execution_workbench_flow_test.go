package integrationtests

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/web/workbench"
)

const (
	flowPrefix = "/cluster"
	flowBoard  = flowPrefix + "/workbench/board"
	flowAPI    = flowPrefix + "/workbench/api/v1"
	flowToken  = "synthetic-board-personal-token-for-tests"
	flowTarget = "tenant_example/cli_example/oc_example"
)

type flowHTTP struct {
	origin string
	client *http.Client
}

func (h flowHTTP) detailPath(t *testing.T, target ...string) string {
	t.Helper()
	t.Setenv("ATO_WORKBENCH_URL", h.origin+flowBoard+"/")
	var out strings.Builder
	args := append([]string{"web", "--print-url"}, target...)
	code, handled := cli.RunStandalone(t.Context(), cli.Options{Out: &out}, args)
	path, ok := strings.CutPrefix(strings.TrimSpace(out.String()), h.origin)
	if !handled || code != 0 || !ok || !strings.HasPrefix(path, flowBoard+"/tasks/") {
		t.Fatalf("invalid Workbench link for %v: %q", args, out.String())
	}
	return path
}

func (h flowHTTP) request(t *testing.T, method, path, body string, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, h.origin+path, strings.NewReader(body))
	must(t, err)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := h.client.Do(req)
	must(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	must(t, err)
	return resp.StatusCode, resp.Header, raw
}

func (h flowHTTP) expect(t *testing.T, want int, method, path, body string, headers map[string]string) (http.Header, []byte) {
	t.Helper()
	status, response, raw := h.request(t, method, path, body, headers)
	if status != want {
		t.Fatalf("%s %s = %d, want %d: %s", method, path, status, want, raw)
	}
	return response, raw
}

func flowData[T any](t *testing.T, raw []byte) T {
	t.Helper()
	res := decode[envelope.Result](t, raw)
	requireReply(t, res, "")
	return decode[T](t, res.Data)
}

func flowWait(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if done() {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func startFlowServer(t *testing.T, root string, services *host.Services, repo ports.Repository) (flowHTTP, func(bool, bool, bool)) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	must(t, err)
	addr := listener.Addr().(*net.TCPAddr)
	must(t, listener.Close())
	origin := "http://" + addr.String()
	config := filepath.Join(root, "flow-config.json")
	t.Setenv("ATO_SERVER_TOKEN_EXECUTION_FLOW", flowToken)
	writeConfig := func(enabled, actions, target bool) {
		t.Helper()
		principal := map[string]any{"token_env": "ATO_SERVER_TOKEN_EXECUTION_FLOW", "personal": true,
			"scopes": []string{"read", "control", "human"}, "repositories": []string{string(repo.Alias)}}
		if target {
			principal["notification_targets"] = map[string][]string{"feishu": {flowTarget}}
		}
		raw, err := json.Marshal(map[string]any{
			"allowed_hosts": []string{addr.String()}, "allowed_origins": []string{origin},
			"execution_board_enabled": enabled, "execution_board_actions": actions,
			"repositories": map[ports.RepoAlias]string{repo.Alias: repo.Root},
			"principals":   map[string]any{"operator": principal},
		})
		must(t, err)
		tmp := config + ".new"
		must(t, os.WriteFile(tmp, raw, 0600))
		must(t, os.Rename(tmp, config))
	}
	writeConfig(true, false, true)
	ctx, cancel := context.WithCancel(t.Context())
	exit := make(chan int, 1)
	go func() {
		exit <- cli.Run(ctx, cli.Options{Host: services, Gateway: services.Gateway, Out: os.Stdout, Err: os.Stderr}, []string{
			"serve", "--host", "127.0.0.1", "--port", fmt.Sprint(addr.Port), "--config", config, "--base-path", flowPrefix,
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case code := <-exit:
			if code != 0 {
				t.Errorf("ato serve exit %d", code)
			}
		case <-time.After(8 * time.Second):
			t.Error("ato serve did not exit")
		}
	})
	jar, err := cookiejar.New(nil)
	must(t, err)
	// Let the server's 15-second operation deadline bound parent normalization
	// when the real Git probes are running under the race detector.
	client := &http.Client{Jar: jar, Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	t.Cleanup(client.CloseIdleConnections)
	flowWait(t, "isolated ato serve", func() bool {
		res, err := client.Get(origin + flowBoard)
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return res.StatusCode == http.StatusUnauthorized
	})
	return flowHTTP{origin, client}, func(enabled, actions, target bool) {
		t.Helper()
		writeConfig(enabled, actions, target)
		must(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))
	}
}

func TestExecutionWorkbenchFlow(t *testing.T) {
	root := isolated(t)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_AUTHOR_NAME", "Fixture")
	t.Setenv("GIT_AUTHOR_EMAIL", "fixture@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "Fixture")
	t.Setenv("GIT_COMMITTER_EMAIL", "fixture@example.invalid")
	ctx := t.Context()
	repoRoot := filepath.Join(root, "repo")
	must(t, os.Mkdir(repoRoot, 0700))
	git := fixtureGit(t, &localFixture{ctx: ctx, root: root})
	git(repoRoot, "init", "--object-format=sha1")
	git(repoRoot, "commit", "--allow-empty", "-m", "base")
	base := ports.GitOID(git(repoRoot, "rev-parse", "HEAD"))
	repo := ports.Repository{Alias: "demo", Root: repoRoot, Key: ports.RepoKey(filepath.Join(repoRoot, ".git"))}

	_, err := host.Maintenance(ctx, host.LayoutFromEnv(), "initialize", "local")
	must(t, err)
	services, err := host.Bootstrap(ctx)
	must(t, err)
	t.Cleanup(func() { must(t, services.Close()) })
	installFlowExecutor(t, root, services)
	// The only provider for this fixture is implemented by the test.
	services.App.Preflight = nil
	services.Queries.Parent.Local.Preflight = nil
	fixtureExecutorFields(services.Executor).Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		err := req.Hooks.Usage(ctx, ports.UsageSample{Run: req.Dispatch.Run, Provider: ports.ProviderCodex,
			Source: "fixture", Input: pointer(int64(0)), Detail: json.RawMessage(`{"mode":"delta","scope":"invocation","event":"fixture"}`)})
		return ports.WorkerResult{Status: ports.WorkerBlocked, Reported: true, Blocker: "Synthetic worker needs an answer."}, err
	})
	frozen, err := services.App.Codec.NormalizeTask(ctx, ports.SpecNormalization{Repository: repo, Source: ports.SpecSource{
		RepoAlias: repo.Alias, RawSpec: fmt.Appendf(nil, `{"schema_version":1,"repo":%q,"base_ref":%q,
		"worker_contract":{"objective":"Synthetic workbench flow","scope":"fixture repo","authorization":"fixture only",
		"acceptance":[{"id":"ready","kind":"command","description":"fixture file","checks":[["test","-f","ready.txt"]]}]}}`, repo.Alias, base),
	}})
	must(t, err)
	binding := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: repo}
	wt, err := services.App.Worktrees.Create(ctx, binding, frozen)
	must(t, err)
	prep := ports.RunPreparation{Task: binding, RunID: runOne, Kind: ports.RunInitial, Frozen: frozen, Worktree: &wt}
	_, err = services.Local.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: binding}, Spec: frozen, Worktree: &wt,
	}, Run: &prep})
	must(t, err)
	must(t, services.Executor.Execute(ctx, prep))
	initial, err := services.Local.Run(ctx, runOne)
	must(t, err)
	if initial.Reason == nil || *initial.Reason != "WORKER_BLOCKED" {
		t.Fatalf("initial execution did not retain a known worker result: %+v", initial)
	}
	q, err := services.Local.OpenQuestion(ctx, ports.Question{TaskID: taskOne, Kind: "clarification", Text: "Synthetic question body."}, nil)
	must(t, err)
	if q.Occurrence == nil {
		t.Fatal("no bound question occurrence")
	}

	web, reload := startFlowServer(t, root, services, repo)
	auth := map[string]string{"Authorization": "Bearer " + flowToken}
	taskAPI := flowAPI + "/tasks/" + string(taskOne)
	path := flowAPI + "/execution-board?assigned_to_me=true"
	if !t.Run("packaged_deep_link_and_read_only", func(t *testing.T) {
		deep := web.detailPath(t, "--task-id", string(taskOne), "--run-id", string(runOne))
		web.expect(t, 401, "GET", deep, "", map[string]string{"Accept": "text/html"})
		form := url.Values{"action": {"login"}, "credential": {flowToken}}
		h, _ := web.expect(t, 303, "POST", deep, form.Encode(), map[string]string{
			"Content-Type": "application/x-www-form-urlencoded", "Origin": web.origin,
		})
		if h.Get("Location") != deep {
			t.Fatalf("login did not preserve deep link: %s", h.Get("Location"))
		}
		h, page := web.expect(t, 200, "GET", deep, "", map[string]string{"Accept": "text/html"})
		if h.Get("Cache-Control") != "no-store" || !strings.Contains(h.Get("Content-Security-Policy"), "connect-src 'self'") ||
			!strings.Contains(string(page), `content="`+flowAPI+`/"`) || !strings.Contains(string(page), `name="ato-board-actions" content="false"`) {
			t.Fatalf("incorrect navigation shell: %v %s", h, page)
		}
		verifyFlowAssets(t, web, page)
		web.expect(t, 404, "GET", flowBoard+"/assets/absent.js", "", map[string]string{"Accept": "text/html"})
		h, raw := web.expect(t, 200, "GET", path, "", nil)
		pageData := flowData[ports.ExecutionBoardPage](t, raw)
		if pageData.AssignedCount != 1 || len(pageData.Groups) != 1 || pageData.Groups[0].Root.DisplayPhase != ports.PhaseNeedsInput ||
			strings.Contains(string(raw), q.Text) {
			t.Fatalf("wrong inbox summary or body disclosed: %s", raw)
		}
		web.expect(t, 304, "GET", path, "", map[string]string{"If-None-Match": h.Get("ETag")})
		web.expect(t, 403, "POST", taskAPI+"/questions/"+string(q.ID)+"/answer", `{}`, map[string]string{"Origin": web.origin})
	}) {
		return
	}

	var deliveryPath string
	var notice ports.BoardNotice
	if !t.Run("uncertain_delivery_and_target_revocation", func(t *testing.T) {
		routes := flowPrefix + "/api/v1/notification-routes"
		headers := map[string]string{"Authorization": auth["Authorization"], "Idempotency-Key": "flow-route", "Content-Type": "application/json"}
		_, raw := web.expect(t, 200, "POST", routes, fmt.Sprintf(`{"task_id":%q,"channel":"feishu","target":%q,"events":["question"]}`, taskOne, flowTarget), headers)
		route := flowData[ports.NotificationRoute](t, raw)
		outbox := routes + "/" + route.ID + "/outbox"
		_, raw = web.expect(t, 200, "GET", outbox, "", auth)
		pending := flowData[[]ports.BoardNotice](t, raw)
		if len(pending) != 1 || pending[0].OccurrenceID != q.Occurrence.ID || strings.Contains(string(raw), q.Text) {
			t.Fatalf("wrong notification: %s", raw)
		}
		deliveryPath = outbox + "/" + pending[0].ID
		deliveryHeaders := map[string]string{"Authorization": auth["Authorization"], "Content-Type": "application/json"}
		_, raw = web.expect(t, 200, "POST", deliveryPath+"/begin", "{}", deliveryHeaders)
		notice = flowData[ports.BoardNotice](t, raw)
		if notice.State != ports.BoardNoticeUncertain || notice.Attempt == "" || notice.Receipt != "" {
			t.Fatalf("send intent was not retained: %+v", notice)
		}
		web.expect(t, 200, "GET", deliveryPath+"?attempt_id="+notice.Attempt, "", auth)
		_, raw = web.expect(t, 200, "GET", outbox, "", auth)
		if len(flowData[[]ports.BoardNotice](t, raw)) != 0 {
			t.Fatalf("uncertain send was offered again: %s", raw)
		}
		web.expect(t, 409, "POST", deliveryPath+"/begin", "{}", deliveryHeaders)

		reload(true, true, false)
		flowWait(t, "revoked Feishu target", func() bool {
			status, _, _ := web.request(t, "GET", deliveryPath+"?attempt_id="+notice.Attempt, "", auth)
			return status == 404
		})
		// Restore the grant to inspect the original delivery after the simulated
		// transport failure. Restore does not schedule a second send attempt.
		reload(true, true, true)
		flowWait(t, "restored Feishu target", func() bool {
			status, _, raw := web.request(t, "GET", deliveryPath, "", auth)
			return status == 200 && flowData[ports.BoardNotice](t, raw).Attempt == notice.Attempt
		})
		_, raw = web.expect(t, 200, "GET", outbox, "", auth)
		if len(flowData[[]ports.BoardNotice](t, raw)) != 0 {
			t.Fatalf("restored route replayed uncertain delivery: %s", raw)
		}
	}) {
		return
	}

	if !t.Run("bound_answer_resume_and_run_usage", func(t *testing.T) {
		questionPath := flowPrefix + notice.Path
		if !strings.HasPrefix(questionPath, flowBoard+"?") {
			t.Fatalf("notification does not target the workbench: %q", questionPath)
		}
		web.expect(t, 200, "GET", questionPath, "", map[string]string{"Accept": "text/html"})
		_, raw := web.expect(t, 200, "GET", taskAPI+"/inbox", "", nil)
		if !strings.Contains(string(raw), q.Text) || !strings.Contains(string(raw), q.Occurrence.ID) {
			t.Fatalf("question is unavailable to assigned operator: %s", raw)
		}
		answerHeaders := map[string]string{"Origin": web.origin, "Idempotency-Key": "flow-answer", "Content-Type": "application/json"}
		answerPath := taskAPI + "/questions/" + string(q.ID) + "/answer"
		answer := fmt.Sprintf(`{"occurrence_id":%q,"answer":"Proceed with the fixture"}`, q.Occurrence.ID)
		_, first := web.expect(t, 200, "POST", answerPath, answer, answerHeaders)
		_, again := web.expect(t, 200, "POST", answerPath, answer, answerHeaders)
		if firstReceipt, replay := flowData[ports.ControlReceipt](t, first), flowData[ports.ControlReceipt](t, again); firstReceipt.State != ports.EffectApplied ||
			replay.State != firstReceipt.State || string(replay.Detail) != string(firstReceipt.Detail) {
			t.Fatalf("answer replay diverged: %s / %s", first, again)
		}
		_, raw = web.expect(t, 200, "GET", taskAPI+"/decisions/"+q.Occurrence.ID, "", nil)
		if receipt := flowData[ports.DecisionReceipt](t, raw); receipt.State != "recorded" || receipt.Occurrence.ID != q.Occurrence.ID {
			t.Fatalf("wrong decision receipt %s", raw)
		}
		web.expect(t, 409, "GET", deliveryPath+"?attempt_id="+notice.Attempt, "", auth)
		_, raw = web.expect(t, 200, "GET", path, "", nil)
		if flowData[ports.ExecutionBoardPage](t, raw).AssignedCount != 0 {
			t.Fatalf("answered question remains assigned: %s", raw)
		}

		resumeHeaders := map[string]string{"Origin": web.origin, "Idempotency-Key": "flow-resume", "Content-Type": "application/json"}
		status, _, raw := web.request(t, "POST", taskAPI+"/resume", "{}", resumeHeaders)
		if status != http.StatusAccepted {
			active, err := services.Local.ActiveRunID(ctx, taskOne)
			must(t, err)
			if active != nil {
				run, _ := services.Local.Run(ctx, *active)
				log, _ := os.ReadFile(filepath.Join(services.Layout.RuntimeRoot, string(taskOne), string(*active), "runner.log"))
				t.Logf("active run: %s state=%s stage=%s launch=%+v\n%s", *active, run.State, run.Stage, run.Launch, log)
			}
			t.Fatalf("resume = %d: %s", status, raw)
		}
		resumed := flowData[ports.ControlReceipt](t, raw)
		if resumed.RunID == nil || *resumed.RunID == runOne || resumed.State != ports.EffectApplied {
			t.Fatalf("resume did not launch a new run: %s", raw)
		}
		flowWait(t, "resumed run and real host check", func() bool {
			run, err := services.Local.Run(ctx, *resumed.RunID)
			must(t, err)
			if run.State != ports.RunSettled {
				return false
			}
			if run.Outcome == nil || *run.Outcome != "completed" {
				log, _ := os.ReadFile(filepath.Join(services.Executor.RuntimeRoot, string(taskOne), string(*resumed.RunID), "runner.log"))
				_, _, evidence := web.request(t, "GET", taskAPI+"/evidence?section=checks", "", nil)
				checks, _ := services.Local.CurrentChecks(ctx, taskOne, resumed.RunID)
				t.Fatalf("resumed run failed: %s\n%s\n%+v\n%s", run.Stage, evidence, checks, log)
			}
			return true
		})
		_, raw = web.expect(t, http.StatusAccepted, "POST", taskAPI+"/resume", "{}", resumeHeaders)
		if replay := flowData[ports.ControlReceipt](t, raw); replay.RunID == nil || *replay.RunID != *resumed.RunID {
			t.Fatalf("resume replay launched another run: %s", raw)
		}
		_, raw = web.expect(t, 200, "GET", taskAPI+"/evidence?section=run_usage", "", nil)
		usage := flowData[ports.RunUsagePage](t, raw)
		prior := slices.IndexFunc(usage.Runs, func(row ports.RunUsage) bool { return row.Run == runOne })
		next := slices.IndexFunc(usage.Runs, func(row ports.RunUsage) bool { return row.Run == *resumed.RunID })
		if prior < 0 || next < 0 || len(usage.Runs) != 2 || usage.Runs[prior].Input == nil || *usage.Runs[prior].Input != 0 ||
			usage.Runs[prior].Output != nil || usage.Runs[next].Input != nil || usage.Runs[next].Total != nil {
			t.Fatalf("usage gap or measured zero lost across resume: %s", raw)
		}
	}) {
		return
	}

	t.Run("concurrent_parents_and_registration_delay", func(t *testing.T) {
		testFlowParentRegistration(t, web, services, repo, base)
	})

	t.Run("create_reviewed_task_and_stop", func(t *testing.T) {
		headers := map[string]string{"Origin": web.origin, "Content-Type": "application/json", "Idempotency-Key": "create-with-review"}
		body := fmt.Sprintf(`{"repo":"demo","spec":{"schema_version":1,"repo":"demo","base_ref":%q,"reviewer":{"agent":{"kind":"codex"},"max_review_rounds":5},"worker_contract":{"objective":"Review the fixture","scope":"fixture","authorization":"fixture only","acceptance":[{"id":"delivery","kind":"manual","description":"Inspect result"}]}}}`, base)
		_, raw := web.expect(t, 200, "GET", flowAPI+"/repositories", "", nil)
		if !strings.Contains(string(raw), `"alias":"demo"`) {
			t.Fatalf("missing repository: %s", raw)
		}
		var created ports.TaskID
		for range 2 {
			_, raw = web.expect(t, 202, "POST", flowAPI+"/board/tasks", body, headers)
			receipt := flowData[ports.SubmissionReceipt](t, raw)
			if created != "" && receipt.Task.ID != created {
				t.Fatal("submit replay created another task")
			}
			created = receipt.Task.ID
		}
		row, err := services.Local.Task(ctx, created)
		must(t, err)
		if row.Reviewer == nil || row.Reviewer.MaxRounds != 5 {
			t.Fatal("incorrect frozen review budget")
		}
		headers["Idempotency-Key"] = "stop-created-task"
		for range 2 {
			web.expect(t, 200, "POST", flowAPI+"/tasks/"+string(created)+"/stop", "{}", headers)
		}
	})

	t.Run("feature_rollback_and_reenable", func(t *testing.T) {
		reload(false, false, true)
		flowWait(t, "board feature disabled", func() bool {
			status, _, _ := web.request(t, "GET", flowBoard, "", nil)
			return status == 404
		})
		web.expect(t, 404, "GET", path, "", nil)
		web.expect(t, 200, "GET", flowPrefix+"/api/v1/tasks/"+string(taskOne), "", auth)
		reload(true, false, true)
		flowWait(t, "read-only board restored", func() bool {
			status, _, raw := web.request(t, "GET", flowBoard, "", nil)
			return status == 200 && strings.Contains(string(raw), `name="ato-board-actions" content="false"`)
		})
		_, raw := web.expect(t, 200, "GET", taskAPI+"/decisions/"+q.Occurrence.ID, "", nil)
		if receipt := flowData[ports.DecisionReceipt](t, raw); receipt.Occurrence.ID != q.Occurrence.ID {
			t.Fatalf("rollback lost recorded decision: %s", raw)
		}
	})
}

func testFlowParentRegistration(t *testing.T, web flowHTTP, services *host.Services, repo ports.Repository, base ports.GitOID) {
	t.Helper()
	ctx := t.Context()
	gate := filepath.Join(services.Layout.Home, "operator-releases-worker")
	t.Cleanup(func() { must(t, os.WriteFile(gate, nil, 0600)) })
	worker := func(title string, argv ...string) map[string]any {
		return map[string]any{"objective": title, "scope": "fixture repo", "authorization": "fixture only",
			"acceptance": []map[string]any{{"id": "fixture", "kind": "command", "description": "fixture artifact", "checks": [][]string{argv}}}}
	}
	type childSpec struct {
		Key      string         `json:"child_key"`
		Deps     []string       `json:"depends_on"`
		Contract map[string]any `json:"worker_contract"`
	}
	submit := func(key string, children []childSpec, finalCheck ...string) ports.TaskID {
		t.Helper()
		spec := map[string]any{"schema_version": 1, "repo": repo.Alias, "base_ref": base, "max_parallel": 2,
			"worker_contract": worker(key, finalCheck...), "children": children}
		body, err := json.Marshal(map[string]any{"repo": repo.Alias, "spec": spec})
		must(t, err)
		_, raw := web.expect(t, http.StatusAccepted, "POST", flowPrefix+"/api/v1/tasks", string(body), map[string]string{
			"Authorization": "Bearer " + flowToken, "Idempotency-Key": key, "Content-Type": "application/json",
		})
		return flowData[ports.SubmissionReceipt](t, raw).Task.ID
	}
	var children []childSpec
	var upstream []string
	for i := 1; i <= 15; i++ {
		name := fmt.Sprintf("member-%02d", i)
		deps := []string{}
		if i > 13 {
			deps = upstream
		}
		children = append(children, childSpec{name, deps, worker(name, "test", "-f", name+".txt")})
		if i <= 13 {
			upstream = append(upstream, name)
		}
	}
	large := submit("flow-large", children, "test", "-f", "member-15.txt")
	small := submit("flow-small", []childSpec{{"hold", []string{}, worker("held member", "test", "-f", "hold.txt")}},
		"test", "-f", "hold.txt")
	tick := func(id ports.TaskID) {
		t.Helper()
		must(t, services.ParentEngine.TickLocal(ctx, id))
	}
	snapshot := func(id ports.TaskID) ports.ParentSnapshot {
		t.Helper()
		p, err := services.Parents.Parent(ctx, id)
		must(t, err)
		return p
	}
	board := func(path string) ports.ExecutionBoardPage {
		t.Helper()
		_, raw := web.expect(t, 200, "GET", path, "", nil)
		return flowData[ports.ExecutionBoardPage](t, raw)
	}
	group := func(page ports.ExecutionBoardPage, id ports.TaskID) ports.ExecutionBoardGroup {
		t.Helper()
		for _, group := range page.Groups {
			if group.Root.TaskID == id {
				return group
			}
		}
		t.Fatalf("parent %s not visible in board response", id)
		return ports.ExecutionBoardGroup{}
	}
	member := func(g ports.ExecutionBoardGroup, key string) ports.ExecutionCard {
		t.Helper()
		for _, card := range g.Members {
			if card.ChildKey == key {
				return card
			}
		}
		t.Fatalf("child %q missing from parent %s", key, g.Root.TaskID)
		return ports.ExecutionCard{}
	}
	tick(small)
	tick(large)
	readAll := flowAPI + "/execution-board"
	initial := board(readAll)
	a, b := group(initial, large), group(initial, small)
	waiting := member(a, "member-14")
	if a.Summary.MaxParallel != 2 || a.Summary.ChildCount != 15 || b.Summary.ChildCount != 1 ||
		waiting.DisplayPhase != ports.PhaseWaitingDependency || len(waiting.WaitingFor) != 13 || member(b, "hold").RunID == nil ||
		member(a, "member-01").RunID == nil || member(a, "member-02").RunID == nil || member(a, "member-03").RunID != nil {
		t.Fatalf("concurrent parents, slot limit or dependency fence missing: large %+v, small %+v, waiting %+v", a.Summary, b.Summary, waiting)
	}
	must(t, os.WriteFile(gate, nil, 0600))

	flowWait(t, "thirteen registered members and two dispatched members", func() bool {
		tick(large)
		p := snapshot(large)
		return p.Children[13].RunID != nil && p.Children[14].RunID != nil
	})
	flowWait(t, "both final ordinary members passed on the host", func() bool {
		p := snapshot(large)
		for _, member := range p.Children[13:] {
			run, err := services.Local.Run(ctx, *member.RunID)
			must(t, err)
			if run.State != ports.RunSettled {
				return false
			}
			if run.Outcome == nil || *run.Outcome != "completed" {
				t.Fatalf("member %s failed before registration: %s", member.Task.ChildName, run.Stage)
			}
		}
		return true
	})
	largePath := readAll + "?root_task_id=" + string(large)
	before := group(board(largePath), large)
	if before.Summary.Passed != 13 || before.Summary.ChildCount != 15 {
		t.Fatalf("host passed inflated registered progress: %+v", before.Summary)
	}
	unregistered := []ports.ExecutionCard{member(before, "member-14"), member(before, "member-15")}
	for _, card := range unregistered {
		if card.DisplayPhase != ports.PhaseAwaitingParentReceipt || card.ChecksPassedAt == nil || card.ProductID == "" || card.Generation == nil {
			t.Fatalf("host-passed member lacks current binding: %+v", card)
		}
	}
	deep := web.detailPath(t, "--task-id", string(large), "--child-task-id", string(unregistered[0].TaskID),
		"--run-id", string(*unregistered[0].RunID))
	web.expect(t, 200, "GET", deep, "", map[string]string{"Accept": "text/html"})
	if playwright := os.Getenv("ATO_BOARD_PLAYWRIGHT"); playwright != "" {
		browserCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
		defer cancel()
		script := filepath.Join("..", "..", "web", "workbench", "tests", "registration-browser.mjs")
		cmd := exec.CommandContext(browserCtx, "node", script, playwright, web.origin+flowBoard+"/", flowToken, web.origin+deep)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("13/15 browser check: %v\n%s", err, out)
		}
		t.Log(strings.TrimSpace(string(out)))
	}
	tick(large)
	after := group(board(largePath), large)
	visibleAt := time.Now()
	if after.Summary.Passed != 15 || after.Summary.ChildCount != 15 || after.FinalAcceptance == nil ||
		after.FinalAcceptance.RunID == nil || after.Root.RawStatus == "completed" {
		t.Fatalf("ordinary progress must leave a distinct final node: %+v", after)
	}
	for _, prior := range unregistered {
		card := member(after, prior.ChildKey)
		if card.TaskID != prior.TaskID || card.RunID == nil || *card.RunID != *prior.RunID || card.Generation == nil || *card.Generation != *prior.Generation ||
			card.ProductID != prior.ProductID || card.DisplayPhase != ports.PhasePassed || card.PhaseSince == nil ||
			card.PhaseSince.Before(*prior.ChecksPassedAt) || visibleAt.Before(*card.PhaseSince) {
			t.Fatalf("invalid registration of the same host proof: before %+v, after %+v", prior, card)
		}
		evidence := flowAPI + "/tasks/" + string(large) + "/evidence?section=manifest&child_task_id=" + string(card.TaskID)
		_, raw := web.expect(t, 200, "GET", evidence, "", nil)
		proof := flowData[struct {
			Receipt *struct {
				ports.ExecutionBinding
				ID      string          `json:"receipt_id"`
				At      *int64          `json:"at"`
				Product ports.ProductID `json:"product_id"`
			} `json:"registered_receipt"`
		}](t, raw).Receipt
		if proof == nil || proof.ID == "" || proof.At == nil || proof.TaskID != prior.TaskID || proof.Product != prior.ProductID ||
			proof.RunID == nil || *proof.RunID != *prior.RunID || proof.Generation == nil || *proof.Generation != *prior.Generation {
			t.Fatalf("registration receipt does not match the host proof: %s", raw)
		}
		t.Logf("%s host_pass_to_parent_registration=%s parent_registration_to_board_response=%s",
			card.ChildKey, card.PhaseSince.Sub(*prior.ChecksPassedAt), visibleAt.Sub(*card.PhaseSince))
	}
	for _, id := range []ports.TaskID{large, small} {
		flowWait(t, "parent final verification and settlement", func() bool {
			tick(id)
			return snapshot(id).Status == "completed"
		})
	}
	if done := group(board(largePath), large); done.Root.RawStatus != "completed" ||
		done.FinalAcceptance.ChildKey != parent.Final || done.FinalAcceptance.DisplayPhase != ports.PhasePassed {
		t.Fatalf("final acceptance did not complete the parent: %+v", done)
	}
}

var flowAsset = regexp.MustCompile(`(?:src|href)="(/cluster/workbench/board/assets/[^"]+)"`)
var flowFont = regexp.MustCompile(`url\((\./)?([a-zA-Z0-9_-]+\.woff2)\)`)

func verifyFlowAssets(t *testing.T, web flowHTTP, page []byte) {
	t.Helper()
	files, err := workbench.Release()
	must(t, err)
	var script, style, font bool
	for _, tag := range flowAsset.FindAllSubmatch(page, -1) {
		path := string(tag[1])
		h, raw := web.expect(t, 200, "GET", path, "", nil)
		want, err := fs.ReadFile(files, strings.TrimPrefix(path, flowBoard+"/"))
		must(t, err)
		if string(raw) != string(want) || !strings.Contains(h.Get("Cache-Control"), "immutable") {
			t.Fatalf("asset is not from the versioned release: %s", path)
		}
		script = script || strings.HasSuffix(path, ".js")
		if strings.HasSuffix(path, ".css") {
			style = true
			for _, ref := range flowFont.FindAllSubmatch(raw, -1) {
				_, data := web.expect(t, 200, "GET", flowBoard+"/assets/"+string(ref[2]), "", nil)
				if !strings.HasPrefix(string(data), "wOF2") {
					t.Fatal("font payload is not WOFF2")
				}
				font = true
			}
		}
	}
	if !script || !style || !font {
		t.Fatalf("missing local script (%t), CSS (%t), or fonts (%t)", script, style, font)
	}
}

func installFlowExecutor(t *testing.T, root string, services *host.Services) {
	t.Helper()
	exe, err := os.Executable()
	must(t, err)
	path := filepath.Join(root, "flow-executor")
	shellQuote := "'" + strings.ReplaceAll(exe, "'", "'\"'\"'") + "'"
	source := "#!/bin/sh\nexec " + shellQuote + " -test.run='^TestWorkbenchFixtureExecutor$' -- \"$@\"\n"
	must(t, os.WriteFile(path, []byte(source), 0700))
	services.App.Launcher.(*runtime.Launcher).Executable = path
}

// The normal launcher gates this subprocess on its durable PID and run binding.
func TestWorkbenchFixtureExecutor(t *testing.T) {
	index := slices.Index(os.Args, runtime.ExecutorArgument)
	if index < 0 {
		t.Skip("internal executor fixture")
	}
	services, err := host.Bootstrap(t.Context())
	must(t, err)
	t.Cleanup(func() { must(t, services.Close()) })
	fixtureExecutorFields(services.Executor).Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		name := req.Dispatch.Run.Task.ChildName
		if name == "hold" {
			gate := filepath.Join(services.Layout.Home, "operator-releases-worker")
			wait, cancel := context.WithTimeout(ctx, 25*time.Second)
			defer cancel()
			ticker := time.NewTicker(30 * time.Millisecond)
			defer ticker.Stop()
			for {
				if _, err := os.Stat(gate); err == nil {
					break
				}
				select {
				case <-wait.Done():
					return ports.WorkerResult{}, wait.Err()
				case <-ticker.C:
				}
			}
		}
		if name == "" {
			name = "ready"
		}
		err := os.WriteFile(filepath.Join(req.Worktree, name+".txt"), []byte("synthetic recovery\n"), 0600)
		return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, err
	})
	handled, err := host.ServeInternalExecutor(t.Context(), os.Args[index:], services)
	must(t, err)
	if !handled {
		t.Fatal("internal executor arguments did not reach production entry point")
	}
}
