package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type clusterInputAdmission struct {
	ServiceAuthority
	task   ports.TaskBinding
	intent ports.RequestIntent
}

func (a *clusterInputAdmission) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return ports.ParentSnapshot{Task: a.task}, nil
}

func (a *clusterInputAdmission) AppendClusterInput(_ context.Context, _ ports.TaskBinding, intent ports.RequestIntent, _ ports.InputAddRequest) (ports.InputRecord, error) {
	a.intent = intent
	return ports.InputRecord{}, nil
}

func TestClusterInputRepairIntentIsStandaloneAndProductBound(t *testing.T) {
	task := ports.TaskBinding{ID: "task-00000000000000000000000000000001", Kind: ports.StandaloneTask}
	authority := &clusterInputAdmission{task: task}
	s := Service{Authority: authority, Auth: observerStatusScope{task: task}}
	caller := ports.Caller{Principal: "fixture", Authority: ports.ClusterAuthority, Origin: ports.OriginCLI}
	key := ports.RequestKey("repair-input")
	binding := ports.AcceptanceBinding{ProductID: "product-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		RunID: "run-00000000000000000000000000000001"}
	q := ports.InputAddRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: task.ID}, Key: &key},
		Text: "Synthetic repair input", ExpectedProduct: &binding}
	if _, err := s.InputAdd(t.Context(), caller, q); err != nil {
		t.Fatal(err)
	}
	first := authority.intent
	var args struct {
		ExpectedProduct map[string]string `json:"expected_product"`
	}
	if err := json.Unmarshal(first.Arguments, &args); err != nil || len(args.ExpectedProduct) != 2 ||
		args.ExpectedProduct["product_id"] != string(binding.ProductID) || args.ExpectedProduct["run_id"] != string(binding.RunID) {
		t.Fatalf("repair intent did not bind the producing run and product: %s (%v)", first.Arguments, err)
	}
	binding.RunID = "run-00000000000000000000000000000002"
	if _, err := s.InputAdd(t.Context(), caller, q); err != nil || authority.intent.Digest == first.Digest {
		t.Fatalf("a different run reused the repair intent: %v", err)
	}
	binding.Generation = 1
	if _, err := s.InputAdd(t.Context(), caller, q); errorCode(err) != ports.ErrUsage {
		t.Fatalf("standalone repair accepted a generation: %v", err)
	}
	binding.Generation = 0
	authority.task.Kind = ports.ParentTask
	s.Auth = observerStatusScope{task: authority.task}
	if _, err := s.InputAdd(t.Context(), caller, q); errorCode(err) != ports.ErrUsage {
		t.Fatalf("parent input accepted a standalone repair binding: %v", err)
	}
}

type replayInputAuthority struct {
	NodeAuthority
	task        ports.ClusterTask
	command     ports.CommandRecord
	held        bool
	settlements int
}

func (a *replayInputAuthority) WithTaskCommandFence(ctx context.Context, _ ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord) error) error {
	return fn(ctx, a.task, a.command)
}

func (a *replayInputAuthority) WithTaskCommandInputs(ctx context.Context, _ ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error) error {
	a.held = true
	defer func() { a.held = false }()
	return fn(ctx, a.task, a.command, []ports.InputRecord{{TaskID: a.task.Task.ID, Revision: 1}})
}

func (a *replayInputAuthority) SettleCommand(context.Context, ports.ClusterSettlement) error {
	a.settlements++
	return nil
}

type replayInputLock struct{}

func (replayInputLock) Release() error { return nil }

type replayInputJournal struct {
	ports.NodeJournal
	entry *ports.JournalEntry
}

func (*replayInputJournal) LockTask(context.Context, ports.TaskID) (ports.FileLease, error) {
	return replayInputLock{}, nil
}

func (j *replayInputJournal) ReadCommand(context.Context, ports.NodeFence, ports.CommandRecord) (*ports.JournalEntry, error) {
	if j.entry == nil {
		return nil, nil
	}
	copy := *j.entry
	return &copy, nil
}

func (j *replayInputJournal) ReserveCommand(_ context.Context, entry ports.JournalEntry) (ports.JournalEntry, error) {
	j.entry = &entry
	return entry, nil
}

func (j *replayInputJournal) RecordPrepared(_ context.Context, _ ports.JournalEntry, run ports.RunID) error {
	j.entry.RunID = &run
	return nil
}

func (j *replayInputJournal) FinishCommand(_ context.Context, entry ports.JournalEntry) error {
	entry.State = ports.EffectApplied
	j.entry = &entry
	return nil
}

type replayInputRuntime struct {
	StandaloneRuntime
	t       *testing.T
	a       *replayInputAuthority
	j       *replayInputJournal
	run     ports.RunID
	issues  int
	settled bool
}

func (*replayInputRuntime) InspectStandalone(context.Context, ports.ClusterTask) (ports.StatusView, error) {
	return ports.StatusView{}, nil
}

func (r *replayInputRuntime) SyncStandalone(_ context.Context, task ports.ClusterTask, inputs []ports.InputRecord, l ports.TaskLease) error {
	if !r.a.held || len(inputs) != 1 || inputs[0].TaskID != task.Task.ID || l.Epoch != 0 {
		r.t.Fatalf("prelaunch did not copy the fenced prefix: %v", inputs)
	}
	return nil
}

func (r *replayInputRuntime) ApplyStandalone(ctx context.Context, _ ports.ClusterTask, _ ports.CommandRecord, admit func(context.Context, ports.RunID, func(context.Context) error) error) (ports.JSONDocument, error) {
	return nil, admit(ctx, r.run, func(context.Context) error {
		if !r.a.held || r.j.entry.RunID == nil || *r.j.entry.RunID != r.run {
			r.t.Fatal("spawn preceded the durable run binding or escaped the fence")
		}
		r.issues++
		return contract.Error(ports.ErrNodeTimeout, nil)
	})
}

func (r *replayInputRuntime) ReconcileStandalone(_ context.Context, task ports.ClusterTask, entry ports.JournalEntry) (ports.EffectState, *ports.RunID, ports.JSONDocument, error) {
	if entry.RunID == nil || *entry.RunID != r.run {
		r.t.Fatal("reconciliation lost the original run")
	}
	if !r.settled {
		return ports.EffectUnknown, nil, nil, nil
	}
	receipt, err := launchReceipt(task, r.run)
	return ports.EffectApplied, &r.run, receipt, err
}

func TestNodeLaunchFailureOnlyReconcilesOriginalIntent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ATO_HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	ctx := t.Context()
	b := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "original"}
	repo := ports.Repository{Alias: "repo", Root: "/fixture", Key: "/fixture/.git"}
	id := ports.TaskID("task-00000000000000000000000000000001")
	cmd := ports.CommandRecord{ID: "command-00000000000000000000000000000001", TaskID: id, Kind: ports.CommandSubmit,
		Version: 1, State: ports.CommandUnknown, Payload: ports.JSONDocument(`{}`)}
	var err error
	cmd.Digest, err = contract.ClusterCommandDigest(id, string(cmd.Kind), cmd.Version, cmd.Payload)
	if err != nil {
		t.Fatal(err)
	}
	a := &replayInputAuthority{command: cmd, task: ports.ClusterTask{Task: ports.TaskBinding{ID: id}, Spec: ports.FrozenSpec{Repo: repo},
		Placement: ports.Placement{Node: b, Repo: repo.Alias, LocalTaskID: id, Reserved: true}}}
	j := &replayInputJournal{}
	r := &replayInputRuntime{t: t, a: a, j: j, run: "run-00000000000000000000000000000001"}
	n := &Node{Binding: b, Authority: a, Journal: j, Runtime: r, Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
	f := ports.LeaseCommand{Lease: ports.TaskLease{TaskID: id, Owner: "scheduler", Epoch: 1}, Node: b, Command: cmd.ID, Version: 1}
	if _, err = n.Apply(ctx, b, f); errorCode(err) != ports.ErrNodeTimeout || r.issues != 1 || a.settlements != 0 {
		t.Fatalf("first dispatch returned %v, issues=%d settled=%d", err, r.issues, a.settlements)
	}
	f.Lease.Epoch++
	if _, err = n.Apply(ctx, b, f); errorCode(err) != ports.ErrRequestUnresolved || r.issues != 1 || a.settlements != 0 {
		t.Fatalf("unknown replay returned %v, issues=%d settled=%d", err, r.issues, a.settlements)
	}
	r.settled = true
	if receipt, err := n.Apply(ctx, b, f); err != nil || receipt.State != ports.CommandAcknowledged || r.issues != 1 || a.settlements != 1 {
		t.Fatalf("retained run returned %+v, %v, issues=%d settled=%d", receipt, err, r.issues, a.settlements)
	}
	n.Authority = nil
	if _, err = n.Apply(ctx, b, f); errorCode(err) != ports.ErrClusterTaskConfigRequired || r.issues != 1 {
		t.Fatalf("missing fence returned %v, issues=%d", err, r.issues)
	}
}

type stoppedInputStore struct {
	NodeTaskStore
	row     ports.TaskRecord
	copied  bool
	revoked ports.RunBinding
}

func (s *stoppedInputStore) Task(context.Context, ports.TaskID) (ports.TaskRecord, error) {
	return s.row, nil
}

func (s *stoppedInputStore) SyncInputs(context.Context, ports.RunBinding, []ports.InputRecord) error {
	s.copied = true
	return nil
}

func (s *stoppedInputStore) RevokeLiveInput(_ context.Context, run ports.RunBinding) error {
	s.revoked = run
	return nil
}

type stoppedInputHost struct {
	ExecutionHost
	run ports.RunBinding
}

func (h stoppedInputHost) Inspect(context.Context, ports.TaskBinding) (ports.StatusView, bool, error) {
	return ports.StatusView{Run: &ports.RunRecord{Binding: h.run}}, false, nil
}

func TestStandaloneStopRevokesCurrentLocalInputGrant(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ATO_HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	local := ports.TaskID("task-00000000000000000000000000000001")
	logical := ports.TaskID("task-00000000000000000000000000000002")
	repo := ports.Repository{Alias: "fixture", Root: home, Key: ports.RepoKey(filepath.Join(home, ".git"))}
	spec := ports.FrozenSpec{Repo: repo, Contract: ports.WorkerContract{Agent: ports.AgentSelection{Transport: ports.WorkerAppServer}}}
	binding := ports.TaskBinding{ID: local, Kind: ports.StandaloneTask, Repository: repo}
	task := ports.ClusterTask{Task: ports.TaskBinding{ID: logical}, Placement: ports.Placement{LocalTaskID: local, Reserved: true}, Spec: spec, Desired: "stop"}
	store := &stoppedInputStore{row: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}, Spec: spec, Origin: ports.SubmissionOrigin{Kind: "cluster"},
		Worktree: &ports.Worktree{Path: filepath.Join(home, string(local))}}}
	run := ports.RunBinding{Task: binding, RunID: "run-00000000000000000000000000000001"}
	r := LocalNodeRuntime{Store: store, Host: stoppedInputHost{run: run}, Git: &gitops.Repository{WorktreesDir: home}}
	if err := r.SyncStandalone(t.Context(), task, nil, ports.TaskLease{Epoch: 1}); err != nil || !store.copied || store.revoked.RunID != run.RunID || store.revoked.Task.ID != local {
		t.Fatalf("STOP sync returned %v, copied=%v, revoked=%+v", err, store.copied, store.revoked)
	}
}

type absentHistoryStore struct{ NodeTaskStore }

func (absentHistoryStore) Task(context.Context, ports.TaskID) (ports.TaskRecord, error) {
	return ports.TaskRecord{}, contract.Error(ports.ErrNotFound, nil)
}

type retainedRunJournal struct {
	ports.NodeJournal
	run *ports.RunID
}

func (j retainedRunJournal) LastRun(context.Context, ports.TaskID) (*ports.RunID, error) {
	return j.run, nil
}

func TestHistoricalNodeRunPreventsMissingLocalLedgerFromProvingIdle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ATO_HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	task := ports.TaskID("task-00000000000000000000000000000001")
	local := ports.TaskID("task-00000000000000000000000000000002")
	run := ports.RunID("run-00000000000000000000000000000003")
	tgt := ports.ClusterTask{Task: ports.TaskBinding{ID: task}, Placement: ports.Placement{LocalTaskID: local}, Desired: "stop"}
	r := LocalNodeRuntime{Store: absentHistoryStore{}, Journal: retainedRunJournal{run: &run}}
	view, err := r.InspectStandalone(t.Context(), tgt)
	if err != nil || view.Task.State != "reconciling" || !bytes.Contains(view.Document, []byte(run)) ||
		!bytes.Contains(view.Document, []byte(`"state":"unknown"`)) {
		t.Fatalf("retained run %+v %s %v", view, view.Document, err)
	}
	r.Journal = retainedRunJournal{}
	view, err = r.InspectStandalone(t.Context(), tgt)
	if err != nil || view.Task.State != "stopped" || !bytes.Contains(view.Document, []byte(`"state":"idle"`)) {
		t.Fatalf("proved absence %+v %s %v", view, view.Document, err)
	}
}
