package integrationtests

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

func testDAGRecovery(t *testing.T) {
	for _, fault := range []string{"stop-resume", "stop-recheck", "controls", "submission", "before-record", "before-intent", "not-issued", "rejected", "running", "settled", "stop-reserved", "uncertain"} {
		t.Run(fault, func(t *testing.T) { runUnifiedDAG(t, false, fault) })
	}
}

// Pause the second writer after its read-side miss. Commit the winner
// before allowing the second writer into the serialized admission transaction.
type delayedDAGAdmission struct {
	cluster.ServiceAuthority
	before func()
}

func (d delayedDAGAdmission) AdmitCommand(ctx context.Context, a ports.ClusterAdmission) (ports.AdmissionReceipt, error) {
	d.before()
	return d.ServiceAuthority.AdmitCommand(ctx, a)
}
func (d delayedDAGAdmission) CreateParent(ctx context.Context, a ports.ParentAdmission) (ports.ParentSnapshot, error) {
	d.before()
	return d.ServiceAuthority.CreateParent(ctx, a)
}

func checkSubmissionKeys(t *testing.T, svc cluster.Service, store *sqlite.Controller, caller, second ports.Caller, edge *maintenanceFixture, spec map[string]any, reopen func()) {
	ctx := t.Context()
	var key ports.RequestKey
	spec["children"].([]any)[0].(map[string]any)["execution_node_id"] = edge.node.Binding.Node
	graph := ports.SubmitRequest{SpecSource: ports.SpecSource{RepoAlias: edge.repo.Alias, RawSpec: ports.JSONDocument(jsonText(t, spec))}, Key: &key}
	raw := ports.JSONDocument(jsonText(t, map[string]any{
		"schema_version": 1, "repo": edge.repo.Alias, "base_ref": edge.spec.Base,
		"worker_contract": map[string]any{"objective": "Fixture", "scope": "temporary fixture", "authorization": "synthetic",
			"agent": map[string]any{"kind": "dsh"}, "sandbox": "workspace-write", "acceptance": []any{
				map[string]any{"id": "inspect", "kind": "manual", "description": "Inspect synthetic evidence", "checks": nil},
			}},
	}))
	single := ports.SubmitRequest{SpecSource: ports.SpecSource{RepoAlias: edge.repo.Alias, Node: &edge.node.Binding.Node, RawSpec: raw}, Key: &key}
	counts := func() [4]int {
		db, err := sql.Open("sqlite", store.Path)
		must(t, err)
		defer db.Close()
		var a [4]int
		must(t, db.QueryRowContext(ctx, `SELECT
			  (SELECT count(*) FROM workflows),
			  (SELECT count(*) FROM tasks),
			  (SELECT count(*) FROM commands),
			  (SELECT coalesce(sum(reserved),0) FROM tasks) + (SELECT count(*) FROM workflow_slots)`).Scan(&a[0], &a[1], &a[2], &a[3]))
		return a
	}
	for _, first := range []string{"parent", "standalone"} {
		key = ports.RequestKey("same-key-" + first)
		winner, loser := graph, single
		want := [4]int{1, 0, 0, 0}
		if first == "standalone" {
			winner, loser = single, graph
			want = [4]int{1, 1, 1, 1}
		}
		var id ports.TaskID
		delayed := svc
		delayed.Authority = delayedDAGAdmission{svc.Authority, func() {
			reply, e := svc.Submit(ctx, caller, winner)
			must(t, e)
			id = reply.Task.ID
		}}
		_, e := delayed.Submit(ctx, caller, loser)
		requireCode(t, e, ports.ErrRequestConflict)
		if id == "" || counts() != want {
			t.Fatalf("%s first: %s, rows %v", first, id, counts())
		}
		if first == "parent" {
			changed := graph
			spec["max_parallel"] = 2
			changed.RawSpec = ports.JSONDocument(jsonText(t, spec))
			_, e = svc.Submit(ctx, caller, changed)
			requireCode(t, e, ports.ErrRequestConflict)
		}
		reopen()
		_, e = svc.Submit(ctx, caller, loser)
		requireCode(t, e, ports.ErrRequestConflict)
		replay, e := svc.Submit(ctx, caller, winner)
		must(t, e)
		if id != replay.Task.ID || counts() != want {
			t.Fatalf("restart changed winner %s: %+v %v", id, replay, counts())
		}
	}
	key = "same-key-parent"
	receipt, err := svc.Submit(ctx, second, single)
	must(t, err)
	replay, err := svc.Submit(ctx, second, single)
	must(t, err)
	if receipt.Task.ID == "" || receipt.Task.ID != replay.Task.ID || counts() != [4]int{1, 2, 2, 2} {
		t.Fatalf("principal isolation: %+v %v", replay, counts())
	}
}

type interruptedMember struct {
	*sqlite.Node
	stage    string
	hit      atomic.Bool
	reserved atomic.Pointer[ports.JournalEntry]
}

func (j *interruptedMember) ReserveCommand(ctx context.Context, entry ports.JournalEntry) (ports.JournalEntry, error) {
	r, err := j.Node.ReserveCommand(ctx, entry)
	if err == nil {
		j.reserved.Store(&r)
	}
	if err == nil && j.stage == "stop-reserved" && j.hit.CompareAndSwap(false, true) {
		return r, context.Canceled
	}
	return r, err
}
func (j *interruptedMember) RecordPrepared(ctx context.Context, entry ports.JournalEntry, run ports.RunID) error {
	if j.stage == "before-record" && j.hit.CompareAndSwap(false, true) {
		return context.Canceled
	}
	return j.Node.RecordPrepared(ctx, entry, run)
}
func (j *interruptedMember) FinishCommand(ctx context.Context, entry ports.JournalEntry) error {
	if (j.stage == "running" || j.stage == "settled" || j.stage == "uncertain") && j.hit.CompareAndSwap(false, true) {
		return context.Canceled
	}
	return j.Node.FinishCommand(ctx, entry)
}
func reopenMemberJournal(t *testing.T, f *maintenanceFixture) *ports.JournalEntry {
	t.Helper()
	var saved *ports.JournalEntry
	if prior, ok := f.node.Journal.(*interruptedMember); ok {
		saved = prior.reserved.Load()
		if !prior.hit.Load() && prior.stage != "before-intent" && prior.stage != "not-issued" && prior.stage != "rejected" {
			t.Fatal("missing launch interruption")
		}
		f.node.Journal = prior.Node
	}
	must(t, f.node.Journal.(*sqlite.Node).Close())
	j, err := sqlite.OpenNode(t.Context(), filepath.Join(f.root, "node", "journal.db"), contract.Codec{}, false)
	must(t, err)
	t.Cleanup(func() { must(t, j.Close()) })
	b, err := j.BindNode(t.Context(), f.node.Binding.Cluster, f.node.Binding.Node)
	must(t, err)
	if b != f.node.Binding {
		t.Fatal("changed node identity after restart")
	}
	f.node.Journal = j
	nodeRuntime := f.node.Runtime.(cluster.LocalNodeRuntime)
	nodeRuntime.Journal = j
	f.node.Runtime = nodeRuntime
	return saved
}
func checkMemberPending(t *testing.T, f *maintenanceFixture, want int) {
	t.Helper()
	journal := f.node.Journal
	rows, e := journal.(*sqlite.Node).PendingCommands(t.Context())
	must(t, e)
	if len(rows) != want {
		t.Fatalf("pending %v, want %d", rows, want)
	}
}
func checkInterruptedLaunch(t *testing.T, stage string, attempt *ports.JournalEntry, authority dagController, edge *maintenanceFixture, p ports.ParentSnapshot, launches []ports.RunPreparation, env localGitParentEnv, tick func() ports.ParentSnapshot, inventory func(int)) {
	ctx := t.Context()

	if attempt == nil {
		t.Fatal("missing launch reservation")
	}
	want := 1
	if stage == "not-issued" || stage == "rejected" {
		want = 0
	}
	checkMemberPending(t, edge, want)
	inventory(1)
	member := p.Children[0]
	switch stage {
	case "stop-reserved":
		must(t, authority.RequestParentStop(ctx, p.Task.ID, p.Epoch))
		after := tick()
		if after.Status != "stopped" || after.Children[0].RunID != nil || len(launches) != 0 {
			t.Fatalf("interrupted STOP: %s", after.Document)
		}
		inventory(0)
	case "running", "settled", "uncertain":
		if len(launches) != 1 {
			t.Fatalf("dispatch count %d", len(launches))
		}
		prep := launches[0]
		switch stage {
		case "running":
			process, e := edge.process.Identify(ctx, os.Getpid())
			must(t, e)
			run, e := edge.store.Run(ctx, prep.RunID)
			must(t, e)
			token := contract.SHA256([]byte("owned dispatch"))
			must(t, edge.store.ReserveRunLaunch(ctx, ports.LaunchIntent{Run: run.Binding, Spec: prep.Frozen.Digest, Token: token, Launcher: process}))
			claim := ports.RunClaim{TaskID: member.Task.ID, RunID: prep.RunID, Identity: process, LaunchToken: token}
			must(t, edge.store.MarkRunStarted(ctx, claim))
			_, e = edge.store.ClaimRun(ctx, claim)
			must(t, e)
		case "settled":
			must(t, env.executor.Execute(ctx, prep))
		case "uncertain":
			token := contract.SHA256([]byte("unconfirmed intent"))
			launcher, e := edge.process.Identify(ctx, os.Getpid())
			must(t, e)
			run, e := edge.store.Run(ctx, prep.RunID)
			must(t, e)
			must(t, edge.store.ReserveRunLaunch(ctx, ports.LaunchIntent{Run: run.Binding, Spec: prep.Frozen.Digest, Token: token, Launcher: launcher}))
		}
		after := tick()
		if stage == "uncertain" {
			after = tick()
			checkMemberPending(t, edge, 1)
			inventory(1)
			if after.Children[0].State != "unknown" {
				t.Fatalf("missing launch evidence: %s", after.Document)
			}
			return
		}
		if after.Children[0].RunID == nil || *after.Children[0].RunID != prep.RunID {
			t.Fatalf("lost run: %s", after.Document)
		}
	default:
		after := tick()
		_, run, e := edge.store.WatchdogTarget(ctx, member.Task.ID)
		must(t, e)
		if run == nil || run.State != ports.RunSettled || run.Launch != nil || run.Executor != nil || after.Children[0].State == "unknown" ||
			after.Children[0].RunID == nil || *after.Children[0].RunID != run.Binding.RunID || len(launches) != 0 {
			t.Fatalf("interrupted preparation %+v, %s", run, after.Document)
		}
		inventory(0)
	}
	checkMemberPending(t, edge, 0)
	entry, err := edge.node.Journal.ReadCommand(ctx, attempt.Fence, attempt.Command)
	must(t, err)
	if entry == nil || entry.State != ports.EffectApplied {
		t.Fatalf("missing settlement for %s", attempt.Command.ID)
	}
	receipt := decode[struct {
		Run       ports.RunID `json:"run_id"`
		NotIssued bool        `json:"dispatch_not_issued"`
	}](t, entry.Receipt)
	if stage == "running" || stage == "settled" {
		if receipt.NotIssued || receipt.Run != launches[0].RunID {
			t.Fatalf("lost launch evidence %+v", receipt)
		}
	} else if !receipt.NotIssued || receipt.Run != "" {
		t.Fatalf("lost negative launch evidence %+v", receipt)
	}
}

type lostControlRPC struct {
	cluster.RPCClient
	dropBefore bool
}

func (r lostControlRPC) AnswerChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, id ports.CommandID) (ports.ControlReceipt, error) {
	if !r.dropBefore {
		_, e := r.RPCClient.AnswerChild(ctx, b, f, id)
		if e != nil {
			return ports.ControlReceipt{}, e
		}
	}
	return ports.ControlReceipt{}, contract.Error(ports.ErrNodeTimeout, nil)
}
func (r lostControlRPC) RecoverChild(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, id ports.CommandID) (ports.ControlReceipt, error) {
	if !r.dropBefore {
		_, e := r.RPCClient.RecoverChild(ctx, b, f, id)
		if e != nil {
			return ports.ControlReceipt{}, e
		}
	}
	return ports.ControlReceipt{}, contract.Error(ports.ErrNodeTimeout, nil)
}

type interruptedRequest struct {
	ports.RequestJournal
	intent       *ports.RequestIntent
	beforeEffect bool
}

func (j *interruptedRequest) BeginRequest(ctx context.Context, i ports.RequestIntent) (ports.RequestRecord, bool, error) {
	r, fresh, e := j.RequestJournal.BeginRequest(ctx, i)
	if e == nil && fresh {
		j.intent = &i
		if j.beforeEffect {
			return r, fresh, context.Canceled
		}
	}
	return r, fresh, e
}

func (j *interruptedRequest) FinishRequest(context.Context, ports.RequestIntent, ports.JSONDocument) (ports.RequestRecord, error) {
	return ports.RequestRecord{}, context.Canceled
}

type reservedMemberControl struct{ cluster.ParentNodeRuntime }

func (r reservedMemberControl) ApplyMemberControl(context.Context, ports.ChildExecution, ports.ParentCommand) (ports.ControlReceipt, error) {
	return ports.ControlReceipt{}, context.Canceled
}

func checkInterruptedControls(t *testing.T, svc cluster.Service, a dagController, rpc cluster.RPCClient, edge *maintenanceFixture, p ports.ParentSnapshot, reopen func(), caller ports.Caller) {
	ctx := t.Context()
	suite := t
	store := a.(*sqlite.Controller)
	ch := p.Children[0]
	if ch.RunID == nil {
		t.Fatal("no member run")
	}
	id, run := ch.Task.ID, *ch.RunID
	binding := edge.claim(t, id, run)
	row, err := edge.store.Task(ctx, id)
	must(t, err)
	_, err = edge.store.SettleRun(ctx, ports.RunOutcome{Run: binding, ExpectedRevision: row.Revision, State: "blocked"})
	must(t, err)
	next := func(client ports.NodeRPC) {
		t.Helper()
		s := cluster.NewParentScheduler(a, a, client, "control-restart", time.Minute, 5*time.Second)
		worked, e := s.Tick(ctx)
		must(t, e)
		if !worked {
			t.Fatal("no command scheduled")
		}
	}
	next(rpc)
	for _, kind := range []ports.CommandKind{ports.CommandRecover, ports.CommandAnswer} {
		var q ports.Question
		var token ports.SHA256
		if kind == ports.CommandAnswer {
			q, err = edge.store.OpenQuestion(ctx, ports.Question{TaskID: id, RunID: &run, Kind: "question", Text: "Which fixture?"}, nil)
			must(t, err)
		} else {
			fixtureSQL(t, edge.localFixture, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'worker_dispatch_open','{"attempt":1}',1)`, id, run)
			doc, e := edge.store.RecoveryEvidence(ctx, id, run)
			must(t, e)
			token = decode[struct {
				Token ports.SHA256 `json:"recovery_token"`
			}](t, doc).Token
		}
		for _, point := range []string{"offline", "executing", "reserved", "intent", "committed", "reply"} {
			t.Run(string(kind)+"-"+point, func(t *testing.T) {
				key := ports.RequestKey("fixture-" + string(kind) + "-" + point)
				m := ports.Mutation{Target: ports.TaskTarget{TaskID: id}, Key: &key}
				var result ports.ControlReceipt
				var e error
				if kind == ports.CommandAnswer {
					result, e = svc.Answer(ctx, caller, ports.AnswerRequest{Mutation: m, QuestionID: q.ID, Answer: "fixture"})
				} else {
					result, e = svc.Recover(ctx, caller, ports.RecoverRequest{Mutation: m, RunID: run, RecoveryToken: token, EvidenceSHA256: contract.SHA256([]byte("fixture evidence"))})
				}
				must(t, e)
				if result.Command == nil {
					t.Fatal("missing control id")
				}
				cmdID := *result.Command
				read := func() ports.ParentCommand {
					cmd, e := store.ParentCommand(ctx, p.Task.ID, cmdID)
					must(t, e)
					return cmd
				}
				before := read()
				if before.State != ports.CommandPending || before.Target.RunID == nil || *before.Target.RunID != run {
					t.Fatalf("incorrect target %+v", before)
				}
				original := edge.node.Parent.Runtime
				requests := &interruptedRequest{RequestJournal: edge.app.Journal}
				switch point {
				case "executing":
					lease, e := a.ClaimParent(ctx, "departed", nil, time.Minute)
					must(t, e)
					if lease == nil {
						t.Fatal("no lease")
					}
					cmd, e := a.BeginParentCommand(ctx, ports.ParentFence{ParentID: p.Task.ID, Owner: lease.Owner, Fence: lease.Epoch, ControlEpoch: p.Epoch})
					must(t, e)
					if cmd == nil || cmd.ID != cmdID || read().State != ports.CommandExecuting {
						t.Fatal("not executing")
					}
					must(t, a.ReleaseParent(ctx, *lease))
				default:
					if point == "reserved" {
						edge.node.Parent.Runtime = reservedMemberControl{original}
					}
					if point == "intent" || point == "committed" {
						requests.beforeEffect = point == "intent"
						edge.app.Journal = requests
					}
					next(lostControlRPC{rpc, point == "offline"})
					edge.node.Parent.Runtime = original
					edge.app.Journal = requests.RequestJournal
					if read().State != ports.ParentCommandUnknown {
						t.Fatalf("lost RPC settled: %+v", read())
					}
					if point == "reserved" || point == "intent" {
						checkMemberPending(t, edge, 1)
					}
					if point == "intent" && requests.intent == nil {
						t.Fatal("failed before intent")
					}
				}
				reopen()
				reopenMemberJournal(suite, edge)
				if point == "offline" {
					next(unboundControlRPC{rpc})
					if read().State != ports.ParentCommandUnknown {
						t.Fatal("unbound reply became definitive")
					}
					checkMemberPending(t, edge, 0)
				}
				if point == "reply" && kind == ports.CommandAnswer {
					must(t, a.RequestParentStop(ctx, p.Task.ID, p.Epoch))
				}
				next(rpc)
				after := read()
				want := ports.CommandFailed
				applied := point == "reply" || point == "committed"
				if applied {
					want = ports.CommandAcknowledged
				}
				if after.State != want || after.ID != before.ID || !record.Equal(after.Target.RunID, before.Target.RunID) {
					t.Fatalf("settlement %+v want %s", after, want)
				}
				checkMemberPending(t, edge, 0)
				if requests.intent != nil {
					saved, e := edge.journal.FindRequest(ctx, *requests.intent)
					must(t, e)
					if saved == nil || saved.State != ports.EffectApplied || bytes.Contains(saved.Result, []byte(ports.EffectNotIssued)) == applied {
						t.Fatalf("unsettled intent %+v", saved)
					}
				}
				lease, e := store.ClaimGraphRepair(ctx, p.Task.ID, "audit-reader", time.Minute)
				must(t, e)
				defer func() { must(t, a.ReleaseParent(ctx, lease)) }()
				version := int64(after.Target.ControlEpoch) + 1
				cr := ports.CommandRecord{ID: cmdID, TaskID: id, Kind: kind, Version: version, Payload: after.Arguments}
				cr.Digest, e = contract.ClusterCommandDigest(id, string(kind), version, cr.Payload)
				must(t, e)
				current, e := a.Parent(ctx, p.Task.ID)
				must(t, e)
				if current.Epoch != after.Target.ControlEpoch {
					cr.State = ports.CommandUnknown
				}
				entry, e := edge.node.Journal.ReadCommand(ctx, ports.NodeFence{Binding: edge.node.Binding, TaskID: id, Epoch: lease.Epoch, Version: int64(current.Epoch) + 1}, cr)
				must(t, e)
				if entry == nil || entry.State != ports.EffectApplied {
					t.Fatalf("unrecorded %+v", entry)
				}
				receipt := decode[ports.ControlReceipt](t, entry.Receipt)
				state := ports.EffectNotIssued
				if applied {
					state = ports.EffectApplied
				}
				if receipt.State != state || receipt.Task.ID != id || receipt.RunID == nil || *receipt.RunID != run {
					t.Fatalf("journal receipt %+v", receipt)
				}
				if point == "reply" && kind == ports.CommandAnswer {
					view, e := a.Parent(ctx, p.Task.ID)
					must(t, e)
					if !view.Stop || view.Epoch <= p.Epoch {
						t.Fatal("late response cleared STOP")
					}
				}
				if kind == ports.CommandAnswer {
					saved, e := edge.store.Question(ctx, q.ID)
					must(t, e)
					if (saved.Answer != nil) != applied {
						t.Fatalf("answer %+v", saved)
					}
				} else {
					saved, e := edge.store.RecoveryEvidence(ctx, id, run)
					must(t, e)
					if (len(saved) == 0) != applied {
						t.Fatalf("unexpected recovery evidence %s", saved)
					}
				}
			})
		}
	}
}

func checkRetryStop(t *testing.T, svc cluster.Service, a dagController, f *maintenanceFixture, p ports.ParentSnapshot, ch ports.ChildSnapshot, caller ports.Caller, tick func() ports.ParentSnapshot, inventory func(int), dispatches func() []ports.RunPreparation) {
	ctx := t.Context()
	base := len(dispatches())
	retry := &interruptedMember{Node: f.node.Journal.(*sqlite.Node), stage: "stop-reserved"}
	f.node.Journal = retry
	key := ports.RequestKey("retry")
	var err error
	if ch.Task.Kind == ports.FinalTask {
		_, err = svc.Recheck(ctx, caller, ports.RecheckRequest{TaskID: p.Task.ID, Key: &key})
	} else {
		_, err = svc.Resume(ctx, caller, ports.ResumeRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: ch.Task.ID}, Key: &key}})
	}
	must(t, err)
	s := cluster.NewParentScheduler(a, a, svc.NodesRPC, "retry-controller", time.Minute, 5*time.Second)
	drain := func(mode ports.DrainMode) {
		req := ports.RequestIntent{Caller: caller, Operation: ports.OpRuntimeDrain, Key: ports.RequestKey("retry-" + mode), Digest: contract.SHA256([]byte(mode))}
		_, e := a.CommitClusterDrain(ctx, req, mode)
		must(t, e)
	}
	drain(ports.Drain)
	for range 4 {
		tick()
		inventory(0)
		if retry.hit.Load() || len(dispatches()) != base {
			t.Fatal("retry reached a drained worker")
		}
	}
	drain(ports.Open)
	_, _ = s.Tick(ctx)
	f.node.Journal = retry.Node
	if !retry.hit.Load() || len(dispatches()) != base {
		current, _ := a.Parent(ctx, p.Task.ID)
		t.Fatalf("no reservation: %s", current.Document)
	}
	checkMemberPending(t, f, 1)
	inventory(1)
	must(t, a.RequestParentStop(ctx, p.Task.ID, p.Epoch))
	after := tick()
	retained := after.Children[0]
	if ch.Task.Kind == ports.FinalTask {
		retained = after.Final
	}
	if after.Status != "stopped" || !record.Equal(retained.RunID, ch.RunID) || len(dispatches()) != base {
		t.Fatalf("lost predecessor: %s", after.Document)
	}
	checkMemberPending(t, f, 0)
	inventory(0)
	key = "after-stop"
	_, err = svc.Resume(ctx, caller, ports.ResumeRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: p.Task.ID}, Key: &key}})
	must(t, err)
	view := tick()
	if len(dispatches()) != base+1 {
		t.Fatalf("retry blocked: %s", view.Document)
	}
	last := dispatches()[base]
	if last.Task.ID != ch.Task.ID || record.Equal(&last.RunID, ch.RunID) {
		t.Fatal("retry did not bind a fresh run to the member")
	}
	checkMemberPending(t, f, 0)
}

type unboundControlRPC struct{ cluster.RPCClient }

func (r unboundControlRPC) ReconcileMemberControl(context.Context, ports.NodeBinding, ports.ParentFence, ports.CommandID, ports.CommandKind) (ports.ControlReceipt, error) {
	return ports.ControlReceipt{}, contract.Error(ports.ErrNodeIdentityMismatch, nil)
}
