package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5/pgconn"
)

var _ cluster.NodeAuthority = (*Store)(nil)

func TestHostCheckDispatchUsesSecondTasksSubmit(t *testing.T) {
	s, ctx := testAuthorityWithCapacity(t, 2)
	first := fixtureAdmission("first", "task-00000000000000000000000000000001")
	second := fixtureAdmission("second", "task-00000000000000000000000000000002")
	second.Frozen.Placement.LocalTaskID = second.Task.ID
	second.Request.Caller.Principal = "second-owner"
	if _, err := s.AdmitCommand(ctx, first); err != nil {
		t.Fatal(err)
	}
	receipt, err := s.AdmitCommand(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Command.Sequence <= 1 {
		t.Fatalf("second submit sequence = %d, want > 1", receipt.Command.Sequence)
	}

	node := second.Frozen.Placement.Node
	var dispatched ports.TaskBinding
	err = s.WithHostCheckDispatch(ctx, &ports.TaskLease{TaskID: second.Task.ID}, nil, node, node,
		func(_ context.Context, task ports.ClusterTask, _ ports.ParentSnapshot, _ ports.Revision, _ func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)) error {
			dispatched = task.Task
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if dispatched.ID != second.Task.ID || dispatched.Owner != second.Request.Caller.Principal {
		t.Fatalf("dispatched task %q with owner %q, want %q with owner %q", dispatched.ID, dispatched.Owner, second.Task.ID, second.Request.Caller.Principal)
	}
}

func fixtureInputFence(t *testing.T) (*Store, context.Context, ports.ClusterAdmission, ports.LeaseCommand) {
	t.Helper()
	s, ctx := testAuthority(t)
	a := fixtureAdmission("first", "task-00000000000000000000000000000001")
	r, err := s.AdmitCommand(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.ClaimTask(ctx, "fixture-owner", time.Minute)
	if err != nil || lease == nil {
		t.Fatalf("claim %v, %v", lease, err)
	}
	return s, ctx, a, ports.LeaseCommand{Lease: *lease, Node: a.Frozen.Placement.Node, Command: r.Command.ID, Version: r.Command.Version}
}

func appendFixtureInput(ctx context.Context, s *Store, b ports.TaskBinding, key ports.RequestKey) (ports.InputRecord, error) {
	return s.AppendClusterInput(ctx, b, ports.RequestIntent{Operation: ports.OpInputAdd, Caller: ports.Caller{Principal: "fixture", Origin: ports.OriginCLI},
		Key: key, Digest: ports.SHA256(key)}, ports.InputAddRequest{Mutation: ports.Mutation{Key: &key}, Text: string(key)})
}

func stopFixtureInputTask(ctx context.Context, s *Store, b ports.TaskBinding) error {
	_, err := s.AdmitCommand(ctx, ports.ClusterAdmission{Task: b, Kind: ports.CommandStop,
		Request: ports.RequestIntent{Operation: ports.OpStop, Caller: ports.Caller{Principal: "fixture"}, Key: "stop", Digest: "stop-digest"}})
	return err
}

func TestClusterRepairInputBindsCurrentProduct(t *testing.T) {
	s, ctx, a, _ := fixtureInputFence(t)
	expected := ports.AcceptanceBinding{
		ProductID: ports.ProductID("product-" + strings.Repeat("a", 64)),
		RunID:     ports.RunID("run-" + strings.Repeat("1", 32)),
	}
	snapshot, err := record.JSON(map[string]any{
		"product":   map[string]any{"product_id": expected.ProductID, "run_id": expected.RunID},
		"execution": map[string]any{"run_id": expected.RunID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pool.Exec(ctx, "UPDATE ato_cluster.tasks SET status='blocked',snapshot=$2::jsonb WHERE task_id=$1", a.Task.ID, snapshot); err != nil {
		t.Fatal(err)
	}
	appendRepair := func(key ports.RequestKey, binding ports.AcceptanceBinding) (ports.InputRecord, error) {
		caller := ports.Caller{Principal: a.Request.Caller.Principal, Origin: ports.OriginCLI}
		return s.AppendClusterInput(ctx, a.Task, ports.RequestIntent{Operation: ports.OpInputAdd, Caller: caller,
			Key: key, Digest: record.Digest([]byte(key))}, ports.InputAddRequest{
			Mutation: ports.Mutation{Key: &key}, Text: "Synthetic repair input", ExpectedProduct: &binding})
	}
	invalid := expected
	invalid.InputSHA256 = ports.SHA256(strings.Repeat("b", 64))
	if _, err := appendRepair("malformed", invalid); !record.Is(err, ports.ErrUsage) {
		t.Fatalf("malformed repair returned %v", err)
	}
	stale := expected
	stale.RunID = ports.RunID("run-" + strings.Repeat("2", 32))
	if _, err := appendRepair("stale", stale); !record.Is(err, ports.ErrProductChanged) {
		t.Fatalf("stale repair returned %v", err)
	}
	first, err := appendRepair("current", expected)
	if err != nil || first.Revision != 1 {
		t.Fatalf("current repair returned %+v, %v", first, err)
	}
	if err := stopFixtureInputTask(ctx, s, a.Task); err != nil {
		t.Fatal(err)
	}
	if _, err := appendRepair("stopped", expected); !record.Is(err, ports.ErrStopped) {
		t.Fatalf("stopped repair returned %v", err)
	}
	replay, err := appendRepair("current", expected)
	if err != nil || replay.ID != first.ID {
		t.Fatalf("retained input changed: %+v, %v", replay, err)
	}
}

func TestTaskCommandInputsSerializesAppendAndStop(t *testing.T) {
	s, ctx, a, f := fixtureInputFence(t)
	first, err := appendFixtureInput(ctx, s, a.Task, "input-one")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan []ports.InputRecord, 1)
	release := make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unlock)
	launch := make(chan error, 1)
	go func() {
		launch <- s.WithTaskCommandInputs(ctx, f, func(_ context.Context, _ ports.ClusterTask, _ ports.CommandRecord, inputs []ports.InputRecord) error {
			started <- inputs
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case inputs := <-started:
		if len(inputs) != 1 || inputs[0].Revision != 1 || inputs[0].Digest != first.Digest {
			t.Fatalf("launch prefix %v", inputs)
		}
	case err := <-launch:
		t.Fatalf("launch did not enter callback: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var id ports.TaskID
	err = s.Pool.QueryRow(ctx, "SELECT task_id FROM ato_cluster.tasks WHERE task_id=$1 FOR UPDATE NOWAIT", a.Task.ID).Scan(&id)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("append/STOP task row was not locked: %v", err)
	}
	appendDone, stopDone := make(chan error, 1), make(chan error, 1)
	go func() { _, err := appendFixtureInput(ctx, s, a.Task, "input-two"); appendDone <- err }()
	go func() { stopDone <- stopFixtureInputTask(ctx, s, a.Task) }()
	unlock()
	for _, done := range []<-chan error{launch, appendDone, stopDone} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if err := s.WithStandaloneInputs(ctx, f.Lease, f.Node, func(_ context.Context, task ports.ClusterTask, inputs []ports.InputRecord) error {
		if task.Desired != "stop" || task.Version != f.Version+1 || len(inputs) != 2 || inputs[1].Text != "input-two" {
			t.Fatalf("reconciliation saw task %+v, prefix %v", task, inputs)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.WithTaskCommandInputs(ctx, f, func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error {
		t.Fatal("superseded launch ran after STOP")
		return nil
	}); !record.Is(err, ports.ErrStopped) {
		t.Fatalf("STOP before launch returned %v", err)
	}
}

func TestInputFenceRejectsStaleOwnerInstanceAndPrefix(t *testing.T) {
	s, ctx, a, f := fixtureInputFence(t)
	check := func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error {
		t.Fatal("invalid launch authorized")
		return nil
	}
	stale := f
	stale.Lease.Epoch++
	if err := s.WithTaskCommandInputs(ctx, stale, check); !record.Is(err, ports.ErrLeaseLost) {
		t.Fatalf("wrong epoch returned %v", err)
	}
	stale = f
	stale.Version++
	if err := s.WithTaskCommandInputs(ctx, stale, check); !record.Is(err, ports.ErrLeaseLost) {
		t.Fatalf("wrong command version returned %v", err)
	}
	stale = f
	stale.Node.Instance = "retired-instance"
	if err := s.WithTaskCommandInputs(ctx, stale, check); !record.Is(err, ports.ErrNodeIdentityMismatch) {
		t.Fatalf("wrong incarnation returned %v", err)
	}
	if _, err := appendFixtureInput(ctx, s, a.Task, "input-one"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pool.Exec(ctx, `UPDATE ato_cluster.task_inputs SET revision=2 WHERE task_id=$1`, a.Task.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.WithTaskCommandInputs(ctx, f, check); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("revision gap returned %v", err)
	}
	if _, err := s.Pool.Exec(ctx, `UPDATE ato_cluster.task_inputs SET revision=1,record=jsonb_set(record,'{text}','"tampered"') WHERE task_id=$1`, a.Task.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.WithTaskCommandInputs(ctx, f, check); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("tampered prefix returned %v", err)
	}
}

func TestInputFenceCallbackErrorKeepsUnknownCapacity(t *testing.T) {
	s, ctx, a, f := fixtureInputFence(t)
	cmd, err := s.PendingCommand(ctx, a.Task.ID)
	if err != nil || cmd == nil {
		t.Fatalf("pending command %v, %v", cmd, err)
	}
	cmd.State = ports.CommandUnknown
	if err := s.SettleCommand(ctx, ports.ClusterSettlement{Lease: f.Lease, Command: cmd}); err != nil {
		t.Fatal(err)
	}
	called := false
	if err := s.WithTaskCommandInputs(ctx, f, func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error {
		called = true
		return record.Error(ports.ErrExecutionUnknown)
	}); !called || !record.Is(err, ports.ErrExecutionUnknown) {
		t.Fatalf("callback error returned %v, called=%v", err, called)
	}
	if got, err := s.PendingCommand(ctx, a.Task.ID); err != nil || got == nil || got.ID != f.Command || got.State != ports.CommandUnknown {
		t.Fatalf("original command was lost: %v, %v", got, err)
	}
	second := fixtureAdmission("second", "task-00000000000000000000000000000002")
	if _, err := s.AdmitCommand(ctx, second); !record.Is(err, ports.ErrNodeCapacity) {
		t.Fatalf("unknown effect released capacity: %v", err)
	}
}

func TestClusterInputAmendmentFencesLeasedTask(t *testing.T) {
	s, ctx := testAuthority(t)
	admission := fixtureAdmission("input-amendment", "task-00000000000000000000000000000001")
	if _, err := s.AdmitCommand(ctx, admission); err != nil {
		t.Fatal(err)
	}
	b := admission.Task
	input, err := appendFixtureInput(ctx, s, b, "first-input")
	if err != nil {
		t.Fatal(err)
	}
	amend := func(key ports.RequestKey, request ports.InputAddRequest) (ports.InputRecord, error) {
		request.Key = &key
		return s.AppendClusterInput(ctx, b, ports.RequestIntent{Operation: ports.OpInputAdd,
			Caller: ports.Caller{Principal: "fixture", Origin: ports.OriginCLI}, Key: key, Digest: record.Digest([]byte(key))}, request)
	}
	withdraw := ports.InputAddRequest{Withdraws: input.ID}
	stored, err := amend("withdraw-input", withdraw)
	if err != nil || stored.Withdraws != input.ID || stored.Revision != 2 {
		t.Fatalf("withdraw before dispatch = %+v, %v", stored, err)
	}
	late, err := appendFixtureInput(ctx, s, b, "second-input")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.ClaimTask(ctx, "fixture-owner", time.Minute)
	if err != nil || lease == nil {
		t.Fatalf("claim = %+v, %v", lease, err)
	}
	if _, err = amend("withdraw-after-claim", ports.InputAddRequest{Withdraws: late.ID}); !record.Is(err, ports.ErrInputRebuildRequired) {
		t.Fatalf("withdrawal crossed the host lease: %v", err)
	}
	if replay, err := amend("withdraw-input", withdraw); err != nil || replay.ID != stored.ID {
		t.Fatalf("idempotent withdrawal = %+v, %v", replay, err)
	}
	replacement, err := amend("replace-input", ports.InputAddRequest{Text: "revised fixture", Supersedes: late.ID})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.ClusterInputs(ctx, b.ID)
	active := ports.ActiveInputs(rows)
	if err != nil || len(rows) != 4 || len(active) != 1 || active[0].ID != replacement.ID {
		t.Fatalf("bad retained input history: %+v, %v", rows, err)
	}
}

func TestLandCommandAdmission(t *testing.T) {
	s, ctx := testAuthority(t)
	a := fixtureAdmission("seed", "task-00000000000000000000000000000001")
	seed, err := s.AdmitCommand(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	b := seed.Task
	intent := ports.RequestIntent{TaskID: &b.ID, Operation: ports.OpLand, Key: "land", Caller: a.Request.Caller, Digest: "land-digest",
		Arguments: []byte(`{"task_id":"task-00000000000000000000000000000001","push":true}`)}
	if _, err := s.AdmitLand(ctx, b, intent); !record.Is(err, ports.ErrChecksRequired) {
		t.Fatalf("unverified task: %v", err)
	}
	if _, err = s.Pool.Exec(ctx, "UPDATE ato_cluster.commands SET state='acknowledged' WHERE command_id=$1", seed.Command.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET status='completed',reserved=false,
		snapshot='{"status":"completed","execution":{"state":"idle","verified":true,"run_id":"run-00000000000000000000000000000001"}}' WHERE task_id=$1`, b.ID); err != nil {
		t.Fatal(err)
	}
	r, err := s.AdmitLand(ctx, b, intent)
	if err != nil {
		t.Fatal(err)
	}
	if r.Command.Kind != ports.CommandLand || r.Command.State != ports.CommandPending || verifyMaintenanceNode(r.Command, *b.Node) != nil {
		t.Fatalf("unbound land command: %+v", r.Command)
	}
	payload, err := record.Decode[record.Object](string(r.Command.Payload))
	if err != nil || !record.Get[bool](payload, "push") || record.Get[string](payload, "_run_id") != "run-00000000000000000000000000000001" {
		t.Fatalf("wrong landing payload: %s", r.Command.Payload)
	}
	replay, err := s.AdmitLand(ctx, b, intent)
	if err != nil || !replay.Replay || replay.Command.ID != r.Command.ID {
		t.Fatalf("replayed land: %+v, %v", replay, err)
	}
	lease, err := s.ClaimTask(ctx, "land-owner", time.Minute)
	if err != nil || lease == nil {
		t.Fatalf("claim landing: %v, %v", lease, err)
	}
	r.Command.State = ports.CommandUnknown
	if err := s.SettleCommand(ctx, ports.ClusterSettlement{Lease: *lease, Command: &r.Command}); err != nil {
		t.Fatal(err)
	}
	if _, err := appendFixtureInput(ctx, s, b, "late-input"); !record.Is(err, ports.ErrBusy) {
		t.Fatalf("input changed during landing: %v", err)
	}
	bound := ports.LeaseCommand{Lease: *lease, Command: r.Command.ID, Version: r.Command.Version, Node: *b.Node}
	executed := false
	execute := func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error {
		executed = true
		return nil
	}
	if err := s.WithTaskCommandInputs(ctx, bound, execute); err != nil || !executed {
		t.Fatalf("verified queued landing could not execute: %v", err)
	}
	if _, err := s.Pool.Exec(ctx, `UPDATE ato_cluster.commands SET payload=jsonb_set(payload,'{_input_sha256}','"wrong"')
		WHERE command_id=$1`, r.Command.ID); err != nil {
		t.Fatal(err)
	}
	executed = false
	if err := s.WithTaskCommandInputs(ctx, bound, execute); !record.Is(err, ports.ErrInputPending) || executed {
		t.Fatalf("landing execution accepted a mismatched input binding: %v", err)
	}
	intent.Digest = "different"
	if _, err := s.AdmitLand(ctx, b, intent); !record.Is(err, ports.ErrRequestConflict) {
		t.Fatalf("changed request: %v", err)
	}
}

func TestLandForceReviewAdmission(t *testing.T) {
	s, ctx := testAuthority(t)
	a := fixtureAdmission("seed", "task-00000000000000000000000000000001")
	seed, err := s.AdmitCommand(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	b := seed.Task
	if _, err = s.Pool.Exec(ctx, "UPDATE ato_cluster.commands SET state='acknowledged' WHERE command_id=$1", seed.Command.ID); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"blocked", "stopped"} {
		t.Run(state, func(t *testing.T) {
			product := "product-" + strings.Repeat("a", 64)
			snapshot := `{"status":"` + state + `","execution":{"state":"idle","verified":true,"stop_requested":true,"run_id":"run-00000000000000000000000000000001"},"product":{"product_id":"` + product + `"}}`
			if _, err := s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET status=$2,desired='stop',reserved=false,snapshot=$3::jsonb WHERE task_id=$1`, b.ID, state, snapshot); err != nil {
				t.Fatal(err)
			}
			intent := ports.RequestIntent{TaskID: &b.ID, Operation: ports.OpLand, Key: ports.RequestKey("land-" + state), Caller: a.Request.Caller, Digest: ports.SHA256("land-" + state), Arguments: []byte(`{"task_id":"` + string(b.ID) + `","push":true}`)}
			if _, err := s.AdmitLand(ctx, b, intent); !record.Is(err, ports.ErrChecksRequired) {
				t.Fatalf("ordinary land: %v", err)
			}
			intent.Arguments = []byte(`{"task_id":"` + string(b.ID) + `","push":true,"force_review":true}`)
			if _, err := s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET reserved=true WHERE task_id=$1`, b.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AdmitLand(ctx, b, intent); !record.Is(err, ports.ErrChecksRequired) {
				t.Fatalf("reserved land: %v", err)
			}
			if _, err := s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET reserved=false WHERE task_id=$1`, b.ID); err != nil {
				t.Fatal(err)
			}
			earlier := ports.RequestKey("early-input-" + state)
			current, err := appendFixtureInput(ctx, s, b, earlier)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.AdmitLand(ctx, b, intent); !record.Is(err, ports.ErrInputPending) {
				t.Fatalf("force review accepted uncovered input: %v", err)
			}
			var stored json.RawMessage
			if err = s.Pool.QueryRow(ctx, `SELECT jsonb_agg(record ORDER BY revision) FROM ato_cluster.task_inputs WHERE task_id=$1`, b.ID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			canonical, err := s.Codec.CanonicalJSON(stored)
			if err != nil {
				t.Fatal(err)
			}
			bindProduct := func(digest ports.SHA256) {
				t.Helper()
				if _, err := s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET snapshot=jsonb_set(snapshot,'{product,task_input}',
					jsonb_build_object('revision',$2::bigint,'sha256',$3::text)) WHERE task_id=$1`,
					b.ID, current.Revision, digest); err != nil {
					t.Fatal(err)
				}
			}
			bindProduct(record.Digest([]byte("wrong input prefix")))
			if _, err = s.AdmitLand(ctx, b, intent); !record.Is(err, ports.ErrBindingChanged) {
				t.Fatalf("force review accepted a wrong input digest: %v", err)
			}
			digest := record.Digest(canonical)
			bindProduct(digest)
			receipt, err := s.AdmitLand(ctx, b, intent)
			if err != nil {
				t.Fatal(err)
			}
			var payload map[string]any
			if err := json.Unmarshal(receipt.Command.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if payload["force_review"] != true || payload["push"] != true || payload["_run_id"] != "run-00000000000000000000000000000001" {
				t.Fatalf("lost force review binding: %s", receipt.Command.Payload)
			}
			if payload["_input_revision"] != float64(current.Revision) || payload["_input_sha256"] != string(digest) || payload["_product_id"] != product {
				t.Fatalf("queued land did not preserve product and input identity: %s", receipt.Command.Payload)
			}
			input, err := appendFixtureInput(ctx, s, b, ports.RequestKey("late-input-"+state))
			if !record.Is(err, ports.ErrBusy) {
				t.Errorf("input changed while force-reviewed landing was pending: revision=%d error=%v", input.Revision, err)
			}
			if input, err := appendFixtureInput(ctx, s, b, earlier); err != nil || input.ID != current.ID {
				t.Fatalf("an accepted input could not be replayed while landing was pending: %+v, %v", input, err)
			}
			if replay, err := s.AdmitLand(ctx, b, intent); err != nil || !replay.Replay || replay.Command.ID != receipt.Command.ID {
				t.Fatalf("landing replay changed during admission: %+v, %v", replay, err)
			}
			if _, err := s.Pool.Exec(ctx, "UPDATE ato_cluster.commands SET state='acknowledged' WHERE command_id=$1", receipt.Command.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}
