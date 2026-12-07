package integrationtests

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func TestObserverBoardWithSQLiteGitWorktree(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires temporary local Git processes")
	}
	f := newLocal(t)
	must(t, os.Mkdir(f.repo.Root, 0700))
	git := fixtureGit(t, f)
	git(f.repo.Root, "init", "--object-format=sha1")
	git(f.repo.Root, "commit", "--allow-empty", "-m", "fixture")
	base := ports.GitOID(git(f.repo.Root, "rev-parse", "HEAD"))
	doc := ports.JSONDocument(`{"worker_contract":{"acceptance":[]}}`)
	spec := ports.FrozenSpec{Base: base, Repo: f.repo, Document: doc, Digest: contract.SHA256(doc)}
	repo := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"),
		FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
			row, err := f.store.Task(ctx, b.ID)
			return row.Spec, err
		}}
	f.queries.Git = repo
	inspector := platform.Inspector{}
	identity, err := inspector.Identify(f.ctx, os.Getpid())
	must(t, err)
	f.process.self = &identity
	binding := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
	worktree, err := repo.Create(f.ctx, binding, spec)
	must(t, err)
	row, err := f.store.CreateTask(f.ctx, ports.TaskCreation{
		Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}, Spec: spec, Worktree: &worktree},
		Run:  &ports.RunPreparation{Task: binding, RunID: runOne, Kind: ports.RunInitial, Frozen: spec},
	})
	must(t, err)
	if row.Worktree.Ref != "refs/heads/"+worktree.Ref {
		t.Fatalf("fixture did not restore a full ref: %s", row.Worktree.Ref)
	}
	run, err := f.store.ClaimRun(f.ctx, ports.RunClaim{TaskID: taskOne, RunID: runOne, Identity: identity})
	must(t, err)
	must(t, f.store.RecordChild(f.ctx, run.Binding, &identity))
	must(t, os.WriteFile(filepath.Join(worktree.Path, "changed.txt"), []byte("synthetic change\n"), 0600))

	o, err := observer.New(observer.Dependencies{
		Role: observer.NodeAuthority, Lifetime: f.ctx, Locks: platform.Locks{}, LockPath: filepath.Join(f.root, "observer.lock"),
		Process: identity, Rows: f.store, Outbox: f.store, History: f.store, Watchdog: f.store, Inspect: inspector, Diff: repo,
		Activity: func(ports.TaskID, ports.RunID) *time.Time { return nil },
		Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{}, nil
		},
	}, observer.Schedule{Poll: time.Hour, Sample: time.Hour, ReadTimeout: 5 * time.Second, SendTimeout: time.Second})
	must(t, err)
	sampleOnce := func(id ports.TaskID, after time.Time) *ports.WatchdogSample {
		t.Helper()
		_, err := o.StartObserver(f.ctx)
		must(t, err)
		defer func() {
			stop, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			_, err := o.StopObserver(stop)
			must(t, err)
		}()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		timeout := time.NewTimer(8 * time.Second)
		defer timeout.Stop()
		for {
			sample, _, err := f.store.ReadWatchdog(f.ctx, id)
			must(t, err)
			if sample != nil && sample.At.After(after) {
				return sample
			}
			select {
			case <-tick.C:
			case <-timeout.C:
				t.Fatalf("missing Observer sample for %s", id)
			}
		}
	}
	board := sqlite.ExecutionBoard{Tasks: f.store, Auth: f.queries.Auth}
	card := func() ports.ExecutionCard {
		t.Helper()
		snapshot, err := board.ReadExecutionBoard(f.ctx, auth.LocalCaller(), ports.ExecutionBoardQuery{RootTaskID: &binding.ID})
		must(t, err)
		page := execution.ProjectExecutionBoard(snapshot)
		if len(page.Groups) != 1 {
			t.Fatalf("unexpected board groups: %+v", page)
		}
		return page.Groups[0].Root
	}
	hasGap := func(card ports.ExecutionCard, code string) bool {
		return slices.ContainsFunc(card.MissingSources, func(gap ports.ActionItemGap) bool { return gap.Code == code })
	}
	assertActive := func(card ports.ExecutionCard, gap bool) {
		t.Helper()
		if card.ActiveWorker == nil || !*card.ActiveWorker || card.Activity == "" || card.ActiveWorkerAt == nil ||
			hasGap(card, "diff_unavailable") != gap {
			t.Fatalf("unexpected activity or diff gap: %+v", card)
		}
	}
	good := sampleOnce(taskOne, time.Time{})
	if good.State != ports.ObservationWitnessed || record.Get[string](decode[record.Object](t, good.Detail), "diff_signature") == "" {
		t.Fatalf("Observer diff missing from SQLite sample: %+v", good)
	}
	assertActive(card(), false)

	// Keep the recorded binding and live run while making the linked checkout unreadable by Git.
	must(t, os.Rename(filepath.Join(worktree.Path, ".git"), filepath.Join(worktree.Path, "moved-git-marker")))
	_, err = f.queries.Diff(f.ctx, auth.LocalCaller(), ports.DiffRequest{Target: ports.TaskTarget{TaskID: taskOne}})
	requireCode(t, err, ports.ErrBindingChanged)
	gap := sampleOnce(taskOne, good.At)
	if gap.State == ports.ObservationWitnessed || record.Get[string](decode[record.Object](t, gap.Detail), "diff_error") != "DIFF_UNAVAILABLE" {
		t.Fatalf("Observer lost the Git failure: %+v", gap)
	}
	assertActive(card(), true)

	for _, tc := range []struct {
		name, set, want string
		args            []any
	}{
		{name: "stale", set: "sampled_at=?", args: []any{record.Unix(time.Now().Add(-2 * ports.WorkerActivityTTL))}, want: "observation_stale"},
		{name: "future", set: "sampled_at=?", args: []any{record.Unix(time.Now().Add(time.Minute))}, want: "observation_stale"},
		{name: "run", set: "run_id=?", args: []any{runTwo}, want: "observation_unavailable"},
		{name: "revision", set: "revision=revision+1", want: "observation_unavailable"},
		{name: "source", set: "metrics_json=json_set(metrics_json,'$.source_instance','other')", want: "observation_unavailable"},
		{name: "sample error", set: "sample_error='SAMPLE_UNAVAILABLE'", want: "observation_unavailable"},
		{name: "unknown owner", set: "metrics_json=json_set(metrics_json,'$.owner_disposition','unknown')", want: "active_worker_unavailable"},
		{name: "reused PID", set: "metrics_json=json_set(metrics_json,'$.owner_disposition','reused')", want: "active_worker_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixtureSQL(t, f, "UPDATE watchdog_state SET "+tc.set+" WHERE task_id=?", append(tc.args, taskOne)...)
			t.Cleanup(func() {
				fixtureSQL(t, f, "UPDATE watchdog_state SET revision=?,run_id=?,sampled_at=?,sample_error=NULL,metrics_json=? WHERE task_id=?",
					gap.Revision, gap.Run.RunID, record.Unix(gap.At), string(gap.Detail), taskOne)
			})
			if got := card(); got.Activity != "" || got.ActiveWorker != nil || got.ActiveWorkerAt != nil || !hasGap(got, tc.want) {
				t.Fatalf("unbound or unverified activity displayed: %+v", got)
			}
		})
	}
	must(t, os.Rename(filepath.Join(worktree.Path, "moved-git-marker"), filepath.Join(worktree.Path, ".git")))

	manifestDoc, err := contract.Encode(map[string]any{"base_commit": base, "dependencies": []any{}})
	must(t, err)
	manifest := ports.IntegrationManifest{Base: base, Document: manifestDoc, Digest: contract.SHA256(manifestDoc)}
	for _, tc := range []struct {
		name string
		kind ports.TaskKind
		run  ports.RunID
	}{
		{name: "build", kind: ports.ChildTask, run: runTwo},
		{name: record.Final, kind: ports.FinalTask, run: "run-00000000000000000000000000000003"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			member := ports.TaskBinding{ID: record.StableTaskID(taskOne, tc.name), ParentID: pointer(taskOne),
				ChildName: tc.name, Kind: tc.kind, Generation: pointer(ports.Generation(0)), Repository: f.repo}
			old, err := repo.Create(f.ctx, member, spec)
			must(t, err)
			child, err := f.store.CreateChildTask(f.ctx, ports.TaskRecord{Summary: ports.TaskSummary{Task: member},
				Spec: spec, Worktree: &old, Origin: ports.SubmissionOrigin{Kind: "child_task"}}, manifest)
			must(t, err)
			member.Generation = pointer(ports.Generation(1))
			checkout := member
			checkout.LocalTaskID = pointer(record.StableTaskID(taskOne, "execution/"+tc.name+"/1"))
			wt, err := repo.Create(f.ctx, checkout, spec)
			must(t, err)
			must(t, os.WriteFile(filepath.Join(wt.Path, "generation.txt"), []byte("replacement checkout\n"), 0600))
			next := child
			next.Summary.Task, next.Worktree = member, &wt
			next, err = f.store.ReplaceChildGeneration(f.ctx, child, next, manifest)
			must(t, err)
			_, err = f.store.PrepareRun(f.ctx, ports.RunPreparation{Task: member, RunID: tc.run, Kind: ports.RunInitial,
				Frozen: spec, ExpectedRowRevision: next.Revision})
			must(t, err)
			run, err := f.store.ClaimRun(f.ctx, ports.RunClaim{TaskID: member.ID, RunID: tc.run, Identity: identity})
			must(t, err)
			must(t, f.store.RecordChild(f.ctx, run.Binding, &identity))
			good := sampleOnce(member.ID, time.Time{})
			if good.State != ports.ObservationWitnessed || !record.Equal(good.Task.Generation, member.Generation) ||
				record.Get[string](decode[record.Object](t, good.Detail), "diff_signature") == "" {
				t.Fatalf("replacement checkout diff missing: %+v", good)
			}
			must(t, os.Rename(filepath.Join(wt.Path, ".git"), filepath.Join(wt.Path, "moved-git-marker")))
			sampleOnce(member.ID, good.At)
			nodeSample := func() ports.BoardObservation {
				t.Helper()
				samples, err := f.store.BoardObservations(f.ctx, "")
				must(t, err)
				for _, sample := range samples {
					if sample.TaskID == member.ID {
						return sample
					}
				}
				t.Fatalf("missing member node observation for %s", member.ID)
				return ports.BoardObservation{}
			}
			if got := nodeSample(); !got.RunActive || got.ActiveWorker == nil || !*got.ActiveWorker || got.Activity == "" ||
				got.DiffUnavailableAt == nil || !record.Equal(got.Generation, member.Generation) {
				t.Fatalf("node dropped the current member activity: %+v", got)
			}
			fixtureSQL(t, f, "UPDATE watchdog_state SET metrics_json=json_set(metrics_json,'$.generation',0) WHERE task_id=?", member.ID)
			if got := nodeSample(); got.RunActive || got.ActiveWorker != nil || got.ActiveWorkerAt != nil || got.DiffUnavailableAt != nil || got.Activity != "" {
				t.Fatalf("node exported facts from the previous generation: %+v", got)
			}
		})
	}
}
