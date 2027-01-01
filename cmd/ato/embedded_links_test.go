package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

// The execution ledger can report completion while the detached controller
// is still collecting the final checkpoint. Wait for the real driver lease
// before removing the fixture directory.
func waitEmbeddedDriver(t *testing.T, id ports.TaskID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	path := filepath.Join(host.LayoutFromEnv().StateRoot, "local-controller", string(id)+".scheduler.lock")
	lease, err := (platform.Locks{}).Acquire(ctx, path, true)
	requireNoError(t, err)
	requireNoError(t, lease.Release())
}

const linkedWorkerOK = `printf '%s\n' '{"version":2,"type":"worker.result","payload":{"self_checks":[{"criterion_id":"hello","outcome":"passed"}],"status":"completed","summary":"done","acceptance_suggestions":[]}}' > "$destination"`

func TestEmbeddedLocalLinks(t *testing.T) {
	f := newRuntimeCLI(t, fixtureFindOutput+`printf 'hi\n' > hello.txt
`+linkedWorkerOK)
	args := f.spec(t, `{"objective":"Produce hello.txt","scope":"hello.txt","authorization":"local fixture",
 "acceptance":[{"id":"hello","kind":"command","description":"hello exists","checks":[["/bin/sh","-c","test -s hello.txt"]]}]}`, "")
	run := func(flags ...string) json.RawMessage {
		t.Helper()
		return f.call(t, append(append([]string{"run"}, args...), flags...)...)
	}
	first := runtimeTaskID(t, run("--foreground"))
	row := requireRuntimeState(t, f, first, "completed", "")
	id, e := f.store.ActiveRunID(t.Context(), first)
	requireNoError(t, e)
	retry := []string{"--retry-from-task", string(first), "--retry-from-run", string(*id), "--retry-from-commit", string(row.Spec.Base), "--request-id", "retry", "--foreground"}
	f.call(t, append(append([]string{"project", "validate"}, args...), retry[:6]...)...)
	bad := append([]string{"run"}, args...)
	f.callStatus(t, t.Context(), ports.ErrBindingChanged, append(bad, "--retry-from-task", string(first), "--retry-from-run", "run-00000000000000000000000000000000")...)
	replacement := runtimeTaskID(t, run(retry...))
	if replacement == first || runtimeTaskID(t, run(retry...)) != replacement {
		t.Fatal("retry replay changed task")
	}
	for _, task := range []ports.TaskID{first, replacement} {
		raw := string(f.call(t, "status", string(task)))
		if !strings.Contains(raw, "retry_lineage") || !strings.Contains(raw, string(*id)) || !strings.Contains(raw, string(replacement)) {
			t.Fatalf("missing retry evidence for %s", task)
		}
	}
	queued := []string{"--after", string(replacement), "--request-id", "followup"}
	doc := run(queued...)
	next := runtimeTaskID(t, doc)
	if !strings.Contains(string(doc), `"after_task_id":"`+string(replacement)+`"`) || runtimeTaskID(t, run(queued...)) != next {
		t.Fatalf("bad queue replay %s", doc)
	}
	f.callStatus(t, t.Context(), ports.ErrRequestConflict, append(bad, "--after", string(first), "--request-id", "followup")...)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if task, err := f.store.Task(t.Context(), next); err == nil && task.Summary.State == "completed" {
			waitEmbeddedDriver(t, next)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("queued task did not run: %s", f.call(t, "status", string(next)))
}

func TestEmbeddedQueueRestart(t *testing.T) {
	testQueuedDispatch(t, false)
}

func TestEmbeddedQueueResume(t *testing.T) {
	testQueuedDispatch(t, true)
}

func testQueuedDispatch(t *testing.T, manual bool) {
	f := newRuntimeCLI(t, fixtureFindOutput+`[ -n "$destination" ] || exit 0
while [ ! -e "$ATO_FIXTURE_ROOT/released" ]; do sleep 0.1; done
printf 'hi\n' > hello.txt
`+linkedWorkerOK)
	args := f.spec(t, `{"objective":"Produce hello.txt","scope":"hello.txt","authorization":"local fixture",
 "acceptance":[{"id":"hello","kind":"command","description":"hello exists","checks":[["/bin/sh","-c","test -s hello.txt"]]}]}`, "")
	run := func(flags ...string) ports.TaskID {
		t.Helper()
		return runtimeTaskID(t, f.call(t, append(append([]string{"run"}, args...), flags...)...))
	}
	source := run()
	a := run("--after", string(source), "--request-id", "first")
	b := run("--after", string(source), "--request-id", "second")
	if manual {
		f.callStatus(t, t.Context(), ports.ErrBusy, "resume", string(a))
		cancelled := run("--after", string(source), "--request-id", "cancel")
		f.call(t, "stop", string(cancelled))
		defer func() {
			if _, err := f.store.ActiveRunID(t.Context(), cancelled); err == nil {
				t.Error("cancelled task received a run")
			}
		}()
	}
	if raw := string(f.call(t, "status", string(a))); !strings.Contains(raw, "PREDECESSOR_RUNNING") {
		t.Fatalf("missing predecessor wait: %.600s", raw)
	}
	if raw := string(f.call(t, "list", "--repo", f.repo)); strings.Count(raw, "PREDECESSOR_RUNNING") < 2 || !strings.Contains(raw, `"after_task_id":"`+string(source)+`"`) {
		t.Fatalf("missing queue in list: %.900s", raw)
	}
	for _, task := range []ports.TaskID{a, b} {
		_, err := f.store.Task(t.Context(), task)
		if !ports.Is(err, ports.ErrNotFound) {
			t.Fatalf("premature execution %s: %v", task, err)
		}
	}
	requireNoError(t, os.WriteFile(filepath.Join(f.root, "released"), []byte("go"), 0600))
	wait := func(id ports.TaskID) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if task, err := f.store.Task(t.Context(), id); err == nil && task.Summary.State == "completed" {
				waitEmbeddedDriver(t, id)
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("not completed: %.500s", f.call(t, "status", string(id)))
	}
	wait(source)
	deadline := time.Now().Add(15 * time.Second)
	for !strings.Contains(string(f.call(t, "status", string(b))), "EARLIER_FOLLOWUP") {
		if time.Now().After(deadline) {
			t.Fatal("second task lost its FIFO position")
		}
	}
	if manual {
		f.call(t, "resume", string(a), "--request-id", "manual-a")
		wait(a)
		f.call(t, "resume", string(a), "--request-id", "manual-a")
		f.call(t, "resume", string(b), "--request-id", "manual-b")
		wait(b)
		return
	}
	// A new controller session recovers both durable requests, even though
	// neither of their original submitting processes is still running.
	svc := bootstrapServices(t, t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- svc.ServeParentScheduler(ctx, func(err error) { t.Log(err) }) }()
	defer func() { cancel(); <-done }()
	wait(a)
	wait(b)
}
