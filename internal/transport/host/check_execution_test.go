package host

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

const checkWaitRun ports.RunID = "run-00000000000000000000000000000001"
const checkWaitReplacement ports.RunID = "run-00000000000000000000000000000002"

type checkWaitInspector struct {
	ports.ProcessInspector
	observed chan struct{}
}

func (checkWaitInspector) Identify(_ context.Context, pid int) (ports.ProcessIdentity, error) {
	return ports.ProcessIdentity{PID: pid, Birth: "check-wait-executor"}, nil
}

func (p checkWaitInspector) Inspect(_ context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
	select {
	case p.observed <- struct{}{}:
	default:
	}
	return ports.ProcessObservation{Identity: id, Disposition: ports.ProcessLive}, nil
}

type checkWaitWatchdog struct {
	*sqlite.Local
	target func(context.Context, ports.TaskID) (ports.TaskRecord, *ports.RunRecord, error)
}

func (s checkWaitWatchdog) WatchdogTarget(ctx context.Context, task ports.TaskID) (ports.TaskRecord, *ports.RunRecord, error) {
	return s.target(ctx, task)
}

func TestCheckEvidenceWaitReturnsWhenNoRunCanRegister(t *testing.T) {
	for _, scenario := range []string{"idle", "launching", "stopping", "settled"} {
		t.Run(scenario, func(t *testing.T) {
			q, row := newCheckWaitFixture(t, checkWaitInspector{})
			ctx := t.Context()
			task := row.Summary.Task.ID
			var active *ports.RunRecord
			if scenario != "idle" {
				run := prepareCheckWaitRun(t, q, row, checkWaitRun, ports.RunInitial, scenario != "launching")
				active = &run
				var err error
				row, err = q.Store.Task(ctx, task)
				if err != nil {
					t.Fatal(err)
				}
			}
			switch scenario {
			case "stopping":
				if _, err := q.Store.RequestStop(ctx, ports.StopRequest{TaskID: task, ExpectedRun: runID(active)}); err != nil {
					t.Fatal(err)
				}
			case "settled":
				settleCheckWaitRun(t, q, row, *active)
			}

			ctx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			doc, err := q.checkEvidence(ctx, ports.EvidenceRequest{CheckWaitSeconds: 5}, row, active)
			if err != nil {
				t.Fatal(err)
			}
			want, err := json.Marshal(ports.CheckExecution{Task: task, State: "unregistered"})
			if err != nil {
				t.Fatal(err)
			}
			if string(doc) != string(want) {
				t.Fatalf("receipt = %s, want %s", doc, want)
			}
		})
	}
}

func TestCheckEvidenceWaitFindsCheckRegisteredBeforeSettlement(t *testing.T) {
	q, row := newCheckWaitFixture(t, checkWaitInspector{})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	task := row.Summary.Task
	run := prepareCheckWaitRun(t, q, row, checkWaitRun, ports.RunInitial, true)
	var dispatch ports.EventID
	store := checkWaitWatchdog{Local: q.Store, target: func(ctx context.Context, id ports.TaskID) (ports.TaskRecord, *ports.RunRecord, error) {
		// Discovery has already seen an unregistered run when it asks for this snapshot.
		set := startCheckWaitCheck(t, q, row, run)
		dispatch = set.Dispatch.ID
		if err := q.Store.SaveChecks(ctx, set); err != nil {
			t.Fatal(err)
		}
		latest, err := q.Store.Task(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		settleCheckWaitRun(t, q, latest, run)
		return q.Store.WatchdogTarget(ctx, id)
	}}
	receipt, err := waitCheckExecution(ctx, store, task, runID(&run), "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if dispatch == 0 || receipt.State != "finished" || receipt.Run != run.Binding.RunID ||
		receipt.Dispatch != dispatch || receipt.Result == nil || !receipt.Result.Passed {
		t.Fatalf("receipt after settlement = %+v, want passing result for dispatch %d", receipt, dispatch)
	}
}

func TestCheckEvidenceWaitRejectsMemberRunReplacement(t *testing.T) {
	for _, kind := range []ports.TaskKind{ports.ChildTask, ports.FinalTask} {
		t.Run(string(kind), func(t *testing.T) {
			q, row := newCheckWaitFixture(t, checkWaitInspector{})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			initial := prepareCheckWaitRun(t, q, row, checkWaitRun, ports.RunInitial, true)
			task := row.Summary.Task
			task.Kind = kind
			task.ParentID = ptr(ports.TaskID("task-00000000000000000000000000000002"))
			task.Generation = ptr(ports.Generation(3))
			store := checkWaitWatchdog{Local: q.Store, target: func(ctx context.Context, id ports.TaskID) (ports.TaskRecord, *ports.RunRecord, error) {
				latest, err := q.Store.Task(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				settleCheckWaitRun(t, q, latest, initial)
				latest, err = q.Store.Task(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				run := prepareCheckWaitRun(t, q, latest, checkWaitReplacement, ports.RunResume, true)
				set := startCheckWaitCheck(t, q, latest, run)
				if err := q.Store.SaveChecks(ctx, set); err != nil {
					t.Fatal(err)
				}
				latest.Summary.Task = task
				run.Binding.Task = task
				return latest, &run, nil
			}}
			got, err := waitCheckExecution(ctx, store, task, runID(&initial), "", 5)
			if err == nil || contract.PublicError(err).Code != ports.ErrBindingChanged {
				t.Fatalf("replacement receipt = %+v, error = %v, want %s", got, err, ports.ErrBindingChanged)
			}
		})
	}
}

func TestCheckEvidenceWaitReturnsFinishedCheck(t *testing.T) {
	for _, scenario := range []string{"registered", "replacement_run"} {
		t.Run(scenario, func(t *testing.T) {
			observed := make(chan struct{}, 1)
			q, row := newCheckWaitFixture(t, checkWaitInspector{observed: observed})
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			initial := prepareCheckWaitRun(t, q, row, checkWaitRun, ports.RunInitial, true)
			run := initial
			if scenario == "replacement_run" {
				task := row.Summary.Task.ID
				row, err := q.Store.Task(ctx, task)
				if err != nil {
					t.Fatal(err)
				}
				settleCheckWaitRun(t, q, row, initial)
				row, err = q.Store.Task(ctx, task)
				if err != nil {
					t.Fatal(err)
				}
				run = prepareCheckWaitRun(t, q, row, checkWaitReplacement, ports.RunResume, true)
			}

			set := startCheckWaitCheck(t, q, row, run)

			type reply struct {
				doc ports.JSONDocument
				err error
			}
			finished := make(chan reply, 1)
			go func() {
				doc, err := q.checkEvidence(ctx, ports.EvidenceRequest{CheckWaitSeconds: 5}, row, &initial)
				finished <- reply{doc, err}
			}()
			select {
			case <-observed:
			case got := <-finished:
				t.Fatalf("wait returned before observing the running check: %s, %v", got.doc, got.err)
			case <-ctx.Done():
				t.Fatal("wait did not observe the running check")
			}
			if err := q.Store.SaveChecks(ctx, set); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-finished:
				var receipt ports.CheckExecution
				if got.err != nil {
					t.Fatal(got.err)
				}
				if err := json.Unmarshal(got.doc, &receipt); err != nil {
					t.Fatal(err)
				}
				if receipt.State != "finished" || receipt.Run != run.Binding.RunID || receipt.Dispatch != set.Dispatch.ID ||
					receipt.Result == nil || !receipt.Result.Passed {
					t.Fatalf("finished receipt = %s", got.doc)
				}
			case <-ctx.Done():
				t.Fatal("wait did not return the completed check")
			}
		})
	}
}

func startCheckWaitCheck(t *testing.T, q *LocalQueries, row ports.TaskRecord, run ports.RunRecord) ports.CheckSet {
	t.Helper()
	ctx := t.Context()
	b := run.Binding
	b.Attempt = 1
	inputs, err := q.Store.FreezeInputs(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	req := ports.CheckRequest{Binding: b, Worktree: *row.Worktree, Snapshot: &product, Inputs: inputs}
	dispatch, err := q.Store.OpenCheckDispatch(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Dispatch = &dispatch
	if err := q.Store.StartCheckExecution(ctx, req, contract.SHA256([]byte("fixture manifest"))); err != nil {
		t.Fatal(err)
	}
	return ports.CheckSet{Run: b, Dispatch: &dispatch, Passed: true, ExpectedInputs: inputs,
		Binding: ports.ProofBinding{TaskID: b.Task.ID, RunID: &b.RunID, Attempt: &b.Attempt,
			Base: &row.Spec.Base, ProductID: &product, Input: &inputs}}
}

func newCheckWaitFixture(t *testing.T, inspector checkWaitInspector) (*LocalQueries, ports.TaskRecord) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "tasks.db")
	if err := sqlite.InitializeLocal(ctx, path); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.OpenLocal(ctx, path, contract.Codec{}, "check-wait", false, inspector)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	task := ports.TaskBinding{ID: "task-00000000000000000000000000000001", Kind: ports.StandaloneTask,
		Repository: ports.Repository{Root: root, Key: ports.RepoKey(filepath.Join(root, ".git"))}}
	base := ports.GitOID(strings.Repeat("1", 40))
	doc := ports.JSONDocument(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
	spec := ports.FrozenSpec{Base: base, Digest: contract.SHA256(doc), Document: doc}
	worktree := ports.Worktree{Task: task, Base: base, Ref: "ato/" + string(task.ID), Path: filepath.Join(root, "checkout")}
	row, err := store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: task}, Spec: spec, Worktree: &worktree,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return &LocalQueries{Store: store}, row
}

func prepareCheckWaitRun(t *testing.T, q *LocalQueries, row ports.TaskRecord, id ports.RunID, kind ports.RunKind, claim bool) ports.RunRecord {
	t.Helper()
	ctx := t.Context()
	task := row.Summary.Task
	run, err := q.Store.PrepareRun(ctx, ports.RunPreparation{Task: task, RunID: id, Kind: kind,
		ExpectedRowRevision: row.Revision, Frozen: row.Spec, Worktree: row.Worktree})
	if err != nil {
		t.Fatal(err)
	}
	if claim {
		identity, _ := (checkWaitInspector{}).Identify(ctx, os.Getpid())
		run, err = q.Store.ClaimRun(ctx, ports.RunClaim{TaskID: task.ID, RunID: id, Identity: identity})
		if err != nil {
			t.Fatal(err)
		}
	}
	return run
}

func settleCheckWaitRun(t *testing.T, q *LocalQueries, row ports.TaskRecord, run ports.RunRecord) {
	t.Helper()
	if _, err := q.Store.SettleRun(t.Context(), ports.RunOutcome{Run: run.Binding, ExpectedRevision: row.Revision, State: "blocked"}); err != nil {
		t.Fatal(err)
	}
}
