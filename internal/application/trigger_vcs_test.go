package application_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/vcs"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

type triggerTaskFixture struct {
	application.NativeProjectTasks
	binding ports.TaskBinding
	status  ports.StatusView
	resumes int
}

func (n *triggerTaskFixture) AuthorizeTask(_ context.Context, _ ports.Caller, _ ports.TaskTarget, _ ports.Operation) (ports.TaskBinding, error) {
	return n.binding, nil
}

func (n *triggerTaskFixture) CheckProjectTaskRepo(_ context.Context, _ ports.Caller, _ ports.TaskBinding, _ ports.Operation, repo ports.RepoAlias) error {
	if repo != n.binding.Repository.Alias {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	return nil
}

func (n *triggerTaskFixture) TriggerStatus(context.Context, ports.Caller, ports.TaskTarget) (ports.StatusView, error) {
	return n.status, nil
}

func (n *triggerTaskFixture) TriggerResume(_ context.Context, _ ports.Caller, q ports.ResumeRequest) (ports.ControlReceipt, error) {
	if !q.Automatic || q.Key == nil || q.Target.TaskID != n.binding.ID {
		return ports.ControlReceipt{}, fmt.Errorf("automatic resume was not fenced")
	}
	n.resumes++
	return ports.ControlReceipt{Task: n.binding, State: ports.EffectApplied}, nil
}

func triggerLinkedIssue(t *testing.T, f projectFixture) (ports.Issue, *triggerTaskFixture) {
	t.Helper()
	i := f.issue(t, "fixture-issue", "Existing issue")
	native := &triggerTaskFixture{binding: ports.TaskBinding{ID: "task-11111111111111111111111111111111", Kind: ports.StandaloneTask,
		Owner: operator.Principal, Repository: ports.Repository{Alias: "demo"}}}
	native.status = ports.StatusView{Task: ports.TaskSummary{Task: native.binding, State: "blocked"},
		Execution: ports.ExecutionView{Current: true, Explanation: ports.Explanation{State: "idle"}}}
	f.app.Tasks, f.other.Tasks = native, native
	_, err := f.app.LinkIssueTask(t.Context(), operator, ports.LinkIssueTask{IssueMutation: ports.IssueMutation{Issue: i.ID, Expected: i.Revision, Key: "link-root"},
		Root: native.binding.ID, Purpose: "fixture", Primary: true})
	projectMust(t, err)
	i.Revision++
	return i, native
}

func TestCollaborationDeliveryTriggerDelegationWakeHandoffAndNativeGates(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	f.app.LegacyBusiness, f.other.LegacyBusiness = true, true
	i, native := triggerLinkedIssue(t, f)
	assignee := f.person(t, "recipient", ports.ProjectMember)
	_, err := f.app.AssignIssue(ctx, operator, ports.IssueMutation{Issue: i.ID, Key: "assign", Expected: i.Revision}, assignee.Principal, "assigned")
	projectMust(t, err)
	const key = "local-fixture-webhook-secret"
	t.Setenv("ATO_FIXTURE_HOOK", key)
	makeSource := func(provider, rule string) webhook.AutomationSource {
		s, err := webhook.LoadAutomationSource(provider, webhook.AutomationSource{Provider: provider, Project: f.main.ID, Rule: rule, Repository: "org/demo",
			SecretEnv: "ATO_FIXTURE_HOOK", OwnActors: []string{"ato-bot"}})
		projectMust(t, err)
		return s
	}
	synthetic := makeSource("synthetic", "wake")
	github := makeSource("github", "continue")
	ingress := webhook.AutomationIngress{Receiver: f.app, Sources: map[string]webhook.AutomationSource{"synthetic": synthetic, "github": github}}
	f.app.TriggerSourceCurrent = ingress.Binding
	f.app.TriggerGrantCurrent = func(_ ports.Caller, repo ports.RepoAlias, _ ports.Scope) bool { return repo == "demo" }
	publish := func(id, action, source, event string, binding ports.SHA256, merge int64, root ports.TaskID) {
		t.Helper()
		_, err := f.app.PutTriggerRule(ctx, operator, application.TriggerAdminRequest{Key: ports.RequestKey("rule-" + id),
			Rule: ports.TriggerRule{Project: f.main.ID, ID: id, Action: action, Source: source, Event: event, Repository: "demo", State: "active",
				Issue: i.ID, Root: root, MergeSeconds: merge}}, binding)
		projectMust(t, err)
	}
	publisher := f.person(t, "automation-publisher", ports.ProjectAdmin)
	executor := ports.Caller{Principal: "automation-executor", Origin: ports.OriginREST, Authority: ports.LocalAuthority}
	projectMust(t, f.admin.PutPrincipal(ctx, ports.ProjectPrincipal{ID: executor.Principal, Kind: ports.ServicePrincipal, Active: true}))
	f.member(t, "executor-member", executor.Principal, ports.ProjectMember, true)
	wake := application.TriggerAdminRequest{Key: "delegated-wake", RunAs: executor.Principal,
		Rule: ports.TriggerRule{Project: f.main.ID, ID: "wake", Action: "remind", Source: "synthetic", Event: "pipeline.ready",
			Repository: "demo", State: "active", Issue: i.ID, MergeSeconds: 120}}
	_, err = f.app.PutTriggerRule(ctx, publisher, wake, synthetic.Binding())
	projectCode(t, err, ports.ErrForbidden)
	delegated := true
	f.app.TriggerDelegationCurrent = func(p, e ports.Caller, repo ports.RepoAlias, action string) bool {
		return delegated && p.Principal == publisher.Principal && e.Principal == executor.Principal && repo == "demo" && action == "remind"
	}
	published, err := f.app.PutTriggerRule(ctx, publisher, wake, synthetic.Binding())
	projectMust(t, err)
	if published.Publisher != publisher.Principal || published.Executor != executor.Principal {
		t.Fatal("rule lost publishing or executing identity")
	}
	publish("continue", "resume", "github", "check_run.completed", github.Binding(), 120, native.binding.ID)
	send := func(provider, id, actor, raw string, good bool) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, webhook.AutomationPath+provider, strings.NewReader(raw))
		mac := hmac.New(sha256.New, []byte(key))
		_, _ = mac.Write([]byte(raw))
		sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if !good {
			sig = "sha256=00"
		}
		if provider == "synthetic" {
			req.Header.Set("X-ATO-Signature-256", sig)
		} else {
			req.Header.Set("X-Hub-Signature-256", sig)
			req.Header.Set("X-GitHub-Delivery", id)
			req.Header.Set("X-GitHub-Event", "check_run")
		}
		out := httptest.NewRecorder()
		ingress.ServeHTTP(out, req)
		return out.Code
	}
	synth := func(id, actor string, good bool) int {
		return send("synthetic", id, actor, fmt.Sprintf(`{"delivery_id":%q,"event":"pipeline.ready","repository_name":"org/demo","actor":%q}`, id, actor), good)
	}
	if synth("bad", "user", false) != 401 || synth("one", "user", true) != 202 || synth("one", "user", true) != 202 ||
		synth("one", "different", true) != 409 || synth("two", "user", true) != 202 || synth("loop", "ato-bot", true) != 202 {
		t.Fatal("unexpected webhook verification or replay outcomes")
	}
	projectMust(t, f.app.AdvanceTriggers(ctx))
	receipts, err := f.app.TriggerReceipts(ctx, operator, f.main.ID, "wake")
	projectMust(t, err)
	if len(receipts) != 3 || receipts[0].Reason != "self_event" || receipts[1].State != "merged" ||
		receipts[1].MergedInto != receipts[2].ID || receipts[2].State != "accepted" {
		t.Fatalf("wake receipt history: %+v", receipts)
	}
	timeline, err := f.app.IssueTimeline(ctx, assignee, i.ID, "", 25)
	projectMust(t, err)
	found := 0
	for _, e := range timeline.Items {
		if e.Kind == "issue.automation_wakeup" && e.To == assignee.Principal && e.Reason == string(receipts[2].ID) {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("expected exactly one routed wakeup: %+v", timeline)
	}
	inbox, err := f.app.WakeupInbox(ctx, assignee)
	projectMust(t, err)
	if len(inbox) != 1 || inbox[0].ID != receipts[2].ID {
		t.Fatalf("assignee inbox = %+v", inbox)
	}
	replacement := f.person(t, "replacement", ports.ProjectMember)
	current, err := f.app.AuthorizeIssue(ctx, operator, i.ID, ports.IssueRead)
	projectMust(t, err)
	_, err = f.app.AssignIssue(ctx, operator, ports.IssueMutation{Issue: i.ID, Key: "handoff-wakeup", Expected: current.Revision},
		replacement.Principal, "handoff before next delivery")
	projectMust(t, err)
	if synth("after-handoff", "user", true) != 202 {
		t.Fatal("replacement reminder was not admitted")
	}
	projectMust(t, f.app.AdvanceTriggers(ctx))
	newInbox, err := f.app.WakeupInbox(ctx, replacement)
	projectMust(t, err)
	if len(newInbox) != 1 || newInbox[0].Recipient != replacement.Principal || newInbox[0].MergedInto != "" {
		t.Fatalf("original recipient absorbed handoff reminder: %+v", newInbox)
	}
	if synth("before-revocation", "user", true) != 202 {
		t.Fatal("could not queue delegated delivery")
	}
	delegated = false
	projectMust(t, f.app.AdvanceTriggers(ctx))
	history, err := f.app.TriggerReceipts(ctx, publisher, f.main.ID, "wake")
	projectMust(t, err)
	if history[0].State != "skipped" || history[0].Reason != "authorization_revoked" {
		t.Fatalf("queued delivery crossed delegation removal: %+v", history[0])
	}
	f.member(t, "revoke-recipient", assignee.Principal, ports.ProjectMember, false)
	inbox, err = f.app.WakeupInbox(ctx, assignee)
	projectMust(t, err)
	if len(inbox) != 0 {
		t.Fatalf("revoked assignee retained a reminder: %+v", inbox)
	}
	normal := native.status
	for _, c := range []struct {
		id, state, witness, reason string
		stopped                    bool
	}{
		{"stop", "blocked", "idle", "durable_stop", true},
		{"unknown", "blocked", "unknown", "execution_unknown", false},
		{"input", "waiting_input", "idle", "waiting_human", false},
		{"ready", "blocked", "idle", "", false},
	} {
		native.status = normal
		native.status.Task.State = ports.TaskState(c.state)
		native.status.Execution.Explanation.State = c.witness
		native.status.Run = &ports.RunRecord{Stop: c.stopped}
		body := `{"action":"completed","repository":{"full_name":"org/demo"},"sender":{"login":"fixture"}}`
		if send("github", c.id, "fixture", body, true) != 202 {
			t.Fatalf("github delivery %s was refused", c.id)
		}
		if c.id == "ready" {
			if send("github", "ready-again", "fixture", body, true) != 202 {
				t.Fatal("could not deliver second resume wakeup")
			}
			r, err := f.app.TriggerReceipts(ctx, operator, f.main.ID, "continue")
			projectMust(t, err)
			if r[0].State != "merged" || r[0].MergedInto != r[1].ID {
				t.Fatalf("pending resume for the same task was not merged: %+v", r)
			}
		}
		projectMust(t, f.app.AdvanceTriggers(ctx))
		r, err := f.app.TriggerReceipts(ctx, operator, f.main.ID, "continue")
		if c.id == "ready" {
			r = r[1:]
		}
		projectMust(t, err)
		if r[0].Reason != c.reason || c.reason == "" && r[0].State != "accepted" || c.reason != "" && r[0].State != "skipped" {
			t.Fatalf("%s gate: %+v", c.id, r[0])
		}
	}
	if native.resumes != 1 {
		t.Fatalf("resume calls = %d", native.resumes)
	}
}

func TestCollaborationDeliveryVCSReplayAndReconciliation(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	f.app.LegacyBusiness, f.other.LegacyBusiness = true, true
	i, native := triggerLinkedIssue(t, f)
	reader := f.person(t, "git-reader", ports.ProjectMember)
	outsider := f.person(t, "git-outsider", ports.ProjectMember)
	const head = "ato/work"
	sha := ports.GitOID(strings.Repeat("a", 40))
	merge := ports.GitOID(strings.Repeat("b", 40))
	var mu sync.Mutex
	var body string
	posts := 0
	merged, moved, offline := false, false, false
	reject := true
	requests := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests++
		if offline {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		token := "Bearer read-fixture"
		if r.Method == http.MethodPost {
			token = "Bearer write-fixture"
		}
		if r.Header.Get("Authorization") != token {
			t.Errorf("wrong credential for %s %s", r.Method, r.URL.Path)
			w.WriteHeader(401)
			return
		}
		emit := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		repo := map[string]any{"full_name": "org/demo"}
		pull := map[string]any{"number": 42, "state": "open", "html_url": "https://git.example.invalid/org/demo/pull/42", "body": body,
			"head": map[string]any{"ref": head, "sha": sha, "repo": repo}, "base": map[string]any{"ref": "main", "repo": repo}}
		switch r.URL.Path {
		case "/repos/org/demo/branches/ato/work":
			emit(map[string]any{"commit": map[string]any{"sha": sha}})
		case "/repos/org/demo/pulls":
			if r.Method == http.MethodPost {
				posts++
				if reject {
					w.WriteHeader(http.StatusUnprocessableEntity)
					emit(map[string]any{"message": "Validation Failed", "errors": []map[string]string{{
						"resource": "PullRequest", "code": "custom", "message": "No commits between main and ato/work",
					}}})
					return
				}
				var request map[string]string
				_ = json.NewDecoder(r.Body).Decode(&request)
				body = request["body"]
				if !strings.Contains(body, "<!-- ato-vcs:request-") || request["head"] != head || request["base"] != "main" {
					t.Errorf("create intent lost its provider binding: %+v", request)
				}
				// An upstream may persist a write even if its proxy reports a timeout.
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			if body == "" {
				emit([]any{})
			} else {
				emit([]any{pull})
			}
		case "/repos/org/demo/pulls/42":
			if moved {
				pull["head"] = map[string]any{"ref": head, "sha": merge, "repo": repo}
			}
			if merged {
				pull["state"], pull["merged"], pull["merged_at"], pull["merge_commit_sha"] = "closed", true, "2026-11-30T10:00:00Z", merge
			}
			emit(pull)
		case "/repos/org/demo/commits/" + string(sha) + "/check-runs":
			emit(map[string]any{"total_count": 1, "check_runs": []any{map[string]string{"name": "host-build", "status": "completed", "conclusion": "success"}}})
		case "/repos/org/demo/commits/" + string(sha) + "/statuses":
			emit([]any{map[string]string{"context": "legacy-ci", "state": "failure"}})
		default:
			t.Errorf("unexpected VCS call %s", r.URL)
			w.WriteHeader(404)
		}
	})
	cfg := vcs.Remote{Provider: "github", APIURL: "https://git-api.fixture.invalid", Repository: "org/demo", Alias: "demo", Readers: []ports.PrincipalID{reader.Principal}, Writers: []ports.PrincipalID{operator.Principal}, AllowedBases: []string{"main"}}
	r, err := vcs.NewClient(cfg, "read-fixture", "write-fixture")
	projectMust(t, err)
	r.HTTP.Transport = fixtureRoundTrip(handler)
	f.app.Remotes = map[string]application.LegacyVCS{"remote": r}
	q := application.VCSWriteRequest{Key: "create", Title: "Delivery", Subject: ports.VCSSubject{
		Project: f.main.ID, Issue: i.ID, Root: native.binding.ID, Remote: "remote", Head: head, Commit: sha, Base: "main",
	}}
	_, err = f.app.CreateVCS(ctx, reader, q)
	projectCode(t, err, ports.ErrForbidden)
	invalid := q
	invalid.Key = "provider-validation"
	rejected, err := f.app.CreateVCS(ctx, operator, invalid)
	projectMust(t, err)
	if rejected.State != "failed" || rejected.Reason != "external_validation_rejected" || rejected.Fact != nil {
		t.Fatalf("confirmed validation rejection lost its terminal reason: %+v", rejected)
	}
	mu.Lock()
	reject = false
	mu.Unlock()
	replayed, err := f.app.CreateVCS(ctx, operator, invalid)
	projectMust(t, err)
	if replayed.ID != rejected.ID || replayed.State != rejected.State {
		t.Fatalf("validation replay did not retain the terminal receipt: %+v", replayed)
	}
	out, err := f.app.CreateVCS(ctx, operator, q)
	projectMust(t, err)
	if out.State != "unknown" || out.Fact != nil {
		t.Fatalf("response loss = %+v", out)
	}
	duplicate := q
	duplicate.Key, duplicate.Title = "different-create", "Parallel delivery"
	_, err = f.app.CreateVCS(ctx, operator, duplicate)
	projectCode(t, err, ports.ErrRequestConflict)
	changed := q
	changed.Title = "Different title"
	_, err = f.app.CreateVCS(ctx, operator, changed)
	projectCode(t, err, ports.ErrRequestConflict)

	// A newly opened collaboration connection can reconcile after the writer
	// loses write access, using the platform read token.
	cfg.Writers = nil
	cfg.Readers = []ports.PrincipalID{reader.Principal}
	r, err = vcs.NewClient(cfg, "read-fixture", "")
	projectMust(t, err)
	r.HTTP.Transport = fixtureRoundTrip(handler)
	f.other.Remotes = map[string]application.LegacyVCS{"remote": r}
	got, err := f.other.ReconcileVCS(ctx, reader, out.ID)
	projectMust(t, err)
	if got.State != "accepted" || got.Fact == nil || got.Fact.Number != 42 || got.Fact.Commit != sha || got.Fact.State != "open" ||
		got.Fact.CIState != "observed" || len(got.Fact.CI) != 2 {
		t.Fatalf("could not recover the provider record: %+v", got.Fact)
	}
	_, err = f.other.ReconcileVCS(ctx, outsider, out.ID)
	projectCode(t, err, ports.ErrForbidden)
	mu.Lock()
	merged = true
	count := posts
	mu.Unlock()
	if count != 2 {
		t.Fatalf("expected one rejected and one ambiguous POST, got %d", count)
	}
	got, err = f.other.RefreshVCS(ctx, reader, out.ID)
	projectMust(t, err)
	if got.Fact.State != "merged" || got.Fact.MergeCommit != merge || got.Fact.MergedAt == nil {
		t.Fatalf("merge fact = %+v", got.Fact)
	}
	rows, err := f.other.IssueVCS(ctx, reader, i.ID)
	projectMust(t, err)
	if len(rows) != 2 || rows[0].Fact == nil || rows[0].Fact.MergeCommit != merge || rows[1].State != "failed" {
		t.Fatalf("issue delivery links = %+v", rows)
	}
	rows, err = f.other.IssueVCS(ctx, outsider, i.ID)
	projectMust(t, err)
	if len(rows) != 0 {
		t.Fatalf("Git evidence leaked after permission check: %+v", rows)
	}
	page, err := f.other.IssueTimeline(ctx, reader, i.ID, "", 25)
	projectMust(t, err)
	var deliveryStates []string
	for _, event := range page.Items {
		if event.VCS != nil {
			deliveryStates = append(deliveryStates, event.VCS.State)
		}
	}
	if len(deliveryStates) != 2 || deliveryStates[0] != "open" || deliveryStates[1] != "merged" {
		t.Fatalf("ordered Git evidence = %v", deliveryStates)
	}
	page, err = f.other.IssueTimeline(ctx, outsider, i.ID, "", 25)
	projectMust(t, err)
	for _, event := range page.Items {
		if event.VCS != nil {
			t.Fatalf("timeline leaked an external fact: %+v", event)
		}
	}
	bound, err := f.app.BindVCS(ctx, operator, "bind-once", q.Subject, 42)
	projectMust(t, err)
	for _, outage := range []bool{true, false} {
		mu.Lock()
		offline, moved = outage, !outage
		before := requests
		mu.Unlock()
		replayed, err := f.app.BindVCS(ctx, operator, "bind-once", q.Subject, 42)
		projectMust(t, err)
		if replayed.ID != bound.ID || replayed.Fact == nil || replayed.Fact.Commit != sha {
			t.Fatalf("binding replay changed: %+v", replayed)
		}
		mu.Lock()
		after := requests
		mu.Unlock()
		if before != after {
			t.Fatal("binding replay queried remote")
		}
	}
	_, err = f.app.BindVCS(ctx, operator, "bind-once", q.Subject, 43)
	projectCode(t, err, ports.ErrRequestConflict)
	_, err = f.app.BindVCS(ctx, outsider, "bind-once", q.Subject, 42)
	projectCode(t, err, ports.ErrForbidden)
}

type fixtureRoundTrip http.HandlerFunc

func (h fixtureRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	http.HandlerFunc(h).ServeHTTP(w, r)
	return w.Result(), nil
}

type togglingTaskAuth struct {
	*triggerTaskFixture
	denyResumeAfter int
	resumeCalls     int
}

func (a *togglingTaskAuth) AuthorizeTask(ctx context.Context, c ports.Caller, target ports.TaskTarget, op ports.Operation) (ports.TaskBinding, error) {
	if op == ports.OpResume {
		a.resumeCalls++
		if a.denyResumeAfter > 0 && a.resumeCalls == a.denyResumeAfter {
			return ports.TaskBinding{}, &ports.APIError{Code: ports.ErrForbidden}
		}
	}
	return a.triggerTaskFixture.AuthorizeTask(ctx, c, target, op)
}

func TestVCSPreIssuanceAuthDenialReleasesEffectKey(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	f.app.LegacyBusiness, f.other.LegacyBusiness = true, true
	i, native := triggerLinkedIssue(t, f)
	authWrap := &togglingTaskAuth{triggerTaskFixture: native, denyResumeAfter: 2}
	f.app.Tasks = authWrap
	const head = "ato/effect-release"
	sha := ports.GitOID(strings.Repeat("c", 40))
	creates := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		emit := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		repo := map[string]any{"full_name": "org/demo"}
		switch r.URL.Path {
		case "/repos/org/demo/branches/ato/effect-release":
			emit(map[string]any{"commit": map[string]any{"sha": sha}})
		case "/repos/org/demo/pulls":
			creates++
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			emit(map[string]any{"number": 7, "state": "open", "html_url": "https://git.example.invalid/org/demo/pull/7", "body": body["body"],
				"head": map[string]any{"ref": head, "sha": sha, "repo": repo}, "base": map[string]any{"ref": "main", "repo": repo}})
		default:
			w.WriteHeader(404)
		}
	})
	cfg := vcs.Remote{Provider: "github", APIURL: "https://git-api.fixture.invalid", Repository: "org/demo", Alias: "demo",
		Readers: []ports.PrincipalID{operator.Principal}, Writers: []ports.PrincipalID{operator.Principal}, AllowedBases: []string{"main"}}
	r, err := vcs.NewClient(cfg, "read-fixture", "write-fixture")
	projectMust(t, err)
	r.HTTP.Transport = fixtureRoundTrip(handler)
	f.app.Remotes = map[string]application.LegacyVCS{"remote": r}
	subject := ports.VCSSubject{Project: f.main.ID, Issue: i.ID, Root: native.binding.ID, Remote: "remote", Head: head, Commit: sha, Base: "main"}
	first, err := f.app.CreateVCS(ctx, operator, application.VCSWriteRequest{Key: "first-attempt", Title: "Denied mid-flight", Subject: subject})
	projectMust(t, err)
	if first.State != "failed" || first.Reason != "write_authorization_denied" || creates != 0 {
		t.Fatalf("expected failed pre-issuance auth denial with zero POSTs, got %+v creates=%d", first, creates)
	}
	second, err := f.app.CreateVCS(ctx, operator, application.VCSWriteRequest{Key: "second-attempt", Title: "Authorized retry", Subject: subject})
	projectMust(t, err)
	if second.State != "accepted" || second.Fact == nil || second.Fact.Number != 7 || creates != 1 {
		t.Fatalf("expected effect_key to be released for new intent, got %+v creates=%d", second, creates)
	}
}

func TestBindVCSReplaysWithoutRemoteInspect(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	f.app.LegacyBusiness, f.other.LegacyBusiness = true, true
	i, native := triggerLinkedIssue(t, f)
	const head = "ato/bind-replay"
	sha := ports.GitOID(strings.Repeat("d", 40))
	inspects := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		emit := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		repo := map[string]any{"full_name": "org/demo"}
		switch r.URL.Path {
		case "/repos/org/demo/pulls/12":
			inspects++
			emit(map[string]any{"number": 12, "state": "open", "html_url": "https://git.example.invalid/org/demo/pull/12",
				"head": map[string]any{"ref": head, "sha": sha, "repo": repo}, "base": map[string]any{"ref": "main", "repo": repo}})
		case "/repos/org/demo/commits/" + string(sha) + "/check-runs":
			emit(map[string]any{"total_count": 0, "check_runs": []any{}})
		case "/repos/org/demo/commits/" + string(sha) + "/statuses":
			emit([]any{})
		default:
			w.WriteHeader(404)
		}
	})
	cfg := vcs.Remote{Provider: "github", APIURL: "https://git-api.fixture.invalid", Repository: "org/demo", Alias: "demo",
		Readers: []ports.PrincipalID{operator.Principal}, Writers: []ports.PrincipalID{operator.Principal}, AllowedBases: []string{"main"}}
	r, err := vcs.NewClient(cfg, "read-fixture", "write-fixture")
	projectMust(t, err)
	r.HTTP.Transport = fixtureRoundTrip(handler)
	f.app.Remotes = map[string]application.LegacyVCS{"remote": r}
	subject := ports.VCSSubject{Project: f.main.ID, Issue: i.ID, Root: native.binding.ID, Remote: "remote", Head: head, Commit: sha, Base: "main"}
	first, err := f.app.BindVCS(ctx, operator, "bind-key", subject, 12)
	projectMust(t, err)
	replay, err := f.app.BindVCS(ctx, operator, "bind-key", subject, 12)
	projectMust(t, err)
	if first.ID != replay.ID || inspects != 1 {
		t.Fatalf("expected replay without second Inspect: first=%+v replay=%+v inspects=%d", first, replay, inspects)
	}
	_, err = f.app.BindVCS(ctx, operator, "bind-key", subject, 99)
	projectCode(t, err, ports.ErrRequestConflict)
	if inspects != 1 {
		t.Fatalf("conflicting replay should not call remote Inspect, got inspects=%d", inspects)
	}
}
