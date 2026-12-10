package integrationtests

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type cancelAfterFrames struct {
	*httptest.ResponseRecorder
	frames int
	cancel context.CancelFunc
}

func (w *cancelAfterFrames) Flush() {
	w.ResponseRecorder.Flush()
	w.frames++
	if w.frames == 3 {
		w.cancel()
	}
}

func TestIdleActivityStreamAuditsOneRequest(t *testing.T) {
	r := newReviewRegression(t, nil, nil)
	var starts int
	r.gw.Backend.Ingress = ingressStartHook{r.journal, func() { starts++ }}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	w := &cancelAfterFrames{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	r.handler().ServeHTTP(w, request(ctx, "GET", "/v1/tasks/"+string(taskOne)+"/activity/stream", "", ""))
	if w.Code != 200 || w.frames != 3 || starts != 1 {
		t.Fatalf("status %d, frames %d, ingress starts %d: %s", w.Code, w.frames, starts, w.Body)
	}
}

// Exercise the compiled CLI against the same run the MCP and HTTP clients see.
func TestLiveActivitySurfaces(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "ato")
	build := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-o", binary, "../../cmd/ato")
	if raw, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, raw)
	}
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}, nil)
	r.queries.Runtime = r.engine.RuntimeRoot
	h := r.handler()
	path := "/v1/tasks/" + string(taskOne) + "/activity"
	page := func(query string) ports.ActivityPage {
		t.Helper()
		res := replyFrom(t, h, request(r.ctx, "GET", path+query, "", ""))
		requireReply(t, res, "")
		return decode[ports.ActivityPage](t, res.Data)
	}
	t.Setenv("ATO_HOME", r.root)
	watchCtx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	watch := exec.CommandContext(watchCtx, binary, "watch", string(taskOne), "--interval", "25ms")
	pipe, err := watch.StdoutPipe()
	must(t, err)
	var log bytes.Buffer
	reader := bufio.NewReader(io.TeeReader(pipe, &log))
	must(t, watch.Start())
	defer func() {
		if watch.ProcessState == nil {
			cancel()
			_ = watch.Wait()
		}
	}()

	original := r.onWorker
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		req.Hooks.Exec.Stdout([]byte(`{"type":"item.started","item":{"type":"command_execution","command":"cat app.py"}}` + "\n"))
		live := page("")
		if live.Summary.CurrentAction != "Read app.py" || live.Summary.Status != "running" {
			t.Fatalf("during worker: %+v", live)
		}
		if r.workerCalls == 1 {
			for {
				line, err := reader.ReadString('\n')
				must(t, err)
				if strings.Contains(line, "[worker] Read app.py") {
					break
				}
			}
		}
		return original(req)
	}
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		req.Hooks.Exec.Stdout([]byte(`{"type":"item.completed","item":{"type":"reasoning"}}` + "\n"))
		if live := page(""); live.Summary.ChecksPassed != 1 || live.Summary.ChecksTotal != 1 {
			t.Fatalf("review started before checks were visible: %+v", live.Summary)
		}
		if req.Binding.Round == 1 {
			return regressionVerdict("request_changes", regressionFinding("F1"))
		}
		return regressionVerdict("approve")
	}
	r.run(t, "completed", "")
	first := page("?limit=1")
	if len(first.Events) != 1 || !first.HasMore || first.Summary.ChecksTotal != 1 || len(first.Summary.ReviewTrend) != 2 || first.Summary.ReviewTrend[0].FindingCount != 1 {
		t.Fatalf("first page: %+v", first)
	}
	for _, bad := range []string{"?limit=101", "?limit=0", "?after_cursor=wrong"} {
		requireReply(t, replyFrom(t, h, request(r.ctx, "GET", path+bad, "", "")), ports.ErrUsage)
	}
	args := map[string]any{"task_id": taskOne, "after_cursor": first.NextCursor, "limit": 2}
	res := reviewMCP(t, r.localFixture, h, "fixture-token", "ato_activity", args)
	requireReply(t, res, "")
	second := decode[ports.ActivityPage](t, res.Data)
	if len(second.Events) != 2 || second.Events[0].Cursor <= first.NextCursor {
		t.Fatal(second)
	}
	res = reviewMCP(t, r.localFixture, h, "fixture-token", "ato_status", map[string]any{"task_id": taskOne})
	requireReply(t, res, "")
	status := decode[map[string]json.RawMessage](t, res.Data)
	summary := decode[ports.LiveActivitySummary](t, status["live_activity"])
	if len(summary.ReviewTrend) != 2 || status["progress"] == nil {
		t.Fatal(summary)
	}
	req := request(r.ctx, "GET", path+"/stream", "", "")
	req.Header.Set("Last-Event-ID", second.NextCursor)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/event-stream" || !w.Flushed || strings.Contains(w.Body.String(), second.NextCursor) {
		t.Fatal(w.Code, w.Body)
	}
	var tail []ports.ActivityEvent
	for line := range strings.SplitSeq(w.Body.String(), "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			p := decode[ports.ActivityPage](t, []byte(data))
			tail = append(tail, p.Events...)
		}
	}
	if len(tail) == 0 || tail[0].Cursor <= second.NextCursor {
		t.Fatal(tail)
	}
	_, err = io.Copy(io.Discard, reader)
	must(t, err)
	must(t, watch.Wait())
	if !strings.Contains(log.String(), "Final: completed") || !strings.Contains(log.String(), "R1(1) -> R2(0)") {
		t.Fatal(log.String())
	}
	t.Logf("ato watch %s --interval 25ms\n%s", taskOne, log.String())
	cmd := exec.CommandContext(t.Context(), binary, "watch", string(taskOne), "--json")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil || !strings.Contains(stderr.String(), "Final: completed") {
		t.Fatal(err, stderr.String())
	}
	previous := ""
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte{'\n'}) {
		e := decode[ports.ActivityEvent](t, line)
		if e.Cursor <= previous {
			t.Fatal(e)
		}
		previous = e.Cursor
	}
}
