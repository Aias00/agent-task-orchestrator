package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func testParentStopOwnedDescendants(t *testing.T) {
	exe, err := os.Executable()
	requireNoError(t, err)
	goBin := filepath.Join(goruntime.GOROOT(), "bin", "go")
	f := newRuntimeCLI(t, fixtureFindOutput+fmt.Sprintf(`
export GOENV=off GOWORK=off GOTOOLCHAIN=local GOFLAGS=''
%q --ato-fixture-go-session %q test -count=1 -timeout=50s . </dev/null >/dev/null 2>&1 &
printf '%%s\n' "$!" > go.pid
while [ ! -e release-worker ]; do /bin/sleep 0.05; done
`, exe, goBin)+fixtureWorkerOK)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	for name, data := range map[string]string{
		"go.mod": "module example.invalid/stopfixture\n\ngo 1.23\n",
		"hold_test.go": `package stopfixture
import ("os"; "os/signal"; "strconv"; "syscall"; "testing"; "time")
func TestHold(t *testing.T) {
	if _, err := syscall.Setsid(); err != nil { t.Fatal(err) }
	signal.Ignore(syscall.SIGTERM)
	if err := os.WriteFile("test.pid", []byte(strconv.Itoa(os.Getpid())), 0600); err != nil { t.Fatal(err) }
	time.Sleep(45*time.Second)
}
`,
	} {
		requireNoError(t, os.WriteFile(filepath.Join(f.repo, name), []byte(data), 0600))
	}
	git := exec.CommandContext(ctx, "git", "-C", f.repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@invalid", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "test fixture", "--allow-empty")
	if out, err := exec.CommandContext(ctx, "git", "-C", f.repo, "add", "go.mod", "hold_test.go").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v: %s", err, out)
	}
	if out, err := git.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v: %s", err, out)
	}
	services, err := host.Bootstrap(ctx)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, services.Close()) })
	const worker = `{"objective":"Run synthetic test","scope":"fixture","authorization":"local fixture only",
		"agent":{"kind":"codex"},
		"acceptance":[{"id":"check","kind":"command","description":"fixture","checks":[["/usr/bin/true"]]}]}`
	submit := func(key string, names ...string) ports.TaskID {
		t.Helper()
		var members []string
		for _, name := range names {
			members = append(members, fmt.Sprintf(`{"child_key":%q,"depends_on":[],"worker_contract":%s}`, name, worker))
		}
		args := f.spec(t, worker, `,"max_parallel":2,"children":[`+strings.Join(members, ",")+`]`)
		return runtimeTaskID(t, f.call(t, append([]string{"run", "--request-id", key}, args...)...))
	}
	selected, other := submit("selected-stop-fixture", "owned", "stale"), submit("parallel-stop-fixture", "other")
	for _, id := range []ports.TaskID{selected, other} {
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if services.ParentEngine.RequestStop(cleanup, id) == nil {
				_ = services.ParentEngine.TickLocal(cleanup, id)
			}
		})
		requireNoError(t, services.ParentEngine.TickLocal(ctx, id))
	}
	type memberFixture struct {
		row    ports.ChildSnapshot
		path   string
		sample ports.DescendantObservation
		ids    []ports.ProcessIdentity
	}
	inspector := platform.Inspector{}
	waitFor := func(ready func() bool, label string) {
		t.Helper()
		for !ready() {
			select {
			case <-ctx.Done():
				f.logRuntimeState(t)
				t.Fatalf("fixture timed out waiting for %s", label)
			case <-time.After(30 * time.Millisecond):
			}
		}
	}
	find := func(parentID ports.TaskID, name string) memberFixture {
		t.Helper()
		var fixture memberFixture
		p, err := services.Parents.Parent(ctx, parentID)
		requireNoError(t, err)
		index := slices.IndexFunc(p.Children, func(c ports.ChildSnapshot) bool { return c.Task.ChildName == name })
		if index < 0 || p.Children[index].RunID == nil {
			t.Fatalf("missing launched %s in %s", name, p.Document)
		}
		fixture.row = p.Children[index]
		row, err := f.store.Task(ctx, fixture.row.Task.ID)
		requireNoError(t, err)
		fixture.path = row.Worktree.Path
		for _, filename := range []string{"go.pid", "test.pid"} {
			var id ports.ProcessIdentity
			waitFor(func() bool {
				raw, _ := os.ReadFile(filepath.Join(fixture.path, filename))
				pid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
				if parseErr != nil || pid <= 1 {
					return false
				}
				var err error
				id, err = inspector.Identify(ctx, pid)
				return err == nil
			}, name+" "+filename)
			fixture.ids = append(fixture.ids, id)
		}
		waitFor(func() bool {
			sample, err := f.store.ReadDescendantObservation(ctx, fixture.row.Task.ID, *fixture.row.RunID)
			requireNoError(t, err)
			if sample == nil || !slices.Contains(sample.Processes, fixture.ids[0]) || !slices.Contains(sample.Processes, fixture.ids[1]) {
				return false
			}
			fixture.sample = *sample
			return true
		}, name+" Go command and subprocess ownership")
		run, err := f.store.Run(ctx, *fixture.row.RunID)
		requireNoError(t, err)
		if run.Child == nil || fixture.sample.Parent != parentID || fixture.sample.Generation != fixture.row.Generation {
			t.Fatalf("invalid retained sample for %s: %+v", name, fixture.sample)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			inspector.StopObservedProcesses(cleanup, fixture.ids)
		})
		for _, id := range fixture.ids {
			o, err := inspector.Inspect(ctx, id)
			requireNoError(t, err)
			if o.Disposition != ports.ProcessLive || o.GroupID == nil || *o.GroupID == run.Child.PID {
				t.Fatalf("fixture process did not detach from worker group: %+v", o)
			}
		}
		return fixture
	}
	owned, stale, parallel := find(selected, "owned"), find(selected, "stale"), find(other, "other")
	verifyLive := func(ids ...ports.ProcessIdentity) {
		t.Helper()
		for _, id := range ids {
			o, err := inspector.Inspect(ctx, id)
			requireNoError(t, err)
			if o.Disposition != ports.ProcessLive {
				t.Fatalf("process outside the selected ownership disappeared: %+v", o)
			}
		}
	}
	for _, fixture := range []memberFixture{owned, stale} {
		requireNoError(t, os.WriteFile(filepath.Join(fixture.path, "release-worker"), nil, 0600))
		waitFor(func() bool {
			run, err := f.store.Run(ctx, *fixture.row.RunID)
			requireNoError(t, err)
			return run.State == ports.RunSettled && run.Child == nil
		}, fixture.row.Task.ChildName+" worker release")
		verifyLive(fixture.ids...)
	}
	// Simulate PID reuse and an observation from a different generation.
	// The replacement PID actually belongs to the other live parent.
	db, err := sql.Open("sqlite", host.LayoutFromEnv().TasksDB)
	requireNoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, "PRAGMA busy_timeout=5000")
	requireNoError(t, err)
	for _, fixture := range []memberFixture{owned, stale} {
		sample, err := f.store.ReadDescendantObservation(ctx, fixture.row.Task.ID, *fixture.row.RunID)
		requireNoError(t, err)
		if fixture.row.Task.ID == owned.row.Task.ID {
			replaced := parallel.ids[0]
			replaced.Birth = "previous-birth-identity"
			sample.Processes = append(sample.Processes, replaced)
		} else {
			sample.Generation++
		}
		raw, err := json.Marshal(sample)
		requireNoError(t, err)
		_, err = db.ExecContext(ctx, `UPDATE events SET detail_json=? WHERE id=(SELECT max(id) FROM events WHERE task_id=? AND run_id=? AND kind=?)`,
			string(raw), sample.Task, sample.Run, ports.DescendantObservationEvent)
		requireNoError(t, err)
	}
	requireNoError(t, db.Close())

	f.call(t, "stop", string(selected))
	requireNoError(t, services.ParentEngine.TickLocal(ctx, selected))
	type parentStatus struct {
		Status        string `json:"status"`
		StopRequested bool   `json:"stop_requested"`
		Children      []struct {
			Task    ports.TaskID             `json:"task_id"`
			Cleanup *ports.DescendantCleanup `json:"descendant_cleanup"`
		} `json:"children"`
	}
	status := value[parentStatus](t, f.call(t, "status", string(selected)))
	if status.Status != "stopped" || !status.StopRequested || len(status.Children) != 2 {
		t.Fatalf("parent STOP did not settle: %+v", status)
	}
	for _, child := range status.Children {
		result := child.Cleanup
		switch child.Task {
		case owned.row.Task.ID:
			if result == nil || result.Run != *owned.row.RunID || result.Generation != owned.row.Generation ||
				result.Exited < 2 || result.Replaced != 1 || result.Unverified != 0 || result.SampledAt == nil {
				t.Fatalf("wrong cleanup for current generation: %+v", result)
			}
		case stale.row.Task.ID:
			if result == nil || result.Coverage != "binding_mismatch" || result.Unverified < 2 || result.Exited != 0 {
				t.Fatalf("wrong cleanup for mismatched generation: %+v", result)
			}
		default:
			t.Fatalf("unexpected child: %+v", child)
		}
	}
	for _, id := range owned.ids {
		o, err := inspector.Inspect(ctx, id)
		requireNoError(t, err)
		if o.Disposition != ports.ProcessAbsent && o.Disposition != ports.ProcessExited {
			t.Fatalf("owned descendant survived STOP: %+v", o)
		}
	}
	verifyLive(stale.ids...)
	verifyLive(parallel.ids...)
	otherStatus := value[parentStatus](t, f.call(t, "status", string(other)))
	if otherStatus.StopRequested || otherStatus.Status != "running" || len(otherStatus.Children) != 1 || otherStatus.Children[0].Cleanup != nil {
		t.Fatalf("parallel parent was affected: %+v", otherStatus)
	}
	overview, err := exec.CommandContext(ctx, f.bin, "--ato-cli-fixture", "status", string(selected), "--overview").CombinedOutput()
	requireNoError(t, err)
	if !strings.Contains(string(overview), "1 PID reused, 0 unverified") || !strings.Contains(string(overview), "Go test descendants (binding mismatch)") {
		t.Fatalf("overview omitted STOP results: %s", overview)
	}
	trace := f.call(t, "trace", string(owned.row.Task.ID))
	if strings.Contains(string(trace), "previous-birth-identity") || strings.Contains(string(trace), owned.ids[0].Birth) {
		t.Fatalf("trace exposed private process identities: %s", trace)
	}
	f.call(t, "stop", string(other))
	requireNoError(t, services.ParentEngine.TickLocal(ctx, other))
}
