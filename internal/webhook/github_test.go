package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

const (
	githubTestSecret = "fixture-github-webhook-secret"
	githubTestToken  = "fixture-github-server-token-0123456789"
)

const githubIssueSpec = `{
  "schema_version": 1, "repo": "demo", "base_ref": "HEAD",
  "worker_contract": {
    "objective": "Handle GitHub issue #{issue.number}: {issue.title}",
    "scope": "Only the files described by the issue body: {issue.body}",
    "authorization": "Edit the task worktree and run tests by {sender}.",
    "acceptance": [{"id": "checks", "kind": "command", "description": "Tests pass.", "checks": [["go", "test", "./..."]]}]
  }
}`

const githubCommentSpec = `{
  "schema_version": 1, "repo": "demo", "base_ref": "HEAD",
  "worker_contract": {
    "objective": "Handle issue #{issue.number}: {issue.title}. Request from {sender}: {command_args}",
    "scope": "Only the requested change.",
    "authorization": "Edit the task worktree.",
    "acceptance": [{"id": "checks", "kind": "command", "description": "Tests pass.", "checks": [["go", "test", "./..."]]}]
  }
}`

const githubPullSpec = `{
  "schema_version": 1, "repo": "demo", "base_ref": "{pr.head_sha}",
  "worker_contract": {
    "objective": "Review pull request #{pr.number}: {pr.title}",
    "scope": "Read the pull request body: {pr.body}",
    "authorization": "Read-only review.",
    "acceptance": [{"id": "checks", "kind": "command", "description": "Review note exists.", "checks": [["test", "-s", "REVIEW.md"]]}]
  }
}`

func githubTestSettings(t *testing.T) *githubSettings {
	t.Helper()
	t.Setenv("ATO_GITHUB_TEST_SECRET", githubTestSecret)
	t.Setenv("ATO_GITHUB_TEST_TOKEN", githubTestToken)
	settings, err := compileGitHub(githubConfig{
		WebhookSecretEnv: "ATO_GITHUB_TEST_SECRET",
		TokenEnv:         "ATO_GITHUB_TEST_TOKEN",
		Repositories: map[string]githubRepoEntry{
			"acme/demo": {
				Repo:    "demo",
				Senders: []string{"alice"},
				Triggers: githubTriggers{
					IssueLabel:     &githubLabelTrigger{Labels: []string{"ato:run"}, Spec: json.RawMessage(githubIssueSpec)},
					CommentCommand: &githubCommentTrigger{Command: "/ato run", Spec: json.RawMessage(githubCommentSpec)},
					PullRequest:    &githubPullTrigger{Actions: []string{"opened", "synchronize"}, Spec: json.RawMessage(githubPullSpec)},
				},
				Writeback: &githubWriteback{Comments: true, Labels: map[string]string{
					"running": "ato:running", "passed": "ato:passed", "failed": "ato:failed",
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("compileGitHub: %v", err)
	}
	return settings
}

func githubPost(t *testing.T, h http.Handler, event, delivery, payload string, sign bool) *httptest.ResponseRecorder {
	t.Helper()
	raw := []byte(payload)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(raw))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	if sign {
		mac := hmac.New(sha256.New, []byte(githubTestSecret))
		mac.Write(raw)
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

type githubCallLog struct {
	method, path, body string
}

func newGitHubWritebackRecorder() (*http.Client, *[]githubCallLog) {
	calls := &[]githubCallLog{}
	client := &http.Client{Transport: staticTransport(func(req *http.Request) (*http.Response, error) {
		var raw []byte
		if req.Body != nil {
			raw, _ = io.ReadAll(req.Body)
		}
		*calls = append(*calls, githubCallLog{req.Method, req.URL.Path, string(raw)})
		w := httptest.NewRecorder()
		switch req.Method {
		case http.MethodPost:
			if strings.HasSuffix(req.URL.Path, "/comments") {
				writeJSON(w, map[string]any{"id": 555})
				return w.Result(), nil
			}
			writeJSON(w, []map[string]any{{"name": "ok"}})
		default:
			writeJSON(w, map[string]any{"id": 555})
		}
		return w.Result(), nil
	})}
	return client, calls
}

const githubIssueLabelBody = `{"action":"labeled","label":{"name":"ato:run"},
 "issue":{"number":7,"title":"Fix bug","body":"Steps to reproduce","html_url":"https://github.com/acme/demo/issues/7","labels":[{"name":"bug"}]},
 "repository":{"full_name":"acme/demo"},"sender":{"login":"alice"}}`

const githubCommentBody = `{"action":"created",
 "issue":{"number":7,"title":"Fix bug","body":"Steps","html_url":"https://github.com/acme/demo/issues/7"},
 "comment":{"id":901,"body":"/ato run update the README\nwith details","html_url":"https://github.com/acme/demo/issues/7#issuecomment-901","user":{"login":"alice"}},
 "repository":{"full_name":"acme/demo"},"sender":{"login":"alice"}}`

const githubPullBody = `{"action":"opened",
 "pull_request":{"number":12,"title":"Add feature","body":"PR details","html_url":"https://github.com/acme/demo/pull/12",
  "head":{"sha":"1111111111111111111111111111111111111111","ref":"feature"},"base":{"ref":"main"}},
 "repository":{"full_name":"acme/demo"},"sender":{"login":"alice"}}`

func TestGitHubWebhookAdmissionSubmitAndWriteback(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	endpoint := "http://127.0.0.1:8765/api/v1/tasks"
	db := openFixtureStore(t, dir, endpoint)
	gh := githubTestSettings(t)
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)

	var submittedCalls []string
	status := "running"
	ato := newSubmitter(endpoint, webhooktest.BearerToken)
	ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if req.Method == http.MethodPost && req.URL.Path == "/api/v1/tasks" {
			raw, _ := io.ReadAll(req.Body)
			submittedCalls = append(submittedCalls, req.Header.Get("Idempotency-Key")+" "+string(raw))
			w.WriteHeader(http.StatusAccepted)
			writeJSON(w, envelope.OK(map[string]any{"task_id": webhooktest.TaskID,
				"Detail": map[string]any{"launch_state": "applied", "dispatch": "started"}}))
			return w.Result(), nil
		}
		if req.Method == http.MethodGet && req.URL.Path == "/api/v1/tasks/"+webhooktest.TaskID {
			writeJSON(w, envelope.OK(map[string]any{"status": status}))
			return w.Result(), nil
		}
		w.WriteHeader(http.StatusNotFound)
		writeJSON(w, envelope.Fail(ports.ErrNotFound, "", nil))
		return w.Result(), nil
	})
	recv, err := openGitHubReceiver(db, gh, ato, webhooktest.BearerToken, "https://ato.example", func() time.Time { return now })
	if err != nil {
		t.Fatalf("openGitHubReceiver: %v", err)
	}
	writerClient, calls := newGitHubWritebackRecorder()
	recv.writer = &githubWriter{token: "writeback-token", apiBase: "https://api.github.test", client: writerClient}

	if got := githubPost(t, recv, "issues", "delivery-1", githubIssueLabelBody, false); got.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned delivery returned %d", got.Code)
	}
	if got := githubPost(t, recv, "ping", "delivery-ping", `{"zen":"ok"}`, true); got.Code != http.StatusOK {
		t.Fatalf("ping returned %d", got.Code)
	}
	if got := githubPost(t, recv, "issues", "delivery-1", githubIssueLabelBody, true); got.Code != http.StatusOK {
		t.Fatalf("labeled delivery returned %d: %s", got.Code, got.Body.String())
	}
	if got := githubPost(t, recv, "issues", "delivery-1", githubIssueLabelBody, true); got.Code != http.StatusOK {
		t.Fatalf("redelivered delivery returned %d", got.Code)
	}
	unmatched := strings.Replace(githubIssueLabelBody, `"name":"ato:run"`, `"name":"other"`, 1)
	if got := githubPost(t, recv, "issues", "delivery-2", unmatched, true); got.Code != http.StatusOK {
		t.Fatalf("unmatched label returned %d", got.Code)
	}
	stranger := strings.ReplaceAll(githubIssueLabelBody, `"login":"alice"`, `"login":"mallory"`)
	if got := githubPost(t, recv, "issues", "delivery-3", stranger, true); got.Code != http.StatusOK {
		t.Fatalf("stranger delivery returned %d", got.Code)
	}
	rows := statusFixture(t, dir)
	if len(rows) != 1 || rows[0].Provider != "github" || rows[0].State != pending || rows[0].ConflictCount != 0 {
		t.Fatalf("unexpected webhook admissions: %+v", rows)
	}

	j, err := db.due(ctx, now.Add(time.Second))
	if err != nil || j.key != rows[0].Key || j.repo != "demo" || j.message.provider != "github" {
		t.Fatalf("due GitHub job: %+v, %v", j, err)
	}
	var frozen struct {
		Repo string `json:"repo"`
		Spec struct {
			BaseRef string `json:"base_ref"`
			Worker  struct {
				Objective     string `json:"objective"`
				Scope         string `json:"scope"`
				Authorization string `json:"authorization"`
			} `json:"worker_contract"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(j.request, &frozen); err != nil {
		t.Fatal(err)
	}
	if frozen.Repo != "demo" || frozen.Spec.BaseRef != "HEAD" ||
		!strings.Contains(frozen.Spec.Worker.Objective, "Handle GitHub issue #7: Fix bug") ||
		!strings.Contains(frozen.Spec.Worker.Scope, "Steps to reproduce") ||
		!strings.Contains(frozen.Spec.Worker.Authorization, "by alice") {
		t.Fatalf("rendered GitHub spec unexpected: %+v", frozen)
	}

	cfg := settings{github: gh}
	w := worker{store: db, submit: func(ctx context.Context, j job) outcome { return cfg.submitOnRoute(ctx, ato, j) },
		now: func() time.Time { return now.Add(2 * time.Second) }}
	if worked, err := w.step(ctx); err != nil || !worked {
		t.Fatalf("submit GitHub job: worked=%v err=%v", worked, err)
	}
	rows = statusFixture(t, dir)
	if len(rows) != 1 || rows[0].State != submitted || rows[0].TaskID != webhooktest.TaskID {
		t.Fatalf("GitHub job not submitted: %+v", rows)
	}
	if len(submittedCalls) != 1 || !strings.Contains(submittedCalls[0], "Handle GitHub issue") {
		t.Fatalf("submitted bodies: %+v", submittedCalls)
	}

	poll := &githubWorker{recv: recv, now: func() time.Time { return now.Add(30 * time.Second) }}
	if err := poll.poll(ctx); err != nil {
		t.Fatalf("writeback poll: %v", err)
	}
	if len(*calls) != 2 {
		t.Fatalf("running writeback calls: %+v", *calls)
	}
	var runningComment struct {
		Body string `json:"body"`
	}
	if (*calls)[0].method != http.MethodPost || (*calls)[0].path != "/repos/acme/demo/issues/7/comments" ||
		json.Unmarshal([]byte((*calls)[0].body), &runningComment) != nil {
		t.Fatalf("running comment request: %+v", (*calls)[0])
	}
	if !strings.Contains(runningComment.Body, "<!-- ato-association:"+webhooktest.TaskID+" -->") ||
		!strings.Contains(runningComment.Body, "**running**") ||
		!strings.Contains(runningComment.Body, "https://ato.example/tasks/"+webhooktest.TaskID) {
		t.Fatalf("running comment body: %q", runningComment.Body)
	}
	if (*calls)[1].method != http.MethodPost || (*calls)[1].path != "/repos/acme/demo/issues/7/labels" ||
		!strings.Contains((*calls)[1].body, "ato:running") {
		t.Fatalf("running label: %+v", (*calls)[1])
	}

	*calls = nil
	status = "completed"
	poll.now = func() time.Time { return now.Add(2 * time.Minute) }
	if err := poll.poll(ctx); err != nil {
		t.Fatalf("terminal writeback poll: %v", err)
	}
	if len(*calls) != 3 {
		t.Fatalf("terminal writeback calls: %+v", *calls)
	}
	if (*calls)[0].method != http.MethodPatch || (*calls)[0].path != "/repos/acme/demo/issues/comments/555" ||
		!strings.Contains((*calls)[0].body, "**passed**") {
		t.Fatalf("terminal comment edit: %+v", (*calls)[0])
	}
	if (*calls)[1].method != http.MethodDelete || (*calls)[1].path != "/repos/acme/demo/issues/7/labels/ato:running" ||
		(*calls)[2].method != http.MethodPost || !strings.Contains((*calls)[2].body, "ato:passed") {
		t.Fatalf("terminal label switch: %+v", *calls)
	}

	*calls = nil
	poll.now = func() time.Time { return now.Add(10 * time.Minute) }
	if err := poll.poll(ctx); err != nil {
		t.Fatalf("finished poll: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("finished association kept polling: %+v", *calls)
	}

	req := httptest.NewRequest(http.MethodGet, "/manage/github/associations", nil)
	rec := httptest.NewRecorder()
	recv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("association read without bearer returned %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/manage/github/associations", nil)
	req.Header.Set("Authorization", "Bearer "+webhooktest.BearerToken)
	rec = httptest.NewRecorder()
	recv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), webhooktest.TaskID) ||
		!strings.Contains(rec.Body.String(), `"last_state":"passed"`) || !strings.Contains(rec.Body.String(), `"done":true`) {
		t.Fatalf("association read: %d %s", rec.Code, rec.Body.String())
	}
}

func TestGitHubIssueIdentityAcrossRepositories(t *testing.T) {
	t.Setenv("ATO_GITHUB_TEST_SECRET", githubTestSecret)
	t.Setenv("ATO_GITHUB_TEST_TOKEN", githubTestToken)
	repos := make(map[string]githubRepoEntry)
	for _, alias := range []string{"demo", "guide"} {
		spec := strings.Replace(githubIssueSpec, `"repo": "demo"`, `"repo": "`+alias+`"`, 1)
		repos["acme/"+alias] = githubRepoEntry{Repo: alias, Senders: []string{"alice"},
			Triggers: githubTriggers{IssueLabel: &githubLabelTrigger{Labels: []string{"ato:run"}, Spec: json.RawMessage(spec)}}}
	}
	gh, err := compileGitHub(githubConfig{WebhookSecretEnv: "ATO_GITHUB_TEST_SECRET",
		TokenEnv: "ATO_GITHUB_TEST_TOKEN", Repositories: repos})
	if err != nil {
		t.Fatal(err)
	}
	const endpoint = "http://127.0.0.1:8765/api/v1/tasks"
	dir := filepath.Join(t.TempDir(), "state")
	db := openFixtureStore(t, dir, endpoint)
	recv, err := openGitHubReceiver(db, gh, newSubmitter(endpoint, webhooktest.BearerToken), webhooktest.BearerToken, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Same issue number, same delivery ID across repositories, then a
	// separate delivery for a changed requirement in the original repo.
	for _, event := range []struct{ id, body string }{
		{"initial", githubIssueLabelBody}, {"initial", githubIssueLabelBody},
		{"initial", strings.ReplaceAll(githubIssueLabelBody, "acme/demo", "acme/guide")},
		{"addition", strings.Replace(githubIssueLabelBody, "Steps to reproduce", "Also document count", 1)},
	} {
		if rec := githubPost(t, recv, "issues", event.id, event.body, true); rec.Code != http.StatusOK {
			t.Fatalf("delivery %s returned %d", event.id, rec.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/manage/github/associations", nil)
	req.Header.Set("Authorization", "Bearer "+webhooktest.BearerToken)
	rec := httptest.NewRecorder()
	recv.ServeHTTP(rec, req)
	var result struct{ Associations []githubAssociationView }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil || len(result.Associations) != 3 {
		t.Fatalf("unexpected associations: %d %s", rec.Code, rec.Body)
	}
	expected := map[string]bool{"demo/initial": true, "guide/initial": true, "demo/addition": true}
	for _, row := range result.Associations {
		key := row.RepoAlias + "/" + row.DeliveryID
		if !expected[key] || row.FullName != "acme/"+row.RepoAlias || row.SubjectNumber != 7 || row.TaskID != "" {
			t.Fatalf("wrong issue association: %+v", row)
		}
		delete(expected, key)
	}
	jobs := statusFixture(t, dir)
	if len(jobs) != 3 {
		t.Fatalf("unexpected admission count: %d", len(jobs))
	}
	for _, j := range jobs {
		if j.State != pending || j.ConflictCount != 0 {
			t.Fatalf("duplicate or changed issue crossed deliveries: %+v", j)
		}
	}
}

func TestGitHubCommentAndPullRequestTriggers(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	endpoint := "http://127.0.0.1:8765/api/v1/tasks"
	db := openFixtureStore(t, dir, endpoint)
	gh := githubTestSettings(t)
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	recv, err := openGitHubReceiver(db, gh, newSubmitter(endpoint, webhooktest.BearerToken), webhooktest.BearerToken, "", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	if got := githubPost(t, recv, "issue_comment", "delivery-comment-1", githubCommentBody, true); got.Code != http.StatusOK {
		t.Fatalf("comment delivery: %d %s", got.Code, got.Body.String())
	}
	// A non-command comment and a disallowed sender are ignored.
	quiet := strings.Replace(githubCommentBody, `"/ato run update the README`, `"please update the README`, 1)
	if got := githubPost(t, recv, "issue_comment", "delivery-comment-2", quiet, true); got.Code != http.StatusOK {
		t.Fatalf("quiet comment delivery: %d", got.Code)
	}
	intruder := strings.ReplaceAll(githubCommentBody, `"login":"alice"`, `"login":"mallory"`)
	if got := githubPost(t, recv, "issue_comment", "delivery-comment-3", intruder, true); got.Code != http.StatusOK {
		t.Fatalf("intruder comment delivery: %d", got.Code)
	}
	pull := strings.Replace(githubPullBody, `"action":"opened"`, `"action":"synchronize"`, 1)
	if got := githubPost(t, recv, "pull_request", "delivery-pr-1", pull, true); got.Code != http.StatusOK {
		t.Fatalf("PR delivery: %d %s", got.Code, got.Body.String())
	}
	ignoredAction := strings.Replace(githubPullBody, `"action":"opened"`, `"action":"closed"`, 1)
	if got := githubPost(t, recv, "pull_request", "delivery-pr-2", ignoredAction, true); got.Code != http.StatusOK {
		t.Fatalf("closed PR delivery: %d", got.Code)
	}

	rows := statusFixture(t, dir)
	if len(rows) != 2 {
		t.Fatalf("expected two admitted GitHub deliveries, got %+v", rows)
	}
	if _, err := db.db.ExecContext(ctx, `UPDATE jobs SET task_id=? WHERE key IN (SELECT key FROM github_tasks WHERE subject_kind='pr')`, webhooktest.TaskID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		want  bool
	}{
		{"?repo=demo&full_name=acme/demo&pr=12", true},
		{"?repo=demo&full_name=acme/demo&pr=7", false},
		{"?repo=demo&full_name=other/demo&pr=12", false},
		{"?repo=other&full_name=acme/demo&pr=12", false},
	} {
		req := httptest.NewRequest(http.MethodGet, githubAssociations+tc.query, nil)
		req.Header.Set("Authorization", "Bearer "+webhooktest.BearerToken)
		rsp := httptest.NewRecorder()
		recv.ServeHTTP(rsp, req)
		if rsp.Code != http.StatusOK || strings.Contains(rsp.Body.String(), webhooktest.TaskID) != tc.want {
			t.Fatalf("filtered associations %s: %s", tc.query, rsp.Body.String())
		}
	}

	jobs, err := db.db.QueryContext(ctx, `SELECT key, request FROM jobs WHERE provider='github' ORDER BY admitted_at, key`)
	if err != nil {
		t.Fatal(err)
	}
	defer jobs.Close()
	foundComment, foundPull := false, false
	commentBase := ""
	for jobs.Next() {
		var key string
		var request []byte
		if err := jobs.Scan(&key, &request); err != nil {
			t.Fatal(err)
		}
		var probe struct {
			Spec struct {
				BaseRef string `json:"base_ref"`
				Worker  struct {
					Objective string `json:"objective"`
				} `json:"worker_contract"`
			} `json:"spec"`
		}
		if json.Unmarshal(request, &probe) != nil {
			t.Fatalf("invalid frozen request for %s", key)
		}
		if strings.Contains(probe.Spec.Worker.Objective, "Request from alice: update the README") {
			foundComment = true
			commentBase = probe.Spec.BaseRef
		}
		if probe.Spec.BaseRef == "1111111111111111111111111111111111111111" &&
			strings.Contains(probe.Spec.Worker.Objective, "Review pull request #12: Add feature") {
			foundPull = true
		}
	}
	if err := jobs.Err(); err != nil {
		t.Fatal(err)
	}
	if !foundComment || !foundPull {
		t.Fatalf("missing rendered specs: comment=%v pull=%v", foundComment, foundPull)
	}
	if commentBase != "HEAD" {
		t.Fatalf("comment base_ref = %q", commentBase)
	}
}

func TestGitHubTemplateUnavailablePlaceholderRejected(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	endpoint := "http://127.0.0.1:8765/api/v1/tasks"
	db := openFixtureStore(t, dir, endpoint)
	gh := githubTestSettings(t)
	// The comment spec now references a pull request placeholder unavailable to issue comments.
	route := gh.routes["acme/demo"]
	route.commentSpec = json.RawMessage(strings.Replace(githubCommentSpec, "{command_args}", "{pr.head_sha}", 1))
	gh.routes["acme/demo"] = route
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	recv, err := openGitHubReceiver(db, gh, newSubmitter(endpoint, webhooktest.BearerToken), webhooktest.BearerToken, "", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if got := githubPost(t, recv, "issue_comment", "delivery-bad-template", githubCommentBody, true); got.Code != http.StatusBadRequest {
		t.Fatalf("unavailable placeholder delivery returned %d", got.Code)
	}
	if rows := statusFixture(t, dir); len(rows) != 0 {
		t.Fatalf("rejected template admitted work: %+v", rows)
	}
}

func TestGitHubWritebackPartialFailureReusesComment(t *testing.T) {
	testGitHubWritebackFailure(t, false)
}

func TestGitHubWritebackMissingCreateReceipt(t *testing.T) {
	testGitHubWritebackFailure(t, true)
}

func testGitHubWritebackFailure(t *testing.T, missingCreateReceipt bool) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	endpoint := "http://127.0.0.1:8765/api/v1/tasks"
	db := openFixtureStore(t, dir, endpoint)
	gh := githubTestSettings(t)
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	ato := newSubmitter(endpoint, webhooktest.BearerToken)
	ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if req.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
			writeJSON(w, envelope.OK(map[string]any{"task_id": webhooktest.TaskID,
				"Detail": map[string]any{"launch_state": "applied", "dispatch": "started"}}))
			return w.Result(), nil
		}
		writeJSON(w, envelope.OK(map[string]any{"status": "running"}))
		return w.Result(), nil
	})
	recv, err := openGitHubReceiver(db, gh, ato, webhooktest.BearerToken, "", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	commentPosts, labelPosts := 0, 0
	failLabel := !missingCreateReceipt
	recv.writer = &githubWriter{token: "writeback-token", apiBase: "https://api.github.test", client: &http.Client{Transport: staticTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/comments") {
			commentPosts++
			if missingCreateReceipt && commentPosts == 1 {
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte("{"))
				return w.Result(), nil
			}
			writeJSON(w, map[string]any{"id": 777})
			return w.Result(), nil
		}
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/labels") {
			labelPosts++
			if failLabel {
				failLabel = false
				w.WriteHeader(http.StatusInternalServerError)
				writeJSON(w, map[string]any{"message": "boom"})
				return w.Result(), nil
			}
			writeJSON(w, []map[string]any{})
			return w.Result(), nil
		}
		writeJSON(w, map[string]any{})
		return w.Result(), nil
	})}}
	if got := githubPost(t, recv, "issues", "delivery-partial", githubIssueLabelBody, true); got.Code != http.StatusOK {
		t.Fatalf("delivery: %d", got.Code)
	}
	cfg := settings{github: gh}
	w := worker{store: db, submit: func(ctx context.Context, j job) outcome { return cfg.submitOnRoute(ctx, ato, j) },
		now: func() time.Time { return now.Add(2 * time.Second) }}
	if worked, err := w.step(ctx); err != nil || !worked {
		t.Fatalf("submit: worked=%v err=%v", worked, err)
	}
	poll := &githubWorker{recv: recv, now: func() time.Time { return now.Add(30 * time.Second) }}
	if err := poll.poll(ctx); err != nil {
		t.Fatalf("first poll: %v", err)
	}
	if missingCreateReceipt {
		// The provider may have created a comment. Without its ID the
		// receiver cannot certify a successful writeback or apply labels.
		var comment, state string
		var done bool
		if err := db.db.QueryRowContext(ctx, `SELECT comment_id, last_state, done FROM github_tasks WHERE delivery_id='delivery-partial'`).
			Scan(&comment, &state, &done); err != nil {
			t.Fatal(err)
		}
		if commentPosts != 1 || labelPosts != 0 || comment != "" || state != "" || done {
			t.Fatalf("uncertain comment acknowledged: posts=%d labels=%d id=%q state=%q done=%t", commentPosts, labelPosts, comment, state, done)
		}
		// A reader without a trusted publisher cannot safely claim a match.
		poll.now = func() time.Time { return now.Add(2 * time.Minute) }
		if err := poll.poll(ctx); err != nil {
			t.Fatalf("second poll: %v", err)
		}
		if commentPosts != 1 || labelPosts != 0 {
			t.Fatalf("missing receipt retried: comment POST=%d, label POST=%d", commentPosts, labelPosts)
		}
		t.Logf("missing create receipt after two polls: comment POST=%d, label POST=%d", commentPosts, labelPosts)
		return
	}
	poll.now = func() time.Time { return now.Add(2 * time.Minute) }
	if err := poll.poll(ctx); err != nil {
		t.Fatalf("second poll: %v", err)
	}
	if commentPosts != 1 || labelPosts != 2 {
		t.Fatalf("comment posts=%d label posts=%d, want 1 and 2", commentPosts, labelPosts)
	}
	var commentID, lastState string
	if err := db.db.QueryRowContext(ctx, `SELECT comment_id, last_state FROM github_tasks WHERE delivery_id='delivery-partial'`).Scan(&commentID, &lastState); err != nil {
		t.Fatal(err)
	}
	if commentID != "777" || lastState != "running" {
		t.Fatalf("association comment=%q state=%q", commentID, lastState)
	}
}

func TestCompileGitHubValidation(t *testing.T) {
	t.Setenv("ATO_GITHUB_TEST_SECRET", githubTestSecret)
	t.Setenv("ATO_GITHUB_TEST_TOKEN", githubTestToken)
	base := func() githubConfig {
		return githubConfig{
			WebhookSecretEnv: "ATO_GITHUB_TEST_SECRET",
			TokenEnv:         "ATO_GITHUB_TEST_TOKEN",
			Repositories: map[string]githubRepoEntry{
				"acme/demo": {
					Repo: "demo", Senders: []string{"alice"},
					Triggers: githubTriggers{IssueLabel: &githubLabelTrigger{Labels: []string{"ato:run"}, Spec: json.RawMessage(githubIssueSpec)}},
				},
			},
		}
	}
	if _, err := compileGitHub(base()); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	cases := map[string]func(*githubConfig){
		"empty repositories": func(c *githubConfig) { c.Repositories = nil },
		"bad repo name": func(c *githubConfig) {
			c.Repositories = map[string]githubRepoEntry{"acme": {Repo: "demo", Senders: []string{"alice"}, Triggers: githubTriggers{IssueLabel: &githubLabelTrigger{Labels: []string{"x"}, Spec: json.RawMessage(githubIssueSpec)}}}}
		},
		"bad alias": func(c *githubConfig) {
			e := c.Repositories["acme/demo"]
			e.Repo = "bad alias"
			c.Repositories["acme/demo"] = e
		},
		"no senders": func(c *githubConfig) {
			e := c.Repositories["acme/demo"]
			e.Senders = nil
			c.Repositories["acme/demo"] = e
		},
		"bad sender login": func(c *githubConfig) {
			e := c.Repositories["acme/demo"]
			e.Senders = []string{"not a login"}
			c.Repositories["acme/demo"] = e
		},
		"no triggers": func(c *githubConfig) {
			e := c.Repositories["acme/demo"]
			e.Triggers = githubTriggers{}
			c.Repositories["acme/demo"] = e
		},
		"bad command": func(c *githubConfig) {
			e := c.Repositories["acme/demo"]
			e.Triggers.CommentCommand = &githubCommentTrigger{Command: "ato run", Spec: json.RawMessage(githubCommentSpec)}
			c.Repositories["acme/demo"] = e
		},
		"unknown pull action": func(c *githubConfig) {
			e := c.Repositories["acme/demo"]
			e.Triggers.PullRequest = &githubPullTrigger{Actions: []string{"closed"}, Spec: json.RawMessage(githubPullSpec)}
			c.Repositories["acme/demo"] = e
		},
		"bad writeback state": func(c *githubConfig) {
			e := c.Repositories["acme/demo"]
			e.Writeback = &githubWriteback{Labels: map[string]string{"done": "ato:done"}}
			c.Repositories["acme/demo"] = e
		},
		"empty writeback": func(c *githubConfig) {
			e := c.Repositories["acme/demo"]
			e.Writeback = &githubWriteback{}
			c.Repositories["acme/demo"] = e
		},
		"bad label": func(c *githubConfig) {
			e := c.Repositories["acme/demo"]
			e.Triggers.IssueLabel = &githubLabelTrigger{Labels: []string{"bad\x00label"}, Spec: json.RawMessage(githubIssueSpec)}
			c.Repositories["acme/demo"] = e
		},
		"spec repo mismatch": func(c *githubConfig) {
			e := c.Repositories["acme/demo"]
			e.Triggers.IssueLabel.Spec = json.RawMessage(strings.Replace(githubIssueSpec, `"repo": "demo"`, `"repo": "other"`, 1))
			c.Repositories["acme/demo"] = e
		},
		"spec missing worker": func(c *githubConfig) {
			e := c.Repositories["acme/demo"]
			e.Triggers.IssueLabel.Spec = json.RawMessage(`{"schema_version":1,"repo":"demo","base_ref":"HEAD"}`)
			c.Repositories["acme/demo"] = e
		},
		"unknown placeholder": func(c *githubConfig) {
			e := c.Repositories["acme/demo"]
			e.Triggers.IssueLabel.Spec = json.RawMessage(strings.Replace(githubIssueSpec, "{issue.title}", "{issue.missing}", 1))
			c.Repositories["acme/demo"] = e
		},
	}
	for name, mutate := range cases {
		cfg := base()
		mutate(&cfg)
		if _, err := compileGitHub(cfg); err == nil {
			t.Errorf("%s: compileGitHub accepted invalid config", name)
		}
	}
	t.Setenv("ATO_GITHUB_SHORT_SECRET", "short")
	shortSecret := base()
	shortSecret.WebhookSecretEnv = "ATO_GITHUB_SHORT_SECRET"
	if _, err := compileGitHub(shortSecret); err == nil {
		t.Error("short webhook secret accepted")
	}
}

func TestGitHubStateMappingAndStatusComment(t *testing.T) {
	cases := map[string]string{
		"": "", "completed": "passed", "passed": "passed",
		"failed": "failed", "stopped": "failed", "cancelled": "failed", "canceled": "failed",
		"invalidated": "failed", "rejected": "failed",
		"queued": "running", "pending": "running", "running": "running", "blocked": "running",
		"waiting_input": "running", "awaiting_acceptance": "running", "stopping": "running",
		"stop_requested": "running", "unknown": "running", "dispatch_unknown": "running",
		"reconciling": "running", "reserved": "running", "launching": "running", "retry_pending": "running",
	}
	for status, want := range cases {
		if got := githubStateForStatus(status); got != want {
			t.Errorf("githubStateForStatus(%q) = %q, want %q", status, got, want)
		}
	}
	task := "task-00000000000000000000000000000001"
	body := githubStatusComment(task, "passed", "https://ato.example")
	if !strings.Contains(body, "<!-- ato-association:"+task+" -->") || !strings.Contains(body, "**passed**") ||
		!strings.Contains(body, "https://ato.example/tasks/"+task) {
		t.Fatalf("status comment missing marker or task link: %q", body)
	}
	if withBase := githubStatusComment(task, "running", "https://ato.example/ato/"); !strings.Contains(withBase, "https://ato.example/ato/tasks/"+task) {
		t.Fatalf("status comment base path: %q", withBase)
	}
	if without := githubStatusComment(task, "running", ""); strings.Contains(without, "/tasks/") {
		t.Fatalf("status comment without task web url linked: %q", without)
	}
}

func TestGitHubAssociationCoverage(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	endpoint := "http://127.0.0.1:8765/api/v1/tasks"
	db := openFixtureStore(t, dir, endpoint)
	gh := githubTestSettings(t)
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	recv, err := openGitHubReceiver(db, gh, newSubmitter(endpoint, webhooktest.BearerToken), webhooktest.BearerToken, "", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := 1; i <= 201; i++ {
		id := fmt.Sprintf("task-%032x", i)
		_, err = tx.ExecContext(ctx, `INSERT INTO jobs(key,fingerprint,provider,tenant,app,message_id,chat_id,sender_id,request,state,next_at,admitted_at,updated_at,task_id)
            VALUES(?,?,'github','','',?,'','',X'7B7D','submitted',0,0,0,?)`, id, id, id, id)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO github_tasks(key,delivery_id,full_name,repo_alias,subject_kind,subject_number,trigger,created_at,updated_at)
            VALUES(?,?,'acme/demo','demo','pr',42,'pull_request',?,0)`, id, id, i)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []bool{true, false} {
		req := httptest.NewRequest("GET", githubAssociations+"?repo=demo&full_name=acme/demo&pr=42", nil)
		req.Header.Set("Authorization", "Bearer "+webhooktest.BearerToken)
		rec := httptest.NewRecorder()
		recv.ServeHTTP(rec, req)
		var got struct {
			Truncated    bool              `json:"truncated"`
			Associations []json.RawMessage `json:"associations"`
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Truncated != want || len(got.Associations) != 200 {
			t.Fatalf("want truncated=%v code=%d count=%d truncated=%v", want, rec.Code, len(got.Associations), got.Truncated)
		}
		if _, err := db.db.ExecContext(ctx, "DELETE FROM github_tasks WHERE created_at=201"); err != nil {
			t.Fatal(err)
		}
	}
}
