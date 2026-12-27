package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

func queueFixture(t *testing.T, s *store, now time.Time) admission {
	t.Helper()
	r := fixtureRoute(t, fixtureSpec)
	job, err := r.freeze(message{
		provider: "feishu", tenant: "tenant_example", app: "cli_example", id: "om_example",
		chat: "oc_example", sender: "ou_sender", material: "some authorized material",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.admit(context.Background(), job, now); err != nil {
		t.Fatal(err)
	}
	return job
}

func TestSubmitReplaysFrozenBodyAfterResponseLossAndWorkerCrash(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	type request struct {
		path, key, auth string
		body            []byte
	}
	var recorded []request
	frozen := make(map[string][]byte)
	endpoint := "http://127.0.0.1:8765/api/v1/tasks"
	client := newSubmitter(endpoint, webhooktest.BearerToken)
	client.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		key := r.Header.Get("Idempotency-Key")
		recorded = append(recorded, request{r.URL.Path, key, r.Header.Get("Authorization"), data})
		previous, seen := frozen[key]
		if !seen {
			frozen[key] = data
		}
		w := httptest.NewRecorder()
		if seen && !bytes.Equal(previous, data) {
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, envelope.Fail(ports.ErrRequestConflict, "", nil))
			return w.Result(), nil
		}
		if len(recorded) == 1 {
			// ATO admitted the task, then the response disappeared.
			return nil, io.ErrUnexpectedEOF
		}
		w.WriteHeader(http.StatusAccepted)
		writeJSON(w, envelope.OK(map[string]any{
			"task_id": webhooktest.TaskID, "Detail": map[string]any{"launch_state": "applied", "dispatch": "started"},
		}))
		return w.Result(), nil
	})
	s := openFixtureStore(t, dir, endpoint)
	now := time.Now()
	admitted := queueFixture(t, s, now)
	w := worker{s, client.submit, func() time.Time { return now }}
	if worked, err := w.step(ctx); err != nil || !worked {
		t.Fatalf("initial submission: %v", err)
	}
	rows := statusFixture(t, dir)
	if len(rows) != 1 || rows[0].State != retry || rows[0].Attempts != 1 || !rows[0].Ambiguous || rows[0].TaskID != "" {
		t.Fatalf("lost response appeared successful: %+v", rows)
	}
	if worked, err := w.step(ctx); err != nil || worked {
		t.Fatalf("retry ignored the backoff: %v", err)
	}

	now = now.Add(time.Minute)
	j, err := s.due(ctx, now)
	if err != nil || j.key != admitted.key {
		t.Fatalf("find retry to simulate crash: %+v, %v", j, err)
	}
	if err := s.reserve(ctx, j, now); err != nil {
		t.Fatal(err)
	}
	if got := client.submit(ctx, j); got.state != submitted || got.taskID != webhooktest.TaskID {
		t.Fatalf("successful receipt before simulated crash: %+v", got)
	}
	// Lose the local process after ATO replies and before it saves the receipt.
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	s = openFixtureStore(t, dir, endpoint)
	w.store = s
	if worked, err := w.step(ctx); err != nil || !worked {
		t.Fatalf("recover submission: %v", err)
	}
	rows = statusFixture(t, dir)
	if len(rows) != 1 || rows[0].State != submitted || rows[0].TaskID != webhooktest.TaskID ||
		rows[0].Ambiguous || rows[0].Attempts != 3 || rows[0].Outcome != "dispatch_started" {
		t.Fatalf("replayed receipt not retained: %+v", rows)
	}
	if len(recorded) != 3 || len(frozen) != 1 {
		t.Fatalf("POST count=%d ATO task effects=%d", len(recorded), len(frozen))
	}
	for _, req := range recorded {
		if req.path != "/api/v1/tasks" || req.key != admitted.key || req.auth != "Bearer "+webhooktest.BearerToken ||
			!bytes.Equal(req.body, admitted.request) {
			t.Fatal("POST did not preserve the endpoint, key, bearer and frozen bytes")
		}
	}
}

func TestSubmitBoundedAmbiguity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		terminal outcome
		attempts int
	}{
		{"exhausted unresolved", retryOutcome("REQUEST_UNRESOLVED", ""), maxAttempts},
		{"later denial", outcome{state: rejected, code: "AUTH_REQUIRED"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			s := openFixtureStore(t, dir, "http://127.0.0.1:8765/api/v1/tasks")
			now := time.Now()
			original := queueFixture(t, s, now)
			calls := 0
			w := worker{s, func(_ context.Context, j job) outcome {
				calls++
				if j.key != original.key || !bytes.Equal(j.request, original.request) {
					t.Fatal("attempt changed frozen submission")
				}
				if calls == 1 {
					return retryOutcome("transport_error", "")
				}
				return tc.terminal
			}, func() time.Time { return now }}
			for range tc.attempts + 2 {
				if _, err := w.step(context.Background()); err != nil {
					t.Fatal(err)
				}
				now = now.Add(2 * time.Minute)
			}
			rows := statusFixture(t, dir)
			if len(rows) != 1 || rows[0].State != uncertain || !rows[0].Ambiguous ||
				rows[0].Attempts != tc.attempts || rows[0].NextAttemptAt != 0 || calls != tc.attempts {
				t.Fatalf("retry budget or unresolved outcome incorrect: %+v, calls=%d", rows, calls)
			}
		})
	}
}

func TestReceiptAndRedirectOutcomes(t *testing.T) {
	marshal := func(result envelope.Result) []byte {
		t.Helper()
		data, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	for name, tc := range map[string]struct {
		status int
		result envelope.Result
		state  string
		task   string
	}{
		"conflict":   {409, envelope.Fail(ports.ErrRequestConflict, "", nil), conflict, ""},
		"unresolved": {409, envelope.Fail(ports.ErrRequestUnresolved, "", nil), retry, ""},
		"no task ID": {202, envelope.OK(map[string]any{}), retry, ""},
		"rejected":   {400, envelope.Fail(ports.ErrInvalidSpec, "", nil), rejected, ""},
		"failed launch": {202, envelope.OK(map[string]any{
			"task_id": webhooktest.TaskID, "Detail": map[string]any{"launch_state": "rejected"},
		}), dispatchFailed, webhooktest.TaskID},
	} {
		t.Run(name, func(t *testing.T) {
			got := receipt(tc.status, marshal(tc.result))
			if got.state != tc.state || got.taskID != tc.task {
				t.Fatalf("unexpected result %+v", got)
			}
		})
	}
	const endpoint = "http://127.0.0.1:8765/api/v1/tasks"
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusSeeOther} {
		var received int
		c := newSubmitter(endpoint, webhooktest.BearerToken)
		c.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			if r.URL.String() != endpoint {
				received++
				return w.Result(), nil
			}
			w.Header().Set("Location", "https://other.invalid/submit")
			w.WriteHeader(status)
			return w.Result(), nil
		})
		got := c.submit(context.Background(), job{key: "fixture-key", request: []byte(`{}`)})
		if got.state != uncertain || !got.ambiguous || !strings.Contains(got.code, "redirect") || received != 0 {
			t.Fatalf("redirect %d not refused: %+v, alternate calls=%d", status, got, received)
		}
	}
}

func TestCollaborationDeliveryFeishuProjectSubmissionReplay(t *testing.T) {
	cfg := conversationSettings(t)
	route := cfg.routes["oc_example"]
	route.project = "project-11111111111111111111111111111111"
	cfg.routes["oc_example"] = route
	cfg.endpoint = "http://127.0.0.1:8765" + submitPath
	dir := filepath.Join(t.TempDir(), "state")
	db := openFixtureStore(t, dir, cfg.endpoint)
	ingress := newIngress(db, cfg)
	const issue = "issue-11111111111111111111111111111111"
	const dispatch = "dispatch-11111111111111111111111111111111"
	submitter := newSubmitter(cfg.endpoint, webhooktest.BearerToken)
	keys := make(map[string]string)
	bodies := make(map[string]string)
	writes, reads, surfaceReads := 0, 0, 0
	revoked := false
	cfg.taskWebURL = "https://fixture.invalid"
	submitter.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/issues", "POST /api/v1/issues/" + issue + "/dispatches":
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			key := r.Header.Get("Idempotency-Key")
			if prior, ok := keys[r.URL.Path]; ok {
				if prior != key || bodies[r.URL.Path] != string(raw) {
					t.Fatal("project admission changed the frozen body or key")
				}
			} else {
				writes++
				keys[r.URL.Path], bodies[r.URL.Path] = key, string(raw)
				if writes == 2 {
					return nil, errors.New("lost dispatch response after commit")
				}
			}
			w.WriteHeader(http.StatusAccepted)
			if r.URL.Path == "/api/v1/issues" {
				if !strings.Contains(string(raw), string(route.project)) || !strings.Contains(string(raw), "fixture project request") {
					t.Fatalf("project issue lost input: %s", raw)
				}
				writeJSON(w, envelope.OK(ports.Issue{ID: issue, Project: route.project, Revision: 1}))
			} else {
				writeJSON(w, envelope.OK(ports.DispatchReceipt{ID: dispatch, Issue: issue, State: ports.DispatchPending}))
			}
		case "GET /api/v1/issues/" + issue + "/dispatches/" + dispatch:
			reads++
			if revoked {
				w.WriteHeader(http.StatusForbidden)
				writeJSON(w, envelope.Fail(ports.ErrForbidden, "", nil))
			} else if reads <= maxAttempts+1 {
				writeJSON(w, envelope.OK(ports.DispatchReceipt{ID: dispatch, Issue: issue, State: ports.DispatchPending}))
			} else {
				writeJSON(w, envelope.OK(ports.DispatchReceipt{ID: dispatch, Issue: issue, State: ports.DispatchAccepted, Root: webhooktest.TaskID}))
			}
		case "GET " + submitPath + "/" + webhooktest.TaskID + "/surface":
			surfaceReads++
			writeJSON(w, envelope.OK(map[string]any{"version": 1, "task": map[string]any{
				"task_id": webhooktest.TaskID, "repo": "demo", "status": "running",
			}}))
		default:
			t.Fatalf("unexpected project request: %s %s", r.Method, r.URL.Path)
		}
		return w.Result(), nil
	})
	now := time.Now().Add(time.Minute)
	taskWorker := worker{db, func(ctx context.Context, j job) outcome { return cfg.submitOnRoute(ctx, submitter, j) }, func() time.Time { return now }}
	for range 2 {
		webhooktest.SendConversation(t, ingress, "om_project_request", "oc_example", "", "", "/ato run fixture project request")
	}
	if !webhooktest.Step(t, taskWorker.step) {
		t.Fatal("project intake was not queued")
	}
	now = now.Add(time.Minute)
	if !webhooktest.Step(t, taskWorker.step) {
		t.Fatal("durable dispatch lookup did not begin")
	}
	state := statusFixture(t, dir)
	if len(state) != 1 || state[0].Project != route.project || state[0].Issue != issue || state[0].Dispatch != dispatch ||
		state[0].TaskID != "" || state[0].State != retry {
		t.Fatalf("project dispatch binding was not saved before root existed: %+v", state)
	}
	if err := db.close(); err != nil {
		t.Fatal(err)
	}
	db = openFixtureStore(t, dir, cfg.endpoint)
	ingress = newIngress(db, cfg)
	taskWorker.store = db
	for range maxAttempts + 1 {
		now = now.Add(2 * time.Minute)
		if !webhooktest.Step(t, taskWorker.step) {
			t.Fatal("registered dispatch stopped polling before a terminal receipt")
		}
	}
	if webhooktest.Step(t, taskWorker.step) || writes != 2 {
		t.Fatalf("replay made duplicate native admission: %d writes", writes)
	}
	state = statusFixture(t, dir)
	if len(state) != 1 || state[0].TaskID != webhooktest.TaskID || state[0].State != submitted {
		t.Fatalf("late project receipt did not retain native task: %+v", state)
	}
	replies := map[string]string{}
	conversation := &controlWorker{store: db, cfg: cfg, ato: submitter, now: func() time.Time { return now },
		send: func(_ context.Context, r replyIntent) (string, string) {
			replies[r.id] = r.text
			return r.id + "_reply", "sent"
		}}
	webhooktest.Step(t, conversation.step)
	webhooktest.SendConversation(t, ingress, "om_project_status", "oc_example", "om_project_request", "om_project_request", "状态")
	webhooktest.Step(t, conversation.step)
	webhooktest.Step(t, conversation.step)
	if surfaceReads != 1 || !strings.Contains(replies["om_project_status"], "https://fixture.invalid/tasks/"+webhooktest.TaskID) {
		t.Fatalf("authorized channel status did not link the task: %+v", replies)
	}
	webhooktest.SendConversation(t, ingress, "om_status_revoked", "oc_example", "om_project_request", "om_project_request", "状态")
	webhooktest.Step(t, conversation.step)
	revoked = true
	webhooktest.Step(t, conversation.step)
	if surfaceReads != 1 || replies["om_status_revoked"] != "" {
		t.Fatalf("revoked status exposed task details: %+v", replies)
	}
	revoked = false
	webhooktest.SendConversation(t, ingress, "om_project_revoked", "oc_example", "", "", "/ato run second fixture")
	route.project = "project-22222222222222222222222222222222"
	cfg.routes["oc_example"] = route
	if !webhooktest.Step(t, taskWorker.step) || writes != 2 {
		t.Fatal("changed project route dispatched frozen intake")
	}
	state = statusFixture(t, dir)
	for _, row := range state {
		if row.TaskID == "" && row.State == rejected {
			return
		}
	}
	t.Fatalf("route revocation missing from durable receipt: %+v", state)
}
