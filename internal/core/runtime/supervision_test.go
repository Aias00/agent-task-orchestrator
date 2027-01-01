package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type supervisorFixture struct {
	mu sync.Mutex
	ports.TaskRows
	ports.Products
	ports.LocalRunTx
	binding ports.RunBinding
	product ports.ProductID
	last    ports.RunProgress
}

func (f *supervisorFixture) Run(context.Context, ports.RunID) (ports.RunRecord, error) {
	return ports.RunRecord{State: ports.RunRunning, Binding: f.binding}, nil
}
func (f *supervisorFixture) Snapshot(context.Context, ports.Worktree) (ports.Product, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return ports.Product{ID: f.product}, nil
}
func (f *supervisorFixture) SaveProgress(_ context.Context, p ports.RunProgress) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last = p
	return nil
}
func TestSupervisorBatchGuidanceAndShutdown(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		f := &supervisorFixture{binding: ports.RunBinding{RunID: "run", Attempt: 1, Owner: "owner"}, product: "candidate"}
		r := execution{engine: &Executor{Rows: f, Products: f, Runs: f}, binding: f.binding, stage: "implement", started: time.Now()}
		req := ports.WorkerRequest{RuntimeDir: dir}
		join := r.supervise(t.Context(), &req, ports.AttemptBoundary{Snapshot: &ports.AttemptSnapshot{Product: "candidate"}})
		defer join()
		synctest.Wait()
		for _, step := range []struct {
			minutes int
			action  string
		}{{10, "report_requested"}, {10, "handoff_requested"}, {10, "takeover_requested"}, {1, "observing"}} {
			if step.minutes == 1 {
				f.mu.Lock()
				f.product = "new"
				f.mu.Unlock()
			}
			time.Sleep(time.Duration(step.minutes) * time.Minute)
			synctest.Wait()
			data, err := os.ReadFile(filepath.Join(dir, ports.WorkerGuidanceFile))
			var control convergenceSample
			if err != nil || json.Unmarshal(data, &control) != nil || control.Action != step.action {
				t.Fatalf("control=%s err=%v", data, err)
			}
			var stage struct {
				Sample   convergenceSample `json:"convergence"`
				Progress bool              `json:"progress_made"`
			}
			if json.Unmarshal(f.stage(), &stage) != nil || stage.Sample.Action != step.action || stage.Progress != (step.minutes == 1) {
				t.Fatalf("stage=%s", f.stage())
			}
		}
		if err := join(); err != nil {
			t.Fatal(err)
		}
		before := string(f.stage())
		time.Sleep(time.Hour)
		if string(f.stage()) != before {
			t.Fatal("stale dispatch wrote after settlement")
		}
	})
}

func (f *supervisorFixture) stage() ports.JSONDocument {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last.Stage
}

type previewFixture struct {
	*supervisorFixture
	ports.HostChecks
	starts chan struct{}
	finish chan struct{}
	reaped chan struct{}
}

func (*previewFixture) Diff(context.Context, ports.Worktree, bool) (ports.DiffView, error) {
	return ports.DiffView{}, nil
}

func (*previewFixture) PrecheckCopy(context.Context, ports.Worktree, ports.ProductID, string) (string, func(), error) {
	return "isolated", func() {}, nil
}

func (f *previewFixture) Precheck(ctx context.Context, _ ports.RunBinding, _ string, _ ports.SHA256, _ ports.ExecHooks) (string, error) {
	f.starts <- struct{}{}
	defer func() { f.reaped <- struct{}{} }()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-f.finish:
		return "", nil
	}
}

func TestSupervisorPrecheckKeepsSamplingAndRejectsOldResult(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		f := &previewFixture{supervisorFixture: &supervisorFixture{binding: ports.RunBinding{RunID: "run", Attempt: 1, Owner: "owner"}, product: "first"},
			starts: make(chan struct{}, 8), finish: make(chan struct{}, 1), reaped: make(chan struct{}, 8)}
		r := execution{engine: &Executor{Rows: f, Products: f, Runs: f, Checks: f, Material: contextManifestMaterial{}}, binding: f.binding, stage: "implement", started: time.Now(), executionResult: &ports.ExecutionResult{ProductID: "formal"}}
		r.task.Spec.Contract.Acceptance = []ports.Criterion{{ID: "preview", Kind: ports.CommandCriterion, Precheck: true}}
		req := ports.WorkerRequest{RuntimeDir: dir}
		join := r.supervise(t.Context(), &req, ports.AttemptBoundary{Snapshot: &ports.AttemptSnapshot{Product: "baseline"}})
		defer join()
		synctest.Wait()
		step := func(minutes int, preview string, starts, reaped int) {
			t.Helper()
			time.Sleep(time.Duration(minutes) * time.Minute)
			synctest.Wait()
			var stage struct {
				Sample convergenceSample `json:"convergence"`
			}
			if json.Unmarshal(f.stage(), &stage) != nil || stage.Sample.Preview != preview || !stage.Sample.Observed.Equal(time.Now()) || len(f.starts) != starts || len(f.reaped) != reaped {
				t.Fatalf("stage=%s starts=%d reaped=%d", f.stage(), len(f.starts), len(f.reaped))
			}
		}
		step(2, "", 0, 0)
		step(1, "running", 1, 0)
		step(31, "running", 1, 0)
		if req.Hooks.WorkerGuidance() != "" {
			t.Fatal("interrupted long preview")
		}
		f.mu.Lock()
		f.product = "second"
		f.mu.Unlock()
		step(1, "", 1, 1)
		step(2, "running", 2, 1)
		f.finish <- struct{}{}
		step(0, "passed", 2, 2)
		step(3, "passed", 2, 2)
		f.mu.Lock()
		f.product = "third"
		f.mu.Unlock()
		step(3, "running", 3, 2)
		if err := join(); err != nil || len(f.reaped) != 3 || r.executionResult.ProductID != "formal" {
			t.Fatalf("join=%v, reaped=%d, product=%s", err, len(f.reaped), r.executionResult.ProductID)
		}
	})
}
