package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type fixtureCodec struct{ ports.ContractCodec }

func (fixtureCodec) CanonicalJSON(doc ports.JSONDocument) ([]byte, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(doc))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	b, err := record.JSON(value)
	return []byte(b), err
}

const fixtureTask = ports.TaskID("task-00000000000000000000000000000001")
const fixtureSession = "12345678-1234-4234-9234-123456789abc"

func fixtureLocal(t *testing.T) (*Local, context.Context, ports.TaskRecord) {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("ATO_HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	path := filepath.Join(home, "ato.db")
	if err := InitializeLocal(ctx, path); err != nil {
		t.Fatal(err)
	}
	s, err := OpenLocal(ctx, path, fixtureCodec{}, "fixture", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	session := fixtureSession
	b := ports.TaskBinding{ID: fixtureTask, Kind: ports.StandaloneTask, Repository: ports.Repository{Root: "/fixture/repo", Key: "/fixture/repo/.git"}}
	task, err := s.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: b},
		Spec:   ports.FrozenSpec{Document: json.RawMessage(`{"worker_contract":{"acceptance":[]}}`), Base: "fixture-base", Digest: "fixture-spec"},
		Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: &session}}})
	if err != nil {
		t.Fatal(err)
	}
	return s, ctx, task
}

func TestQuestionAndOutboxRollbackOnInsertFault(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TRIGGER fail_fixture_notice BEFORE INSERT ON notifications BEGIN SELECT RAISE(ABORT, 'fixture fault'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	id := ports.RequestID("request-00000000000000000000000000000001")
	if _, err := s.OpenQuestion(ctx, ports.Question{ID: id, TaskID: fixtureTask, Kind: "question", Text: "Approve synthetic input?", Reason: "fixture"}, nil); err == nil {
		t.Fatal("injected outbox failure committed")
	}
	if _, err := s.Question(ctx, id); !record.Is(err, ports.ErrNotFound) {
		t.Fatalf("question leaked: %v", err)
	}
	if rows, err := s.Events(ctx, fixtureTask, nil, 20); err != nil || len(rows) != 0 {
		t.Fatalf("events leaked: %v %v", rows, err)
	}
	if current, err := s.Task(ctx, fixtureTask); err != nil || current.Revision != task.Revision {
		t.Fatalf("task update leaked: %v %v", current.Revision, err)
	}
}

func TestDeliveryAfterBeginLossAndReceiptCAS(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	for _, kind := range []ports.NoticeKind{ports.NoticeCompletion, ports.NoticeFailure, ports.NoticeQuestion, ports.NoticeWatchdog} {
		t.Run(string(kind), func(t *testing.T) {
			session := fixtureSession
			if kind == ports.NoticeQuestion {
				if _, err := s.OpenQuestion(ctx, ports.Question{TaskID: fixtureTask, Kind: "q", Text: "fixture", Reason: "fixture"}, nil); err != nil {
					t.Fatal(err)
				}
			} else {
				key := string(kind)
				if kind == ports.NoticeWatchdog {
					current, err := s.Task(ctx, fixtureTask)
					if err != nil {
						t.Fatal(err)
					}
					now := time.Now()
					alert := ports.WatchdogAlert{ID: "fixture-alert", TaskID: fixtureTask, Kind: "fixture", State: "active", LastSeenAt: now, Detail: json.RawMessage(`{}`)}
					sample := ports.WatchdogSample{Task: current.Summary.Task, Revision: current.Revision, At: now, State: ports.ObservationWitnessed, Detail: json.RawMessage(`{}`)}
					if err := s.SaveWatchdog(ctx, sample, []ports.WatchdogAlert{alert}); err != nil {
						t.Fatal(err)
					}
					key = "watchdog:" + alert.ID
				}
				if err := s.Enqueue(ctx, ports.Notification{DedupeKey: key, TaskID: fixtureTask, Kind: kind, Target: &session, Body: "fixture"}); err != nil {
					t.Fatal(err)
				}
			}
			pending, err := s.Pending(ctx)
			if err != nil || len(pending) != 1 {
				t.Fatalf("pending: %v %v", pending, err)
			}
			claim, err := s.Claim(ctx, pending[0])
			if err != nil || claim == nil {
				t.Fatalf("claim: %v %v", claim, err)
			}
			if dupe, e := s.Claim(ctx, pending[0]); dupe != nil || e != nil {
				t.Fatalf("duplicate claim: %v %v", dupe, e)
			}
			if err = s.write(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, "UPDATE notifications SET updated_at=0 WHERE id=?", pending[0].ID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			newClaim, err := s.Claim(ctx, pending[0])
			if err != nil || newClaim == nil || newClaim.Token == claim.Token {
				t.Fatalf("expired claim did not rotate: %v %v", newClaim, err)
			}
			if stale, e := s.Begin(ctx, *claim, nil); stale != nil || e != nil {
				t.Fatalf("previous claim issued a send: %v %v", stale, e)
			}
			attempt, err := s.Begin(ctx, *newClaim, nil)
			if err != nil || attempt == nil {
				t.Fatalf("begin: %v %v", attempt, err)
			}
			reopened, err := OpenLocal(ctx, s.path, fixtureCodec{}, "fixture", false)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if pending, err = reopened.Pending(ctx); err != nil || len(pending) != 0 {
				t.Fatalf("unknown became pending: %v %v", pending, err)
			}
			if repeated, e := reopened.Claim(ctx, newClaim.Notice); repeated != nil || e != nil {
				t.Fatalf("begun attempt became claimable after reopen: %v %v", repeated, e)
			}
			r := ports.QueueReceipt{AttemptID: "wrong", Binding: attempt.Binding, Target: fixtureSession, MessageID: "12345678-1234-4234-9234-123456789abd"}
			if valid, e := reopened.Finish(ctx, *attempt, r); valid || e != nil {
				t.Fatalf("wrong attempt: %v %v", valid, e)
			}
			r.AttemptID = attempt.AttemptID
			for range 2 {
				if valid, e := reopened.Finish(ctx, *attempt, r); !valid || e != nil {
					t.Fatalf("valid replay: %v %v", valid, e)
				}
			}
			r.MessageID = "12345678-1234-4234-9234-123456789abe"
			if valid, e := reopened.Finish(ctx, *attempt, r); valid || e != nil {
				t.Fatalf("receipt overwritten: %v %v", valid, e)
			}
		})
	}
}

func TestSchemaRollbackFencesOpenWriterAndQuarantines(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	if _, e := s.CommitDrain(ctx, "fixture", ports.Drain); e != nil {
		t.Fatal(e)
	}
	session := fixtureSession
	n := ports.Notification{DedupeKey: "legacy", TaskID: fixtureTask, Kind: ports.NoticeWatchdog, Target: &session, Body: "fixture"}
	if e := s.Enqueue(ctx, n); e != nil {
		t.Fatal(e)
	}
	if _, e := s.NotificationSchema(ctx, ports.NotificationRollback); e != nil {
		t.Fatal(e)
	}
	if e := s.Enqueue(ctx, n); !record.Is(e, ports.ErrLocalSchemaMismatch) {
		t.Fatalf("open writer bypassed rollback: %v", e)
	}
	if _, e := OpenLocal(ctx, s.path, fixtureCodec{}, "fixture", false); !record.Is(e, ports.ErrLocalSchemaMismatch) {
		t.Fatalf("open migrated file: %v", e)
	}
	if _, e := MigrateLocal(ctx, s.path, ports.NotificationUpgrade); e != nil {
		t.Fatal(e)
	}
	if p, e := s.Pending(ctx); e != nil || len(p) != 0 {
		t.Fatalf("quarantined delivery pending: %v %v", p, e)
	}
	var data string
	e := s.read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT delivery_json FROM notifications WHERE dedupe_key='legacy'").Scan(&data)
	})
	if e != nil || !bytes.Contains([]byte(data), []byte(`"previous_state":"pending"`)) {
		t.Fatalf("quarantine evidence lost: %s %v", data, e)
	}
}

func TestRequestJournalLossAndReplay(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "transport-requests.db")
	if e := InitializeRequests(ctx, path); e != nil {
		t.Fatal(e)
	}
	r, e := OpenRequests(ctx, path, fixtureCodec{}, false)
	if e != nil {
		t.Fatal(e)
	}
	i := ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: "submit", Key: "fixture-key", Digest: "frozen-digest"}
	if row, created, e := r.BeginRequest(ctx, i); e != nil || !created || row.State != ports.EffectUnknown {
		t.Fatalf("reserve: %v %v %v", row, created, e)
	}
	if e = r.Close(); e != nil {
		t.Fatal(e)
	}
	r, e = OpenRequests(ctx, path, fixtureCodec{}, false)
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	if row, created, e := r.BeginRequest(ctx, i); e != nil || created || row.State != ports.EffectUnknown {
		t.Fatalf("replay acquired lease: %v %v %v", row, created, e)
	}
	doc := json.RawMessage(`{"ok":true,"integer":12345678901234567890}`)
	if row, e := r.FinishRequest(ctx, i, doc); e != nil || string(row.Result) != `{"integer":12345678901234567890,"ok":true}` {
		t.Fatalf("finish: %v %v", row, e)
	}
	if _, e := r.FinishRequest(ctx, i, json.RawMessage(`{"ok":false}`)); !record.Is(e, ports.ErrRequestConflict) {
		t.Fatalf("overwrite: %v", e)
	}
	i.Digest = "different"
	if _, _, e := r.BeginRequest(ctx, i); !record.Is(e, ports.ErrRequestConflict) {
		t.Fatalf("alien digest: %v", e)
	}
}

func TestNodeJournalReopenRetainsIntentAndNewFenceWins(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	path := filepath.Join(root, "node-journal.db")
	if e := InitializeNode(ctx, path); e != nil {
		t.Fatal(e)
	}
	n, e := OpenNode(ctx, path, fixtureCodec{}, false)
	if e != nil {
		t.Fatal(e)
	}
	b, e := n.BindNode(ctx, "fixture-cluster", "fixture-node")
	if e != nil {
		t.Fatal(e)
	}
	f := ports.NodeFence{Binding: b, TaskID: fixtureTask, Epoch: 4, Version: 1}
	command := ports.CommandRecord{ID: "fixture-command", TaskID: fixtureTask, Version: 1, Digest: "a", Kind: ports.CommandSubmit}
	j := ports.JournalEntry{Command: command, Fence: f, LocalTaskID: fixtureTask}
	if _, e = n.ReserveCommand(ctx, j); e != nil {
		t.Fatal(e)
	}
	run := ports.RunID("run-123456789012345678901234567890ab")
	if e = n.RecordPrepared(ctx, j, run); e != nil {
		t.Fatal(e)
	}
	if e = n.Close(); e != nil {
		t.Fatal(e)
	}
	n, e = OpenNode(ctx, path, fixtureCodec{}, false)
	if e != nil {
		t.Fatal(e)
	}
	defer n.Close()
	prior, e := n.ReadCommand(ctx, f, command)
	if e != nil || prior == nil || prior.State != ports.EffectUnknown || prior.RunID == nil || *prior.RunID != run {
		t.Fatalf("lost run binding: %v %v", prior, e)
	}
	if _, e = n.ReserveCommand(ctx, j); !record.Is(e, ports.ErrRequestUnresolved) {
		t.Fatalf("re-reserve: %v", e)
	}
	observed, e := n.BindNode(ctx, b.Cluster, b.Node)
	if e != nil || observed != b {
		t.Fatalf("reopen changed node binding: %v %v", observed, e)
	}
	conflicting := command
	conflicting.Digest = "b"
	if _, e = n.ReadCommand(ctx, f, conflicting); !record.Is(e, ports.ErrRequestConflict) {
		t.Fatalf("changed digest was accepted: %v", e)
	}
	stale := j
	stale.Fence.Epoch--
	stale.Fence.Version++
	stale.Command.Version = stale.Fence.Version
	stale.Command.ID = "stale-fixture-command"
	if _, e = n.ReserveCommand(ctx, stale); !record.Is(e, ports.ErrLeaseLost) {
		t.Fatalf("stale epoch obtained a new command reservation: %v", e)
	}
	f.Epoch++
	if e = n.RecordFence(ctx, f); e != nil {
		t.Fatal(e)
	}
	if e = n.RecordPrepared(ctx, j, run); !record.Is(e, ports.ErrLeaseLost) {
		t.Fatalf("stale writer: %v", e)
	}
	finished := *prior
	finished.Fence = f
	finished.Receipt = json.RawMessage(`{"data":{"run_id":"` + string(run) + `"},"ok":true}`)
	if e = n.FinishCommand(ctx, finished); e != nil {
		t.Fatal(e)
	}
	readOnly, e := OpenNode(ctx, path, fixtureCodec{}, true)
	if e != nil {
		t.Fatal(e)
	}
	defer readOnly.Close()
	recovered, e := readOnly.ReadCommand(ctx, f, command)
	if e != nil || recovered == nil || recovered.State != ports.EffectApplied || !bytes.Equal(recovered.Receipt, finished.Receipt) {
		t.Fatalf("settled receipt did not survive reopen: %+v %v", recovered, e)
	}
}

func TestNodeAuthorityKeepsIdentityAndRejectsRegressingFences(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	path := filepath.Join(root, "node.db")
	if err := InitializeNode(ctx, path); err != nil {
		t.Fatal(err)
	}
	original, err := OpenNode(ctx, path, fixtureCodec{}, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { original.Close() })
	binding, err := original.BindNode(ctx, "first", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	current := ports.NodeFence{Binding: binding, TaskID: fixtureTask, Epoch: 8, Version: 4}
	if err = original.RecordFence(ctx, current); err != nil {
		t.Fatal(err)
	}
	other, err := OpenNode(ctx, path, fixtureCodec{}, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	for _, implied := range []ports.NodeBinding{{Cluster: "second", Node: "node-a"}, {Cluster: "first", Node: "node-b"}} {
		if _, err := other.BindNode(ctx, implied.Cluster, implied.Node); !record.Is(err, ports.ErrBindingChanged) {
			t.Fatalf("accepted changed node binding: %+v (%v)", implied, err)
		}
	}
	for _, stale := range []ports.NodeFence{
		{Binding: binding, TaskID: fixtureTask, Epoch: 7, Version: 4},
		{Binding: binding, TaskID: fixtureTask, Epoch: 9, Version: 3},
	} {
		if err := other.RecordFence(ctx, stale); !record.Is(err, ports.ErrLeaseLost) {
			t.Fatalf("accepted regressing fence: %+v (%v)", stale, err)
		}
	}
	reopened, err := other.BindNode(ctx, binding.Cluster, binding.Node)
	if err != nil || reopened != binding {
		t.Fatalf("node binding changed: %+v (%v)", reopened, err)
	}
	if err = other.RecordFence(ctx, current); err != nil {
		t.Fatalf("rejected original authority after stale fences: %v", err)
	}
	t.Run("host_task_lock", func(t *testing.T) {
		lease, err := original.LockTask(ctx, fixtureTask)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Release()
		if competing, err := other.LockTask(ctx, fixtureTask); !record.Is(err, ports.ErrBusy) {
			if competing != nil {
				competing.Release()
			}
			t.Fatalf("competing host task crossed active lease: %v", err)
		}
	})
}

func TestParentNoticeRequiresCurrentFinalProductAndEpoch(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	if e := InitializeParents(ctx, s.path); e != nil {
		t.Fatal(e)
	}
	parents, e := OpenParents(ctx, s.path, fixtureCodec{}, false)
	if e != nil {
		t.Fatal(e)
	}
	defer parents.Close()
	session := fixtureSession
	spec := json.RawMessage(`{"base_commit":"fixture-base","max_parallel":1,"order":["child"],"parent":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}},"nodes":[{"id":"child","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}]}`)
	p, e := parents.CreateParent(ctx, ports.ParentAdmission{
		Definition: ports.ParentDefinition{Document: spec},
		Request:    ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: "submit", Key: "parent", Digest: "digest"},
		Origin:     ports.SubmissionOrigin{Kind: "codex", SessionID: &session},
	})
	if e != nil {
		t.Fatal(e)
	}
	stage, e := record.Decode[record.Object](string(p.Document))
	if e != nil {
		t.Fatal(e)
	}
	if e = stage.Set("status", "notifying"); e != nil {
		t.Fatal(e)
	}
	if e = stage.Set("product", map[string]string{"commit": "fixture-commit"}); e != nil {
		t.Fatal(e)
	}
	nodes := record.Get[map[string]record.Object](stage, "nodes")
	finalNode := nodes[record.Final]
	if e = finalNode.Set("state", "passed"); e != nil {
		t.Fatal(e)
	}
	if e = finalNode.Set("artifact", map[string]any{"commit": "fixture-commit", "task_id": p.Final.Task.ID}); e != nil {
		t.Fatal(e)
	}
	if e = stage.Set("nodes", nodes); e != nil {
		t.Fatal(e)
	}
	doc, e := record.JSON(stage)
	if e != nil {
		t.Fatal(e)
	}
	after := p
	after.Document = record.Document(doc)
	if e = parents.SaveTransition(ctx, ports.ParentTransition{Before: p, After: after}); e != nil {
		t.Fatal(e)
	}
	final := p.Final.Task.ID
	binding := ports.TaskBinding{ID: final, Kind: ports.FinalTask, Repository: ports.Repository{Root: "/fixture/repo", Key: "/fixture/repo/.git"}}
	if _, e = s.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding},
		Spec:   ports.FrozenSpec{Document: json.RawMessage(`{"worker_contract":{"acceptance":[]}}`), Base: "fixture-base", Digest: "final-digest"},
		Origin: ports.SubmissionOrigin{Kind: "child_task"}}}); e != nil {
		t.Fatal(e)
	}
	if e = s.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "UPDATE tasks SET status='completed' WHERE id=?", final)
		return e
	}); e != nil {
		t.Fatal(e)
	}
	n := ports.Notification{ID: "fixture-parent-notice", TaskID: final, Kind: ports.NoticeParent, DedupeKey: "task-completed:" + string(p.Task.ID) + ":fixture-commit",
		Target: &session, Body: "fixture final"}
	if e = s.Enqueue(ctx, n); e != nil {
		t.Fatal(e)
	}
	claim, e := s.Claim(ctx, n)
	if e != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, e)
	}
	bad := ports.ParentNoticeWitness{ParentID: p.Task.ID, FinalID: final, Commit: "wrong", Target: session, Epoch: p.Epoch}
	if intent, e := s.Begin(ctx, *claim, &bad); intent != nil || !record.Is(e, ports.ErrBindingChanged) {
		t.Fatalf("wrong product crossed fence: %v %v", intent, e)
	}
	bad.Commit = "fixture-commit"
	if intent, e := s.Begin(ctx, *claim, &bad); intent != nil || e != nil {
		t.Fatalf("notifying parent crossed fence: %v %v", intent, e)
	}
	if pending, e := s.Pending(ctx); len(pending) != 1 || e != nil {
		t.Fatalf("notifying parent lost its notice: %v %v", pending, e)
	}
	before, e := parents.Parent(ctx, p.Task.ID)
	if e != nil {
		t.Fatal(e)
	}
	if e = stage.Set("status", "completed"); e != nil {
		t.Fatal(e)
	}
	doc, e = record.JSON(stage)
	if e != nil {
		t.Fatal(e)
	}
	after = before
	after.Document = record.Document(doc)
	if e = parents.SaveTransition(ctx, ports.ParentTransition{Before: before, After: after}); e != nil {
		t.Fatal(e)
	}
	claim, e = s.Claim(ctx, n)
	if e != nil || claim == nil {
		t.Fatalf("reclaim: %v %v", claim, e)
	}
	if intent, e := s.Begin(ctx, *claim, nil); intent != nil || e != nil {
		t.Fatalf("stale negative observation crossed fence: %v %v", intent, e)
	}
	claim, e = s.Claim(ctx, n)
	if e != nil || claim == nil {
		t.Fatalf("confirmed completion was consumed: %v %v", claim, e)
	}
	if intent, e := s.Begin(ctx, *claim, &bad); intent == nil || e != nil {
		t.Fatalf("current product missed: %v %v", intent, e)
	}
	if pending, e := s.Pending(ctx); len(pending) != 0 || e != nil {
		t.Fatalf("parent begin is not durable: %v %v", pending, e)
	}
}

func TestLegacyDrainPersistsWithoutChangingSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ato.db")
	if err := InitializeLocal(ctx, path); err != nil {
		t.Fatal(err)
	}
	if err := DrainLegacyLocal(ctx, path, "fixture"); !record.Is(err, ports.ErrLocalSchemaMismatch) {
		t.Fatalf("schema 6 unexpectedly accepted by legacy drain: %v", err)
	}
	db, err := connect(path, "rw")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "PRAGMA user_version=5; DELETE FROM runtime_maintenance"); err != nil {
		t.Fatal(err)
	}
	if err := DrainLegacyLocal(ctx, path, "fixture"); err != nil {
		t.Fatal(err)
	}
	if err := DrainLegacyLocal(ctx, path, "retry"); err != nil {
		t.Fatal(err)
	}
	var schema int
	var actor string
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schema); err != nil || schema != 5 {
		t.Fatalf("schema=%d err=%v", schema, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT actor FROM runtime_maintenance WHERE draining=1").Scan(&actor); err != nil || actor != "fixture" {
		t.Fatalf("actor=%q err=%v", actor, err)
	}
	if schema, err := MigrateLocal(ctx, path, ports.NotificationUpgrade); err != nil || schema != ports.LocalSchemaVersion {
		t.Fatalf("schema=%d err=%v", schema, err)
	}
}

func TestGlobalInboxFiltersMirroredParentMembers(t *testing.T) {
	parents, ctx, member, fence := fixtureParentLaunch(t)
	store, err := OpenLocal(ctx, parents.taskDB, fixtureCodec{}, "fixture", false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	member.Repository = ports.Repository{Root: "/fixture/repo", Key: "/fixture/repo/.git"}
	if _, err = store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: member},
		Spec:    ports.FrozenSpec{Document: json.RawMessage(`{"worker_contract":{"acceptance":[]}}`), Base: "fixture-base", Digest: "fixture-child"},
		Origin:  ports.SubmissionOrigin{Kind: "child_task"},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []ports.TaskID{fixtureTask, member.ID} {
		if _, err = store.OpenQuestion(ctx, ports.Question{TaskID: id, Kind: "question", Text: "Fixture question", Reason: "fixture"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := store.GlobalInboxQuestions(ctx, parents)
	if err != nil || len(rows) != 2 {
		t.Fatalf("local members: %v %v", rows, err)
	}
	if err = parents.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workflows SET state_json=json_set(state_json,'$.cluster_mirror',json('true')) WHERE id=?`, fence.ParentID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rows, err = store.GlobalInboxQuestions(ctx, parents)
	if err != nil || len(rows) != 1 || rows[0].TaskID != fixtureTask {
		t.Fatalf("mirrored member remained visible: %v %v", rows, err)
	}
}
