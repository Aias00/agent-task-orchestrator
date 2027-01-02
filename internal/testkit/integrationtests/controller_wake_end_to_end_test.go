package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type controllerFixtureQueue struct {
	*observer.QueueSender
	busy, leased, loseReceipt bool
	messages                  []string
}

type controllerFixtureSlot struct{ q *controllerFixtureQueue }

func (s controllerFixtureSlot) Release() error {
	s.q.leased = false
	return nil
}

func (q *controllerFixtureQueue) AcquireQueueSlot(_ context.Context, target string) (ports.FileLease, error) {
	if target != session || q.leased {
		return nil, contract.Error(ports.ErrBindingChanged, nil)
	}
	if q.busy {
		return nil, nil
	}
	q.leased = true
	return controllerFixtureSlot{q}, nil
}

func controllerQueueFixture(t *testing.T, root string) *controllerFixtureQueue {
	t.Helper()
	q := &controllerFixtureQueue{busy: true}
	var err error
	q.QueueSender, err = observer.NewQueueSender(observer.QueueConfig{
		Binary: root + "/fixture-queue", Directory: root, CodexHome: root,
		VerifySession: func(_ context.Context, home, target string) (bool, error) {
			return home == root && target == session, nil
		},
		Exec: fixtureExec(func(_ context.Context, r ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			if !q.leased || len(r.Argv) != 6 || r.Argv[3] != session {
				return ports.ProcessResult{}, contract.Error(ports.ErrBindingChanged, nil)
			}
			q.messages = append(q.messages, r.Argv[5])
			res := ports.ProcessResult{ExitCode: new(int)}
			if !q.loseReceipt {
				res.Stdout = []byte("Queued message " + observerFixtureReceipt + " for thread " + session)
			}
			return res, nil
		}),
	})
	must(t, err)
	return q
}

// Wait for two Pending calls, so the first dispatch, including its durable
// Finish or unknown result, has completed before stopping the observer.
func wakeObserverPass(t *testing.T, f *localFixture, db *sqlite.Local, parents *sqlite.Parents, q *controllerFixtureQueue) {
	t.Helper()
	polls := make(chan struct{}, 2)
	var reader observer.ParentReader
	var box ports.Outbox = db
	role := observer.NodeAuthority
	if parents != nil {
		reader, role = parents, observer.LocalAuthority
		box = sqlite.LocalOutbox{Local: db, Parents: parents}
	}
	o, err := observer.New(observer.Dependencies{Role: role, Lifetime: f.ctx,
		Locks: platform.Locks{}, LockPath: f.path + ".wake-observer",
		Process: ports.ProcessIdentity{PID: os.Getpid(), Birth: "fixture-observer"}, Rows: noSampling{db}, Parents: reader,
		Outbox: observedPending{box, polls}, History: db, Watchdog: db, Inspect: f.process, Diff: &gitops.Repository{},
		Activity: func(ports.TaskID, ports.RunID) *time.Time { return nil },
		Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true, ControllerWakeup: true, Mode: ports.NotificationNormal}, nil
		}, Sender: q},
		observer.Schedule{Poll: 10 * time.Millisecond, Sample: time.Hour, ReadTimeout: time.Second, SendTimeout: time.Second})
	must(t, err)
	_, err = o.StartObserver(f.ctx)
	must(t, err)
	defer func() {
		_, err := o.StopObserver(f.ctx)
		must(t, err)
	}()
	awaitSignal(t, polls)
	awaitSignal(t, polls)
}

type wakeHint struct {
	Version int    `json:"version"`
	Type    string `json:"type"`
	Payload struct {
		ports.ExecutionBinding
		Parent *ports.TaskID `json:"parent_task_id"`
		Child  *ports.TaskID `json:"child_task_id"`
		Epoch  *ports.Epoch  `json:"control_epoch"`
		ID     string        `json:"occurrence_id"`
		Action string        `json:"action_required"`
	} `json:"payload"`
}

type wakeHandling struct {
	ports.NoticeFollowThrough
	Wake presentation.ControllerWakeView `json:"controller_wake"`
}

func wakeReadCLI(t *testing.T, args ...string) envelope.Result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code, handled := cli.RunReadOnly(t.Context(), cli.Options{Out: &stdout, Err: &stderr}, args)
	if !handled || code != 0 {
		t.Fatalf("read-only startup missed %v: handled=%v code=%d stdout=%s stderr=%s", args, handled, code, stdout.Bytes(), stderr.Bytes())
	}
	reply := decode[envelope.Result](t, stdout.Bytes())
	requireReply(t, reply, "")
	diagnostic := decode[struct {
		Wake ports.ControllerWakeDiagnostic `json:"controller_wake"`
	}](t, reply.Data)
	if reply.IngressID != "" || diagnostic.Wake.ObservedAt.IsZero() || diagnostic.Wake.Source == "" {
		t.Fatalf("invalid preflight result: %s", stdout.Bytes())
	}
	return reply
}

func TestControllerWakeEndToEnd(t *testing.T) {
	t.Run("enrolled_origin", testWakeDesktopOrigin)
	t.Run("legacy_read_only", testWakeLegacyReadOnly)
	t.Run("member_before_dispatch", testWakeMemberCheckpoint)
	t.Run("sqlite_clock_evidence", testWakeStoredClocks)
	t.Run("enrolled_read_only", func(t *testing.T) {
		root, unchanged := embeddedReadFixture(t, true)
		for range 2 {
			wakeReadCLI(t, "status", root, "--controller-wake")
			unchanged(t)
			wakeReadCLI(t, "cluster", "status", "--task-id", root, "--controller-wake")
			unchanged(t)
		}
	})
	t.Run("sqlite_offline_final", testWakeOfflineSQLite)
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("postgres_offline_final", testWakeOfflineFinal)
	}
	t.Run("handling_cannot_approve", func(t *testing.T) {
		r := newReviewRegression(t, nil, nil, manualNoticeContract)
		r.run(t, "completed", "")
		status := func() ports.NoticeFollowThrough {
			return wakeStatus(t, actionItemsCLI(t, r.ctx, r.gw, "status", string(taskOne)))
		}
		before := status()
		if before.State != ports.FollowWaiting || before.Responsible != ports.ResponsibleHuman {
			t.Fatalf("manual decision missing: %+v", before)
		}
		for _, action := range []string{"read", "claim", "diagnose"} {
			requireReply(t, actionItemsCLI(t, r.ctx, r.gw, "receipt-ack", string(taskOne),
				"--follow-through", action, "--occurrence-id", before.ID, "--request-id", "manual-"+action), ports.ErrStaleRequest)
		}
		after := status()
		if after.ID != before.ID || after.ReadAt != nil || after.ClaimedAt != nil || after.ProgressAt != nil ||
			after.State != ports.FollowWaiting || after.Responsible != ports.ResponsibleHuman || after.Resolution != nil {
			t.Fatalf("manual decision advanced via handling receipt: %+v", after)
		}
	})
	t.Run("standalone", func(t *testing.T) {
		r := newReviewRegression(t, nil, nil)
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
		complete := r.onWorker
		r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
			return actionableWorker("missing_evidence", "fixture-private")
		}
		blocked := r.run(t, "blocked", "WORKER_BLOCKED")
		exerciseWakeOccurrence(t, r.localFixture, nil, taskOne, taskOne, func() {
			r.onWorker = complete
			r.prep.Kind, r.prep.RunID, r.prep.ExpectedRowRevision = ports.RunResume, runTwo, blocked.Revision
			_, err := r.store.PrepareRun(r.ctx, r.prep)
			must(t, err)
			r.run(t, "completed", "")
		})
	})
	t.Run("parent_final", func(t *testing.T) {
		proof := filepath.Join(t.TempDir(), "final-proof")
		g := newGitWorkflowFixtureWithChecks(t, []workflowNode{{name: "verify"}}, false, func(name string) []string {
			if name == "integrate" {
				return []string{"/bin/test", "-f", proof}
			}
			return []string{"/usr/bin/true"}
		})
		configureUnifiedLocalParent(g)
		g.admission.Request.Caller, g.admission.Request.Key = auth.LocalCaller(), "wake-final"
		initial, err := g.authority.CreateParent(g.ctx, g.admission)
		must(t, err)
		g.parentID = initial.Task.ID
		g.tick(t)
		g.finish(t, "verify")
		g.tick(t)
		g.finish(t, parent.Final)
		blocked := g.tick(t)
		if blocked.Final.State != "blocked" {
			t.Fatalf("expected blocked final, got %s", blocked.Final.State)
		}
		member := blocked.Final.Task.ID
		box := sqlite.LocalOutbox{Local: g.store, Parents: g.authority}
		must(t, box.SampleParentException(g.ctx, member))
		exerciseWakeOccurrence(t, g.localFixture, g.authority, g.parentID, member, func() {
			must(t, os.WriteFile(proof, []byte("verified fixture"), 0600))
			must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResume,
				Fence: ports.ParentFence{ChildName: parent.Final}}))
			g.tick(t)
			g.finish(t, parent.Final)
			if after := g.tick(t); after.Status != "completed" || after.Final.Artifact == nil {
				t.Fatalf("replacement final did not complete: %s", after.Status)
			}
		})
	})
	t.Run("unconfirmed_send_survives_restart", func(t *testing.T) {
		r := newReviewRegression(t, nil, nil)
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
		r.onWorker = func(ports.WorkerRequest) ports.WorkerResult { return actionableWorker("missing_evidence", "synthetic") }
		r.run(t, "blocked", "WORKER_BLOCKED")
		q := controllerQueueFixture(t, r.root)
		q.busy, q.loseReceipt = false, true
		wakeObserverPass(t, r.localFixture, r.store, nil, q)
		reopened, err := sqlite.OpenLocal(r.ctx, r.path, contract.Codec{}, "wake-restart", false)
		must(t, err)
		defer reopened.Close()
		q.loseReceipt = false
		wakeObserverPass(t, r.localFixture, reopened, nil, q)
		f := wakeStatus(t, actionItemsCLI(t, r.ctx, r.gw, "status", string(taskOne)))
		if len(q.messages) != 1 || f.Delivery == nil || f.Delivery.State != ports.NoticeUnknown ||
			f.ReadAt != nil || f.ClaimedAt != nil || presentation.ControllerWake(f).Stage != "delivery_unknown" {
			t.Fatalf("ambiguous receipt retried or promoted: calls=%d, row=%+v", len(q.messages), f)
		}
	})
}

// Keep each address bound until the last CLI read. Even a full member
// inspection that probes an expired binding can reach only this TCP fixture.
// Reject the TLS handshake before the controller can exchange any RPC data.
func offlineWakeEndpoint(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { listener.Close() })
	addr := listener.Addr().(*net.TCPAddr)
	if !addr.IP.IsLoopback() {
		t.Fatal("offline fixture escaped loopback")
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	return "https://" + addr.String()
}

func testWakeOfflineSQLite(t *testing.T) {
	s, c, p, _ := offlineControllerFixture(t)
	db := openSQLite(t, s.Path)
	db.SetMaxOpenConns(1)
	snapshot := func() (state [2]int64) {
		t.Helper()
		must(t, db.QueryRowContext(c.ctx, "PRAGMA data_version").Scan(&state[0]))
		must(t, db.QueryRowContext(c.ctx, "SELECT count(*) FROM lifecycle_ingress").Scan(&state[1]))
		return state
	}
	before := snapshot()
	verifyOfflineWake(t, c, s, p, func() {
		if after := snapshot(); after != before {
			t.Fatalf("preflight wrote the SQLite authority or ingress: %v -> %v", before, after)
		}
	})
}

func testWakeOfflineFinal(t *testing.T) {
	isolated(t)
	const id ports.ClusterID = "controller-wake"
	east := ports.Repository{Alias: "demo", Root: "/fixture/east", Key: "/fixture/east/.git"}
	west := ports.Repository{Alias: "demo", Root: "/fixture/west", Key: "/fixture/west/.git"}
	f := newActionItemsAuthority(t, id, map[ports.NodeID]string{"east": offlineWakeEndpoint(t), "west": offlineWakeEndpoint(t)},
		map[ports.NodeID]string{"east": fixtureNodeToken, "west": fixtureNodeToken + "-west"}, map[ports.NodeBinding][]ports.Repository{
			{Cluster: id, Node: "east", Instance: "wake-east"}: {east},
			{Cluster: id, Node: "west", Instance: "wake-west"}: {west},
		})
	p := f.parent(east, west, "request-00000000000000000000000000000081", "request-00000000000000000000000000000082")
	f.offline()
	store := f.authority.(*postgres.Store)
	must(t, store.EnsureLifecycle(f.ctx))
	journal := func() string {
		t.Helper()
		var rows string
		must(t, store.Pool.QueryRow(f.ctx, `SELECT coalesce(jsonb_agg(to_jsonb(i) ORDER BY seq)::text, '[]')
			FROM ato_cluster.lifecycle_ingress i`).Scan(&rows))
		return rows
	}
	before, ingress := f.snapshot(), journal()
	verifyOfflineWake(t, entrySurfaces{ctx: f.ctx, config: f.config, t: t}, store, p, func() {
		if journal() != ingress {
			t.Fatal("preflight inserted, changed or evicted PostgreSQL ingress")
		}
	})
	if f.snapshot() != before {
		t.Fatal("inspection changed the controller")
	}
}

func verifyOfflineWake(t *testing.T, c entrySurfaces, store record.ParentFollowThroughReader, p ports.ParentSnapshot, checkReadOnly func()) {
	t.Helper()
	root := string(p.Task.ID)
	read := func() ports.NoticeFollowThrough {
		return controllerFinal(t, c.ctx, store, p)
	}
	final := read()
	args := []string{"cluster", "status", "--task-id", root, "--child-task-id", string(p.Final.Task.ID), "--controller-wake"}
	status := c.cli(args...)
	requireReply(t, status, "")
	requireReply(t, c.cli(args...), "")
	requireReply(t, c.cli("cluster", "status", "--task-id", string(taskTwo), "--controller-wake"), ports.ErrNotFound)
	checkReadOnly()
	observed := decode[struct {
		Wake ports.ControllerWakeDiagnostic `json:"controller_wake"`
	}](t, status.Data).Wake
	if observed.ObservedAt.IsZero() || observed.Source == "" || observed.Capabilities.NativeWakeAck != ports.WakeUnsupported ||
		observed.Capabilities.ReadAck != ports.WakeUnsupported || observed.Reachability == ports.ControllerCanAttempt {
		t.Fatalf("offline preflight promoted an unverified controller route: %+v", observed)
	}
	row := wakeStatus(t, status)
	if row.ID != final.ID || row.TaskID != p.Final.Task.ID {
		t.Fatalf("controller returned another handling occurrence: %+v", row)
	}
	view := catchupView(t, c.cli("cluster", "inbox", "--aggregate", "--controller", "--parent-task-id", root,
		"--consumer", "wake", "--limit", "1"))
	assertControllerClusterSnapshot(t, view, p)
	for _, gap := range view.Gaps {
		if gap.Wake == nil || gap.Wake.Stage != "unknown" || gap.Wake.Source != "missing_source" {
			t.Fatalf("offline node supplied handling evidence: %+v", gap)
		}
	}
	for _, item := range view.Items {
		if item.Wake == nil || item.Wake.NativeWake != "unknown" || item.Wake.Source == "" || item.Wake.Reachability != ports.ControllerUnknown ||
			item.TaskID == p.Final.Task.ID && item.Wake.Stage != presentation.ControllerWake(row).Stage {
			t.Fatalf("missing or conflicting cross-host evidence: %+v", item)
		}
	}
	// The configured consumer has only read scope. A valid ID and a queue
	// hint convey no additional grant, even on the controller itself.
	requireReply(t, c.cli("cluster", "receipt-ack", "--task-id", root, "--follow-through", "claim",
		"--occurrence-id", final.ID, "--request-id", "read-only-handler"), ports.ErrForbidden)
	if got := read(); got.ReadAt != nil || got.ClaimedAt != nil || got.ID != final.ID {
		t.Fatalf("read-only controller changed the authority: %+v", got)
	}
}

func exerciseWakeOccurrence(t *testing.T, f *localFixture, authority *sqlite.Parents, root, target ports.TaskID, resolve func()) {
	t.Helper()
	call := func(args ...string) envelope.Result { return actionItemsCLI(t, f.ctx, f.gw, args...) }
	status := func() envelope.Result { return call("status", string(root)) }
	initial := wakeStatus(t, status())
	if authority == nil {
		// No live route, executable, or session index can escape the fixture.
		t.Setenv("ATO_CODEX_BIN", f.root+"/absent")
		t.Setenv("ATO_QUEUE_BIN", f.root+"/absent")
		s := &host.Services{Layout: host.Layout{StateRoot: f.root}, App: f.app, Local: f.store, Gateway: f.gw}
		probe := cliReply(t, f.ctx, cli.Options{Gateway: f.gw, Host: s}, "status", string(root), "--controller-wake")
		requireReply(t, probe, "")
		d := decode[struct {
			Wake ports.ControllerWakeDiagnostic `json:"controller_wake"`
		}](t, probe.Data).Wake
		if d.ObservedAt.IsZero() || d.Capabilities.NativeWakeAck != ports.WakeUnsupported ||
			d.Capabilities.ReadAck != ports.WakeUnsupported || d.Source == "" {
			t.Fatalf("missing host capability evidence: %+v", d)
		}
	}
	if initial.TaskID != target || initial.RunID == nil || initial.ReadAt != nil || initial.ClaimedAt != nil {
		t.Fatalf("missing original occurrence: %+v", initial)
	}
	if root != target {
		memberRows := wakeRows(t, call("status", string(root), "--child-task-id", string(target)))
		if len(memberRows) != 1 || memberRows[0].ID != initial.ID || memberRows[0].TaskID != target {
			t.Fatalf("member inspection lost the parent authority binding: %+v", memberRows)
		}
	}
	inspect := func(stage string) wakeHandling {
		t.Helper()
		res := status()
		requireReply(t, res, "")
		view := decode[struct {
			Rows []wakeHandling `json:"notice_follow_through"`
		}](t, res.Data)
		for _, row := range view.Rows {
			if row.ID == initial.ID {
				if row.Wake.Stage != stage || row.TaskID != target || !ports.Equal(row.RunID, initial.RunID) ||
					!ports.Equal(row.Epoch, initial.Epoch) || !ports.Equal(row.Generation, initial.Generation) {
					t.Fatalf("expected %s for original binding, got %+v", stage, row)
				}
				return row
			}
		}
		t.Fatalf("lost occurrence in status: %s", res.Data)
		return wakeHandling{}
	}
	q := controllerQueueFixture(t, f.root)
	wakeObserverPass(t, f, f.store, authority, q)
	busy := inspect("queue_occupied_before_send")
	if len(q.messages) != 0 || busy.Delivery == nil || busy.Delivery.State != ports.NoticePending ||
		busy.Delivery.Reason != ports.QueueOccupied || busy.ReadAt != nil {
		t.Fatal("occupied queue crossed the send fence")
	}
	// Age only the fixture's pre-send observation beyond the existing cooldown.
	fixtureSQL(t, f, "UPDATE notifications SET updated_at=updated_at-60 WHERE task_id=? AND state='pending' AND error=?", target, ports.QueueOccupied)
	q.busy = false
	wakeObserverPass(t, f, f.store, authority, q)
	delivered := inspect("queued_read_unconfirmed")
	if len(q.messages) != 1 || q.leased || delivered.ReadAt != nil || delivered.ClaimedAt != nil {
		t.Fatalf("queue manipulated controller handling: calls=%d, %+v", len(q.messages), delivered)
	}
	var hint wakeHint
	must(t, json.Unmarshal([]byte(q.messages[0]), &hint))
	p := hint.Payload
	if hint.Version != 1 || hint.Type != "controller.wakeup" || p.Action != "refresh_status" ||
		p.ID != initial.ID || p.TaskID != target || !ports.Equal(p.RunID, initial.RunID) ||
		!ports.Equal(p.Parent, initial.ParentID) || !ports.Equal(p.Epoch, initial.Epoch) ||
		!ports.Equal(p.Generation, initial.Generation) || root != target && !ports.Equal(p.Child, &target) ||
		strings.Contains(q.messages[0], "fixture-private") || strings.Contains(q.messages[0], session) {
		t.Fatalf("queue payload crossed occurrence or privacy boundary: %s", q.messages[0])
	}
	// The original observer is stopped. Reopen on disk and run the CLI
	// startup path for a new read-only consumer, including receipt history.
	t.Setenv("ATO_REPO_ROOT", f.repo.Root)
	t.Setenv("ATO_REPO_ALIAS", string(f.repo.Alias))
	query := []string{"inbox", "--aggregate", "--controller", "--limit", "1"}
	if authority != nil {
		query = append(query, "--parent-task-id", string(root), "--consumer", "wake")
	}
	reconnect := func() catchupResult {
		t.Helper()
		home := t.TempDir()
		t.Setenv("ATO_HOME", home)
		ledgers := []string{f.path}
		if authority != nil {
			ledgers = append(ledgers, sqlite.ParentPath(f.path))
		}
		for _, path := range ledgers {
			_, err := openSQLite(t, path).ExecContext(f.ctx, "VACUUM INTO ?", filepath.Join(home, filepath.Base(path)))
			must(t, err)
		}
		return catchupView(t, actionItemsCLI(t, f.ctx, nil, query...))
	}
	for range 2 {
		view := reconnect()
		if len(view.Items) != 1 || view.Items[0].Occurrence != p.ID || view.Items[0].Wake == nil || view.Items[0].FollowThrough == nil ||
			view.Items[0].Wake.Stage != delivered.Wake.Stage || view.Items[0].FollowThrough.ReadAt != nil ||
			authority != nil && (view.Receipts == nil || view.Receipts.Acknowledged != 0) {
			t.Fatalf("incorrect read-only catch-up: %+v", view)
		}
	}
	reopened, err := sqlite.OpenLocal(f.ctx, f.path, contract.Codec{}, "wake-observer-restart", false)
	must(t, err)
	defer reopened.Close()
	wakeObserverPass(t, f, reopened, authority, q)
	ack := func(action, key string) envelope.Result {
		return call("receipt-ack", string(root), "--follow-through", action, "--occurrence-id", p.ID, "--request-id", key)
	}
	requireReply(t, ack("diagnose", "premature-diagnosis"), ports.ErrStaleRequest)
	for _, step := range []struct{ action, stage string }{
		{"read", "read_unclaimed"}, {"claim", "claimed_waiting_progress"}, {"diagnose", "diagnosing"},
	} {
		for range 2 {
			requireReply(t, ack(step.action, "owner-"+step.action), "")
		}
		got := inspect(step.stage)
		if got.ReadAt == nil || (got.ClaimedAt == nil) != (step.action == "read") ||
			(got.ProgressAt != nil) != (step.action == "diagnose") {
			t.Fatalf("receipt advanced another phase: %+v", got)
		}
	}
	if len(q.messages) != 1 {
		t.Fatal("replay duplicated delivery")
	}
	resolve()
	old := inspect("resolved")
	if old.Current || old.Resolution == nil || old.Resolution.ProductID == "" || ports.Equal(old.Resolution.RunID, initial.RunID) {
		t.Fatalf("lost verified replacement resolution: %+v", old)
	}
	requireReply(t, ack("claim", "late-hint"), ports.ErrStaleRequest)
	if rows := reconnect().Items; slices.ContainsFunc(rows, func(i presentation.ControllerItem) bool { return i.Occurrence == p.ID }) {
		t.Fatal("receipt history recreated an action")
	}
	_ = inspect("resolved")
}
