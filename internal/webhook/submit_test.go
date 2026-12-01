package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

const fixtureTaskID = "task-00000000000000000000000000000001"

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
	var mu sync.Mutex
	ato := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		key := r.Header.Get("Idempotency-Key")
		recorded = append(recorded, request{r.URL.Path, key, r.Header.Get("Authorization"), data})
		previous, seen := frozen[key]
		if !seen {
			frozen[key] = data
		}
		drop := len(recorded) == 1
		mu.Unlock()
		if seen && !bytes.Equal(previous, data) {
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, envelope.Fail(ports.ErrRequestConflict, "", nil))
			return
		}
		if drop {
			// ATO admitted the task, then the response disappeared.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		w.WriteHeader(http.StatusAccepted)
		writeJSON(w, envelope.OK(map[string]any{
			"task_id": fixtureTaskID, "Detail": map[string]any{"launch_state": "applied", "dispatch": "started"},
		}))
	}))
	defer ato.Close()
	endpoint := ato.URL + "/api/v1/tasks"
	s := openFixtureStore(t, dir, endpoint)
	now := time.Now()
	admitted := queueFixture(t, s, now)
	client := newSubmitter(endpoint, fixtureBearer)
	defer client.client.CloseIdleConnections()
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
	if got := client.submit(ctx, j); got.state != submitted || got.taskID != fixtureTaskID {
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
	if len(rows) != 1 || rows[0].State != submitted || rows[0].TaskID != fixtureTaskID ||
		rows[0].Ambiguous || rows[0].Attempts != 3 || rows[0].Outcome != "dispatch_started" {
		t.Fatalf("replayed receipt not retained: %+v", rows)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != 3 || len(frozen) != 1 {
		t.Fatalf("POST count=%d ATO task effects=%d", len(recorded), len(frozen))
	}
	for _, req := range recorded {
		if req.path != "/api/v1/tasks" || req.key != admitted.key || req.auth != "Bearer "+fixtureBearer ||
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
			"task_id": fixtureTaskID, "Detail": map[string]any{"launch_state": "rejected"},
		}), dispatchFailed, fixtureTaskID},
	} {
		t.Run(name, func(t *testing.T) {
			got := receipt(tc.status, marshal(tc.result))
			if got.state != tc.state || got.taskID != tc.task {
				t.Fatalf("unexpected result %+v", got)
			}
		})
	}
	var received atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { received.Add(1) }))
	defer other.Close()
	ato := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", other.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer ato.Close()
	c := newSubmitter(ato.URL+"/api/v1/tasks", fixtureBearer)
	defer c.client.CloseIdleConnections()
	got := c.submit(context.Background(), job{key: "fixture-key", request: []byte(`{}`)})
	if got.state != uncertain || !got.ambiguous || !strings.Contains(got.code, "redirect") || received.Load() != 0 {
		t.Fatalf("redirect not refused: %+v, alternate calls=%d", got, received.Load())
	}
}
